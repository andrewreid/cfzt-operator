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

function cloud(result, status = 200) {
  return Response.json({ success: status < 400, result }, { status });
}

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
  const token = "example_test_token_1234567890_1234567890_abc";
  const digest = createHash("sha256").update(token).digest("hex");
  const env = {
    ACCOUNT_ID: "auth-test",
    SITES_JSON: JSON.stringify([
      { ...primary, tokenSHA256: digest },
      { ...standby, groups: ["peer-only-group"], tokenSHA256: "f".repeat(64) },
    ]),
  };
  const object = new AccountCoordinator({ storage: new Storage() }, env);
  env.COORDINATOR = {
    idFromName(id) { assert.equal(id, env.ACCOUNT_ID); return id; },
    get() { return { fetch: (url, init) => object.fetch(new Request(url, init)) }; },
  };
  const send = (envelope, opts = {}) => worker.fetch(new Request(opts.url ?? "https://example.com/v1/execute", {
    method: "POST",
    headers: { "Content-Type": "application/json", Authorization: opts.auth ?? `Bearer ${token}` },
    body: typeof envelope === "string" ? envelope : JSON.stringify(envelope),
  }), env);
  const envelope = request(env, primary, "Failover.Decide");

  const valid = await send(envelope);
  assert.equal(valid.status, 200);
  assert.equal(valid.headers.get("Cache-Control"), "no-store");
  assert.equal((await valid.json()).Result.Owner, primary.id);
  assert.equal((await send({ ...envelope, SiteID: standby.id })).status, 403);
  assert.equal((await send({ ...envelope, AccountID: "other" })).status, 403);
  assert.equal((await send(envelope, { auth: `Bearer ${"A".repeat(43)}` })).status, 403);
  const forgedUID = request(env, primary, "AccessTags.Ensure", { scope: { Group: "", UID: "peer-only-group" } });
  assert.equal((await send(forgedUID)).status, 403);
  assert.equal((await send(envelope, { url: "http://example.com/v1/execute" })).status, 400);
  assert.equal((await send(envelope, { url: "https://example.com/api" })).status, 404);
  assert.equal((await send("a".repeat(1024 * 1024 + 1))).status, 400);
});
