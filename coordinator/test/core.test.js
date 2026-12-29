import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import test from "node:test";
import { dispatch } from "../src/core.js";
import worker, { AccountCoordinator } from "../src/index.js";

const hostname = "app.example.com";
const primary = { id: "home", groups: ["primary-group", "other-group"], suffixes: ["example.com"], force: true, groupAdmin: true };
const standby = { id: "backup", groups: ["primary-group"], suffixes: ["example.com"], force: true };

class Storage {
  data = new Map([
    ["tunnel:home-tunnel", { site: primary.id, uid: "primary-tunnel", name: "home" }],
    ["tunnel:backup-tunnel", { site: standby.id, uid: "standby-tunnel", name: "backup" }],
  ]);

  async get(key) {
    return structuredClone(this.data.get(key));
  }

  async put(key, value) {
    const entries = typeof key === "string" ? [[key, value]] : Object.entries(key);
    for (const [name, entry] of entries) this.data.set(name, structuredClone(entry));
  }

  async delete(keys) {
    for (const key of Array.isArray(keys) ? keys : [keys]) this.data.delete(key);
  }

  async list({ prefix }) {
    return new Map([...this.data].filter(([key]) => key.startsWith(prefix)));
  }
}

function request(env, site, op, { scope = {}, ...fields } = {}) {
  return {
    AccountID: env.ACCOUNT_ID,
    SiteID: site.id,
    Op: op,
    Scope: { Kind: "Exposure", UID: `${site.id}-uid`, Hostname: hostname, Group: "primary-group", TunnelID: `${site.id}-tunnel`, ...scope },
    ...fields,
  };
}

function client(storage, env, site) {
  return (op, opts) => dispatch(storage, env, request(env, site, op, opts), site);
}

function workerFixture(sites) {
  const token = (site) => `example_test_coordinator_bearer_token_for_site_${site.id}`;
  const env = {
    ACCOUNT_ID: "auth-test",
    CF_API_TOKEN: "dummy",
    SITES_JSON: JSON.stringify(sites.map((site) => ({
      ...site, tokenSHA256: createHash("sha256").update(token(site)).digest("hex"),
    }))),
  };
  const object = new AccountCoordinator({ storage: new Storage() }, env);
  env.COORDINATOR = {
    idFromName(id) { assert.equal(id, env.ACCOUNT_ID); return id; },
    get() { return { fetch: (url, init) => object.fetch(new Request(url, init)) }; },
  };
  const send = (site, envelope, opts = {}) => worker.fetch(new Request(opts.url ?? "https://example.com/v1/execute", {
    method: "POST",
    headers: { "Content-Type": "application/json", Authorization: opts.auth ?? `Bearer ${token(site)}` },
    body: typeof envelope === "string" ? envelope : JSON.stringify(envelope),
  }), env);
  const execute = async (site, op, opts) => (await send(site, request(env, site, op, opts))).json();
  return { env, send, execute };
}

function cloud(result, status = 200) {
  return Response.json({ success: status < 400, result }, { status });
}

test("identity provider resolution is scoped, ordered, and returns only IDs", async (t) => {
  const admin = {...primary, policyAdmin: true};
  const { env, execute } = workerFixture([admin, standby]);
  const oidc = "983c8087-f9ba-46fa-85aa-de1416c79ed6";
  const saml = "4d69fa80-b87a-416f-9ccc-5bea8908145d";
  const duplicate = {id: "83796ad6-63f4-4e4a-acc3-fb913ee9f5a4", name: "Company OIDC"};
  const providers = [
    {id: oidc, name: "Company OIDC", config: {client_secret: "private"}},
    {id: saml, name: "Company SAML", config: {sso_target_url: "https://private.example"}},
  ];
  const fetch = t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(url.href, `https://api.cloudflare.com/client/v4/accounts/${env.ACCOUNT_ID}/access/identity_providers`);
    assert.equal(options.method, "GET");
    return cloud(providers);
  });
  const op = "IdentityProviders.Resolve";
  const Input = {Refs: [{Name: "Company SAML"}, {UUID: oidc.toUpperCase()}, {Name: "Company SAML"}]};
  const exposure = {TunnelID: ""};
  const policy = {Kind: "AccessPolicy", TunnelID: "", Hostname: "", Group: ""};
  assert.deepEqual(await execute(standby, op, {scope: exposure, Input}), {Result: [saml, oidc, saml]});
  assert.deepEqual(await execute(admin, op, {scope: policy, Input}), {Result: [saml, oidc, saml]});
  assert.deepEqual(await execute(standby, op, {scope: policy, Input}), {Code: "Forbidden"});
  assert.deepEqual(await execute(standby, op, {scope: {...exposure, Hostname: "foreign.example.net"}, Input}), {Code: "Forbidden"});
  assert.deepEqual(await execute(standby, op, {scope: {...exposure, Group: "other-group"}, Input}), {Code: "Forbidden"});
  for (const Refs of [[], [{Name: ""}], [{Name: " Company OIDC"}], [{UUID: "bad"}], [{Name: "Company OIDC", UUID: oidc}]]) {
    assert.deepEqual(await execute(admin, op, {scope: policy, Input: {Refs}}), {Code: "Invalid"});
  }
  assert.equal(fetch.mock.callCount(), 2);
  assert.deepEqual(await execute(admin, op, {scope: policy, Input: {Refs: [{Name: "company oidc"}]}}), {Code: "NotFound"});
  providers.push(duplicate);
  assert.deepEqual(await execute(admin, op, {scope: policy, Input: {Refs: [{Name: duplicate.name}]}}), {Code: "Conflict"});
  assert.deepEqual(await execute(admin, op, {scope: policy, Input: {Refs: [{UUID: oidc}]}}), {Result: [oidc]});
});

const baselineFingerprint = `v1:${"a".repeat(64)}`;
const updatedFingerprint = `v1:${"b".repeat(64)}`;

