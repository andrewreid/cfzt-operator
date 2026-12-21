import assert from "node:assert/strict";
import test from "node:test";
import { assertPublicReleased, publish } from "../src/public.js";

const hostname = "portal.apps.example.com";
const site = { id: "home", suffixes: ["apps.example.com"], policyAdmin: true };
const exposure = { Kind: "Exposure", UID: "exposure-owner", Hostname: hostname, TunnelID: "tunnel-one" };
const accessPolicy = { Kind: "AccessPolicy", UID: "policy-owner" };
const accessRoot = "/access";
const comment = "managed-by=cfzt-operator source-uid=exposure-owner";
const tags = ["managed-by=cfzt-operator", "source-uid-0=exposure-owner"];
const timestamp = "2025-01-01T00:00:00Z";

function fakeStorage() {
  const data = new Map([["tunnel:tunnel-one", { site: site.id, uid: "tunnel-owner", name: "managed-tunnel" }]]);
  return {
    async get(key) { return structuredClone(data.get(key)); },
    async put(key, value) {
      const entries = typeof key === "string" ? [[key, value]] : Object.entries(key);
      for (const [name, item] of entries) data.set(name, structuredClone(item));
    },
    async delete(keys) {
      for (const key of Array.isArray(keys) ? keys : [keys]) data.delete(key);
    },
    async list({ prefix }) {
      return new Map([...data].filter(([key]) => key.startsWith(prefix)));
    },
  };
}

let sequence = 0;
function fixture(t) {
  const storage = fakeStorage();
  const env = { ACCOUNT_ID: `test-account-${++sequence}`, CF_API_TOKEN: "test-token" };
  const zones = [
    { id: "parent-zone", name: "example.com", account: { id: env.ACCOUNT_ID } },
    { id: "child-zone", name: "apps.example.com", account: { id: env.ACCOUNT_ID } },
    { id: "foreign-zone", name: hostname, account: { id: "another-account" } },
  ];
  const records = new Map();
  const apps = new Map();
  const policies = new Map();
  const tagRows = new Map();
  const requests = [];
  const reply = (result, status = 200) => Response.json({ success: status === 200, result }, { status });
  const faults = new Map();

  function operation(method, path, body, data, id) {
    if (method === "GET") return id ? (data.has(id) ? reply(data.get(id)) : reply(null, 404)) : reply([...data.values()]);
    if (method === "DELETE") {
      if (!data.delete(id)) return reply(null, 404);
      return reply(null);
    }
    const newID = id || `${path.split("/").at(-1)}-${data.size + 1}`;
    if (method === "PUT" && !data.has(id)) return reply(null, 404);
    const row = { ...body, id: newID };
    data.set(newID, row);
    const key = `${method} ${path}`;
    if (faults.delete(key)) throw new Error("ambiguous response");
    return reply(row);
  }

  t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(url.origin, "https://api.cloudflare.com");
    const path = url.pathname.replace("/client/v4", "").replace(`/accounts/${env.ACCOUNT_ID}`, "");
    const { method } = options;
    const body = options.body && JSON.parse(options.body);
    requests.push({ method, path, params: Object.fromEntries(url.searchParams), body });
    if (path === "/zones") return reply(zones);
    if (path === "/cfd_tunnel/tunnel-one") return reply({ id: "tunnel-one", name: "managed-tunnel", remote_config: true });
    if (path.startsWith("/zones/child-zone/dns_records")) {
      return operation(method, path, body, records, path.split("/")[4]);
    }
    if (path.startsWith(`${accessRoot}/apps`)) return operation(method, path, body, apps, path.split("/")[3]);
    if (path.startsWith(`${accessRoot}/policies`)) return operation(method, path, body, policies, path.split("/")[3]);
    if (path.startsWith(`${accessRoot}/tags`)) {
      const tag = decodeURIComponent(path.split("/")[3] ?? "");
      if (method === "GET") {
        if (!tagRows.has(tag)) return reply(null, 404);
        const app_count = [...apps.values()].filter((app) => app.tags?.includes(tag)).length;
        return reply({ ...tagRows.get(tag), app_count });
      }
      if (method === "POST") {
        const row = { name: body.name, created_at: timestamp };
        tagRows.set(body.name, row);
        return reply(row);
      }
      if (method === "DELETE") {
        tagRows.delete(tag);
        return reply(null);
      }
    }
    throw new Error(`unexpected upstream request ${method} ${path}`);
  });

  const call = (Op, request = {}, caller = site) => publish(storage, env, { Op, Scope: exposure, ...request }, caller);
  return { storage, env, zones, records, apps, policies, tagRows, requests, faults, call };
}

