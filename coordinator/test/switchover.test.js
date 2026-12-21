import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import test from "node:test";
import worker, { AccountCoordinator } from "../src/index.js";

const hostname = "app.example.com";
const group = "planned-group";
const groupKey = `group:${group}`;
const fingerprint = `v1:${"a".repeat(64)}`;
const otherFingerprint = `v1:${"b".repeat(64)}`;

class Storage {
  data = new Map();

  async get(key) {
    return structuredClone(this.data.get(key));
  }

  async put(key, value) {
    const entries = typeof key === "string" ? [[key, value]] : Object.entries(key);
    for (const [name, entry] of entries) this.data.set(name, structuredClone(entry));
  }
}

function cloud(result) {
  return Response.json({ success: true, result });
}

function fixture(t) {
  let now = 100_000;
  const advance = (ms) => { now += ms; };
  t.mock.method(Date, "now", () => now);
  const storage = new Storage();
  const ids = ["home", "backup", "third"];
  const token = (id) => `fixture_coordinator_switchover_token_for_site_${id}`;
  const sites = ids.map((id) => ({
    id, groups: [group], suffixes: ["example.com"], force: true, switchover: id !== "third",
    tokenSHA256: createHash("sha256").update(token(id)).digest("hex"),
  }));
  const env = { ACCOUNT_ID: t.name.replace(/[^a-z]/g, "-").slice(0, 100), SITES_JSON: JSON.stringify(sites), CF_API_TOKEN: "cloud-fixture-token" };
  for (const id of ids) storage.data.set(`tunnel:${id}-tunnel`, { site: id, uid: `${id}-tunnel-uid` });
  const configure = (id, flags) => {
    Object.assign(sites.find((site) => site.id === id), flags);
    env.SITES_JSON = JSON.stringify(sites);
  };
  let coordinator;
  let queued = () => {};
  env.COORDINATOR = {
    idFromName: (id) => id,
    get: () => ({
      fetch: (...args) => {
        const response = coordinator.fetch(new Request(...args));
        queued();
        return response;
      },
    }),
  };
  const restart = () => { coordinator = new AccountCoordinator({ storage }, env); };
  restart();

  const probes = [];
  let dnsSite = "home";
  let edgeSite = "home";
  let onProbe = async () => {};
  let onManagement = () => {};
  t.mock.method(globalThis, "fetch", async (url, options) => {
    const target = new URL(url);
    if (target.hostname === "api.cloudflare.com") {
      onManagement(target);
      switch (target.pathname) {
        case "/client/v4/zones":
          return cloud([{ id: "zone", name: "example.com", status: "active", type: "full", account: { id: env.ACCOUNT_ID } }]);
        case "/client/v4/zones/zone/dns_records":
          if (target.searchParams.get("type") === "NS") return cloud([]);
          return cloud([{
            id: "record", name: hostname, type: "CNAME", content: `${dnsSite}-tunnel.cfargotunnel.com`,
            proxied: true, comment: `managed-by=cfzt-operator source-uid=${group}`,
          }]);
      }
    }
    assert.equal(target.href, `https://${hostname}/.well-known/cfzt-site`);
    const headers = new Headers(options.headers);
    probes.push(edgeSite);
    await onProbe();
    return new Response(null, { headers: { "X-Cfzt-Site": edgeSite, "X-Cfzt-Nonce": headers.get("X-Cfzt-Nonce") } });
  });

  async function call(id, Op, { scope, ...fields } = {}) {
    const req = {
      AccountID: env.ACCOUNT_ID, SiteID: id, Op,
      Scope: { Kind: "Exposure", UID: `${id}-uid`, TunnelID: `${id}-tunnel`, Hostname: hostname, Group: group, ...scope },
      ...fields,
    };
    const response = await worker.fetch(new Request("https://worker.example.com/v1/execute", {
      method: "POST", headers: { "Content-Type": "application/json", Authorization: `Bearer ${token(id)}` },
      body: JSON.stringify(req),
    }), env);
    const { Code, Result } = await response.json();
    if (Code) throw Object.assign(new Error(Code), { code: Code });
    return Result;
  }

  function decide(id, input, scope) {
    return call(id, "Failover.DecideV3", { scope, Input: {
      Policy: "HealthAware", LeaseSeconds: 60, RequireMatch: true, ConfigurationFingerprint: fingerprint,
      HealthState: "Healthy", HealthExpiresAtMillis: now + 90_000, Priority: 5, CooldownSeconds: 600, ...input,
    } });
  }

  const confirm = (id, Generation) => call(id, "Failover.Confirm", {
    scope: { Generation }, Input: { ConfigurationFingerprint: fingerprint },
  });

  async function bootstrap(input) {
    const { Generation } = await decide("home", { ForceToken: "bootstrap", ...input });
    assert.equal(Generation, 1);
    await confirm("home", Generation);
    return Generation;
  }

  function operation(id = "home", options = {}) {
    const deadline = options.deadline ?? now + 45_000;
    return (Action, overrides = {}) => call(id, "Failover.Switchover", {
      scope: { Generation: options.generation ?? 1, ConfigurationFingerprint: fingerprint, ...overrides.scope },
      Input: { Action, RequestID: options.requestID ?? "request", TargetSite: options.targetID ?? "backup",
        DeadlineMillis: deadline, ...overrides.input },
    });
  }

  return {
    call, decide, confirm, bootstrap, operation, advance, storage, configure, probes, restart,
    route: (dns, edge = dns) => { dnsSite = dns; edgeSite = edge; },
    injectProbe: (callback) => { onProbe = callback; },
    observeManagement: (callback) => { onManagement = callback; },
    observeQueue: (callback) => { queued = callback; },
  };
}

