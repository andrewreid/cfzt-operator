import assert from "node:assert/strict";
import test from "node:test";
import { assertPublicReleased, publish } from "../src/public.js";
import { sharedBypassPolicyPrefix } from "../src/bypass-policy.js";
import { routeBypassKey, routeBypassStateKey } from "../src/route-access.js";
import { tunnels } from "../src/tunnels.js";

const hostname = "portal.apps.example.com";
const site = { id: "home", suffixes: ["apps.example.com"], policyAdmin: true };
const exposure = { Kind: "Exposure", UID: "exposure-owner", Hostname: hostname, TunnelID: "tunnel-one" };
const accessPolicy = { Kind: "AccessPolicy", UID: "policy-owner" };
const accessRoot = "/access";
const comment = "managed-by=cfzt-operator source-uid=exposure-owner";
const tags = ["managed-by=cfzt-operator", "source-uid-0=exposure-owner"];
const timestamp = "2025-01-01T00:00:00Z";
const stagedTarget = "00000000-0000-0000-0000-000000000000.cfargotunnel.com";
const oidc = "983c8087-f9ba-46fa-85aa-de1416c79ed6";
const saml = "4d69fa80-b87a-416f-9ccc-5bea8908145d";
const instantAuth = {AllowedIdPs: [oidc], InstantAuth: true};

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
  const policyReadbacks = new Map();
  const policyWrites = new Map();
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
    const override = policyWrites.get(`${method} ${path}`);
    const row = { ...body, id: newID, ...override };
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
    if (/^\/cfd_tunnel\/tunnel-(one|two)$/.test(path)) return reply({ id: path.split("/").at(-1), name: "managed-tunnel", remote_config: true });
    if (path.endsWith("/configurations") && method === "PUT") return reply({});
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
    if (path.startsWith(`${accessRoot}/policies`)) {
      const id = path.split("/")[3];
      if (method === "GET" && policyReadbacks.has(id)) return policyReadbacks.get(id)();
      return operation(method, path, body, policies, id);
    }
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
  return { storage, env, zones, records, apps, policies, tagRows, requests, faults, probes, challenges, appReadbacks, policyReadbacks, policyWrites, call };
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

test("authenticated apps validate, write, read back, preserve unmanaged settings and explicitly reset", async (t) => {
  const {call, env, requests, apps, appReadbacks} = fixture(t);
  const create = (Authentication) => call("AccessApplications.CreateAuthenticated", {Input: {...appInput, Authentication}});
  for (const auth of [null, {AllowedIdPs: []}, {AllowedIdPs: ["invalid"], InstantAuth: false},
    {AllowedIdPs: [oidc, oidc.toUpperCase()], InstantAuth: false}, {AllowedIdPs: [oidc, saml], InstantAuth: true}]) {
    await assert.rejects(create(auth), {code: "Invalid"});
  }
  await assert.rejects(call("AccessApplications.Create", {Input: {...appInput, Authentication: instantAuth}}), {code: "Invalid"});
  env.PUBLIC_BYPASS_POLICY_ID = "public-policy";
  await assert.rejects(call("AccessApplications.CreateAuthenticated", {Input: {...appInput, PolicyUUIDs: [], Public: true,
    Authentication: instantAuth}}), {code: "Invalid"});
  assert.equal(requests.length, 0);

  const created = await create({AllowedIdPs: [oidc.toUpperCase()], InstantAuth: true});
  assert.deepEqual(created.Authentication, instantAuth);
  assert.equal(created.AuthenticationManaged, true);
  const writes = () => requests.filter(({method, path}) => (method === "POST" || method === "PUT") && path.startsWith("/access/apps"));
  assert.deepEqual(writes()[0].body.allowed_idps, [oidc]);
  assert.equal(writes()[0].body.auto_redirect_to_identity, true);
  assert.equal((await create(instantAuth)).ID, created.ID);
  assert.equal(writes().length, 1);
  await assert.rejects(create({AllowedIdPs: [saml], InstantAuth: false}), {code: "Conflict"});

  const {ID} = created;
  assert.deepEqual((await call("AccessApplications.Update", {ID, Input: appInput})).Authentication, instantAuth);
  assert.deepEqual(writes()[1].body.allowed_idps, [oidc]);
  appReadbacks.set(ID, apps.get(ID));
  await assert.rejects(call("AccessApplications.UpdateAuthenticated", {ID, Input: appInput}), {code: "AccessPending"});
  appReadbacks.delete(ID);
  const cleared = await call("AccessApplications.UpdateAuthenticated", {ID, Input: appInput});
  assert.equal(Object.hasOwn(cleared, "Authentication"), false);
  assert.equal(cleared.AuthenticationManaged, true);
  assert.deepEqual(writes().at(-1).body.allowed_idps, []);
  assert.equal(writes().at(-1).body.auto_redirect_to_identity, false);
  assert.equal(Object.hasOwn((await call("AccessApplications.List", {Hostname: hostname}))[0], "Authentication"), false);
  apps.set("foreign-auth-app", protectedApp("foreign-auth-app", `${hostname}/other`, {tags: [], allowed_idps: [saml]}));
  const foreign = (await call("AccessApplications.List", {Hostname: hostname})).find(({ID}) => ID === "foreign-auth-app");
  assert.equal(Object.hasOwn(foreign, "Authentication"), false);
});