const dnsInput = {
  ZoneID: "child-zone", Name: hostname, Type: "CNAME", Content: "tunnel-one.cfargotunnel.com", Proxied: true, Comment: comment,
};
const appInput = { Name: "portal-web-cfzt", Domains: [`${hostname}/admin`, hostname], PolicyUUIDs: ["external-policy", "other-policy"], Tags: tags };
const policyInput = {
  Name: "staff-cfzt", Decision: "non_identity", Include: [{ ServiceToken: "service-token" }, { Everyone: true }],
  Exclude: [{ Email: "guest@example.com" }, { EmailDomain: "blocked.example.com" }],
  Require: [{ IP: "192.0.2.0/24" }, { GeoCountryCode: "US" }], SessionDuration: "24h",
  PurposeJustificationRequired: true, PurposeJustificationPrompt: "Why do you need access?",
};

test("zone resolution stays in the account and selects its longest matching zone", async (t) => {
  const { call, env, requests } = fixture(t);
  assert.deepEqual(await call("Zones.Resolve", { Hostname: hostname.toUpperCase() + "." }), { ID: "child-zone", Name: "apps.example.com" });
  assert.deepEqual(requests[0].params, { "account.id": env.ACCOUNT_ID });
  assert.deepEqual(await call("Zones.List"), [{ ID: "child-zone", Name: "apps.example.com" }]);
  await assert.rejects(call("Zones.Resolve", { Hostname: "unrelated.example.com" }), { code: "Forbidden" });
  await assert.rejects(call("DNSRecords.List", { ...dnsInput, ZoneID: "parent-zone" }), { code: "Forbidden" });
  assert.equal(requests.some(({ path }) => path.includes("dns_records")), false);
});

test("DNS enforces proxied site-owned target, exact hostname and ownership before writing", async (t) => {
  const { call, records, requests } = fixture(t);
  await assert.rejects(call("DNSRecords.Create", { Input: { ...dnsInput, Type: "TXT" } }), { code: "Invalid" });
  await assert.rejects(call("DNSRecords.Create", { Input: { ...dnsInput, Proxied: false } }), { code: "Invalid" });
  await assert.rejects(call("DNSRecords.Create", { Input: { ...dnsInput, Content: "foreign.cfargotunnel.com" } }), { code: "Invalid" });
  await assert.rejects(call("DNSRecords.Create", { Input: dnsInput }, { ...site, id: "away" }), { code: "Conflict" });
  assert.equal(requests.some(({ method }) => method === "POST"), false);

  records.set("foreign", { id: "foreign", name: hostname, type: "CNAME", content: "running.example.net", comment: "manually managed" });
  await assert.rejects(call("DNSRecords.Delete", { ZoneID: "child-zone", ID: "foreign" }), { code: "Conflict" });
  await assert.rejects(call("DNSRecords.Update", { ID: "foreign", Input: dnsInput }), { code: "Conflict" });
  await assert.rejects(call("DNSRecords.Create", { Input: dnsInput }), { code: "Conflict" });
  const [record] = await call("DNSRecords.List", dnsInput);
  assert.equal(record.ID, "foreign");
  assert.equal(record.Comment, "");
  assert.equal(record.Content, "");
  assert.equal(requests.some(({ method }) => method !== "GET"), false);
});

test("ambiguous DNS creation is reconciled and known drift prevents release", async (t) => {
  const { call, records, requests, storage, env, faults } = fixture(t);
  faults.set("POST /zones/child-zone/dns_records", true);
  await assert.rejects(call("DNSRecords.Create", { Input: dnsInput }), { code: "Unavailable" });
  const record = await call("DNSRecords.Create", { Input: dnsInput });
  assert.deepEqual(record, { ...dnsInput, ID: "dns_records-1" });
  assert.equal(requests.filter(({ method }) => method === "POST").length, 1);
  records.get(record.ID).comment = "edited outside coordinator";
  await assert.rejects(assertPublicReleased(storage, env, { Scope: exposure }, site, { dns: true, access: false }), { code: "Conflict" });
  records.get(record.ID).comment = comment;
  await call("DNSRecords.Delete", { ZoneID: "child-zone", ID: record.ID });
  await assertPublicReleased(storage, env, { Scope: exposure }, site, { dns: true, access: false });
  assert.equal(requests.some(({ path }) => path.startsWith("/access")), false);
});