function phase(Phase, Reason, target) {
  return { Phase, Reason, TargetTunnelID: target ? `${target.site}-tunnel` : "", TargetGeneration: target?.generation ?? 0 };
}

test("an authenticated pending request hands off once through a fresh, eligible V3 decision and proves the exact confirmed target", async (t) => {
  const f = fixture(t);
  await f.bootstrap();
  f.configure("home", { force: false });
  f.configure("backup", { groups: ["*"], suffixes: [hostname], force: false, switchover: false });
  assert.equal((await f.decide("backup")).Action, "Wait");
  const op = f.operation();
  const waiting = phase("AwaitingTarget", "WaitingForTarget");
  assert.deepEqual(await op("Start"), waiting);
  f.restart();
  assert.deepEqual(await op("Start"), waiting);
  assert.deepEqual(await op("Poll"), waiting);
  assert.deepEqual(f.probes, ["home"]);
  assert.deepEqual(await f.operation("home", { requestID: "concurrent" })("Start"), phase("Failed", "SwitchoverInProgress"));
  f.advance(1);
  assert.equal((await f.decide("third", { Priority: 1000 })).Action, "Wait");
  for (const input of [
    { Maintenance: true }, { HealthState: "Unknown" }, { HealthState: "Unhealthy" }, { HealthExpiresAtMillis: Date.now() },
    { BlockAcquisition: true }, { EvidenceExpiresAtMillis: Date.now() }, { ConfigurationFingerprint: otherFingerprint },
  ]) assert.equal((await f.decide("backup", input)).Action, "Blocked");
  await assert.rejects(f.decide("backup", {}, { TunnelID: "home-tunnel" }), { code: "Forbidden" });
  assert.equal((await f.call("backup", "Failover.DecideV2", { Input: { RequireMatch: true, ConfigurationFingerprint: fingerprint } })).Action, "Blocked");

  const writes = t.mock.method(f.storage, "put");
  const acquired = await f.decide("backup", { Priority: 0 });
  assert.equal(acquired.Action, "Acquire");
  assert.equal(acquired.Owner, "backup");
  assert.equal(acquired.Generation, 2);
  assert.equal(acquired.CutoverPending, true);
  assert.equal(writes.mock.callCount(), 1);
  assert.deepEqual(Object.keys(writes.mock.calls[0].arguments[0]).sort(), [
    groupKey, `group-tunnel:backup-tunnel:${group}`, `group-tunnel:home-tunnel:${group}`, "switchover:home:request",
  ].sort());
  const target = { site: "backup", generation: 2 };
  assert.deepEqual(await op("Poll"), phase("Verifying", "WaitingForConfirmation", target));
  assert.deepEqual(f.probes, ["home"]);
  await assert.rejects(f.confirm("home", 1), { code: "Conflict" });
  await assert.rejects(f.call("home", "DNSRecords.Delete", {
    scope: { Generation: 1, Cleanup: true }, ZoneID: "zone", ID: "record",
  }), { code: "Conflict" });

  await f.confirm("backup", 2);
  f.advance(1000);
  assert.deepEqual(await op("Poll"), phase("Verifying", "TargetVerificationPending", target));
  f.advance(1000);
  f.route("backup", "home");
  assert.deepEqual(await op("Poll"), phase("Verifying", "TargetVerificationPending", target));
  f.advance(1000);
  f.route("backup");
  const success = phase("Succeeded", "SwitchoverVerified", target);
  assert.deepEqual(await op("Poll"), success);
  f.restart();
  assert.deepEqual(await op("Start"), success);
  assert.deepEqual(await op("Cancel"), success);
  assert.deepEqual(f.probes, ["home", "home", "backup"]);
  assert.equal((await f.decide("home", { Priority: 1000 })).HealthDecision, "Cooldown");

  f.advance(1000);
  const failback = f.operation("backup", { requestID: "reverse", targetID: "home", generation: 2 });
  await assert.rejects(failback("Start"), { code: "Forbidden" });
  f.configure("backup", { switchover: true });
  assert.deepEqual(await failback("Start"), waiting);
  f.advance(1);
  const returned = await f.decide("home");
  assert.equal(returned.Action, "Acquire");
  assert.equal(returned.Generation, 3);
  await f.confirm("home", 3);
  f.advance(1000);
  f.route("home");
  assert.deepEqual(await failback("Poll"), phase("Succeeded", "SwitchoverVerified", { site: "home", generation: 3 }));
  assert.deepEqual(await op("Poll"), success);
});