test("only confirmed authentication ownership follows a group app across sites and survives reset", async (t) => {
  const {call, apps, faults, appReadbacks} = fixture(t);
  const Scope = {...exposure, Group: "shared-group"};
  const groupTags = ["managed-by=cfzt-operator", "source-uid-0=shared-group"];
  const peer = {...site, id: "peer"};
  const app = protectedApp("group-app", hostname, {tags: groupTags, allowed_idps: [oidc], auto_redirect_to_identity: true});
  apps.set(app.id, app);
  const Input = {...appInput, Domains: [hostname], Tags: groupTags};
  const update = (Op, input, caller = site) => call(Op, {Scope, ID: app.id, Input: input}, caller);
  const list = async (caller = site) => (await call("AccessApplications.List", {Scope, Hostname: hostname}, caller))[0];

  // An unconfirmed write cannot claim a manually configured matching value.
  faults.set(`PUT /access/apps/${app.id}`, true);
  await assert.rejects(update("AccessApplications.UpdateAuthenticated", {...Input, Authentication: instantAuth}), {code: "Unavailable"});
  assert.equal((await list()).AuthenticationManaged, undefined);
  assert.equal((await list(peer)).AuthenticationManaged, undefined);
  assert.equal((await update("AccessApplications.Update", Input)).AuthenticationManaged, undefined);

  // The write confirms the setting even when the extra GET is stale.
  appReadbacks.set(app.id, {...apps.get(app.id), auto_redirect_to_identity: false});
  await assert.rejects(update("AccessApplications.UpdateAuthenticated", {...Input, Authentication: instantAuth}), {code: "AccessPending"});
  appReadbacks.clear();
  assert.equal((await list(peer)).AuthenticationManaged, true);
  const cleared = await update("AccessApplications.UpdateAuthenticated", Input, peer);
  assert.equal(cleared.Authentication, undefined);
  assert.equal(cleared.AuthenticationManaged, true);
  assert.equal((await update("AccessApplications.Update", Input, peer)).AuthenticationManaged, true);
  assert.equal((await list()).AuthenticationManaged, true);

  apps.get(app.id).tags = [];
  assert.equal((await list(peer)).AuthenticationManaged, undefined);
});

test("authenticated create recovers a matching committed app after a lost response", async (t) => {
  const {call, faults} = fixture(t);
  const create = () => call("AccessApplications.CreateAuthenticated", {Input: {...appInput, Authentication: instantAuth}});
  faults.set("POST /access/apps", true);
  await assert.rejects(create(), {code: "Unavailable"});
  const [app] = await call("AccessApplications.List", {Hostname: hostname});
  assert.equal(app.AuthenticationManaged, undefined);
  const recovered = await create();
  assert.equal(recovered.ID, app.ID);
  assert.equal(recovered.AuthenticationManaged, true);
});