test("Access rejects cross-host ownership and leaves unrelated app data outside the scoped read", async (t) => {
  const { call, apps, requests } = fixture(t);
  const foreign = {
    id: "foreign", name: "Foreign App", type: "self_hosted", domain: "foreign.example.net",
    destinations: [{ type: "public", uri: hostname }, { type: "public", uri: "foreign.example.net/secret" }],
    policies: [{ id: "private-policy", precedence: 0 }], tags,
  };
  apps.set(foreign.id, foreign);
  assert.deepEqual(await call("AccessApplications.List", { Hostname: hostname }), [
    { ID: "foreign", Name: "", Domain: hostname, Domains: [hostname], PolicyUUIDs: [], Tags: [] },
  ]);
  await assert.rejects(call("AccessApplications.Update", { ID: foreign.id, Input: appInput }), { code: "Conflict" });
  await assert.rejects(call("AccessApplications.Delete", { ID: foreign.id }), { code: "Conflict" });
  await assert.rejects(call("AccessApplications.Create", { Input: appInput }), { code: "Conflict" });
  await assert.rejects(call("AccessApplications.Create", { Input: { ...appInput, Domains: ["foreign.example.net"] } }), { code: "Forbidden" });
  assert.equal(requests.some(({ method }) => method !== "GET"), false);
});

test("Access guards wildcard and concrete overlap for writes and keeps discovery scoped", async (t) => {
  const { call, apps, requests } = fixture(t);
  const wildcard = "*.apps.example.com";
  apps.set("wildcard", { id: "wildcard", type: "self_hosted", domain: wildcard });
  assert.deepEqual(await call("AccessApplications.List", { Hostname: hostname }), []);
  await assert.rejects(call("AccessApplications.Create", { Input: appInput }), { code: "Conflict" });

  apps.clear();
  apps.set("concrete", { id: "concrete", type: "self_hosted", domain: `${hostname}/admin` });
  await assert.rejects(call("AccessApplications.Create", {
    Scope: { ...exposure, Hostname: wildcard }, Input: { ...appInput, Domains: [wildcard] },
  }), { code: "Conflict" });
  assert.equal(requests.some(({ method }) => method !== "GET"), false);
});

test("Access serializes public destinations and precedence and restricts tag cleanup", async (t) => {
  const { call, apps, records, requests, tagRows, storage, env } = fixture(t);
  const app = await call("AccessApplications.Create", { Input: appInput });
  assert.deepEqual(app.PolicyUUIDs, appInput.PolicyUUIDs);
  assert.deepEqual(requests.find(({ method, path }) => method === "POST" && path === "/access/apps").body, {
    name: appInput.Name, domain: appInput.Domains[0], type: "self_hosted", tags,
    destinations: appInput.Domains.map((uri) => ({ type: "public", uri })),
    policies: [{ id: "external-policy", precedence: 0 }, { id: "other-policy", precedence: 1 }],
  });
  apps.get(app.ID).policies.reverse();
  const [live] = await call("AccessApplications.List", { Hostname: hostname });
  assert.deepEqual(live.PolicyUUIDs, appInput.PolicyUUIDs);
  assert.equal((await call("AccessApplications.Create", { Input: appInput })).ID, app.ID);
  await call("AccessTags.Delete", { Name: tags[1] });
  assert.equal(tagRows.has(tags[1]), true);
  await assert.rejects(call("AccessTags.Delete", { Name: tags[0] }), { code: "Forbidden" });
  await assert.rejects(call("AccessTags.Delete", { Name: "foreign-tag" }), { code: "Forbidden" });
  await assert.rejects(assertPublicReleased(storage, env, { Scope: exposure }, site, { dns: false, access: true }), { code: "Conflict" });
  await call("AccessApplications.Delete", { ID: app.ID });
  await call("AccessTags.Delete", { Name: tags[1], Scope: { ...exposure, Hostname: "another.apps.example.com" } });
  assert.equal(tagRows.has(tags[1]), true);
  await call("AccessTags.Delete", { Name: tags[1] });
  assert.equal(tagRows.has(tags[1]), false);
  assert.equal(tagRows.has(tags[0]), true);
  records.set("dns", { id: "dns", name: hostname, type: "CNAME", comment });
  await assertPublicReleased(storage, env, { Scope: exposure }, site, { dns: false, access: true });
  assert.equal(requests.some(({ path }) => path === "/zones"), false);
});

test("Access policy creation recovers both lost POST and lost final rename responses", async (t) => {
  const { call, faults, policies, requests } = fixture(t);
  const request = { Scope: accessPolicy, Input: policyInput };
  faults.set("POST /access/policies", true);
  faults.set("PUT /access/policies/policies-1", true);
  await assert.rejects(call("AccessPolicies.Create", request), { code: "Unavailable" });
  assert.deepEqual(await call("AccessPolicies.List", { Scope: accessPolicy }), []);
  await assert.rejects(call("AccessPolicies.Create", request), { code: "Unavailable" });
  const result = await call("AccessPolicies.Create", request);
  assert.deepEqual(result, { ID: "policies-1", ...policyInput });
  assert.equal(policies.size, 1);
  assert.equal(requests.filter(({ method }) => method === "POST").length, 1);
  const body = requests.find(({ method }) => method === "PUT").body;
  assert.deepEqual(body.include, [{ service_token: { token_id: "service-token" } }, { everyone: {} }]);
  assert.deepEqual(body.exclude, [{ email: { email: "guest@example.com" } }, { email_domain: { domain: "blocked.example.com" } }]);
  assert.deepEqual(body.require, [{ ip: { ip: "192.0.2.0/24" } }, { geo: { country_code: "US" } }]);
  assert.equal(body.session_duration, "24h");
  assert.equal(body.purpose_justification_required, true);
});

