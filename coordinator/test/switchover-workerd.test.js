import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { mkdtemp, readdir, rm } from "node:fs/promises";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

test("workerd hands over managed DNS to a site with wildcard group access and persists the receipt across a restart", async (t) => {
  const require = createRequire(import.meta.url);
  const { Miniflare, convertV4MiniflareOptions } = createRequire(require.resolve("wrangler"))("miniflare");
  const src = fileURLToPath(new URL("../src/", import.meta.url));
  const imports = (await readdir(src)).filter((file) => file.endsWith(".js") && file !== "index.js");
  const modules = ["index.js", ...imports].map((file) => ({ type: "ESModule", path: join(src, file) }));
  const storageDir = await mkdtemp(join(tmpdir(), "cfzt-switchover-"));
  let worker;
  t.after(async () => {
    try {
      await worker?.dispose();
    } finally {
      await rm(storageDir, { recursive: true, force: true });
    }
  });

  const account = "switchover-runtime-test";
  const hostname = "app.example.com";
  const group = "runtime-group";
  const fingerprint = `v1:${"a".repeat(64)}`;
  const managementToken = "mock-cloudflare-api-token";
  const access = { clientId: "runtime-test.access", clientSecret: "mock-access-secret" };
  const token = (site) => `cfzt_switchover_workerd_test_token_for_site_${site}`;
  const sites = ["home", "backup"].map((id) => ({
    id,
    tokenSHA256: createHash("sha256").update(token(id)).digest("hex"),
    ...(id === "home"
      ? { groups: [group], suffixes: ["example.com"], force: true, switchover: true }
      : { groups: ["*"], suffixes: [hostname] }),
  }));

  const tunnelPath = `/client/v4/accounts/${account}/cfd_tunnel`;
  const dnsPath = "/client/v4/zones/zone-id/dns_records";
  const tunnels = new Map();
  const dnsWrites = [];
  const endpointProbes = [];
  let record;
  let serving = "home";
  const ok = (result) => Response.json({ success: true, result });
  async function outboundService(request) {
    const url = new URL(request.url);
    const { method, headers } = request;
    if (url.href === `https://${hostname}/.well-known/cfzt-site`) {
      assert.equal(method, "GET");
      assert.equal(headers.get("Authorization"), null);
      assert.equal(headers.get("CF-Access-Client-Id"), access.clientId);
      assert.equal(headers.get("CF-Access-Client-Secret"), access.clientSecret);
      const nonce = headers.get("X-Cfzt-Nonce");
      assert.match(nonce, /^[0-9a-f-]{36}$/);
      endpointProbes.push({ serving, nonce });
      return new Response(null, { headers: { "X-Cfzt-Site": serving, "X-Cfzt-Nonce": nonce } });
    }
    assert.equal(url.origin, "https://api.cloudflare.com");
    assert.equal(headers.get("Authorization"), `Bearer ${managementToken}`);
    assert.equal(headers.get("CF-Access-Client-Secret"), null);
    if (url.pathname === "/client/v4/zones" && method === "GET") {
      assert.equal(url.searchParams.get("account.id"), account);
      return ok([{ id: "zone-id", name: "example.com", type: "full", status: "active", account: { id: account } }]);
    }
    if (url.pathname === tunnelPath && method === "POST") {
      const item = { ...await request.json(), id: `tunnel-${tunnels.size + 1}` };
      tunnels.set(item.id, item);
      return ok(item);
    }
    if (url.pathname === tunnelPath && method === "GET") {
      return ok([...tunnels.values()].filter((item) => item.name === url.searchParams.get("name")));
    }
    if (url.pathname.startsWith(`${tunnelPath}/`)) {
      const item = tunnels.get(url.pathname.split("/").at(-1));
      assert.ok(item);
      if (method === "PATCH") Object.assign(item, await request.json());
      else assert.equal(method, "GET");
      return ok(item);
    }
    if (url.pathname === dnsPath && method === "GET") {
      if (url.searchParams.get("type") === "NS") return ok([]);
      assert.equal(url.searchParams.get("name.exact"), hostname);
      assert.equal(url.searchParams.get("type"), "CNAME");
      return ok(record ? [record] : []);
    }
    if (url.pathname === `${dnsPath}/record-id` && method === "GET") return ok(record);
    if ((url.pathname === dnsPath && method === "POST") || (url.pathname === `${dnsPath}/record-id` && method === "PUT")) {
      record = { ...await request.json(), id: "record-id" };
      dnsWrites.push({ method, id: record.id, content: record.content });
      return ok(record);
    }
    throw new Error(`Unexpected outbound request ${method} ${url}`);
  }

  const options = convertV4MiniflareOptions({
    cf: false, resourcePersistencePath: storageDir,
    workers: [{
      name: "cfzt-coordinator", modulesRoot: src, modules,
      compatibilityDate: "2026-10-01", compatibilityFlags: ["fetch_redirect_error"],
      durableObjects: { COORDINATOR: { className: "AccountCoordinator", useSQLite: true } },
      bindings: {
        ACCOUNT_ID: account, CF_API_TOKEN: managementToken, SITES_JSON: JSON.stringify(sites),
        SWITCHOVER_ACCESS_JSON: JSON.stringify({ [hostname]: access }),
      },
      outboundService,
    }],
  });
  worker = new Miniflare(options);

  async function execute(site, Op, Scope, fields = {}, status = 200) {
    const response = await worker.dispatchFetch("https://coordinator.test/v1/execute", {
      method: "POST", headers: { Authorization: `Bearer ${token(site)}`, "Content-Type": "application/json" },
      body: JSON.stringify({ AccountID: account, SiteID: site, Op, Scope, ...fields }),
    });
    const payload = await response.json();
    assert.equal(response.status, status, `${Op} at ${site} returned ${JSON.stringify(payload)}`);
    return status === 200 ? payload.Result : payload.Code;
  }

  async function create(site) {
    const { ID } = await execute(site, "Tunnels.Create", { Kind: "Tunnel", UID: `${site}-tunnel-uid` }, {
      Input: { Name: `${site}-tunnel`, ConfigSrc: "cloudflare" },
    });
    return { Kind: "Exposure", UID: `${site}-exposure`, TunnelID: ID, Hostname: hostname, Group: group, ConfigurationFingerprint: fingerprint };
  }
  const home = await create("home");
  const backup = await create("backup");
  assert.equal(await execute("backup", "Failover.Inspect", { ...backup, Group: "*" }, {}, 400), "Invalid");
  assert.equal(await execute("backup", "Failover.Inspect", { ...backup, Hostname: "other.example.com" }, {}, 403), "Forbidden");
  const decide = (site, scope, input = {}) => execute(site, "Failover.DecideV3", scope, { Input: {
    Policy: "HealthAware", LeaseSeconds: 60, RequireMatch: true, ConfigurationFingerprint: fingerprint,
    HealthState: "Healthy", HealthExpiresAtMillis: Date.now() + 60_000, EvidenceExpiresAtMillis: Date.now() + 60_000,
    Priority: site === "home" ? 100 : 0, CooldownSeconds: 90, ...input,
  } });
  const confirm = (site, scope) => execute(site, "Failover.Confirm", scope, { Input: { ConfigurationFingerprint: fingerprint } });
  const dnsInput = (scope) => ({
    ZoneID: "zone-id", Name: hostname, Type: "CNAME", Content: `${scope.TunnelID}.cfargotunnel.com`,
    Proxied: true, Comment: `managed-by=cfzt-operator source-uid=${group}`,
  });

  const source = await decide("home", home, { ForceToken: "bootstrap" });
  assert.equal(source.Action, "Acquire");
  home.Generation = source.Generation;
  const dns = await execute("home", "DNSRecords.Create", home, { Input: dnsInput(home) });
  await confirm("home", home);
  assert.equal((await decide("backup", backup)).Action, "Wait");

  const request = { RequestID: "planned-request-uid", TargetSite: "backup", DeadlineMillis: Date.now() + 60_000 };
  const switchover = (Action) => execute("home", "Failover.Switchover", home, { Input: { ...request, Action } });
  const started = await switchover("Start");
  assert.equal(started.Phase, "AwaitingTarget");
  assert.deepEqual(await switchover("Start"), started);
  assert.deepEqual(endpointProbes.map(({ serving }) => serving), ["home"]);

  const target = await decide("backup", backup);
  assert.equal(target.Action, "Acquire");
  assert.equal(target.Generation, source.Generation + 1);
  assert.equal(target.CutoverPending, true);
  backup.Generation = target.Generation;
  assert.equal((await switchover("Poll")).Phase, "Verifying");
  assert.equal(await execute("home", "DNSRecords.Update", home, { ID: dns.ID, Input: dnsInput(home) }, 409), "Conflict");
  await execute("backup", "DNSRecords.Update", backup, { ID: dns.ID, Input: dnsInput(backup) });
  await confirm("backup", backup);

  const pending = await switchover("Poll");
  assert.equal(pending.Phase, "Verifying");
  assert.equal(pending.Reason, "TargetVerificationPending");
  serving = "backup";
  const verified = await switchover("Poll");
  assert.deepEqual(verified, { Phase: "Succeeded", Reason: "SwitchoverVerified", TargetTunnelID: backup.TunnelID, TargetGeneration: target.Generation });
  assert.deepEqual(endpointProbes.map(({ serving }) => serving), ["home", "home", "backup"]);
  assert.equal(new Set(endpointProbes.map(({ nonce }) => nonce)).size, endpointProbes.length);
  assert.deepEqual(dnsWrites, [
    { method: "POST", id: dns.ID, content: dnsInput(home).Content },
    { method: "PUT", id: dns.ID, content: dnsInput(backup).Content },
  ]);

  await worker.dispose();
  worker = new Miniflare(options);
  assert.deepEqual(await switchover("Start"), verified);
  assert.deepEqual(await switchover("Poll"), verified);
  assert.equal(endpointProbes.length, 3);
  assert.equal((await decide("home", home)).Owner, "backup");
});