test("authenticated DNS uses live application settings before staging and activation", async (t) => {
  const {call, storage, apps, records, probes, challenges, appReadbacks} = fixture(t);
  const app = protectedApp("root-app", hostname, {allowed_idps: [oidc], auto_redirect_to_identity: true});
  apps.set(app.id, app);
  const Input = {...dnsInput, AccessAppIDs: [app.id], AccessAppAuthentication: [{ID: app.id, Authentication: instantAuth}]};
  const create = () => call("DNSRecords.CreateAuthenticated", {Input});
  await assert.rejects(call("DNSRecords.CreateProtected", {Input}), {code: "Invalid"});
  await assert.rejects(call("DNSRecords.CreateAuthenticated", {Input: {...Input,
    AccessAppAuthentication: [{ID: "other-app", Authentication: instantAuth}]}}), {code: "Invalid"});
  appReadbacks.set(app.id, {...app, allowed_idps: [saml]});
  await assert.rejects(create(), {code: "Conflict"});
  assert.equal(records.size, 0);
  appReadbacks.clear();
  await assert.rejects(create(), {code: "AccessPending"});
  const [record] = records.values();
  assert.equal(record.content, stagedTarget);
  record.created_on = timestamp;
  appReadbacks.set(app.id, {...app, auto_redirect_to_identity: false});
  await assert.rejects(create(), {code: "Conflict"});
  assert.equal(probes.length, 0);
  appReadbacks.clear();
  const unrelated = protectedApp("foreign-app", `${hostname}/webhook`, {tags: []});
  apps.set(unrelated.id, unrelated);
  await assert.rejects(create(), {code: "Conflict"});
  apps.delete(unrelated.id);
  await assert.rejects(create(), {code: "AccessPending"});
  challenges.set("/", app.aud);
  assert.equal((await create()).Content, dnsInput.Content);
  apps.set(unrelated.id, unrelated);
  const Scope = {...exposure, TunnelID: "tunnel-two"};
  await storage.put("tunnel:tunnel-two", {site: site.id, uid: "tunnel-owner", name: "managed-tunnel"});
  const reroute = () => call("DNSRecords.UpdateAuthenticated", {Scope, ID: record.id, Input: {...Input, Content: "tunnel-two.cfargotunnel.com"}});
  assert.equal((await reroute()).Content, "tunnel-two.cfargotunnel.com");
  unrelated.domain = `${hostname}/*`;
  await assert.rejects(reroute(), {code: "Conflict"});
  unrelated.domain = `${hostname}/webhook`;
  appReadbacks.set(app.id, {...app, domain: `${hostname}/moved`});
  await assert.rejects(reroute(), {code: "Conflict"});
  appReadbacks.clear();
  app.allowed_idps = [saml];
  await assert.rejects(reroute(), {code: "Conflict"});
});

test("routed authentication verification checks live allowlists even when conditional Bypass exempts a challenge", async (t) => {
  const {call, records, apps, challenges, policies, probes, appReadbacks} = fixture(t);
  records.set("current", stagedRecord({content: dnsInput.Content}));
  const browser = protectedApp("browser-app", hostname, {allowed_idps: [saml, oidc]});
  const bypass = protectedApp("bypass-app", `${hostname}/au`, {allowed_idps: [oidc], auto_redirect_to_identity: true,
    policies: [{id: "geo", precedence: 0}, {id: "external-policy", precedence: 1}]});
  apps.set(browser.id, browser);
  apps.set(bypass.id, bypass);
  policies.set("external-policy", {id: "external-policy", decision: "allow"});
  policies.set("geo", {id: "geo", decision: "bypass", updated_at: timestamp, include: [{geo: {country_code: "AU"}}]});
  challenges.set("/", browser.aud);
  const Applications = [
    {ID: browser.id, Domains: [browser.domain], PolicyUUIDs: ["external-policy"], Authentication: {AllowedIdPs: [oidc, saml], InstantAuth: false}},
    {ID: bypass.id, Domains: [bypass.domain], PolicyUUIDs: ["geo", "external-policy"], BypassPolicyUUIDs: ["geo"], Authentication: instantAuth},
  ];
  const verify = (recheck = false) => call("AccessApplications.VerifyAuthentication", {Input: {Applications, ...(recheck && {RecheckBypass: true})}});
  await assert.rejects(call("AccessApplications.Verify", {Input: {Applications}}), {code: "Invalid"});
  await verify();
  assert.deepEqual(probes.map(({path}) => path), ["/"]);
  await verify(true);
  appReadbacks.set(browser.id, {...browser, allowed_idps: []});
  await assert.rejects(verify(true), {code: "Conflict"});
  appReadbacks.clear();
  appReadbacks.set(bypass.id, {...bypass, auto_redirect_to_identity: false});
  await assert.rejects(verify(), {code: "Conflict"});
  await assert.rejects(verify(true), {code: "Conflict"});
});

