import assert from "node:assert/strict";
import test from "node:test";
import { dispatch } from "../src/core.js";

const hostname = "app.example.com";
const group = "geo-test";
const fingerprint = `v1:${"a".repeat(64)}`;
const changedFingerprint = `v1:${"b".repeat(64)}`;
const groupKey = `group:${group}`;
const tagName = `source-uid-0=${group}`;

class Storage {
  data = new Map();

  async get(key) {
    return structuredClone(this.data.get(key));
  }

  async put(key, value) {
    for (const [name, entry] of typeof key === "string" ? [[key, value]] : Object.entries(key)) {
      this.data.set(name, structuredClone(entry));
    }
  }

  async list({ prefix }) {
    return new Map([...this.data].filter(([key]) => key.startsWith(prefix)));
  }

  async delete(key) {
    this.data.delete(key);
  }
}

function fixture(t, siteIDs = ["home", "backup", "third"]) {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const storage = new Storage();
  const env = { ACCOUNT_ID: `ha-${t.name.replace(/[^a-z0-9]/g, "-")}`, CF_API_TOKEN: "fixture" };
  for (const id of siteIDs) storage.data.set(`tunnel:${id}-tunnel`, { site: id, uid: `${id}-tunnel-uid` });

  function invoke(id, Op, { scope, force = true, ...fields } = {}) {
    const site = { id, groups: [group], suffixes: ["example.com"], force, groupAdmin: id === "home", accountSiteIDs: siteIDs };
    const Scope = { Kind: "Exposure", UID: `${id}-uid`, TunnelID: `${id}-tunnel`, Hostname: hostname, Group: group, ...scope };
    return dispatch(storage, env, { AccountID: env.ACCOUNT_ID, SiteID: id, Op, Scope, ...fields }, site);
  }

  function decide(id, input, scope) {
    return invoke(id, "Failover.DecideV3", {
      scope,
      Input: {
        Policy: "HealthAware", LeaseSeconds: 30, RequireMatch: true, ConfigurationFingerprint: fingerprint,
        HealthState: "Healthy", HealthExpiresAtMillis: now + 20_000, Priority: 0, CooldownSeconds: 40, ...input,
      },
    });
  }

  const confirm = (id, Generation, ConfigurationFingerprint = fingerprint) =>
    invoke(id, "Failover.Confirm", { scope: { Generation }, Input: { ConfigurationFingerprint } });

  async function bootstrap(input) {
    const acquired = await decide("home", { ForceToken: "bootstrap", ...input });
    assert.equal(acquired.Action, "Acquire");
    assert.equal(acquired.HealthDecision, "Serving");
    assert.equal(acquired.CutoverPending, true);
    await confirm("home", acquired.Generation);
    return acquired;
  }

  function tag(id, Op, Generation, Cleanup = false) {
    return invoke(id, `AccessTags.${Op}`, { scope: { Generation, ConfigurationFingerprint: fingerprint, Cleanup }, Name: tagName });
  }

  return { storage, invoke, decide, confirm, bootstrap, tag, advance: (ms) => { now += ms; } };
}

function cloud(result, status = 200) {
  return Response.json({ success: status < 400, result }, { status });
}