test("authorization, immutable bindings and missing-receipt cancellation are enforced independently", async (t) => {
  const f = fixture(t);
  await f.bootstrap();
  const start = f.operation();
  await assert.rejects(start("Poll"), { code: "NotFound" });
  assert.equal(await f.storage.get("switchover:home:request"), undefined);
  await assert.rejects(f.operation("third")("Start"), { code: "Forbidden" });
  await assert.rejects(f.operation("home", { targetID: "unconfigured" })("Start"), { code: "Forbidden" });
  f.configure("backup", { groups: [] });
  await assert.rejects(start("Start"), { code: "Forbidden" });
  f.configure("backup", { groups: ["*"], suffixes: ["elsewhere.example"] });
  await assert.rejects(start("Start"), { code: "Forbidden" });
  f.configure("backup", { groups: [group], suffixes: ["example.com"] });
  await assert.rejects(start("Start", { scope: { Hostname: "*.example.com" } }), { code: "Invalid" });
  await assert.rejects(start("Start", { scope: { Group: "" } }), { code: "Invalid" });
  await assert.rejects(start("Start", { input: { DeadlineMillis: Date.now() + 3_600_001 } }), { code: "Invalid" });
  await assert.rejects(f.operation("home", { targetID: "home" })("Start"), { code: "Invalid" });
  await assert.rejects(start("Start", { input: { RequestID: "foreign:request" } }), { code: "Invalid" });
  assert.deepEqual(f.probes, []);

  const cancel = f.operation("home", { requestID: "cancel-first" });
  const cancelled = phase("Cancelled", "Cancelled");
  assert.deepEqual(await cancel("Cancel"), cancelled);
  f.restart();
  assert.deepEqual(await cancel("Start"), cancelled);
  assert.deepEqual(await cancel("Poll"), cancelled);
  assert.deepEqual(f.probes, []);

  assert.equal((await start("Start")).Phase, "AwaitingTarget");
  for (const scope of [
    { UID: "other" }, { TunnelID: "other" }, { Hostname: "other.example.com" },
    { Generation: 2 }, { ConfigurationFingerprint: otherFingerprint },
  ]) await assert.rejects(start("Cancel", { scope }), { code: "Conflict" });
  await assert.rejects(start("Poll", { input: { TargetSite: "third" } }), { code: "Conflict" });
  await assert.rejects(start("Start", { input: { DeadlineMillis: Date.now() + 40_000 } }), { code: "Conflict" });
  await assert.rejects(f.operation("backup", { targetID: "home" })("Poll"), { code: "NotFound" });
  f.advance(1);
  f.configure("home", { switchover: false });
  assert.equal((await f.decide("backup")).Action, "Wait");
  await assert.rejects(start("Poll"), { code: "Forbidden" });
  f.configure("home", { switchover: true });
  assert.deepEqual(await start("Cancel"), cancelled);
  assert.equal((await f.decide("backup")).Action, "Wait");
});

