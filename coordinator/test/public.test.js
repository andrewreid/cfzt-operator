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
const stagedTarget = "00000000-0000-0000-0000-000000000000.cfargotunnel.com";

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
  const wallTime = Date.now.bind(Date);
  let elapsed = 0;
  t.mock.method(Date, "now", () => wallTime() + elapsed);
  const storage = fakeStorage();
  const env = { ACCOUNT_ID: `test-account-${++sequence}`, CF_API_TOKEN: "test-token" };
  const zones = [
    { id: "parent-zone", name: "example.com", account: { id: env.ACCOUNT_ID } },
    { id: "child-zone", name: "apps.example.com", type: "full", status: "active", paused: false, account: { id: env.ACCOUNT_ID } },
    { id: "foreign-zone", name: hostname, account: { id: "another-account" } },
  ];
  const records = new Map();
  const apps = new Map();
  const policies = new Map();
  const tagRows = new Map();
  const requests = [];
  const probes = [];
  const challenges = new Map();
  const appReadbacks = new Map();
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
    if (path.includes("/dns_records")) row.created_on = data.get(newID)?.created_on ?? new Date(Date.now()).toISOString();
    if (path.startsWith("/access/apps")) row.updated_at = new Date(Date.now()).toISOString();
    data.set(newID, row);
    const key = `${method} ${path}`;
    if (faults.delete(key)) throw new Error("ambiguous response");
    return reply(row);
  }

  t.mock.method(globalThis, "fetch", async (url, options) => {
    if (url.origin === `https://${hostname}`) {
      probes.push({ path: url.pathname, method: options.method });
      const probeBase = url.pathname.replace(/\/cfzt-access-[a-f0-9-]+$/, "");
      const aud = challenges.get(url.pathname) ?? challenges.get(`${probeBase}/cfzt-access-*`);
      if (!aud) return new Response(null, { status: 530 });
      const query = new URLSearchParams({ kid: aud, meta: "dummy", redirect_url: url.pathname });
      const Location = `https://team.cloudflareaccess.com/cdn-cgi/access/login/${hostname}?${query}`;
      return new Response(null, { status: 302, headers: { Location } });
    }
    assert.equal(url.origin, "https://api.cloudflare.com");
    // Let the API limiter replenish between simulated upstream requests.
    elapsed += 250;
    const path = url.pathname.replace("/client/v4", "").replace(`/accounts/${env.ACCOUNT_ID}`, "");
    const { method } = options;
    const body = options.body && JSON.parse(options.body);
    requests.push({ method, path, params: Object.fromEntries(url.searchParams), body });
    if (path === "/zones") return reply(zones);
    if (path === "/cfd_tunnel/tunnel-one") return reply({ id: "tunnel-one", name: "managed-tunnel", remote_config: true });
    if (path.startsWith("/zones/child-zone/dns_records")) {
      const id = path.split("/")[4];
      if (method === "GET" && !id) {
        const type = url.searchParams.get("type");
        const name = url.searchParams.get("name.exact");
        return reply([...records.values()].filter((row) => row.type === type && (!name || row.name === name)));
      }
      return operation(method, path, body, records, id);
    }
    if (path.startsWith(`${accessRoot}/apps`)) {
      const id = path.split("/")[3];
      if (method === "GET" && appReadbacks.has(id)) return reply(appReadbacks.get(id));
      return operation(method, path, body, apps, id);
    }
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
  return { storage, env, zones, records, apps, policies, tagRows, requests, faults, probes, challenges, appReadbacks, call };
}

const dnsInput = {
  ZoneID: "child-zone", Name: hostname, Type: "CNAME", Content: "tunnel-one.cfargotunnel.com", Proxied: true, Comment: comment,
};
const appInput = { Name: "portal-web-cfzt", Domains: [`${hostname}/admin`, hostname], PolicyUUIDs: ["external-policy", "other-policy"], Tags: tags };
function protectedApp(id, domain, fields = {}) {
  return {
    id, domain, type: "self_hosted", aud: "a".repeat(64), tags, updated_at: timestamp,
    policies: [{ id: "external-policy", decision: "allow" }], ...fields,
  };
}

function stagedRecord(fields = {}) {
  return { id: "current", name: hostname, type: "CNAME", content: stagedTarget, proxied: true, comment, created_on: timestamp, ...fields };
}

const policyInput = {
  Name: "staff-cfzt", Decision: "non_identity", Include: [{ ServiceToken: "service-token" }, { Everyone: true }],
  Exclude: [{ Email: "guest@example.com" }, { EmailDomain: "blocked.example.com" }],
  Require: [{ IP: "192.0.2.0/24" }, { GeoCountryCode: "US" }], SessionDuration: "24h",
  PurposeJustificationRequired: true, PurposeJustificationPrompt: "Why do you need access?",
};

test("published routed Access verifies the exact scope, live app set, and base and child audiences", async (t) => {
  const {call, records, apps, probes, challenges, appReadbacks, storage, requests} = fixture(t);
  const aud = "1".repeat(64);
  const rootAud = "2".repeat(64);
  const root = protectedApp("root-app", hostname, {aud: rootAud});
  const api = protectedApp("api-app", `${hostname}/api`, {aud});
  const Input = {Applications: [root, api].map((app) => ({ID: app.id, Domains: [app.domain], PolicyUUIDs: ["external-policy"]}))};
  const verify = () => call("AccessApplications.Verify", {Input});
  records.set("current", stagedRecord());
  apps.set(root.id, root);
  apps.set(api.id, api);
  await assert.rejects(verify(), {code: "AccessPending"});
  assert.equal(probes.length, 0);
  records.get("current").content = dnsInput.Content;
  apps.set("foreign", protectedApp("foreign", `${hostname}/other`, {tags: []}));
  await assert.rejects(verify(), {code: "Conflict"});
  apps.delete("foreign");
  appReadbacks.set(api.id, {...api, policies: [{id: "wrong-policy", decision: "allow"}]});
  await assert.rejects(verify(), {code: "Conflict"});
  appReadbacks.delete(api.id);
  challenges.set("/", rootAud);
  challenges.set("/api", aud);
  challenges.set("/api/cfzt-access-*", rootAud);
  await assert.rejects(verify(), {code: "AccessPending"});
  assert.equal(await storage.get(`route-access:tunnel-one:${hostname}:${api.id}`), undefined);
  challenges.set("/api/cfzt-access-*", aud);
  assert.equal(await verify(), null);
  assert.deepEqual(await storage.get(`route-access:tunnel-one:${hostname}:${api.id}`), {aud, domains: [api.domain], teamName: "team"});
  assert.deepEqual(await storage.get(`route-access:tunnel-one:${hostname}:${root.id}`), {aud: rootAud, domains: [hostname], teamName: "team"});
  assert.equal(await storage.get("access-team-name"), "team");
  assert.equal(requests.some(({method}) => method !== "GET"), false);
});

test("explicit public Access paths use only the configured Bypass Everyone policy", async (t) => {
  const {call, env, apps, policies, records, storage, probes} = fixture(t);
  const Input = {Name: "health-cfzt", Domains: [`${hostname}/health`], Tags: tags, Public: true};
  const create = () => call("AccessApplications.Create", {Input});
  await assert.rejects(create(), {code: "Unavailable"});
  env.PUBLIC_BYPASS_POLICY_ID = "configured-public";
  const policy = {id: env.PUBLIC_BYPASS_POLICY_ID, decision: "bypass", include: [{everyone: {}}]};
  policies.set(policy.id, {...policy, require: [{ip: {ip: "192.0.2.0/24"}}]});
  await assert.rejects(create(), {code: "Conflict"});
  policies.set(policy.id, policy);
  await assert.rejects(call("AccessApplications.Create", {Input: {...Input, PolicyUUIDs: ["user-policy"]}}), {code: "Invalid"});
  const result = await create();
  assert.equal(result.Public, true);
  assert.deepEqual(result.PolicyUUIDs, [policy.id]);
  const live = apps.get(result.ID);
  assert.deepEqual(live.policies, [{id: policy.id, precedence: 0}]);
  live.updated_at = timestamp;
  records.set("current", stagedRecord({content: dnsInput.Content}));
  const verify = () => call("AccessApplications.Verify", {Input: {Applications: [{ID: result.ID, Domains: result.Domains, Public: true}]}});
  assert.equal(await verify(), null);
  assert.equal(probes.length, 0);
  assert.equal(await storage.get(`route-access:tunnel-one:${hostname}:${result.ID}`), undefined);
  await assert.rejects(call("AccessApplications.Verify", {Input: {Applications: [
    {ID: result.ID, Domains: result.Domains, PolicyUUIDs: [policy.id]},
  ]}}), {code: "Conflict"});
  policies.set(policy.id, {...policy, decision: "allow"});
  await assert.rejects(verify(), {code: "Conflict"});

  env.PUBLIC_BYPASS_POLICY_ID = "replacement-bypass";
  policies.set(env.PUBLIC_BYPASS_POLICY_ID, {...policy, id: env.PUBLIC_BYPASS_POLICY_ID});
  const [beforeRotation] = await call("AccessApplications.List", {Hostname: hostname});
  assert.equal(beforeRotation.Public, undefined);
  assert.deepEqual(beforeRotation.PolicyUUIDs, [policy.id]);
  await assert.rejects(verify(), {code: "Conflict"});
  const rotated = await call("AccessApplications.Update", {ID: result.ID, Input});
  assert.equal(rotated.ID, result.ID);
  assert.equal(rotated.Public, true);
  assert.deepEqual(rotated.PolicyUUIDs, [env.PUBLIC_BYPASS_POLICY_ID]);
  apps.get(rotated.ID).updated_at = timestamp;
  assert.equal(await verify(), null);
});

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

test("protected DNS creation requires the complete set of valid owned applications", async (t) => {
  const { call, apps, records, requests, storage } = fixture(t);
  const create = (AccessAppIDs) => call("DNSRecords.CreateProtected", { Input: { ...dnsInput, AccessAppIDs } });
  for (const ids of [undefined, [], ["app", "app"], [""], ["../app"]]) {
    await assert.rejects(create(ids), { code: "Invalid" });
  }
  await assert.rejects(create(["app"]), { code: "AccessPending" });
  apps.set("app", protectedApp("app", hostname, { policies: [] }));
  await assert.rejects(create(["app"]), { code: "Conflict" });
  apps.get("app").policies = [{ id: "staff", decision: "allow" }];
  apps.set("foreign", protectedApp("bad/app", `${hostname}/admin`));
  await assert.rejects(create(["app"]), { code: "Conflict" });
  apps.set("foreign", protectedApp("foreign", `${hostname}/admin`, { tags: [] }));
  await assert.rejects(create(["app", "foreign"]), { code: "Conflict" });
  apps.delete("foreign");
  await storage.put("public-resource:app:app", { owner: { hostname, site: "away", uid: exposure.UID } });
  await assert.rejects(create(["app"]), { code: "Conflict" });
  assert.equal(records.size, 0);
  assert.equal(requests.some(({ method }) => method !== "GET"), false);
});

test("protected DNS stages through a lost response and cuts over once every Access challenge is ready", async (t) => {
  const { call, apps, records, requests, faults, probes, challenges, appReadbacks } = fixture(t);
  const root = protectedApp("root", hostname);
  const admin = protectedApp("admin", `${hostname}/admin`, { aud: "b".repeat(64) });
  apps.set(root.id, root);
  apps.set(admin.id, admin);
  const Input = { ...dnsInput, AccessAppIDs: [root.id, admin.id] };
  const create = () => call("DNSRecords.CreateProtected", { Input });
  const ID = "dns_records-1";
  const update = () => call("DNSRecords.UpdateProtected", { ID, Input });
  faults.set("POST /zones/child-zone/dns_records", true);
  await assert.rejects(create(), { code: "Unavailable" });
  assert.equal(records.get(ID).content, stagedTarget);
  await assert.rejects(create(), { code: "AccessPending" });
  assert.equal(probes.length, 0);
  await assert.rejects(call("DNSRecords.Create", { Input: dnsInput }), { code: "Conflict" });
  await assert.rejects(call("DNSRecords.Update", { ID, Input: dnsInput }), { code: "Conflict" });

  records.get(ID).created_on = timestamp;
  for (const value of [undefined, "2025-02-30T00:00:00Z", new Date(Date.now() + 60_000).toISOString()]) {
    admin.updated_at = value;
    await assert.rejects(update(), { code: "AccessPending" });
  }
  admin.updated_at = timestamp;
  appReadbacks.set(admin.id, { ...admin, updated_at: new Date().toISOString() });
  await assert.rejects(update(), { code: "AccessPending" });
  assert.equal(probes.length, 0);
  appReadbacks.clear();

  challenges.set("/", root.aud);
  await assert.rejects(update(), { code: "AccessPending" });
  assert.deepEqual(probes, [{ method: "GET", path: "/" }, { method: "GET", path: "/admin" }]);
  assert.equal(records.get(ID).content, stagedTarget);
  assert.equal(requests.filter(({ method }) => method === "POST").length, 1);
  assert.equal(requests.filter(({ method }) => method === "PUT").length, 0);

  challenges.set("/admin", admin.aud);
  faults.set(`PUT /zones/child-zone/dns_records/${ID}`, true);
  await assert.rejects(update(), { code: "Unavailable" });
  assert.equal(records.get(ID).content, dnsInput.Content);
  assert.deepEqual(await create(), { ...dnsInput, ID });
  assert.equal(requests.filter(({ method }) => method === "PUT").length, 1);
});

test("protected DNS only probes a sole proxied staging record in an authoritative zone", async (t) => {
  const { call, apps, records, requests, probes, zones } = fixture(t);
  const app = protectedApp("root", hostname);
  apps.set(app.id, app);
  const record = stagedRecord();
  records.set(record.id, record);
  const Input = { ...dnsInput, AccessAppIDs: [app.id] };
  const update = () => call("DNSRecords.UpdateProtected", { ID: record.id, Input });
  const zone = zones[1];
  for (const changes of [{ type: "partial" }, { status: "pending" }, { paused: true }, { paused: undefined }]) {
    Object.assign(zone, changes);
    await assert.rejects(update(), { code: "AccessPending" });
    Object.assign(zone, { type: "full", status: "active", paused: false });
  }
  zones.push({ ...zone, id: "duplicate-zone" });
  await assert.rejects(update(), { code: "AccessPending" });
  zones.pop();
  records.set("delegation", { id: "delegation", name: hostname, type: "NS", content: "ns.example.net" });
  await assert.rejects(update(), { code: "AccessPending" });
  records.delete("delegation");
  records.set("another", stagedRecord({ id: "another" }));
  await assert.rejects(update(), { code: "Conflict" });
  records.delete("another");
  record.proxied = false;
  await assert.rejects(update(), { code: "Conflict" });
  record.proxied = true;
  record.comment += " | extra";
  await assert.rejects(update(), { code: "Conflict" });
  assert.equal(probes.length, 0);
  assert.equal(requests.some(({ method }) => method !== "GET"), false);
});

test("protected wildcard DNS can settle by age and still requires exact ownership", async (t) => {
  const { call, apps, records, probes } = fixture(t);
  const wildcard = "*.apps.example.com";
  const Scope = { ...exposure, Hostname: wildcard };
  const app = protectedApp("wildcard", `${wildcard}/admin`);
  const record = stagedRecord({ name: wildcard });
  apps.set(app.id, app);
  records.set(record.id, record);
  const result = await call("DNSRecords.CreateProtected", { Scope, Input: { ...dnsInput, Name: wildcard, AccessAppIDs: [app.id] } });
  assert.equal(result.ID, record.id);
  assert.equal(result.Content, dnsInput.Content);
  assert.equal(probes.length, 0);
});

test("protected Service Auth DNS can settle without an edge probe in a partial zone", async (t) => {
  const { call, apps, records, probes, zones, requests } = fixture(t);
  zones[1].type = "partial";
  const app = protectedApp("service-auth", hostname, { policies: [{ id: "service", decision: "non_identity" }] });
  const record = stagedRecord();
  apps.set(app.id, app);
  records.set(record.id, record);
  const Input = { ...dnsInput, AccessAppIDs: [app.id] };
  assert.equal((await call("DNSRecords.UpdateProtected", { ID: record.id, Input })).Content, dnsInput.Content);
  assert.equal(probes.length, 0);
  assert.equal(requests.some(({ params }) => params.type === "NS"), false);
});

test("legacy DNS can leave staging after Access removal and protected rerouting keeps existing DNS live", async (t) => {
  const { call, apps, records, storage, requests, probes } = fixture(t);
  const record = stagedRecord();
  records.set(record.id, record);
  const app = protectedApp("root", hostname);
  const owner = { hostname, site: site.id, uid: exposure.UID };
  app.domain = "moved.apps.example.com";
  apps.set(app.id, app);
  await storage.put(`public-host:${hostname}:app:${app.id}`, { kind: "app", id: app.id, owner });
  const update = () => call("DNSRecords.Update", { ID: record.id, Input: dnsInput });
  await assert.rejects(update(), { code: "Conflict" });
  apps.delete(app.id);
  assert.equal((await update()).Content, dnsInput.Content);
  records.get(record.id).content = "previous-tunnel.cfargotunnel.com";
  const count = requests.length;
  const reroute = await call("DNSRecords.UpdateProtected", { ID: record.id, Input: { ...dnsInput, AccessAppIDs: ["existing-app"] } });
  assert.equal(reroute.Content, dnsInput.Content);
  assert.equal(probes.length, 0);
  assert.equal(requests.slice(count).some(({ path }) => path.startsWith("/access")), false);
  const nilID = stagedTarget.split(".")[0];
  await assert.rejects(call("DNSRecords.UpdateProtected", {
    Scope: { ...exposure, TunnelID: nilID }, ID: record.id, Input: { ...dnsInput, Content: stagedTarget, AccessAppIDs: ["existing-app"] },
  }), { code: "Invalid" });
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