test("published owner renewal preserves a legacy lease through repeated lookup failures", async (t) => {
  const { storage, invoke, confirm, advance } = fixture(t);
  const Input = { LeaseSeconds: 30, ConfigurationFingerprint: fingerprint };
  const owner = await invoke("home", "Failover.DecideV2", { Input: { ...Input, Policy: "Manual", ForceToken: "bootstrap", RequireMatch: true } });
  assert.equal(owner.Action, "Acquire");
  const scope = { Generation: owner.Generation };
  const renew = (id = "home", options = {}) => invoke(id, "Failover.Renew", { scope, Input, ...options });
  await assert.rejects(renew(), { code: "Conflict" });
  await confirm("home", owner.Generation);
  const original = await storage.get(groupKey);
  const writes = t.mock.method(storage, "put");

  const hold = await renew();
  assert.equal(hold.Action, "Hold");
  assert.equal(hold.ExpiresAt, owner.ExpiresAt);
  assert.equal(writes.mock.callCount(), 0);
  for (const [options, code] of [
    [{ scope: { ...scope, Cleanup: true } }, "Invalid"],
    [{ scope: { ...scope, ConfigurationFingerprint: fingerprint } }, "Invalid"],
    [{ scope: { ...scope, Group: "" } }, "Invalid"],
    [{ scope: { Generation: owner.Generation + 1 } }, "Conflict"],
    [{ scope: { ...scope, UID: "another-uid" } }, "Conflict"],
    [{ scope: { ...scope, Hostname: "another.example.com" } }, "Conflict"],
    [{ scope: { ...scope, TunnelID: "backup-tunnel" } }, "Forbidden"],
    [{ Input: { LeaseSeconds: 30 } }, "Invalid"],
    [{ Input: { ...Input, LeaseSeconds: 29 } }, "Invalid"],
    [{ Input: { ...Input, ForceToken: "try-acquiring" } }, "Invalid"],
    [{ Input: { ...Input, ConfigurationFingerprint: changedFingerprint } }, "Conflict"],
  ]) await assert.rejects(renew("home", options), { code });
  await assert.rejects(renew("backup"), { code: "Conflict" });
  assert.equal(writes.mock.callCount(), 0);

  advance(16_000);
  assert.equal((await renew()).Action, "Renew");
  advance(16_000);
  const renewed = await renew();
  assert.equal(renewed.Action, "Renew");
  assert.equal(renewed.AcquisitionGeneration, owner.AcquisitionGeneration);
  assert.equal(renewed.Generation, owner.Generation);
  assert.equal(renewed.PublicationAllowed, undefined);
  assert.equal(writes.mock.callCount(), 2);
  assert.deepEqual(await storage.get(groupKey), { ...original, renewedAt: renewed.RenewedAt, expiresAt: renewed.ExpiresAt });
  for (const Policy of ["Automatic", "Manual"]) {
    const decision = await invoke("backup", "Failover.DecideV2", { Input: { ...Input, Policy, RequireMatch: true } });
    assert.equal(decision.Action, "Wait");
    assert.equal(decision.Owner, "home");
  }
});

test("published owner renewal preserves HealthAware evidence and rejects an unsafe lease", async (t) => {
  const { storage, invoke, bootstrap, advance } = fixture(t);
  const owner = await bootstrap({ HealthExpiresAtMillis: Date.now() + 90_000 });
  const original = {...await storage.get(groupKey), cooldowns: [{siteID: "backup", until: 140}]};
  const renew = () => invoke("home", "Failover.Renew", {
    scope: { Generation: owner.Generation }, Input: { LeaseSeconds: 30, ConfigurationFingerprint: fingerprint },
  });
  const writes = t.mock.method(storage, "put");
  advance(16_000);
  for (const unsafe of [
    { draining: true }, { publicationSuspended: true }, { proposalPending: true }, { cutoverPending: true },
    { proposedFingerprint: changedFingerprint }, { dns: false }, { expiresAt: Math.floor(Date.now() / 1000) },
    { healthExpiresAtMillis: Date.now() }, { switchover: { deadline: Date.now() + 1000, generation: owner.Generation } },
  ]) {
    storage.data.set(groupKey, {...original, ...unsafe});
    await assert.rejects(renew(), { code: "Conflict" });
  }
  assert.equal(writes.mock.callCount(), 0);
  storage.data.set(groupKey, original);
  const renewed = await renew();
  assert.equal(renewed.Action, "Renew");
  assert.deepEqual(await storage.get(groupKey), { ...original, renewedAt: renewed.RenewedAt, expiresAt: renewed.ExpiresAt });
});

