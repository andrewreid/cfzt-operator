import assert from "node:assert/strict";
import test from "node:test";
import { dispatch } from "../src/core.js";

const fingerprint = `v1:${"a".repeat(64)}`;
const maxHealthLead = (2 * 60 * 60 + 60) * 1000;
const maxGateLead = (24 * 60 * 60 + 30) * 1000;

function fixture(t) {
  let now = 100_000;
  t.mock.method(Date, "now", () => now);
  const data = new Map([["tunnel:home-tunnel", { site: "home", uid: "home-tunnel-uid" }]]);
  const storage = {
    async get(key) { return structuredClone(data.get(key)); },
    async put(key, value) {
      const writes = typeof key === "string" ? [[key, value]] : Object.entries(key);
      for (const [name, entry] of writes) data.set(name, structuredClone(entry));
    },
  };
  const env = { ACCOUNT_ID: "failover-expiry-test" };
  const site = { id: "home", groups: ["expiry-test"], suffixes: ["example.com"], force: true };
  const scope = { Kind: "Exposure", UID: "home-uid", TunnelID: "home-tunnel", Hostname: "app.example.com", Group: "expiry-test" };
  function invoke(Op, Input, Generation = 0) {
    return dispatch(storage, env, { AccountID: env.ACCOUNT_ID, SiteID: site.id, Op, Scope: { ...scope, Generation }, Input }, site);
  }
  const v2 = (input) => invoke("Failover.DecideV2", { ConfigurationFingerprint: fingerprint, RequireMatch: true, ...input });
  const v3 = (input) => invoke("Failover.DecideV3", {
    Policy: "HealthAware", LeaseSeconds: 30, ConfigurationFingerprint: fingerprint, RequireMatch: true,
    HealthState: "Healthy", HealthExpiresAtMillis: now + 20_000, CooldownSeconds: 60, ...input,
  });
  return {
    data, v2, v3, advance: (millis) => { now += millis; },
    confirm: (Generation) => invoke("Failover.Confirm", { ConfigurationFingerprint: fingerprint }, Generation),
    inspect: () => invoke("Failover.Inspect"),
  };
}

test("V2 rejects impossible gate freshness for acquisition and lets a confirmed owner renew", async (t) => {
  const { data, v2, confirm, advance } = fixture(t);
  const force = { ForceToken: "bootstrap" };
  const tooFar = Date.now() + maxGateLead + 1;
  for (const EvidenceExpiresAtMillis of [tooFar, Number.MAX_SAFE_INTEGER]) {
    const blocked = await v2({ ...force, EvidenceExpiresAtMillis });
    assert.equal(blocked.Action, "Blocked");
    assert.equal(blocked.Generation, 0);
  }
  assert.equal(data.size, 1);

  const acquired = await v2({ ...force, EvidenceExpiresAtMillis: tooFar - 1 });
  assert.equal(acquired.Action, "Acquire");
  await confirm(acquired.Generation);
  advance(30_000);
  const renewed = await v2({ EvidenceExpiresAtMillis: Date.now() + maxGateLead + 1 });
  assert.equal(renewed.Action, "Renew");
  assert.equal(renewed.Generation, acquired.Generation);
});

test("V3 checks health and gate expiry independently before acquiring", async (t) => {
  const { data, v3 } = fixture(t);
  const force = { ForceToken: "bootstrap" };
  const atBounds = {
    HealthExpiresAtMillis: Date.now() + maxHealthLead,
    EvidenceExpiresAtMillis: Date.now() + maxGateLead,
  };
  for (const input of [
    { HealthExpiresAtMillis: atBounds.HealthExpiresAtMillis + 1 },
    { HealthExpiresAtMillis: Number.MAX_SAFE_INTEGER },
    { EvidenceExpiresAtMillis: atBounds.EvidenceExpiresAtMillis + 1 },
  ]) {
    const blocked = await v3({ ...force, ...atBounds, ...input });
    assert.equal(blocked.Action, "Blocked");
    assert.equal(blocked.HealthDecision, "Ineligible");
    assert.equal(blocked.Generation, 0);
  }
  assert.equal(data.size, 1);

  const acquired = await v3({ ...force, ...atBounds });
  assert.equal(acquired.Action, "Acquire");
  assert.equal(acquired.HealthDecision, "Serving");
  const state = data.get("group:expiry-test");
  assert.equal(state.healthExpiresAtMillis, atBounds.HealthExpiresAtMillis);
  assert.equal(state.gateExpiresAtMillis, atBounds.EvidenceExpiresAtMillis);
});

test("V3 suspends unconfirmed publication when the gate deadline becomes implausible", async (t) => {
  const { v3, confirm, inspect, advance } = fixture(t);
  const acquired = await v3({ ForceToken: "bootstrap", EvidenceExpiresAtMillis: Date.now() + 5 });
  assert.equal(acquired.Action, "Acquire");
  assert.equal((await inspect()).PublicationAllowed, true);
  advance(5);
  const expired = await inspect();
  assert.equal(expired.Generation, acquired.Generation);
  assert.equal(expired.PublicationAllowed, undefined);

  const blocked = await v3({ EvidenceExpiresAtMillis: Date.now() + maxGateLead + 1 });
  assert.equal(blocked.Action, "Hold");
  assert.equal(blocked.HealthDecision, "Ineligible");
  assert.equal(blocked.CutoverPending, true);
  await assert.rejects(confirm(blocked.Generation), { code: "Conflict" });

  const recovered = await v3({ EvidenceExpiresAtMillis: Date.now() + maxGateLead });
  assert.equal(recovered.HealthDecision, "Serving");
  await confirm(recovered.Generation);
  const confirmed = await v3({ EvidenceExpiresAtMillis: Date.now() + maxGateLead + 1 });
  assert.equal(confirmed.HealthDecision, "Serving");
  assert.equal(confirmed.Generation, recovered.Generation);
});

test("V3 treats an impossible unhealthy report as unknown for a confirmed owner", async (t) => {
  const { v3, confirm, advance } = fixture(t);
  const acquired = await v3({ ForceToken: "bootstrap" });
  await confirm(acquired.Generation);
  advance(15_000);

  const unknown = await v3({ HealthState: "Unhealthy", HealthExpiresAtMillis: Date.now() + maxHealthLead + 1 });
  assert.equal(unknown.Action, "Renew");
  assert.equal(unknown.HealthDecision, "HealthUnknown");
  assert.equal(unknown.Generation, acquired.Generation + 1);
  assert.ok(unknown.ExpiresAt > acquired.ExpiresAt);
  await assert.rejects(confirm(unknown.Generation), { code: "Conflict" });

  const healthy = await v3({ HealthExpiresAtMillis: Date.now() + maxHealthLead });
  assert.equal(healthy.HealthDecision, "Serving");
  await confirm(healthy.Generation);
});