function evidence(ConfigurationFingerprint = baselineFingerprint, fields = {}) {
  return { Input: { ConfigurationFingerprint, RequireMatch: true, ...fields } };
}

function confirmation(Generation, ConfigurationFingerprint = baselineFingerprint, scope = {}) {
  return { scope: { Generation, ...scope }, Input: { ConfigurationFingerprint } };
}

test("strict bootstrap requires fresh force and ready evidence before claiming a hostname", async (t) => {
  t.mock.method(Date, "now", () => 100_000);
  const storage = new Storage();
  const writes = t.mock.method(storage, "put");
  const env = { ACCOUNT_ID: "bootstrap-test" };
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);
  const decide = (options) => home("Failover.DecideV2", options);

  const denied = await decide(evidence());
  assert.equal(denied.Action, "Blocked");
  assert.equal(denied.ConfigurationResult, "BootstrapRequired");
  assert.equal(denied.MatchRequired, false);
  assert.equal((await decide(evidence(baselineFingerprint, { Policy: "Manual" }))).Action, "AwaitingPromotion");
  const force = { ForceToken: "bootstrap" };
  assert.equal((await decide(evidence("", force))).ConfigurationResult, "Unknown");
  assert.equal((await decide(evidence(baselineFingerprint, { ...force, BlockAcquisition: true }))).Action, "Blocked");
  assert.equal(writes.mock.callCount(), 0);
  assert.equal(await storage.get("group:primary-group"), undefined);
  assert.equal(await storage.get(`host:${hostname}`), undefined);

  const acquired = await decide(evidence(baselineFingerprint, force));
  assert.equal(acquired.Action, "Acquire");
  assert.equal(acquired.ConfigurationResult, "Pending");
  assert.equal(acquired.MatchRequired, true);
  assert.equal(acquired.Generation, 1);
  assert.ok(!JSON.stringify(acquired).includes(baselineFingerprint));
  assert.equal((await decide(evidence())).Action, "Hold");
  assert.equal((await backup("Failover.DecideV2", evidence(updatedFingerprint))).Action, "Wait");
  assert.equal((await backup("Failover.DecideV2", evidence(updatedFingerprint))).ConfigurationResult, "Pending");
  assert.equal(writes.mock.callCount(), 1);

  await assert.rejects(backup("Failover.Confirm", confirmation(1)), { code: "Conflict" });
  await assert.rejects(home("Failover.Confirm", confirmation(1, updatedFingerprint)), { code: "Conflict" });
  await assert.rejects(home("Failover.Confirm", confirmation(2)), { code: "Conflict" });
  await assert.rejects(home("Failover.Confirm", confirmation(1, baselineFingerprint, { UID: "wrong-uid" })), { code: "Conflict" });
  await storage.put("tunnel:alternate-tunnel", { site: primary.id, uid: "alternate-tunnel-uid" });
  await assert.rejects(home("Failover.Confirm", confirmation(1, baselineFingerprint, { TunnelID: "alternate-tunnel" })), { code: "Conflict" });
  await storage.delete("tunnel:home-tunnel");
  await assert.rejects(home("Failover.Confirm", confirmation(1)), { code: "Forbidden" });
  await storage.put("tunnel:home-tunnel", { site: primary.id, uid: "primary-tunnel" });

  const beforeConfirm = writes.mock.callCount();
  const confirmed = await home("Failover.Confirm", confirmation(1));
  assert.equal(confirmed.Action, "Hold");
  assert.equal(confirmed.ConfigurationResult, "Match");
  assert.deepEqual(await home("Failover.Confirm", confirmation(1)), confirmed);
  assert.equal(writes.mock.callCount(), beforeConfirm + 1);
  assert.equal((await backup("Failover.DecideV2", evidence())).ConfigurationResult, "Match");
});

test("evidence expiry during a storage read blocks acquisition without consuming force", async (t) => {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const storage = new Storage();
  const get = storage.get.bind(storage);
  t.mock.method(storage, "get", async (key) => {
    if (key.startsWith("force:")) now++;
    return get(key);
  });
  const writes = t.mock.method(storage, "put");
  const env = { ACCOUNT_ID: "expiry-test" };
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);
  const force = { ForceToken: "retryable" };

  const expired = await home("Failover.DecideV2", evidence(baselineFingerprint, {
    ...force, EvidenceExpiresAtMillis: now + 1,
  }));
  assert.equal(expired.Action, "Blocked");
  assert.equal(expired.ConfigurationResult, "BootstrapRequired");
  const staleObserve = { EvidenceExpiresAtMillis: now, RequireMatch: false };
  assert.equal((await home("Failover.DecideV2", evidence(baselineFingerprint, staleObserve))).Action, "Blocked");
  assert.equal((await home("Failover.DecideV2", evidence(baselineFingerprint, {
    ...staleObserve, Policy: "Manual",
  }))).Action, "AwaitingPromotion");
  assert.equal(writes.mock.callCount(), 0);
  assert.equal(await storage.get(`host:${hostname}`), undefined);

  const acquired = await home("Failover.DecideV2", evidence(baselineFingerprint, {
    ...force, EvidenceExpiresAtMillis: now + 2,
  }));
  assert.equal(acquired.Action, "Acquire");
  await home("Failover.Confirm", confirmation(1));
  const expiredEvidence = { EvidenceExpiresAtMillis: now };
  assert.equal((await home("Failover.DecideV2", evidence(baselineFingerprint, expiredEvidence))).Action, "Hold");
  now += 30_000;
  const renewed = await home("Failover.DecideV2", evidence(baselineFingerprint, expiredEvidence));
  assert.equal(renewed.Action, "Renew");
  assert.equal(renewed.Generation, 1);

  now += 61_000;
  assert.equal((await backup("Failover.DecideV2", evidence(baselineFingerprint, expiredEvidence))).Action, "Blocked");
  const taken = await backup("Failover.DecideV2", evidence(baselineFingerprint, { EvidenceExpiresAtMillis: now + 1 }));
  assert.equal(taken.Action, "Acquire");
  assert.equal(taken.Generation, 2);
});