test("strict bootstrap rejects stale or malformed evidence without reserving or consuming force", async (t) => {
  const { storage, invoke, decide, confirm } = fixture(t);
  const writes = t.mock.method(storage, "put");
  const fetch = t.mock.method(globalThis, "fetch", async () => { throw new Error("unexpected request"); });
  const denied = await decide("home");
  assert.equal(denied.Action, "Blocked");
  assert.equal(denied.HealthDecision, "ConfigurationBlocked");
  assert.equal(denied.ConfigurationResult, "BootstrapRequired");

  const force = { ForceToken: "bootstrap" };
  for (const input of [
    { Maintenance: true }, { HealthState: "Unknown" }, { HealthState: "Unhealthy" }, { HealthExpiresAtMillis: 0 },
    { HealthExpiresAtMillis: undefined }, { HealthExpiresAtMillis: Date.now() }, { BlockAcquisition: true },
    { EvidenceExpiresAtMillis: Date.now() },
  ]) {
    const result = await decide("home", { ...force, ...input });
    assert.equal(result.Action, "Blocked");
    assert.equal(result.HealthDecision, "Ineligible");
  }
  for (const input of [
    { Policy: "Automatic" }, { RequireMatch: false }, { RequireMatch: undefined }, { HealthState: "Ready" },
    { HealthState: null }, { HealthExpiresAtMillis: "100000" }, { HealthExpiresAtMillis: -1 }, { Priority: 1.5 },
    { Priority: -1 }, { Priority: 1001 }, { CooldownSeconds: 86_401 }, { CooldownSeconds: 0 },
    { CooldownSeconds: undefined }, { Maintenance: 0 },
  ]) await assert.rejects(decide("home", input), { code: "Invalid" });
  await assert.rejects(decide("home", {}, { Group: "" }), { code: "Invalid" });
  await assert.rejects(invoke("home", "Failover.DecideV2", { Input: { Policy: "HealthAware" } }), { code: "Invalid" });
  assert.equal(writes.mock.callCount(), 0);
  assert.equal(await storage.get(`host:${hostname}`), undefined);

  const acquired = await decide("home", force);
  assert.equal(acquired.Action, "Acquire");
  assert.equal(acquired.Generation, 1);
  assert.equal(acquired.MatchRequired, true);
  assert.equal(acquired.ConfigurationResult, "Pending");
  assert.equal(acquired.CutoverPending, true);
  assert.equal((await invoke("home", "Failover.Inspect")).PublicationAllowed, true);
  assert.equal(JSON.stringify(acquired).includes(fingerprint), false);
  await confirm("home", 1);
  assert.equal((await decide("home")).CutoverPending, undefined);
  assert.equal((await decide("backup", { ConfigurationFingerprint: changedFingerprint })).HealthDecision, "ConfigurationBlocked");
  assert.equal((await decide("backup", { Priority: 1000 })).HealthDecision, "Waiting");
  assert.equal(fetch.mock.callCount(), 0);
});

test("legacy migration suspends unknown publication and latches protection on a healthy proposal", async (t) => {
  const { storage, invoke, decide, confirm, tag } = fixture(t);
  t.mock.method(globalThis, "fetch", async () => cloud([]));
  const legacy = await invoke("home", "Failover.DecideV2", { Input: { ConfigurationFingerprint: fingerprint } });
  await confirm("home", legacy.Generation);
  const stateBeforeUpgrade = await storage.get(groupKey);
  delete stateBeforeUpgrade.acquisitionGeneration;
  await storage.put(groupKey, stateBeforeUpgrade);
  assert.equal((await invoke("home", "Failover.Inspect")).AcquisitionGeneration, legacy.Generation);
  const unknown = await decide("home", { HealthState: "Unknown", ConfigurationFingerprint: changedFingerprint });
  assert.equal(unknown.Action, "Hold");
  assert.equal(unknown.HealthDecision, "HealthUnknown");
  assert.equal(unknown.MatchRequired, false);
  assert.equal(unknown.Generation, legacy.Generation + 1);
  assert.equal(unknown.AcquisitionGeneration, legacy.Generation);
  assert.equal((await storage.get(groupKey)).acquisitionGeneration, legacy.Generation);
  assert.equal((await invoke("home", "Failover.Inspect")).PublicationAllowed, undefined);
  assert.equal((await storage.get(groupKey)).proposedFingerprint, fingerprint);
  assert.equal((await storage.get(groupKey)).healthAware, undefined);
  assert.equal((await invoke("home", "Failover.Decide")).Action, "Blocked");
  await assert.rejects(tag("home", "Ensure", unknown.Generation), { code: "Conflict" });
  await assert.rejects(confirm("home", unknown.Generation), { code: "Conflict" });

  const healthy = await decide("home", { ConfigurationFingerprint: changedFingerprint });
  assert.equal(healthy.Action, "Hold");
  assert.equal(healthy.HealthDecision, "Serving");
  assert.equal(healthy.MatchRequired, true);
  assert.equal(healthy.ConfigurationResult, "Pending");
  assert.equal(healthy.Generation, unknown.Generation + 1);
  assert.equal(healthy.AcquisitionGeneration, legacy.Generation);
  assert.equal((await invoke("home", "Failover.Inspect")).PublicationAllowed, true);
  await confirm("home", healthy.Generation, changedFingerprint);
  const older = await invoke("home", "Failover.DecideV2", { Input: { RequireMatch: true, ConfigurationFingerprint: changedFingerprint } });
  assert.equal(older.Action, "Blocked");
  assert.equal(older.ConfigurationResult, "Mismatch");
  assert.equal(older.ExpiresAt, healthy.ExpiresAt);
  const released = await invoke("home", "Failover.Release", { scope: { Generation: healthy.Generation } });
  assert.equal(released.AcquisitionGeneration, undefined);
  assert.equal((await invoke("backup", "Failover.Decide")).Action, "Blocked");
  assert.equal((await storage.get(groupKey)).confirmedFingerprint, changedFingerprint);
  await assert.rejects(invoke("backup", "Groups.Unreserve"), { code: "Forbidden" });
  assert.equal((await invoke("home", "Groups.Unreserve")).Action, "Released");
  assert.equal((await invoke("home", "Failover.Decide", { scope: { Hostname: "other.example.com" } })).Action, "Acquire");
});