test("revoking wildcard access during a planned switchover blocks target acquisition", async (t) => {
  const f = fixture(t);
  f.configure("home", { groups: ["*"] });
  f.configure("backup", { groups: ["*"], suffixes: [hostname] });
  await f.bootstrap();
  const op = f.operation();
  assert.deepEqual(await op("Start"), phase("AwaitingTarget", "WaitingForTarget"));
  f.advance(1);

  f.configure("home", { groups: ["other-group"] });
  assert.equal((await f.decide("backup")).Action, "Wait");
  await assert.rejects(op("Poll"), { code: "Forbidden" });
  f.configure("home", { groups: [group], suffixes: ["elsewhere.example"] });
  assert.equal((await f.decide("backup")).Action, "Wait");
  f.configure("home", { suffixes: [hostname] });

  f.configure("backup", { groups: ["other-group"] });
  await assert.rejects(f.decide("backup"), { code: "Forbidden" });
  f.configure("backup", { groups: ["*"], suffixes: ["elsewhere.example"] });
  await assert.rejects(f.decide("backup"), { code: "Forbidden" });
  assert.equal((await f.storage.get(groupKey)).owner, "home");
  f.configure("backup", { suffixes: [hostname] });
  assert.equal((await f.decide("backup")).Action, "Acquire");
});

test("source proof failure is durable, including when DNS does not point to the incumbent", async (t) => {
  const f = fixture(t);
  const op = f.operation();
  const acquire = await f.decide("home", { ForceToken: "bootstrap" });
  const unconfirmed = f.operation("home", { requestID: "unconfirmed" });
  assert.deepEqual(await unconfirmed("Start"), phase("Failed", "SourceNotServing"));
  await f.confirm("home", acquire.Generation);
  f.route("backup");
  const failed = phase("Failed", "SourceVerificationFailed");
  assert.deepEqual(await op("Start"), failed);
  f.route("home", "backup");
  const wrongSite = f.operation("home", { requestID: "wrong-site" });
  assert.deepEqual(await wrongSite("Start"), failed);
  f.route("home");
  assert.deepEqual(await op("Start"), failed);
  assert.equal((await f.decide("backup")).Action, "Wait");
  assert.deepEqual(f.probes, ["backup"]);
});

test("deadlines are checked again after external I/O and an expired request does not retain the group slot", async (t) => {
  const f = fixture(t);
  await f.bootstrap();
  const timedOut = phase("TimedOut", "DeadlineExceeded");
  const short = f.operation("home", { deadline: Date.now() + 1 });
  f.injectProbe(async () => { f.advance(1); });
  assert.deepEqual(await short("Start"), timedOut);
  f.injectProbe(async () => {});
  const expiring = f.operation("home", { requestID: "expiring", deadline: Date.now() + 1 });
  assert.equal((await expiring("Start")).Phase, "AwaitingTarget");
  f.advance(1);
  assert.equal((await f.decide("backup")).Action, "Wait");
  f.advance(1000);
  const fresh = f.operation("home", { requestID: "fresh", deadline: Date.now() + 3000 });
  assert.equal((await fresh("Start")).Phase, "AwaitingTarget");
  assert.deepEqual(await expiring("Poll"), timedOut);
  f.advance(1);
  const { Generation } = await f.decide("backup");
  assert.equal(Generation, 2);
  await f.confirm("backup", Generation);
  f.advance(1000);
  f.route("backup");
  f.injectProbe(async () => { f.advance(2000); });
  const uncertain = phase("Uncertain", "VerificationDeadlineExceeded", { site: "backup", generation: 2 });
  assert.deepEqual(await fresh("Poll"), uncertain);
  assert.deepEqual(await fresh("Cancel"), uncertain);
  assert.equal((await f.storage.get(groupKey)).owner, "backup");
});