test("managed policies round trip login and authentication methods and require explicit identity updates", async (t) => {
  const {call, requests} = fixture(t);
  const Input = {...policyInput, Decision: "allow", Include: [{LoginMethod: oidc.toUpperCase()}],
    Exclude: [{AuthenticationMethod: "pwd"}], Require: [{AuthenticationMethod: "mfa"}]};
  const create = (changes = {}) => call("AccessPolicies.CreateWithIdentity", {Scope: accessPolicy, Input: {...Input, ...changes}});
  await assert.rejects(call("AccessPolicies.Create", {Scope: accessPolicy, Input}), {code: "Invalid"});
  for (const invalid of [{Decision: "bypass"}, {Decision: "non_identity"}, {Include: [{LoginMethod: "malformed"}]},
    {Require: [{AuthenticationMethod: "mfa\n"}]}, {Require: [{AuthenticationMethod: "mfa", Everyone: true}]}]) {
    await assert.rejects(create(invalid), {code: "Invalid"});
  }
  assert.equal(requests.length, 0);

  const result = await create();
  const {ID} = result;
  const policy = {Scope: accessPolicy, ID};
  const post = requests.find(({method}) => method === "POST");
  assert.deepEqual(post.body.include, [{login_method: {id: oidc}}]);
  assert.deepEqual(post.body.exclude, [{auth_method: {auth_method: "pwd"}}]);
  assert.deepEqual(post.body.require, [{auth_method: {auth_method: "mfa"}}]);
  assert.deepEqual(result.Include, [{LoginMethod: oidc}]);
  assert.deepEqual(result.Require, Input.Require);
  assert.deepEqual(await call("AccessPolicies.Get", policy), result);
  assert.equal((await call("AccessPolicies.GetMetadata", policy)).Require, null);

  const ordinaryPolicy = {...policy, Input: {...policyInput, Decision: "deny"}};
  await assert.rejects(call("AccessPolicies.Update", ordinaryPolicy), {code: "UnsupportedAccessRule"});
  const updated = await call("AccessPolicies.UpdateWithIdentity", ordinaryPolicy);
  assert.deepEqual(updated.Include, policyInput.Include);
  assert.deepEqual(updated.Require, policyInput.Require);
});

test("identity policy writes return owned observed rules for retries and reject malformed readback", async (t) => {
  const {call, policyWrites} = fixture(t);
  const Input = {...policyInput, Decision: "allow", Include: [{LoginMethod: oidc}], Require: [{AuthenticationMethod: "mfa"}]};
  const write = "PUT /access/policies/policies-1";
  const config = {client_secret: "private"};
  policyWrites.set(write, {include: [{everyone: {}}], require: [], config});
  const created = await call("AccessPolicies.CreateWithIdentity", {Scope: accessPolicy, Input});
  assert.equal(created.ID, "policies-1");
  assert.deepEqual(created.Include, [{Everyone: true}]);
  assert.deepEqual(created.Require, []);
  assert.equal(Object.hasOwn(created, "config"), false);
  const request = {Scope: accessPolicy, ID: created.ID};
  assert.deepEqual(await call("AccessPolicies.Get", request), created);

  const update = () => call("AccessPolicies.UpdateWithIdentity", {...request, Input});
  policyWrites.set(write, {require: [{auth_method: {auth_method: "pwd"}}], config});
  const observed = await update();
  assert.equal(observed.ID, created.ID);
  assert.deepEqual(observed.Require, [{AuthenticationMethod: "pwd"}]);
  assert.equal(Object.hasOwn(observed, "config"), false);
  const metadata = await call("AccessPolicies.GetMetadata", request);
  assert.equal(metadata.Include, null);
  assert.equal(metadata.Require, null);
  assert.equal(Object.hasOwn(metadata, "config"), false);

  policyWrites.set(write, {include: [{login_method: {id: oidc, config}}]});
  await assert.rejects(update(), {code: "UnsupportedAccessRule"});
});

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
  assert.deepEqual(live.policies, [{id: policy.id, precedence: 1}]);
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