test("a pending fingerprint is recoverable only by the previous binding", async (t) => {
  const { decide, confirm, advance } = fixture(t);
  const acquired = await decide("home", { ForceToken: "initial" });
  assert.equal(acquired.ConfigurationResult, "Pending");
  assert.equal((await decide("backup", { ForceToken: "alternate" })).CutoverPending, undefined);
  advance(30_000);
  const otherSite = await decide("backup", { ForceToken: "alternate" });
  assert.equal(otherSite.HealthDecision, "ConfigurationBlocked");
  assert.equal(otherSite.ConfigurationResult, "Pending");
  const otherBinding = await decide("home", { ForceToken: "alternate-binding" }, { UID: "alternate" });
  assert.equal(otherBinding.HealthDecision, "ConfigurationBlocked");
  const changed = await decide("home", { ForceToken: "recover", ConfigurationFingerprint: changedFingerprint });
  assert.equal(changed.HealthDecision, "ConfigurationBlocked");
  const recovered = await decide("home", { ForceToken: "recover" });
  assert.equal(recovered.Action, "Acquire");
  assert.equal(recovered.Generation, acquired.Generation + 1);
  assert.equal(recovered.CutoverPending, true);
  await assert.rejects(confirm("home", acquired.Generation), { code: "Conflict" });
  assert.equal((await confirm("home", recovered.Generation)).ConfigurationResult, "Match");
});

test("draining retains the incumbent until expiry and permits only trusted cleanup", async (t) => {
  const { storage, invoke, decide, confirm, bootstrap, tag, advance } = fixture(t);
  const tagRecord = { name: tagName, created_at: "2026-01-01T00:00:00Z", app_count: 0 };
  let exists = false;
  const fetch = t.mock.method(globalThis, "fetch", async (_url, options) => {
    if (options.method === "POST") exists = true;
    if (options.method === "DELETE") {
      exists = false;
      return cloud(null);
    }
    return exists ? cloud(tagRecord) : cloud(null, 404);
  });
  const acquired = await bootstrap();
  await tag("home", "Ensure", acquired.Generation);
  assert.equal(exists, true);
  const preDrainCalls = fetch.mock.callCount();
  advance(15_000);
  const drain = await decide("home", { HealthState: "Unhealthy", ForceToken: "consumed-owner-token" });
  assert.equal(drain.Action, "Drain");
  assert.equal(drain.HealthDecision, "Draining");
  assert.equal(drain.Owner, "home");
  assert.equal(drain.ExpiresAt, acquired.ExpiresAt);
  assert.equal(drain.RenewedAt, acquired.RenewedAt);
  assert.equal(drain.Generation, acquired.Generation + 1);
  await assert.rejects(confirm("home", drain.Generation), { code: "Conflict" });
  await assert.rejects(tag("home", "Ensure", acquired.Generation), { code: "Conflict" });
  await assert.rejects(tag("home", "Delete", drain.Generation), { code: "Conflict" });
  await assert.rejects(tag("backup", "Delete", drain.Generation, true), { code: "Conflict" });
  assert.equal(fetch.mock.callCount(), preDrainCalls);

  advance(14_000);
  assert.deepEqual(await decide("home"), { ...drain, RetryAfterSeconds: 1 });
  assert.equal((await decide("backup", { Priority: 1000 })).Action, "Wait");
  assert.equal(fetch.mock.callCount(), preDrainCalls);
  advance(1000);
  assert.equal((await decide("home", { ForceToken: "consumed-owner-token" })).HealthDecision, "Electing");
  assert.equal(fetch.mock.callCount(), preDrainCalls);
  assert.equal(exists, true);
  await tag("home", "Delete", drain.Generation, true);
  assert.equal(exists, false);
  t.mock.method(globalThis, "fetch", async () => cloud([]));
  await invoke("home", "Failover.Release", { scope: { Generation: drain.Generation } });
  assert.equal((await storage.get(groupKey)).election, undefined);
  assert.equal((await decide("backup")).HealthDecision, "Electing");
});