test("strict peers are fenced during publication and a reverted fingerprint remains pending", async (t) => {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const storage = new Storage();
  const env = { ACCOUNT_ID: "pending-test" };
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);
  const decide = (options) => home("Failover.DecideV2", options);
  const force = { ForceToken: "take-over" };

  // The coordinator may commit acquisition even if the caller never sees its response.
  await home("Failover.Decide");
  const inspected = await home("Failover.Inspect");
  assert.equal(inspected.Action, "Hold");
  assert.equal(inspected.AcquisitionGeneration, 1);
  assert.equal(inspected.PublicationAllowed, true);
  assert.equal((await backup("Failover.Inspect")).PublicationAllowed, undefined);
  await assert.rejects(home("Failover.Confirm", confirmation(1)), { code: "Conflict" });
  assert.equal((await decide(evidence())).ConfigurationResult, "Pending");
  await home("Failover.Confirm", confirmation(1));
  const updated = await decide(evidence(updatedFingerprint));
  assert.equal(updated.Action, "Hold");
  assert.equal(updated.Generation, 2);
  assert.equal(updated.AcquisitionGeneration, 1);
  assert.equal(updated.ExpiresAt, 160);
  assert.equal(updated.ConfigurationResult, "Pending");
  assert.equal((await backup("Failover.DecideV2", evidence(updatedFingerprint, force))).Action, "Blocked");
  await assert.rejects(home("Failover.Confirm", confirmation(1)), { code: "Conflict" });
  const reverted = await decide(evidence());
  assert.equal(reverted.Generation, 3);
  assert.equal(reverted.AcquisitionGeneration, 1);
  assert.equal(reverted.ConfigurationResult, "Pending");
  await assert.rejects(home("Failover.Confirm", confirmation(1)), { code: "Conflict" });
  await assert.rejects(home("Failover.Confirm", confirmation(2, updatedFingerprint)), { code: "Conflict" });

  now += 61_000;
  assert.equal((await home("Failover.Inspect")).PublicationAllowed, undefined);
  await assert.rejects(home("Failover.Confirm", confirmation(3)), { code: "Conflict" });
  assert.equal((await backup("Failover.DecideV2", evidence(baselineFingerprint, force))).Action, "Blocked");
  assert.equal((await decide(evidence(updatedFingerprint))).Action, "Blocked");
  const resumed = await decide(evidence());
  assert.equal(resumed.Action, "Acquire");
  assert.equal(resumed.Generation, 4);
  assert.equal(resumed.AcquisitionGeneration, 4);
  assert.equal(resumed.ConfigurationResult, "Pending");
  await assert.rejects(home("Failover.Confirm", confirmation(3)), { code: "Conflict" });
  assert.equal((await home("Failover.Confirm", confirmation(4))).ConfigurationResult, "Match");
  assert.equal((await decide(evidence(baselineFingerprint, { ForceToken: "already-owner" }))).Action, "Hold");

  const taken = await backup("Failover.DecideV2", evidence(baselineFingerprint, force));
  assert.equal(taken.Action, "Acquire");
  assert.equal(taken.Generation, 5);
  assert.equal(taken.AcquisitionGeneration, 5);
  assert.equal(taken.ConfigurationResult, "Match");
  await assert.rejects(home("Failover.Confirm", confirmation(4)), { code: "Conflict" });
  assert.equal((await backup("Failover.Confirm", confirmation(5))).ConfigurationResult, "Match");
  assert.equal((await decide(evidence(baselineFingerprint, { ForceToken: "already-owner" }))).Action, "Wait");
  assert.equal((await home("Failover.DecideV2", evidence(baselineFingerprint, force))).Action, "Acquire");
});

test("mixed clients preserve a protected baseline and gate failures never take over", async (t) => {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const storage = new Storage();
  const env = { ACCOUNT_ID: "mixed-client-test" };
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);
  const force = { ForceToken: "emergency" };

  await home("Failover.DecideV2", evidence(baselineFingerprint, force));
  await home("Failover.Confirm", confirmation(1));
  now += 30_000;
  const legacyRenewal = await home("Failover.Decide", { Input: { Policy: "Manual" } });
  assert.equal(legacyRenewal.Action, "Renew");
  assert.equal(legacyRenewal.ConfigurationResult, undefined);
  assert.equal(legacyRenewal.MatchRequired, undefined);
  const observeOwner = await home("Failover.DecideV2", evidence(updatedFingerprint, { RequireMatch: false }));
  assert.equal(observeOwner.Action, "Hold");
  assert.equal(observeOwner.ConfigurationResult, "Mismatch");
  assert.equal(observeOwner.MatchRequired, true);
  await assert.rejects(home("Failover.Confirm", confirmation(1, updatedFingerprint)), { code: "Conflict" });

  now += 30_000;
  const gatedRenewal = await home("Failover.DecideV2", evidence(baselineFingerprint, { BlockAcquisition: true }));
  assert.equal(gatedRenewal.Action, "Renew");
  assert.equal(gatedRenewal.ConfigurationResult, "Match");
  const mismatch = await backup("Failover.DecideV2", evidence(updatedFingerprint));
  assert.equal(mismatch.Action, "Wait");
  assert.equal(mismatch.ConfigurationResult, "Mismatch");

  now += 61_000;
  const awaiting = await backup("Failover.DecideV2", evidence(updatedFingerprint, { Policy: "Manual" }));
  assert.equal(awaiting.Action, "AwaitingPromotion");
  assert.equal(awaiting.ConfigurationResult, "Mismatch");
  assert.equal((await backup("Failover.Decide", { Input: force })).Action, "Blocked");
  assert.equal((await backup("Failover.DecideV2", evidence(baselineFingerprint, { ...force, RequireMatch: false }))).Action, "Blocked");
  assert.equal((await backup("Failover.DecideV2", evidence(baselineFingerprint, { ...force, BlockAcquisition: true }))).Action, "Blocked");
  assert.equal((await backup("Failover.DecideV2", evidence(updatedFingerprint, force))).Action, "Blocked");
  const pendingForce = await backup("Failover.DecideV2", evidence(baselineFingerprint, { ...force, Policy: "Manual" }));
  assert.equal(pendingForce.Action, "Acquire");
  assert.equal(pendingForce.Generation, 2);
  assert.equal(pendingForce.ConfigurationResult, "Match");
  now += 61_000;
  assert.equal((await backup("Failover.DecideV2", evidence(baselineFingerprint, { ...force, Policy: "Manual" }))).Action, "AwaitingPromotion");
});

