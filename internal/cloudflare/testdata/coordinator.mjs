import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { createInterface } from "node:readline/promises";
import worker, { AccountCoordinator } from "../../../coordinator/src/index.js";

const accountID = "fixture-account";
const group = "fixture-group";
const hostname = "app.example.com";
const keyForSite = (site) => site.repeat(Math.ceil(43 / site.length)).slice(0, 43);
const accountPath = "/client/v4/accounts/" + accountID;
const dnsPath = "/client/v4/zones/fixture-zone/dns_records";
const tunnels = new Map(["home", "peer"].map((site) => [
  site + "-tunnel",
  { id: site + "-tunnel", name: site, config_src: "cloudflare", account_tag: accountID },
]));
let record;

const data = new Map(["home", "peer"].map((site) => [
  "tunnel:" + site + "-tunnel",
  { site, uid: site + "-tunnel-uid", name: site },
]));
const storage = {
  async get(key) {
    return structuredClone(data.get(key));
  },
  async put(key, value) {
    const entries = typeof key === "string" ? [[key, value]] : Object.entries(key);
    for (const [key, value] of entries) data.set(key, structuredClone(value));
  },
  async delete(keys) {
    for (const key of Array.isArray(keys) ? keys : [keys]) data.delete(key);
  },
  async list({ prefix }) {
    return new Map([...data.entries()].filter(([key]) => key.startsWith(prefix)));
  },
};

const env = {
  ACCOUNT_ID: accountID,
  CF_API_TOKEN: "upstream-fixture",
  SITES_JSON: JSON.stringify(["home", "peer"].map((site) => ({
    id: site,
    groups: [group],
    suffixes: ["example.com"],
    tokenSHA256: createHash("sha256").update(keyForSite(site)).digest("hex"),
    force: true,
  }))),
};
const coordinator = new AccountCoordinator({ storage }, env);
env.COORDINATOR = {
  idFromName(account) {
    assert.equal(account, accountID);
    return account;
  },
  get(id) {
    assert.equal(id, accountID);
    return { fetch: (href, init) => coordinator.fetch(new Request(href, init)) };
  },
};

const ok = (result) => Response.json({ success: true, result });
globalThis.fetch = async (url, options) => {
  assert.equal(url.origin, "https://api.cloudflare.com");
  assert.equal(options.headers.Authorization, "Bearer upstream-fixture");
  const { method, body } = options;
  const { pathname, searchParams } = url;
  if (pathname === "/client/v4/zones" && method === "GET") {
    assert.equal(searchParams.get("account.id"), accountID);
    return ok([{ id: "fixture-zone", name: "example.com", account: { id: accountID } }]);
  }
  if (pathname.startsWith(accountPath + "/cfd_tunnel/")) {
    const [id, action] = pathname.slice((accountPath + "/cfd_tunnel/").length).split("/");
    assert(tunnels.has(id));
    if (!action && method === "GET") return ok(tunnels.get(id));
    if (action === "token" && method === "GET") return ok("connector-fixture-token");
    if (action === "configurations" && method === "PUT") {
      const document = JSON.parse(body);
      const ingress = document.config.ingress[0].hostname === "verified.example.com" ? [
        { hostname: "verified.example.com", service: "https://service:8443", originRequest: {
          originServerName: "service.internal", caPool: "/etc/cfzt/ca/" + "a".repeat(64) + ".pem",
          httpHostHeader: "origin.internal:8443", http2Origin: true, connectTimeout: 7, tlsTimeout: 3,
        } },
        { hostname: "insecure.example.com", service: "https://[2001:db8::1]:443", originRequest: { noTLSVerify: true } },
      ] : [{ hostname, service: "http://service:8080" }];
      assert.deepEqual(document, { config: { ingress: [...ingress, { service: "http_status:404" }] } });
      return ok({});
    }
  }
  if (pathname === dnsPath) {
    if (method === "GET") {
      assert.equal(searchParams.get("name.exact"), hostname);
      assert.equal(searchParams.get("type"), "CNAME");
      return ok(record ? [record] : []);
    }
    if (method === "POST") {
      assert.equal(record, undefined);
      record = { id: "fixture-record", ...JSON.parse(body) };
      return ok(record);
    }
  }
  if (pathname === dnsPath + "/fixture-record" && record) {
    if (method === "GET") return ok(record);
    if (method === "PUT") {
      record = { ...record, ...JSON.parse(body) };
      return ok(record);
    }
    if (method === "DELETE") {
      record = undefined;
      return ok(null);
    }
  }
  throw new Error("unexpected fixture Cloudflare request");
};

for await (const line of createInterface({ input: process.stdin })) {
  const { url, method, authorization, contentType, body, nowMillis } = JSON.parse(line);
  if (nowMillis !== undefined) Date.now = () => Number(nowMillis);
  const response = await worker.fetch(new Request(url, {
    method,
    headers: { "Authorization": authorization, "Content-Type": contentType },
    body,
  }), env);
  process.stdout.write(JSON.stringify({ status: response.status, body: await response.text() }) + "\n");
}