test("stale health fences publication during upstream reads and rotates on healthy recovery", async (t) => {
  const { decide, confirm, bootstrap, tag, advance } = fixture(t);
  const acquired = await bootstrap({ HealthExpiresAtMillis: Date.now() + 1 });
  const fetch = t.mock.method(globalThis, "fetch", async (_url, options) => {
    assert.equal(options.method, "GET");
    advance(1);
    return cloud(null, 404);
  });
  await assert.rejects(tag("home", "Ensure", acquired.Generation), { code: "Conflict" });
  await assert.rejects(confirm("home", acquired.Generation), { code: "Conflict" });
  assert.equal(fetch.mock.callCount(), 1);

  const recovered = await decide("home", { BlockAcquisition: true, Maintenance: true });
  assert.equal(recovered.Action, "Hold");
  assert.equal(recovered.HealthDecision, "Serving");
  assert.equal(recovered.Generation, acquired.Generation + 1);
  await confirm("home", recovered.Generation);
  await assert.rejects(tag("home", "Ensure", acquired.Generation), { code: "Conflict" });
  assert.equal(fetch.mock.callCount(), 1);

  advance(15_000);
  const unknown = await decide("home", { HealthExpiresAtMillis: Date.now() });
  assert.equal(unknown.Action, "Renew");
  assert.equal(unknown.HealthDecision, "HealthUnknown");
  assert.ok(unknown.ExpiresAt > acquired.ExpiresAt);
  assert.equal(unknown.Generation, recovered.Generation + 1);
  await assert.rejects(tag("home", "Ensure", unknown.Generation), { code: "Conflict" });
  const resumed = await decide("home");
  assert.equal(resumed.Generation, unknown.Generation + 1);
  assert.equal(resumed.HealthDecision, "Serving");
});

test("election admits only registered candidates, with priority then ASCII site ID ordering", async (t) => {
  const { decide, bootstrap, advance } = fixture(t, ["home", "backup", "constructor", "toString"]);
  const fetch = t.mock.method(globalThis, "fetch", async () => { throw new Error("unexpected request"); });
  await bootstrap();
  advance(30_000);
  const opened = await decide("backup", { Priority: 1 });
  assert.equal(opened.HealthDecision, "Electing");
  assert.equal(opened.Owner, "home");
  assert.equal(opened.RetryAfterSeconds, 5);
  advance(2000);
  assert.equal((await decide("toString", { Priority: 2 })).HealthDecision, "Electing");
  assert.equal((await decide("constructor", { Priority: 2 })).HealthDecision, "Electing");
  advance(3000);
  assert.equal((await decide("home", { Priority: 1000 })).HealthDecision, "Electing");
  assert.equal((await decide("backup", { Priority: 1000 })).HealthDecision, "Electing");
  assert.equal((await decide("toString", { Priority: 2 })).HealthDecision, "Electing");
  const winner = await decide("constructor", { Priority: 2 });
  assert.equal(winner.Action, "Acquire");
  assert.equal(winner.Owner, "constructor");
  assert.equal(winner.ConfigurationResult, "Match");
  assert.equal(winner.CutoverPending, true);
  assert.equal(fetch.mock.callCount(), 0);
});