test("policy metadata is restricted and explicit import never trusts caller-supplied identity alone", async (t) => {
  const { call, env, policies, requests } = fixture(t);
  policies.set("external", { id: "external", name: "unrelated-policy", include: [{ group: { id: "id" } }] });
  policies.set("legacy", { id: "legacy", name: "staff-cfzt", include: [{ group: { id: "id" } }], app_count: 1 });
  const request = { Scope: accessPolicy, ID: "legacy" };
  const listed = await call("AccessPolicies.List", { Scope: accessPolicy });
  assert.deepEqual(listed.map(({ ID, Include }) => ({ ID, Include })), [{ ID: "legacy", Include: null }]);
  await assert.rejects(call("AccessPolicies.GetMetadata", request), { code: "Conflict" });
  await assert.rejects(call("AccessPolicies.Delete", request), { code: "Conflict" });
  assert.equal(requests.some(({ path }) => path.endsWith("/legacy")), false);

  env.POLICY_MIGRATIONS_JSON = JSON.stringify([{ id: "legacy", site: site.id, uid: accessPolicy.UID, name: "staff-cfzt" }]);
  await assert.rejects(call("AccessPolicies.GetMetadata", request, { ...site, id: "away" }), { code: "Conflict" });
  await assert.rejects(call("AccessPolicies.GetMetadata", request, { ...site, policyAdmin: false }), { code: "Forbidden" });
  assert.equal((await call("AccessPolicies.GetMetadata", request)).Name, "staff-cfzt");
  delete env.POLICY_MIGRATIONS_JSON;
  await assert.rejects(call("AccessPolicies.Get", request), { code: "UnsupportedAccessRule" });
  await assert.rejects(call("AccessPolicies.Update", { ...request, Input: policyInput }), { code: "UnsupportedAccessRule" });
  await assert.rejects(call("AccessPolicies.Delete", request), { code: "Conflict" });
  assert.equal(requests.some(({ method }) => method === "DELETE" || method === "PUT"), false);
});

test("scope-only policy cleanup recovers a staged policy without touching foreign names", async (t) => {
  const { call, faults, policies, requests } = fixture(t);
  const request = { Scope: accessPolicy };
  faults.set("POST /access/policies", true);
  await assert.rejects(call("AccessPolicies.Create", { ...request, Input: policyInput }), { code: "Unavailable" });
  const stagedName = policies.get("policies-1").name;
  assert.match(stagedName, /^cfzt-pending-/);
  policies.set("foreign", { id: "foreign", name: policyInput.Name });
  const reads = requests.length;
  await call("AccessPolicies.CleanupPending", request, { ...site, id: "away" });
  await call("AccessPolicies.CleanupPending", { Scope: { ...accessPolicy, UID: "another-owner" } });
  assert.equal(requests.length, reads);
  const staged = policies.get("policies-1");
  policies.delete(staged.id);
  await assert.rejects(call("AccessPolicies.CleanupPending", request), { code: "Unavailable" });
  policies.set(staged.id, staged);
  await call("AccessPolicies.CleanupPending", request);
  await call("AccessPolicies.CleanupPending", request);
  assert.deepEqual([...policies.keys()], ["foreign"]);
  assert.equal(requests.filter(({ method }) => method === "DELETE").length, 1);
});

test("scope-only policy cleanup finds a completed binding after a lost coordinator reply", async (t) => {
  const { call, policies, requests } = fixture(t);
  const request = { Scope: accessPolicy };
  const created = await call("AccessPolicies.Create", { ...request, Input: policyInput });
  const row = policies.get(created.ID);
  row.app_count = 1;
  await assert.rejects(call("AccessPolicies.CleanupPending", request), { code: "Conflict" });
  row.app_count = 0;
  row.name = "manually-renamed";
  await assert.rejects(call("AccessPolicies.CleanupPending", request), { code: "Conflict" });
  row.name = policyInput.Name;
  await call("AccessPolicies.CleanupPending", request);
  await call("AccessPolicies.CleanupPending", request);
  assert.equal(policies.size, 0);
  assert.equal(requests.filter(({ method }) => method === "DELETE").length, 1);
});
