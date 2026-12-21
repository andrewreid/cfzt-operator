import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { request } from "node:https";
import test from "node:test";

test("Wrangler runs the Worker and SQLite Durable Object locally", async (t) => {
  process.env.WRANGLER_SEND_METRICS = "false";
  const { unstable_dev } = await import("wrangler");
  const token = "coordinator_token_for_local_runtime_tests_only";
  const sites = [{
    id: "local-site",
    tokenSHA256: createHash("sha256").update(token).digest("hex"),
    groups: [],
    suffixes: ["example.com"],
  }];
  const worker = await unstable_dev("src/index.js", {
    config: "wrangler.toml",
    local: true,
    localProtocol: "https",
    logLevel: "error",
    persist: false,
    var: ["ACCOUNT_ID:local-account", `SITES_JSON:${JSON.stringify(sites)}`],
    experimental: { disableDevRegistry: true, disableExperimentalWarning: true, forceLocal: true },
  });
  t.after(() => worker.stop());

  const execute = (Op, bearer = token) => new Promise((resolve, reject) => {
    const req = request({
      hostname: "127.0.0.1",
      port: worker.port,
      path: "/v1/execute",
      method: "POST",
      rejectUnauthorized: false, // Wrangler's localhost certificate is self-signed.
      headers: { Authorization: `Bearer ${bearer}`, "Content-Type": "application/json" },
    }, async (response) => {
      try {
        assert.equal(response.headers["cache-control"], "no-store");
        const chunks = [];
        for await (const chunk of response) chunks.push(chunk);
        resolve(JSON.parse(Buffer.concat(chunks).toString("utf8")));
      } catch (error) {
        reject(error);
      }
    });
    req.on("error", reject);
    req.end(JSON.stringify({
      Op,
      AccountID: "local-account",
      SiteID: "local-site",
      Scope: { Kind: "Exposure", UID: "local-uid", Hostname: "app.example.com" },
    }));
  });

  assert.equal((await execute("Failover.Inspect")).Result?.Action, "Wait");
  assert.equal((await execute("Failover.Release")).Result?.Action, "Released");
  assert.deepEqual(await execute("AccessApplications.Delete"), { Code: "Conflict" });
  assert.deepEqual(await execute("Failover.Inspect", "x".repeat(43)), { Code: "Forbidden" });
});