test("election drops stale evidence, changed bindings and ineligible registrations", async (t) => {
  const { decide, bootstrap, advance } = fixture(t, ["home", "backup", "third", "fourth"]);
  await bootstrap();
  advance(30_000);
  await decide("backup", { Priority: 1 });
  await decide("home", { Priority: 3, EvidenceExpiresAtMillis: Date.now() + 5000 });
  await decide("third", { Priority: 2 });
  await decide("fourth", { Priority: 4 });
  advance(5000);
  assert.equal((await decide("fourth", { Priority: 4, Maintenance: true })).HealthDecision, "Ineligible");
  assert.equal((await decide("third", { Priority: 2 }, { UID: "replacement" })).HealthDecision, "Electing");
  assert.equal((await decide("home", { Priority: 3 })).HealthDecision, "Electing");
  assert.equal((await decide("backup", { Priority: 1 })).Action, "Acquire");
});

test("a silent election winner loses its slot within five seconds", async (t) => {
  const { decide, bootstrap, advance } = fixture(t);
  await bootstrap();
  advance(30_000);
  await decide("backup", { Priority: 1 });
  await decide("third", { Priority: 2 });
  advance(5000);
  const waiting = await decide("backup", { Priority: 1 });
  assert.equal(waiting.HealthDecision, "Electing");
  assert.equal(waiting.RetryAfterSeconds, 5);
  advance(5000);
  assert.equal((await decide("backup", { Priority: 1 })).HealthDecision, "Electing");
  advance(5000);
  assert.equal((await decide("backup", { Priority: 1 })).Action, "Acquire");
});

test("forced takeover requires current evidence, skips cooldown and retains unrelated cooldowns", async (t) => {
  const { invoke, decide, confirm, bootstrap, advance } = fixture(t);
  const acquired = await bootstrap();
  const drained = await decide("home", { HealthState: "Unhealthy" });
  assert.ok(drained.Generation > acquired.Generation);
  const force = { ForceToken: "emergency" };
  const ineligible = await decide("backup", { ...force, Maintenance: true });
  assert.equal(ineligible.HealthDecision, "Ineligible");
  const mismatch = await decide("backup", { ...force, ConfigurationFingerprint: changedFingerprint });
  assert.equal(mismatch.HealthDecision, "ConfigurationBlocked");
  await assert.rejects(invoke("backup", "Failover.DecideV3", {
    force: false,
    Input: { ...force, Policy: "HealthAware", RequireMatch: true, CooldownSeconds: 40 },
  }), { code: "Forbidden" });
  const backup = await decide("backup", { ...force, CooldownSeconds: 80 });
  assert.equal(backup.Action, "Acquire");
  assert.equal(backup.Owner, "backup");
  await confirm("backup", backup.Generation);

  advance(1000);
  const cooling = await decide("home", { Priority: 1000 });
  assert.equal(cooling.HealthDecision, "Cooldown");
  assert.equal(cooling.CooldownUntil, 140);
  const unknown = await decide("backup", { HealthState: "Unknown" });
  assert.equal(unknown.HealthDecision, "HealthUnknown");
  assert.equal((await decide("third", force)).Action, "Acquire");
  assert.equal((await decide("home")).CooldownUntil, 140);
  assert.equal((await decide("backup")).CooldownUntil, 181);
  const returned = await decide("home", { ForceToken: "authorized-return" });
  assert.equal(returned.Action, "Acquire");
  assert.equal(returned.CooldownUntil, undefined);
  assert.equal((await decide("backup")).CooldownUntil, 181);
});