test("V2 validates protocol input and redacts occupied hostname or group conflicts without writing", async (t) => {
  const storage = new Storage();
  const writes = t.mock.method(storage, "put");
  const env = { ACCOUNT_ID: "scope-test" };
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);

  for (const fingerprint of [null, {}, `v2:${"a".repeat(64)}`, `v1:${"A".repeat(64)}`, `${baselineFingerprint}\n`]) {
    await assert.rejects(home("Failover.DecideV2", evidence(fingerprint)), { code: "Invalid" });
  }
  for (const fields of [{ RequireMatch: "true" }, { BlockAcquisition: null }]) {
    await assert.rejects(home("Failover.DecideV2", evidence(baselineFingerprint, fields)), { code: "Invalid" });
  }
  for (const EvidenceExpiresAtMillis of [null, "100000", -1, 0, 100_000.5, Number.MAX_SAFE_INTEGER + 1]) {
    await assert.rejects(home("Failover.DecideV2", evidence(baselineFingerprint, { EvidenceExpiresAtMillis })), { code: "Invalid" });
  }
  await assert.rejects(home("Failover.DecideV2", { Input: {}, scope: { Group: "" } }), { code: "Invalid" });
  await assert.rejects(home("Failover.Confirm", confirmation(0, baselineFingerprint, { Group: "" })), { code: "Invalid" });
  assert.equal(writes.mock.callCount(), 0);

  await home("Failover.DecideV2", evidence(baselineFingerprint, { ForceToken: "bootstrap" }));
  for (const scope of [{ Hostname: "different.example.com" }, { Group: "other-group" }]) {
    const result = await home("Failover.DecideV2", { ...evidence(baselineFingerprint, { ForceToken: "preserve" }), scope });
    assert.equal(result.Action, "Blocked");
    assert.equal(result.ConfigurationResult, "Mismatch");
    assert.equal(result.MatchRequired, false);
    assert.equal(result.Owner, "");
    assert.equal(result.TunnelID, "");
    assert.equal(result.Generation, 0);
    await assert.rejects(home("Failover.Confirm", confirmation(1, baselineFingerprint, scope)), { code: "Conflict" });
  }
  await assert.rejects(backup("Failover.DecideV2", { ...evidence(), scope: { Group: "other-group" } }), { code: "Forbidden" });
  await assert.rejects(backup("Failover.DecideV2", { ...evidence(), scope: { Hostname: "app.other-example.com" } }), { code: "Forbidden" });
  await assert.rejects(backup("Failover.DecideV2", { ...evidence(), scope: { Hostname: "different.example.com", TunnelID: "home-tunnel" } }), { code: "Forbidden" });
  assert.equal(writes.mock.callCount(), 1);
});

test("protected mutations require the current proposal and cleanup is limited to the last owner", async (t) => {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const env = { ACCOUNT_ID: "publication-test", CF_API_TOKEN: "dummy" };
  const storage = new Storage();
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);
  const tagName = "source-uid-0=primary-group";
  const tag = { name: tagName, created_at: "2026-01-01T00:00:00Z", app_count: 0 };
  let tagExists = false;
  const fetch = t.mock.method(globalThis, "fetch", async (url, options) => {
    if (options.method === "POST") {
      assert.equal(JSON.parse(options.body).name, tagName);
      tagExists = true;
    }
    if (options.method === "DELETE") {
      tagExists = false;
      return cloud(null);
    }
    return tagExists ? cloud(tag) : cloud(null, 404);
  });
  const publication = (ConfigurationFingerprint, Cleanup = false) => ({
    scope: { Generation: 2, ConfigurationFingerprint, Cleanup }, Name: tagName,
  });

  await home("Failover.DecideV2", evidence(baselineFingerprint, { ForceToken: "bootstrap" }));
  await home("Failover.Confirm", confirmation(1));
  await home("Failover.DecideV2", evidence(updatedFingerprint));

  await assert.rejects(home("AccessTags.Ensure", publication()), { code: "Conflict" });
  await assert.rejects(home("AccessTags.Ensure", publication(baselineFingerprint)), { code: "Conflict" });
  await assert.rejects(home("AccessTags.Ensure", publication(updatedFingerprint, true)), { code: "Conflict" });
  assert.equal(fetch.mock.callCount(), 0);
  assert.equal(await home("AccessTags.Ensure", publication(updatedFingerprint)), null);
  assert.equal(tagExists, true);

  now += 61_000;
  await assert.rejects(home("AccessTags.Delete", publication(updatedFingerprint)), { code: "Conflict" });
  await assert.rejects(backup("AccessTags.Delete", publication("", true)), { code: "Conflict" });
  assert.equal(fetch.mock.callCount(), 2);
  assert.equal(await home("AccessTags.Delete", publication("", true)), null);
  assert.equal(tagExists, false);
});