test("conditional Bypass keeps Cloudflare policy order and preserves the other apps' Access challenges", async (t) => {
  const {call, records, apps, policies, probes, challenges, storage, requests} = fixture(t);
  records.set("current", stagedRecord({content: dnsInput.Content}));
  const root = protectedApp("root-app", hostname);
  const australia = protectedApp("australia-app", `${hostname}/australia`, {aud: undefined, policies: [
    {id: "block", precedence: 2, decision: "deny"}, {id: "geo-bypass", precedence: 1}, {id: "staff", precedence: 0, decision: "allow"},
  ]});
  const service = protectedApp("service-app", `${hostname}/service`, {aud: undefined, policies: [
    {id: "network-bypass", precedence: 0}, {id: "machine", precedence: 1, decision: "non_identity"},
  ]});
  const nested = protectedApp("nested-app", `${australia.domain}/private`, {aud: "b".repeat(64)});
  for (const app of [root, australia, service, nested]) apps.set(app.id, app);
  policies.set("geo-bypass", {id: "geo-bypass", decision: "bypass", reusable: true, updated_at: timestamp,
    include: [{geo: {country_code: "AU"}}], require: null, exclude: []});
  policies.set("network-bypass", {id: "network-bypass", decision: "bypass", reusable: true, updated_at: timestamp,
    include: [{everyone: {}}], require: [{ip_list: {id: "work-networks"}}], exclude: [{ip: {ip: "2001:db8::/64"}}]});
  // The rules of ordinary reusable policies remain opaque to the Worker.
  policies.set("staff", {id: "staff", decision: "allow", include: [{group: {id: "staff-group"}}]});
  policies.set("block", {id: "block", decision: "deny"});
  policies.set("machine", {id: "machine", decision: "non_identity", include: [{service_token: {token_id: "machine-token"}}]});
  const Input = {Applications: [
    {ID: root.id, Domains: [root.domain], PolicyUUIDs: ["external-policy"]},
    {ID: australia.id, Domains: [australia.domain], PolicyUUIDs: ["staff", "geo-bypass", "block"], BypassPolicyUUIDs: ["geo-bypass"]},
    {ID: service.id, Domains: [service.domain], PolicyUUIDs: ["network-bypass", "machine"], BypassPolicyUUIDs: ["network-bypass"]},
    {ID: nested.id, Domains: [nested.domain], PolicyUUIDs: ["external-policy"]},
  ]};
  const verify = (input = Input) => call("AccessApplications.Verify", {Input: input});
  const wrongOrder = structuredClone(Input);
  wrongOrder.Applications[1].PolicyUUIDs.reverse();
  await assert.rejects(verify(wrongOrder), {code: "Conflict"});
  assert.equal(probes.length, 0);
  challenges.set("/", root.aud);
  challenges.set("/australia/private", nested.aud);
  challenges.set("/australia/private/cfzt-access-*", nested.aud);
  assert.equal(await verify(), null);
  assert.deepEqual(probes.map(({path}) => path.replace(/\/cfzt-access-[a-f0-9-]+$/, "/child")), ["/", "/australia/private", "/australia/private/child"]);
  const bypass = await storage.get(routeBypassStateKey(hostname, australia.id));
  assert.equal(await storage.get(routeBypassKey("tunnel-one", hostname, australia.id)), bypass.epoch);
  assert.deepEqual(bypass.domains, [australia.domain]);
  assert.deepEqual(bypass.excludedDomains, [nested.domain]);
  assert.deepEqual(await storage.get(`route-access:tunnel-one:${hostname}:${nested.id}`), {aud: nested.aud, domains: [nested.domain], teamName: "team"});
  assert.equal(requests.some(({method}) => method !== "GET"), false);
});

test("updating an AU-only Bypass application sends one-based mixed policy precedence", async (t) => {
  const {call, apps, requests} = fixture(t);
  const app = protectedApp("australia-app", `${hostname}/australia`, {policies: [{id: "au-bypass", precedence: 0}]});
  apps.set(app.id, app);
  const PolicyUUIDs = ["country-bypass", "staff-allow"];
  const result = await call("AccessApplications.Update", {ID: app.id, Input: {
    Name: "australia-cfzt", Domains: [app.domain], Tags: tags, PolicyUUIDs,
  }});
  assert.equal(result.ID, app.id);
  assert.deepEqual(result.PolicyUUIDs, PolicyUUIDs);
  const update = requests.find(({method, path}) => method === "PUT" && path === `/access/apps/${app.id}`);
  assert.deepEqual(update.body.policies, [{id: "country-bypass", precedence: 1}, {id: "staff-allow", precedence: 2}]);
  apps.get(app.id).policies.reverse();
  const [live] = await call("AccessApplications.List", {Hostname: hostname});
  assert.deepEqual(live.PolicyUUIDs, PolicyUUIDs);
});