test("the five-second proof budget covers DNS discovery before the HTTPS challenge", async (t) => {
  const f = fixture(t);
  await f.bootstrap();
  const paths = [];
  f.observeManagement((url) => {
    paths.push(url.pathname);
    f.advance(5000);
  });
  assert.deepEqual(await f.operation()("Start"), phase("Failed", "SourceVerificationFailed"));
  assert.deepEqual(paths, ["/client/v4/zones"]);
  assert.deepEqual(f.probes, []);
  assert.equal((await f.decide("backup")).Action, "Wait");
});

test("a target request queued during source proof cannot authorize the transfer", { timeout: 5000 }, async (t) => {
  const f = fixture(t);
  await f.bootstrap();
  const probing = Promise.withResolvers();
  const release = Promise.withResolvers();
  f.injectProbe(async () => {
    probing.resolve();
    await release.promise;
  });
  const starting = f.operation()("Start");
  await probing.promise;
  const queued = Promise.withResolvers();
  f.observeQueue(queued.resolve);
  const earlyDecision = f.decide("backup");
  await queued.promise;
  f.advance(1);
  release.resolve();
  assert.equal((await starting).Phase, "AwaitingTarget");
  assert.equal((await earlyDecision).Action, "Wait");
  f.advance(1);
  assert.equal((await f.decide("backup")).Action, "Acquire");
});

test("a source fence aborts the request, a later emergency takeover supersedes an acquired target, and cancellation never reverses ownership", async (t) => {
  const f = fixture(t);
  await f.bootstrap();
  const stale = f.operation();
  assert.equal((await stale("Start")).Phase, "AwaitingTarget");
  assert.equal((await f.decide("home", { HealthState: "Unknown" })).Generation, 2);
  assert.equal((await f.decide("backup")).Action, "Wait");
  assert.deepEqual(await stale("Poll"), phase("Failed", "SourceChanged"));
  const recovered = await f.decide("home");
  await f.confirm("home", recovered.Generation);

  const inFlight = f.operation("home", { requestID: "cancel-transferred", generation: recovered.Generation });
  assert.equal((await inFlight("Start")).Phase, "AwaitingTarget");
  f.advance(1);
  const moved = await f.decide("backup");
  assert.equal(moved.Owner, "backup");
  const backup = { site: "backup", generation: moved.Generation };
  assert.deepEqual(await inFlight("Cancel"), phase("Uncertain", "CancelledAfterTransfer", backup));
  assert.equal((await f.storage.get(groupKey)).owner, "backup");
  await f.confirm("backup", moved.Generation);
  f.advance(1000);
  f.route("backup");

  const interrupted = f.operation("backup", { requestID: "superseded", targetID: "home", generation: moved.Generation });
  assert.equal((await interrupted("Start")).Phase, "AwaitingTarget");
  f.advance(1);
  const returned = await f.decide("home");
  assert.equal(returned.Owner, "home");
  assert.equal((await f.decide("third", { ForceToken: "emergency" })).Owner, "third");
  assert.deepEqual(await interrupted("Poll"), phase("Uncertain", "TargetSuperseded", { site: "home", generation: returned.Generation }));
});

test("a target emergency token and normal expiry election retain their existing precedence", async (t) => {
  const f = fixture(t);
  await f.bootstrap();
  const op = f.operation();
  assert.equal((await op("Start")).Phase, "AwaitingTarget");
  const forced = await f.decide("backup", { ForceToken: "target-emergency" });
  assert.equal(forced.Action, "Acquire");
  assert.deepEqual(await op("Poll"), phase("Failed", "SourceChanged"));
  await f.confirm("backup", forced.Generation);
  f.route("backup");
  const stranded = f.operation("backup", { requestID: "stranded", targetID: "home", generation: forced.Generation,
    deadline: Date.now() + 120_000 });
  assert.equal((await stranded("Start")).Phase, "AwaitingTarget");
  f.advance(60_000);
  assert.equal((await f.decide("third")).HealthDecision, "Electing");
  f.advance(5000);
  assert.equal((await f.decide("third")).Action, "Acquire");
  assert.deepEqual(await stranded("Poll"), phase("Failed", "SourceChanged"));
});