test("release clears pending evidence after cleanup while only unreserve clears protection", async (t) => {
  t.mock.method(globalThis, "fetch", async () => cloud([]));
  const env = { ACCOUNT_ID: "release-evidence-test", CF_API_TOKEN: "dummy" };
  const storage = new Storage();
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);

  await home("Failover.DecideV2", evidence(baselineFingerprint, { ForceToken: "bootstrap" }));
  await home("Failover.Confirm", confirmation(1));
  await home("Failover.DecideV2", evidence(updatedFingerprint));
  await assert.rejects(home("Failover.Release", { scope: { Generation: 1 } }), { code: "Conflict" });
  const released = await home("Failover.Release", { scope: { Generation: 2 } });
  assert.equal(released.Action, "Released");
  assert.equal(released.ConfigurationResult, undefined);
  assert.equal((await backup("Failover.Decide")).Action, "Blocked");
  const mismatch = await backup("Failover.DecideV2", evidence(updatedFingerprint));
  assert.equal(mismatch.Action, "Blocked");
  assert.equal(mismatch.ConfigurationResult, "Mismatch");
  assert.equal(mismatch.MatchRequired, true);

  const recovered = await backup("Failover.DecideV2", evidence());
  assert.equal(recovered.Action, "Acquire");
  assert.equal(recovered.Generation, 3);
  assert.equal(recovered.ConfigurationResult, "Match");
  await backup("Failover.Release", { scope: { Generation: 3 } });
  await assert.rejects(backup("Groups.Unreserve"), { code: "Forbidden" });
  assert.equal((await home("Groups.Unreserve")).Action, "Released");
  await assert.rejects(backup("Failover.DecideV2", evidence()), { code: "Conflict" });
  const moved = { scope: { Hostname: "different.example.com" } };
  const next = await home("Failover.Decide", moved);
  assert.equal(next.Action, "Acquire");
  assert.equal(next.Generation, 4);
  const observed = await backup("Failover.DecideV2", { ...moved, ...evidence(baselineFingerprint, { RequireMatch: false }) });
  assert.equal(observed.ConfigurationResult, "Unknown");
  assert.equal(observed.MatchRequired, false);
});

test("Observe reports differences and a legacy takeover clears unprotected evidence", async (t) => {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const env = { ACCOUNT_ID: "observe-test" };
  const storage = new Storage();
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);
  const observe = (fingerprint, fields) => evidence(fingerprint, { ...fields, RequireMatch: false });

  const waiting = await home("Failover.DecideV2", observe(baselineFingerprint, { Policy: "Manual" }));
  assert.equal(waiting.Action, "AwaitingPromotion");
  assert.equal((await storage.get(`host:${hostname}`)).group, "primary-group");
  assert.equal((await home("Failover.DecideV2", observe(baselineFingerprint))).ConfigurationResult, "Pending");
  await home("Failover.Confirm", confirmation(1));
  const difference = await backup("Failover.DecideV2", observe(updatedFingerprint));
  assert.equal(difference.Action, "Wait");
  assert.equal(difference.ConfigurationResult, "Mismatch");
  assert.equal(difference.MatchRequired, false);

  now += 61_000;
  assert.equal((await backup("Failover.Decide", { Input: { Policy: "Automatic" } })).Action, "Acquire");
  assert.equal((await home("Failover.DecideV2", observe(baselineFingerprint))).ConfigurationResult, "Unknown");
  await assert.rejects(backup("Failover.Confirm", confirmation(2)), { code: "Conflict" });
});

test("a failover epoch fences former owners and allows last-owner cleanup after expiry", async (t) => {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  let calls = 0;
  t.mock.method(globalThis, "fetch", async (url) => {
    if (url.pathname.endsWith("/home-tunnel")) return cloud({ id: "home-tunnel", name: "home", config_src: "cloudflare", account_tag: "epoch-test" });
    calls++;
    return cloud([]);
  });
  const env = { ACCOUNT_ID: "epoch-test", CF_API_TOKEN: "dummy" };
  const storage = new Storage();
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);

  assert.equal((await home("Failover.Inspect")).Action, "Wait");
  assert.equal((await home("Failover.Decide")).Generation, 1);
  assert.equal((await home("Failover.Decide")).Action, "Hold");
  assert.equal((await backup("Failover.Decide")).Action, "Wait");
  await assert.rejects(home("Tunnels.Delete", { scope: { Kind: "Tunnel", UID: "primary-tunnel", Hostname: "", Group: "", TunnelID: "" }, ID: "home-tunnel" }), { code: "Conflict" });

  now += 30_000;
  const renewed = await home("Failover.Decide");
  assert.equal(renewed.Action, "Renew");
  assert.equal(renewed.Generation, 1);
  now += 60_000;
  assert.equal((await home("Failover.Inspect")).Action, "Hold");
  await assert.rejects(home("DNSRecords.Update", { scope: { Generation: 1 } }), { code: "Conflict" });
  await assert.rejects(home("DNSRecords.Delete", { scope: { Generation: 1 } }), { code: "Invalid" });
  assert.equal(calls, 0);

  assert.equal((await backup("Failover.Decide")).Generation, 2);
  await assert.rejects(home("DNSRecords.Delete", { scope: { Generation: 1 } }), { code: "Conflict" });
  await assert.rejects(home("Failover.Release", { scope: { Generation: 1 } }), { code: "Conflict" });
  now += 60_000;
  const released = await backup("Failover.Release", { scope: { Generation: 2 } });
  assert.equal(released.Action, "Released");
  assert.equal(released.Generation, 2);
  assert.equal(calls, 1);
  assert.deepEqual(await backup("Failover.Release", { scope: { Generation: 2 } }), released);
  await assert.rejects(backup("Failover.Decide"), { code: "Conflict" });
  assert.equal((await home("Failover.Decide")).Generation, 3);
});