test("conditional Bypass verifies native rule shapes and rejects malformed, unconditional, or unmarked policies", async (t) => {
  const {call, env, records, apps, policies, probes, storage} = fixture(t);
  records.set("current", stagedRecord({content: dnsInput.Content}));
  const app = protectedApp("australia-app", `${hostname}/australia`, {aud: undefined, policies: [{id: "geo-bypass"}]});
  apps.set(app.id, app);
  const expected = {ID: app.id, Domains: [app.domain], PolicyUUIDs: ["geo-bypass"], BypassPolicyUUIDs: ["geo-bypass"]};
  const verify = (fields = expected) => call("AccessApplications.Verify", {Input: {Applications: [fields]}});
  const geo = {geo: {country_code: "AU"}};
  const everyone = {everyone: {}};
  const policy = {id: "geo-bypass", decision: "bypass", updated_at: timestamp, include: [geo]};
  for (const changed of [
    {BypassPolicyUUIDs: null}, {BypassPolicyUUIDs: []}, {BypassPolicyUUIDs: ["geo-bypass", "geo-bypass"]},
    {BypassPolicyUUIDs: ["other-policy"]}, {PolicyUUIDs: ["geo-bypass", "geo-bypass"]}, {Public: true},
  ]) await assert.rejects(verify({...expected, ...changed}), {code: "Invalid"});
  await assert.rejects(verify(), {code: "Conflict"});
  for (const changed of [
    {id: "other-policy"}, {reusable: false}, {decision: "allow"}, {decision: "unknown"}, {updated_at: "bad"},
    {include: []}, {include: [geo, everyone]}, {include: [everyone], require: [everyone]},
    {include: [{geo: {country_code: "AU\n"}}]}, {include: [{geo: {}}]},
    {include: [{geo: {country_code: "AU"}, ip: {ip: "192.0.2.0/24"}}]},
    {include: [{ip: {ip: "192.0.2.0/33"}}]}, {include: [{unknown: {enabled: true}}]},
    {include: [{email: {email: "person@example.com"}}]}, {exclude: {}},
    {require: [{group: {id: "opaque-group"}}]}, {approval_required: true}, {purpose_justification_required: true},
  ]) {
    policies.set(policy.id, {...policy, ...changed});
    await assert.rejects(verify(), {code: "Conflict"}, JSON.stringify(changed));
  }
  policies.set(policy.id, {...policy, updated_at: new Date(Date.now()).toISOString()});
  await assert.rejects(verify(), {code: "AccessPending"});
  policies.set(policy.id, {...policy, include: [everyone, geo], require: [{ip: {ip: "192.0.2.0/24"}}]});
  assert.equal(env.ACCESS_TEAM_NAME, undefined);
  assert.equal(await verify(), null);
  assert.equal(probes.length, 0);
  assert.equal((await storage.list({prefix: sharedBypassPolicyPrefix(policy.id)})).size, 0);
  app.aud = "c".repeat(64);
  const {BypassPolicyUUIDs, ...unmarked} = expected;
  await assert.rejects(verify(unmarked), {code: "AccessPending"});
  await call("AccessApplications.Update", {ID: app.id, Input: {Name: "australia-cfzt", Domains: [app.domain], Tags: tags,
    PolicyUUIDs: ["new-policy"]}});
  assert.equal(await storage.get(`route-bypass:${hostname}:${app.id}`), undefined);
});

test("active Bypass rechecks identify drift without probing or updating durable state", async (t) => {
  const {call, records, apps, policies, storage, probes, requests, policyReadbacks} = fixture(t);
  records.set("current", stagedRecord({content: dnsInput.Content}));
  const app = protectedApp("australia-app", `${hostname}/australia`, {policies: [{id: "geo-bypass", precedence: 0}, {id: "other", precedence: 1}]});
  apps.set(app.id, app);
  const policy = {id: "geo-bypass", decision: "bypass", updated_at: timestamp, include: [{geo: {country_code: "AU"}}]};
  const other = {id: "other", decision: "deny"};
  policies.set(policy.id, policy);
  policies.set(other.id, other);
  const Applications = [{ID: app.id, Domains: [app.domain], PolicyUUIDs: [policy.id, other.id], BypassPolicyUUIDs: [policy.id]}];
  await call("AccessApplications.Verify", {Input: {Applications}});
  const put = t.mock.method(storage, "put");
  const deleteStored = t.mock.method(storage, "delete");
  const recheck = () => call("AccessApplications.Verify", {Input: {Applications, RecheckBypass: true}});
  requests.length = 0;
  assert.equal(await recheck(), null);
  assert.equal(requests.some(({method, path}) => method !== "GET" || path.startsWith("/zones")), false);
  policies.set(policy.id, {...policy, include: [{geo: {country_code: "NZ"}}]});
  await assert.rejects(recheck(), {code: "Conflict"});
  policies.set(policy.id, policy);
  policies.set(other.id, {...policy, id: other.id});
  await assert.rejects(recheck(), {code: "Conflict"});
  policies.set(other.id, other);
  policyReadbacks.set(policy.id, () => Response.json({success: true, result: null}));
  await assert.rejects(recheck(), {code: "Conflict"});
  policyReadbacks.set(policy.id, () => new Response(null, {status: 503}));
  await assert.rejects(recheck(), {code: "Unavailable"});
  policyReadbacks.delete(policy.id);
  policies.delete(policy.id);
  await assert.rejects(recheck(), {code: "Conflict"});
  policies.set(policy.id, policy);
  apps.delete(app.id);
  await assert.rejects(recheck(), {code: "Conflict"});
  assert.equal(put.mock.callCount(), 0);
  assert.equal(deleteStored.mock.callCount(), 0);
  assert.equal(probes.length, 0);
});