test("an unconfirmed same-digest cutover rechecks current gates until successful confirmation", async (t) => {
  const { decide, confirm, bootstrap, tag, advance } = fixture(t);
  const fetch = t.mock.method(globalThis, "fetch", async () => { throw new Error("unexpected request"); });
  await bootstrap();
  const acquire = await decide("backup", { ForceToken: "cutover", EvidenceExpiresAtMillis: Date.now() + 1 });
  assert.equal(acquire.Action, "Acquire");
  assert.equal(acquire.ConfigurationResult, "Match");
  assert.equal(acquire.CutoverPending, true);
  const changed = await decide("backup", { ConfigurationFingerprint: changedFingerprint });
  assert.equal(changed.HealthDecision, "ConfigurationBlocked");
  assert.equal(changed.ConfigurationResult, "Mismatch");
  assert.equal(changed.Generation, acquire.Generation + 1);
  assert.equal(changed.CutoverPending, true);
  await assert.rejects(confirm("backup", changed.Generation, changedFingerprint), { code: "Conflict" });
  advance(1);
  await assert.rejects(tag("backup", "Ensure", acquire.Generation), { code: "Conflict" });
  await assert.rejects(confirm("backup", acquire.Generation), { code: "Conflict" });
  const blocked = await decide("backup", { BlockAcquisition: true });
  assert.equal(blocked.Action, "Hold");
  assert.equal(blocked.HealthDecision, "Ineligible");
  assert.equal(blocked.CutoverPending, true);
  assert.equal(blocked.Generation, changed.Generation);
  assert.equal((await decide("backup", { Maintenance: true })).HealthDecision, "Ineligible");
  assert.equal(fetch.mock.callCount(), 0);

  advance(15_000);
  const recovered = await decide("backup", { EvidenceExpiresAtMillis: Date.now() + 1 });
  assert.equal(recovered.Action, "Renew");
  assert.equal(recovered.HealthDecision, "Serving");
  assert.equal(recovered.CutoverPending, true);
  assert.equal(recovered.Generation, blocked.Generation + 1);
  await confirm("backup", recovered.Generation);
  advance(1);
  const serving = await decide("backup", { BlockAcquisition: true, Maintenance: true });
  assert.equal(serving.HealthDecision, "Serving");
  assert.equal(serving.CutoverPending, undefined);
  assert.equal(serving.Generation, recovered.Generation);
});

test("an ineligible pending owner lets its lease expire and another site win", async (t) => {
  const { decide, confirm, bootstrap, advance } = fixture(t);
  await bootstrap();
  advance(30_000);
  assert.equal((await decide("backup", { Priority: 10 })).HealthDecision, "Electing");
  assert.equal((await decide("third")).HealthDecision, "Electing");
  advance(5000);
  const pending = await decide("backup", { Priority: 10 });
  assert.equal(pending.Action, "Acquire");
  assert.equal(pending.Owner, "backup");
  assert.equal(pending.CutoverPending, true);
  assert.equal((await decide("third")).Action, "Wait");

  advance(15_000);
  for (const [input, decision] of [
    [{ Maintenance: true }, "Ineligible"],
    [{ BlockAcquisition: true }, "Ineligible"],
    [{ EvidenceExpiresAtMillis: Date.now() }, "Ineligible"],
    [{ HealthState: "Unknown" }, "HealthUnknown"],
    [{ HealthExpiresAtMillis: Date.now() }, "HealthUnknown"],
    [{ ConfigurationFingerprint: changedFingerprint }, "ConfigurationBlocked"],
    [{ ConfigurationFingerprint: "" }, "ConfigurationBlocked"],
  ]) {
    const held = await decide("backup", input);
    assert.equal(held.Action, "Hold");
    assert.equal(held.HealthDecision, decision);
    assert.equal(held.ExpiresAt, pending.ExpiresAt);
    assert.equal(held.RenewedAt, pending.RenewedAt);
    assert.equal(held.Generation, pending.Generation + 1);
    assert.equal(held.RetryAfterSeconds, 15);
    assert.equal(held.CutoverPending, true);
  }
  await assert.rejects(confirm("backup", pending.Generation + 1), { code: "Conflict" });

  advance(14_000);
  const held = await decide("backup", { Maintenance: true });
  assert.equal(held.ExpiresAt, pending.ExpiresAt);
  assert.equal(held.RetryAfterSeconds, 1);
  const waiting = await decide("third");
  assert.equal(waiting.Action, "Wait");
  assert.equal(waiting.RetryAfterSeconds, 1);

  advance(1000);
  assert.equal((await decide("backup", { Maintenance: true })).Action, "Blocked");
  assert.equal((await decide("third")).HealthDecision, "Electing");
  advance(5000);
  const acquired = await decide("third");
  assert.equal(acquired.Action, "Acquire");
  assert.equal(acquired.Owner, "third");
  assert.equal(acquired.Generation, held.Generation + 1);
  await assert.rejects(confirm("backup", pending.Generation), { code: "Conflict" });
  await assert.rejects(confirm("backup", held.Generation), { code: "Conflict" });
  assert.equal((await confirm("third", acquired.Generation)).ConfigurationResult, "Match");
});