test("protected DNS rechecks the failover epoch after edge proof and keeps staged DNS releasable", async (t) => {
  let now = Date.UTC(2025, 0, 1);
  t.mock.method(Date, "now", () => now);
  const env = { ACCOUNT_ID: "protected-epoch-test", CF_API_TOKEN: "dummy" };
  const storage = new Storage();
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);
  const ID = "managed-dns";
  const comment = "managed-by=cfzt-operator source-uid=primary-group";
  const staged = "00000000-0000-0000-0000-000000000000.cfargotunnel.com";
  const app = {
    id: "root", domain: hostname, type: "self_hosted", aud: "a".repeat(64),
    tags: ["managed-by=cfzt-operator", "source-uid-0=primary-group"],
    policies: [{ id: "staff", decision: "allow" }], updated_at: new Date(Date.now() - 60_000).toISOString(),
  };
  const inputFor = (tunnelID) => ({
    ZoneID: "zone", Name: hostname, Type: "CNAME", Proxied: true, Comment: comment,
    Content: `${tunnelID}.cfargotunnel.com`, AccessAppIDs: [app.id],
  });
  let record;
  let probes = 0;
  let writes = 0;
  let leaseExpiresAt;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    if (url.hostname === hostname) {
      if (++probes === 1) {
        assert.ok(now < leaseExpiresAt);
        now = leaseExpiresAt;
      }
      return new Response(null, { status: 302, headers: {
        Location: `https://team.cloudflareaccess.com/cdn-cgi/access/login/${hostname}?kid=${app.aud}&meta=dummy&redirect_url=%2F`,
      } });
    }
    // Refill the upstream limiter as each simulated API call completes.
    now += 250;
    if (url.pathname.endsWith("/home-tunnel")) return cloud({ id: "home-tunnel", name: "home", remote_config: true });
    if (url.pathname.endsWith("/backup-tunnel")) return cloud({ id: "backup-tunnel", name: "backup", remote_config: true });
    if (url.pathname.endsWith("/zones")) {
      return cloud([{ id: "zone", name: "example.com", type: "full", status: "active", paused: false, account: { id: env.ACCOUNT_ID } }]);
    }
    if (url.pathname.endsWith("/access/apps")) return cloud([app]);
    if (url.pathname.endsWith(`/access/apps/${app.id}`)) return cloud(app);
    if (url.pathname.includes("/dns_records")) {
      if (options.method === "GET") {
        if (url.pathname.endsWith(`/${ID}`)) return cloud(record);
        return cloud(record && url.searchParams.get("type") === "CNAME" ? [record] : []);
      }
      writes++;
      if (options.method === "DELETE") {
        assert.equal(record.content, staged);
        record = undefined;
        return cloud(null);
      }
      record = { ...JSON.parse(options.body), id: ID, created_on: record?.created_on ?? new Date(Date.now()).toISOString() };
      return cloud(record);
    }
    throw new Error(`unexpected upstream request ${options.method} ${url.pathname}`);
  });

  const acquired = await home("Failover.Decide");
  assert.equal(acquired.Generation, 1);
  leaseExpiresAt = acquired.ExpiresAt * 1000;
  const generation1 = { scope: { Generation: 1 }, Input: inputFor("home-tunnel") };
  await assert.rejects(backup("DNSRecords.CreateProtected", generation1), { code: "Conflict" });
  await assert.rejects(home("DNSRecords.CreateProtected", generation1), { code: "AccessPending" });
  assert.equal(record.content, staged);
  assert.equal((await home("Failover.Inspect")).DNSClaimed, true);

  now = leaseExpiresAt - 4_000;
  await assert.rejects(home("DNSRecords.UpdateProtected", { ...generation1, ID }), { code: "Conflict" });
  assert.equal(probes, 1);
  assert.equal(writes, 1);
  assert.equal(record.content, staged);
  await assert.rejects(home("Failover.Release", { scope: generation1.scope }), { code: "Conflict" });
  assert.equal((await backup("Failover.Decide")).Generation, 2);
  await assert.rejects(home("DNSRecords.Delete", { scope: generation1.scope, ID, ZoneID: "zone" }), { code: "Conflict" });
  const scope = { Generation: 2 };
  await backup("DNSRecords.Delete", { scope, ID, ZoneID: "zone" });
  assert.equal(record, undefined);
  assert.equal((await backup("Failover.Release", { scope })).Action, "Released");
});

test("manual groups do not elect on expiry and force tokens cannot replay", async (t) => {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const env = { ACCOUNT_ID: "manual-test" };
  const storage = new Storage();
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);
  const manual = (ForceToken = "") => ({ Input: { Policy: "Manual", ForceToken } });

  assert.equal((await home("Failover.Decide", manual())).Action, "AwaitingPromotion");
  assert.equal((await home("Failover.Decide", manual("one"))).Generation, 1);
  assert.equal((await home("Failover.Decide", manual("two"))).Action, "Hold");
  assert.equal((await backup("Failover.Decide", manual("one"))).Generation, 2);
  assert.equal((await home("Failover.Decide", manual("two"))).Action, "Wait");
  assert.equal((await home("Failover.Decide", manual("one"))).Action, "Wait");
  now += 61_000;
  assert.equal((await backup("Failover.Decide", manual("one"))).Action, "AwaitingPromotion");
  assert.equal((await backup("Failover.Decide", manual("three"))).Generation, 3);
  await assert.rejects(client(storage, env, { ...primary, force: false })("Failover.Decide", manual("forbidden")), { code: "Forbidden" });
});

test("hostname reservations reject group and standalone bypass, and can be retired by a group administrator", async (t) => {
  t.mock.method(globalThis, "fetch", async () => cloud([]));
  const env = { ACCOUNT_ID: "reservations-test", CF_API_TOKEN: "dummy" };
  const storage = new Storage();
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);

  await home("Failover.Decide", { scope: { Hostname: "App.Example.Com." } });
  await assert.rejects(home("DNSRecords.Delete", { scope: { Group: "" } }), { code: "Conflict" });
  await assert.rejects(home("Failover.Decide", { scope: { Group: "other-group" } }), { code: "Conflict" });
  await assert.rejects(backup("Failover.Decide", { scope: { Group: "other-group" } }), { code: "Forbidden" });
  await assert.rejects(home("Failover.Decide", { scope: { Hostname: "app.otherexample.com" } }), { code: "Forbidden" });
  await assert.rejects(home("Failover.Decide", { scope: { Hostname: "different.example.com" } }), { code: "Conflict" });
  await assert.rejects(home("Groups.Unreserve"), { code: "Conflict" });
  await home("Failover.Release", { scope: { Generation: 1 } });
  await assert.rejects(backup("Groups.Unreserve"), { code: "Forbidden" });
  assert.equal((await home("Groups.Unreserve", { Input: { CheckDNS: true, CheckAccess: true } })).Generation, 1);
  assert.equal((await home("Groups.Unreserve")).Generation, 1);
  await assert.rejects(backup("Failover.Decide"), { code: "Conflict" });
  assert.equal((await home("Failover.Decide", { scope: { Hostname: "different.example.com" } })).Generation, 2);
  assert.equal((await home("Failover.Decide", { scope: { Group: "other-group" } })).Generation, 1);
});