test("failover verification preserves equivalent Bypass approvals and revokes old snapshots after drift", async (t) => {
  const {call, env, records, apps, policies, storage, requests} = fixture(t);
  const app = protectedApp("au-app", `${hostname}/au`, {policies: [{id: "geo-bypass"}]});
  const policy = {id: "geo-bypass", decision: "bypass", updated_at: timestamp, include: [{geo: {country_code: "AU"}}]};
  const record = stagedRecord({content: dnsInput.Content});
  records.set(record.id, record);
  apps.set(app.id, app);
  policies.set(policy.id, policy);
  await storage.put("tunnel:tunnel-two", {site: site.id, uid: "tunnel-owner", name: "managed-tunnel"});
  const verify = (TunnelID, recheck = false, bypass = true) => call("AccessApplications.Verify", {
    Scope: {...exposure, TunnelID}, Input: {
      Applications: [{ID: app.id, Domains: [app.domain], PolicyUUIDs: [policy.id], ...(bypass && {BypassPolicyUUIDs: [policy.id]})}],
      ...(recheck && {RecheckBypass: true}),
    },
  });
  const update = (ID, replay = true) => tunnels(storage, env, {Op: "Configurations.UpdateV3", ID, Scope: {UID: "tunnel-owner"},
    Input: {Ingress: [
      ...(replay ? [{Hostname: hostname, Path: String.raw`^/au(?:/[\s\S]*)?$`, Service: "http://origin:80", AccessAppID: app.id, AccessBypass: true}] : []),
      {Hostname: hostname, Service: replay ? "http_status:404" : "http_status:503"},
      {Hostname: "another.apps.example.com", Service: "http_status:503"},
      {Service: "http_status:404"},
    ]},
  }, site);
  await verify("tunnel-one");
  await assert.rejects(update("tunnel-two"), {code: "AccessPending"});
  record.content = "tunnel-two.cfargotunnel.com";
  await verify("tunnel-two");
  assert.equal(await verify("tunnel-two", true), null);
  assert.equal(await update("tunnel-two"), null);
  assert.equal(await update("tunnel-one"), null);
  assert.deepEqual(requests.find(({path, method}) => path === "/cfd_tunnel/tunnel-one/configurations" && method === "PUT").body.config.ingress[2],
    {hostname: "another.apps.example.com", service: "http_status:503"});

  policies.set(policy.id, {...policy, include: [{geo: {country_code: "NZ"}}]});
  await verify("tunnel-two");
  assert.equal(await update("tunnel-two"), null);
  await assert.rejects(update("tunnel-one"), {code: "AccessPending"});
  policies.set(policy.id, policy);
  await verify("tunnel-two");
  await assert.rejects(update("tunnel-one"), {code: "AccessPending"});
  assert.equal(await update("tunnel-one", false), null);

  env.ACCESS_TEAM_NAME = "team";
  policies.set(policy.id, {...policy, decision: "deny"});
  await verify("tunnel-two", false, false);
  await assert.rejects(update("tunnel-two"), {code: "AccessPending"});
});

test("app mutations revoke Bypass approvals for every tunnel before the upstream request", async (t) => {
  const {call, records, apps, policies, storage, faults} = fixture(t);
  const app = protectedApp("au-app", `${hostname}/au`, {policies: [{id: "geo-bypass"}]});
  const record = stagedRecord({content: dnsInput.Content});
  records.set(record.id, record);
  apps.set(app.id, app);
  policies.set("geo-bypass", {id: "geo-bypass", decision: "bypass", updated_at: timestamp, include: [{geo: {country_code: "AU"}}]});
  await storage.put("tunnel:tunnel-two", {site: site.id, uid: "tunnel-owner", name: "managed-tunnel"});
  const Applications = [{ID: app.id, Domains: [app.domain], PolicyUUIDs: ["geo-bypass"], BypassPolicyUUIDs: ["geo-bypass"]}];
  const checked = (TunnelID, recheck = false) => call("AccessApplications.Verify", {
    Scope: {...exposure, TunnelID}, Input: {Applications, ...(recheck && {RecheckBypass: true})},
  });
  const verifyBoth = async () => {
    record.content = dnsInput.Content;
    await checked("tunnel-one");
    record.content = "tunnel-two.cfargotunnel.com";
    await checked("tunnel-two");
  };
  await verifyBoth();
  await checked("tunnel-one", true);
  await checked("tunnel-two", true);
  faults.set(`PUT /access/apps/${app.id}`, true);
  await assert.rejects(call("AccessApplications.Update", {ID: app.id, Input: {Name: "australia-cfzt", Domains: [app.domain], Tags: tags,
    PolicyUUIDs: ["geo-bypass"]}}), {code: "Unavailable"});
  assert.equal(await storage.get(routeBypassStateKey(hostname, app.id)), undefined);
  await assert.rejects(checked("tunnel-one", true), {code: "Conflict"});
  await assert.rejects(checked("tunnel-two", true), {code: "Conflict"});
  app.updated_at = timestamp;
  apps.set(app.id, app);
  await verifyBoth();
  await call("AccessApplications.Delete", {ID: app.id});
  assert.equal(await storage.get(routeBypassStateKey(hostname, app.id)), undefined);
});

test("managed policy updates cannot widen a shared Bypass app verified by another site", async (t) => {
  const {call, records, apps, policies, storage, requests, faults, appReadbacks} = fixture(t);
  const peer = {...site, id: "peer", policyAdmin: false};
  const Group = "shared-group";
  const Scope = {...exposure, Group, TunnelID: "tunnel-two"};
  const appTags = [tags[0], `source-uid-0=${Group}`];
  const app = protectedApp("shared-app", `${hostname}/au`, {tags: appTags, policies: [
    {id: "geo-policy", precedence: 0}, {id: "staff-policy", precedence: 1},
  ]});
  const geo = {id: "geo-policy", name: "geo-cfzt", decision: "bypass", updated_at: timestamp, include: [{geo: {country_code: "AU"}}]};
  const staff = {id: "staff-policy", name: "staff-cfzt", decision: "allow", include: [{email_domain: {domain: "example.com"}}]};
  policies.set(geo.id, geo);
  policies.set(staff.id, staff);
  for (const policy of [geo, staff]) await storage.put(`policy:${policy.id}`, {site: site.id, uid: accessPolicy.UID, name: policy.name});
  await storage.put("tunnel:tunnel-two", {site: peer.id, uid: "tunnel-owner", name: "managed-tunnel"});
  records.set("current", stagedRecord({content: "tunnel-two.cfargotunnel.com", comment: `managed-by=cfzt-operator source-uid=${Group}`}));
  apps.set(app.id, app);
  await call("AccessApplications.Verify", {Scope, Input: {Applications: [{ID: app.id, Domains: [app.domain],
    PolicyUUIDs: [geo.id, staff.id], BypassPolicyUUIDs: [geo.id]}]}}, peer);
  const update = (policy, Include, Decision = "bypass") => call("AccessPolicies.Update", {Scope: accessPolicy, ID: policy.id,
    Input: {Name: policy.name, Decision, Include}});
  const unrestricted = [{Everyone: true}];
  const conditional = [{GeoCountryCode: "NZ"}];

  requests.length = 0;
  await assert.rejects(update(geo, unrestricted), {code: "AccessPending"});
  await assert.rejects(update(staff, conditional), {code: "AccessPending"});
  assert.deepEqual(requests.filter(({path}) => path.startsWith("/access/apps")).map(({path}) => path),
    ["/access/apps/shared-app", "/access/apps/shared-app"]);
  assert.equal(requests.some(({method}) => method === "PUT"), false);
  requests.length = 0;
  assert.equal((await update(geo, conditional)).Decision, "bypass");
  assert.equal(requests.some(({path}) => path.startsWith("/access/apps")), false);

  const original = [{GeoCountryCode: "AU"}];
  assert.equal((await update(geo, original, "allow")).Decision, "allow");
  await assert.rejects(update(geo, unrestricted), {code: "AccessPending"});
  const restored = await update(geo, original);
  assert.equal(restored.Decision, "bypass");
  assert.deepEqual(restored.Include, original);

  faults.set(`PUT /access/apps/${app.id}`, true);
  await assert.rejects(call("AccessApplications.Update", {Scope, ID: app.id, Input: {Name: "shared-cfzt", Domains: [app.domain], Tags: appTags,
    PolicyUUIDs: [geo.id, staff.id]}}, peer), {code: "Unavailable"});
  assert.equal(await storage.get(routeBypassStateKey(hostname, app.id)), undefined);
  await assert.rejects(update(geo, unrestricted), {code: "AccessPending"});
  appReadbacks.set(app.id, {...app, id: "wrong-app"});
  await assert.rejects(update(geo, unrestricted), {code: "Unavailable"});
  appReadbacks.delete(app.id);

  apps.get(app.id).policies = [{id: geo.id, precedence: 0}];
  assert.equal((await update(staff, conditional)).Decision, "bypass");
  apps.delete(app.id);
  faults.set(`PUT /access/policies/${geo.id}`, true);
  await assert.rejects(update(geo, unrestricted), {code: "Unavailable"});
  assert.deepEqual((await update(geo, unrestricted)).Include, unrestricted);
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
    policies: [{ id: "external-policy", precedence: 1 }, { id: "other-policy", precedence: 2 }],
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