test("standalone release requires only previously used permissions and fences a released UID", async (t) => {
  let calls = 0;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    calls++;
    if (url.pathname.endsWith("/access/apps")) return cloud([]);
    if (options.method === "GET") return cloud(null, 404);
    assert.match(url.pathname, /\/access\/tags$/);
    return cloud({ name: JSON.parse(options.body).name, created_at: "2026-01-01T00:00:00Z" });
  });
  const env = { ACCOUNT_ID: "standalone-test", CF_API_TOKEN: "dummy" };
  const storage = new Storage();
  const home = client(storage, env, primary);
  const backup = client(storage, env, standby);
  const standalone = { scope: { Group: "" } };
  const untouched = { scope: { Group: "", UID: "never-published" } };

  await home("Failover.Release", untouched);
  assert.equal(calls, 0);
  await assert.rejects(home("AccessApplications.Delete", { ...standalone, ID: "already-missing" }), { code: "NotFound" });
  assert.equal((await home("Failover.Inspect", standalone)).AccessClaimed, false);
  await home("AccessTags.Ensure", { ...standalone, Name: "source-uid-0=home-uid" });
  const inspected = await home("Failover.Inspect", standalone);
  assert.equal(inspected.AccessClaimed, true);
  assert.equal(inspected.DNSClaimed, false);
  await assert.rejects(backup("AccessApplications.Delete", { ...standalone, ID: "already-missing" }), { code: "Conflict" });
  await home("Failover.Release", standalone);
  assert.equal(calls, 4);
  await assert.rejects(home("AccessApplications.Delete", { ...standalone, ID: "already-missing" }), { code: "Conflict" });
  await assert.rejects(backup("AccessApplications.Delete", { ...standalone, ID: "already-missing" }), { code: "NotFound" });
});

test("the account coordinator orders an upstream request and a forced takeover", async (t) => {
  const env = { ACCOUNT_ID: "queue-test", CF_API_TOKEN: "dummy" };
  const storage = new Storage();
  const object = new AccountCoordinator({ storage }, env);
  const execute = (site, op, options) => object.fetch(new Request("https://coordinator.internal/v1/execute", {
    method: "POST", body: JSON.stringify({ req: request(env, site, op, options), site }),
  })).then((reply) => reply.json());
  const reached = Promise.withResolvers();
  const unblock = Promise.withResolvers();
  const app = { id: "app-id", type: "self_hosted", domain: hostname, tags: ["managed-by=cfzt-operator", "source-uid-0=primary-group"] };
  t.mock.method(globalThis, "fetch", async (url, options) => {
    if (options.method === "DELETE") {
      reached.resolve();
      await unblock.promise;
      return cloud(null);
    }
    return cloud(url.pathname.endsWith("/apps") ? [app] : app);
  });

  assert.equal((await execute(primary, "Failover.Decide")).Result.Generation, 1);
  const write = execute(primary, "AccessApplications.Delete", { scope: { Generation: 1 }, ID: "app-id" });
  await reached.promise;
  const order = [];
  const waitingWrite = execute(primary, "AccessApplications.Delete", { scope: { Generation: 1 }, ID: "app-id" })
    .then((result) => { order.push("write"); return result; });
  const takeover = execute(standby, "Failover.Decide", { Input: { ForceToken: "force-new-epoch" } })
    .then((result) => { order.push("decide"); return result; });
  const inspectors = Array.from({ length: 5 }, () => execute(standby, "Failover.Inspect")
    .then((result) => { order.push("inspect"); return result; }));
  await new Promise(setImmediate);
  assert.equal((await storage.get("group:primary-group")).generation, 1);
  unblock.resolve();
  assert.deepEqual(await write, { Result: null });
  assert.equal((await takeover).Result.Generation, 2);
  assert.deepEqual(await waitingWrite, { Code: "Conflict" });
  for (const observed of await Promise.all(inspectors)) assert.equal(observed.Result.Generation, 2);
  assert.deepEqual(order, ["decide", "inspect", "inspect", "inspect", "write", "inspect", "inspect"]);
});

test("the Worker authenticates one site and rejects alternate accounts, transports, and oversized bodies", async () => {
  const { env, send } = workerFixture([primary, { ...standby, groups: ["peer-only-group"] }]);
  const envelope = request(env, primary, "Failover.Decide");

  const valid = await send(primary, envelope);
  assert.equal(valid.status, 200);
  assert.equal(valid.headers.get("Cache-Control"), "no-store");
  assert.equal((await valid.json()).Result.Owner, primary.id);
  assert.equal((await send(primary, { ...envelope, SiteID: standby.id })).status, 403);
  assert.equal((await send(primary, { ...envelope, AccountID: "other" })).status, 403);
  assert.equal((await send(primary, envelope, { auth: `Bearer ${"A".repeat(43)}` })).status, 403);
  const forgedUID = request(env, primary, "AccessTags.Ensure", { scope: { Group: "", UID: "peer-only-group" } });
  assert.equal((await send(primary, forgedUID)).status, 403);
  assert.equal((await send(primary, envelope, { url: "http://example.com/v1/execute" })).status, 400);
  assert.equal((await send(primary, envelope, { url: "https://example.com/api" })).status, 404);
  assert.equal((await send(primary, "a".repeat(1024 * 1024 + 1))).status, 400);
});

test("the group wildcard allows new leases within the site's existing authority", async (t) => {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const wildcard = { id: primary.id, groups: ["*"], suffixes: primary.suffixes };
  const standalone = { id: "standalone", groups: [], suffixes: primary.suffixes };
  const { execute } = workerFixture([wildcard, standby, standalone]);
  const scope = { Group: "new-dr-group" };
  const forbidden = { Code: "Forbidden" };

  assert.deepEqual(await execute(standby, "Failover.Decide", { scope }), forbidden);
  assert.deepEqual(await execute(standalone, "Failover.Inspect"), forbidden);
  assert.equal((await execute(standby, "Failover.Inspect")).Result.Action, "Wait");
  assert.equal((await execute(standalone, "Failover.Inspect", { scope: { Group: "" } })).Result.Action, "Wait");
  assert.deepEqual(await execute(wildcard, "Failover.Decide", { scope: { Group: "*" } }), { Code: "Invalid" });
  assert.deepEqual(await execute(wildcard, "Failover.Decide", { scope: { ...scope, Hostname: "app.otherexample.com" } }), forbidden);
  assert.deepEqual(await execute(wildcard, "Failover.Decide", { scope: { ...scope, TunnelID: "backup-tunnel" } }), forbidden);
  assert.deepEqual(await execute(wildcard, "Failover.Decide", { scope, Input: { ForceToken: "promote" } }), forbidden);

  const acquired = (await execute(wildcard, "Failover.Decide", { scope })).Result;
  assert.equal(acquired.Action, "Acquire");
  assert.equal(acquired.Owner, wildcard.id);
  assert.equal(acquired.Generation, 1);
  assert.deepEqual(await execute(wildcard, "Groups.Unreserve", { scope }), forbidden);
  assert.deepEqual(await execute(wildcard, "Failover.Inspect", { scope: { ...scope, Hostname: "another.example.com" } }), { Code: "Conflict" });
  assert.deepEqual(await execute(wildcard, "Failover.Decide", { scope: { Group: "another-group" } }), { Code: "Conflict" });
  now += 30_000;
  const renewed = (await execute(wildcard, "Failover.Decide", { scope })).Result;
  assert.equal(renewed.Action, "Renew");
  assert.equal(renewed.Generation, acquired.Generation);
});

test("wildcard group configuration fails closed for mixed, repeated, and partial wildcards", async () => {
  for (const groups of [["*", "primary-group"], ["primary-group", "*"], ["*", "*"], ["primary-*"], ["*-group"]]) {
    const { env, send } = workerFixture([primary, { ...standby, groups }]);
    const response = await send(primary, request(env, primary, "Failover.Inspect"));
    assert.equal(response.status, 503, JSON.stringify(groups));
    assert.deepEqual(await response.json(), { Code: "Unavailable" });
  }
});

test("standalone publication works with wildcard sites and fences group UIDs across hostnames", async (t) => {
  const fetch = t.mock.method(globalThis, "fetch", async (url, options) => {
    const path = "/client/v4/accounts/auth-test/access/tags";
    if (options.method === "GET") {
      if (url.pathname === "/client/v4/zones" || url.pathname === "/client/v4/accounts/auth-test/access/apps") return cloud([]);
      assert.ok(url.pathname.startsWith(`${path}/`));
      return cloud(null, 404);
    }
    assert.equal(options.method, "POST");
    assert.equal(url.pathname, path);
    return cloud(JSON.parse(options.body));
  });
  const wildcard = { ...primary, groups: ["*"] };
  const { env, execute } = workerFixture([wildcard, standby]);
  const UID = "7d5ea323-0f21-4aaa-a2b3-68c2bc209a4f";
  const scope = { Group: "", UID };
  const tag = { Name: "managed-by=cfzt-operator" };
  const group = { Group: UID, Hostname: "failover.example.com" };
  const unclaimed = { ...scope, Hostname: "unclaimed.example.com" };
  const forbidden = { Code: "Forbidden" };

  assert.deepEqual(await execute(wildcard, "AccessTags.Ensure", { ...tag, scope: { ...unclaimed, UID: standby.groups[0] } }), forbidden);
  assert.deepEqual(await execute(wildcard, "AccessTags.Ensure", { ...tag, scope }), { Result: null });
  assert.equal((await execute(wildcard, "Failover.Decide", { scope: group })).Result.Action, "Acquire");
  assert.equal((await execute(wildcard, "Failover.Inspect", { scope })).Result.AccessClaimed, true);
  assert.deepEqual(await execute(wildcard, "AccessTags.Ensure", { ...tag, scope: unclaimed }), forbidden);
  assert.deepEqual(await execute(standby, "Failover.Inspect", { scope }), forbidden);
  assert.equal(fetch.mock.callCount(), 2);

  assert.equal((await execute(wildcard, "Failover.Release", { scope })).Result.Action, "Released");
  assert.equal(fetch.mock.callCount(), 3);
  for (const op of ["Failover.Inspect", "Failover.Release"]) {
    assert.equal((await execute(wildcard, op, { scope })).Result.Action, "Released");
  }
  assert.deepEqual(await execute(standby, "Failover.Release", { scope }), forbidden);
  assert.deepEqual(await execute(wildcard, "AccessApplications.List", { scope }), forbidden);
  assert.deepEqual(await execute(wildcard, "AccessTags.Ensure", { ...tag, scope }), forbidden);
  assert.equal(fetch.mock.callCount(), 3);

  assert.equal((await execute(wildcard, "Failover.Release", { scope: { ...group, Generation: 1 } })).Result.Action, "Released");
  assert.equal((await execute(wildcard, "Groups.Unreserve", { scope: group })).Result.Action, "Released");
  const sites = JSON.parse(env.SITES_JSON);
  sites[0].groups = [];
  env.SITES_JSON = JSON.stringify(sites);
  assert.deepEqual(await execute(wildcard, "Failover.Inspect", { scope: unclaimed }), forbidden);
});
