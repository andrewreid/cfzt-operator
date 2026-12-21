import assert from "node:assert/strict";
import test from "node:test";
import { verifySite } from "../src/switchover-verification.js";

const hostname = "portal.apps.example.com";
const group = "failover-group";
const site = "site-one";
const tunnel = "site-one-tunnel";
const scope = { Kind: "Exposure", Hostname: hostname, Group: group, UID: "site-one-uid", TunnelID: tunnel };
const dnsRecord = {
  id: "group-record", name: hostname, type: "CNAME", proxied: true,
  content: `${tunnel}.cfargotunnel.com`, comment: `managed-by=cfzt-operator source-uid=${group}`,
};
const nsRecord = { id: "ns-record", name: "apps.example.com", type: "NS", content: "ns.example.net" };
const access = { clientId: "client.access", clientSecret: "service-token-secret" };

function proof(headers, { status = 200, siteID = site, nonce = headers.get("X-Cfzt-Nonce") } = {}) {
  return new Response(null, { status, headers: { "X-Cfzt-Site": siteID, "X-Cfzt-Nonce": nonce } });
}

let sequence = 0;
function fixture(t) {
  const env = { ACCOUNT_ID: `switchover-verification-${++sequence}`, CF_API_TOKEN: "management-token" };
  const zones = [
    { id: "parent-zone", name: "example.com", type: "full", status: "active", account: { id: env.ACCOUNT_ID } },
    { id: "child-zone", name: "apps.example.com", type: "full", status: "active", account: { id: env.ACCOUNT_ID } },
    { id: "foreign-zone", name: hostname, type: "full", status: "active", account: { id: "another-account" } },
  ];
  const state = { zones, nsRecords: [], records: [dnsRecord], respond: proof };
  const requests = [];
  const bindings = new Map();
  const storage = { async get(key) { return bindings.get(key); } };
  t.mock.method(globalThis, "fetch", async (url, options) => {
    const headers = new Headers(options.headers);
    requests.push({ url: url.href, headers, options });
    if (url.origin !== "https://api.cloudflare.com") return state.respond(headers);
    if (url.pathname === "/client/v4/zones") return Response.json({ success: true, result: state.zones });
    if (url.pathname === "/client/v4/zones/child-zone/dns_records" || url.pathname === "/client/v4/zones/parent-zone/dns_records") {
      if (url.searchParams.get("type") === "NS") {
        const result = state.readNSRecords ? state.readNSRecords(url) : { result: state.nsRecords };
        return Response.json({ success: true, ...result });
      }
      const result = state.readRecords ? state.readRecords(url) : { result: state.records };
      return Response.json({ success: true, ...result });
    }
    return Response.json({ success: false }, { status: 404 });
  });
  const call = (binding = scope, siteID = site, tunnelID = tunnel) => verifySite(storage, env, binding, siteID, tunnelID);
  return { env, call, requests, state, bindings };
}

test("a fresh HTTPS challenge uses the exact owned host and its Access service token", async (t) => {
  const { env, call, requests, state } = fixture(t);
  env.SWITCHOVER_ACCESS_JSON = JSON.stringify({ [hostname]: access });
  state.nsRecords = [nsRecord, { ...nsRecord, id: "other-ns-record", name: "other.apps.example.com" }];
  state.records = [{ ...dnsRecord, name: `${hostname.toUpperCase()}.`, content: `${dnsRecord.content.toUpperCase()}.` }];
  assert.equal(await call({ ...scope, Hostname: `${hostname.toUpperCase()}.`, URL: "https://foreign.example/" }), true);
  assert.equal(await call(), true);
  const [zones, nameservers, dns, first, , , , second] = requests;
  assert.equal(zones.url, `https://api.cloudflare.com/client/v4/zones?account.id=${env.ACCOUNT_ID}`);
  assert.equal(nameservers.url, "https://api.cloudflare.com/client/v4/zones/child-zone/dns_records?type=NS");
  assert.equal(dns.url, `https://api.cloudflare.com/client/v4/zones/child-zone/dns_records?name.exact=${hostname}&type=CNAME`);
  for (const management of [zones, nameservers, dns]) {
    assert.equal(management.options.method, "GET");
    assert.equal(management.headers.get("Authorization"), `Bearer ${env.CF_API_TOKEN}`);
    assert.equal(management.headers.has("CF-Access-Client-Secret"), false);
  }
  for (const request of [first, second]) {
    assert.equal(request.url, `https://${hostname}/.well-known/cfzt-site`);
    assert.equal(request.options.method, "GET");
    assert.equal(request.options.redirect, "error");
    assert.equal(request.options.cache, "no-store");
    assert.ok(request.options.signal instanceof AbortSignal);
    assert.deepEqual([...request.headers.keys()], ["cf-access-client-id", "cf-access-client-secret", "x-cfzt-nonce"]);
    assert.equal(request.headers.get("CF-Access-Client-Id"), access.clientId);
    assert.equal(request.headers.get("CF-Access-Client-Secret"), access.clientSecret);
    assert.match(request.headers.get("X-Cfzt-Nonce"), /^[0-9a-f-]{36}$/);
  }
  assert.notEqual(first.headers.get("X-Cfzt-Nonce"), second.headers.get("X-Cfzt-Nonce"));
});

test("credentials for another hostname are never attached", async (t) => {
  const { env, call, requests } = fixture(t);
  env.SWITCHOVER_ACCESS_JSON = JSON.stringify({ "apps.example.com": access, "second.apps.example.com": access });
  assert.equal(await call(), true);
  assert.deepEqual([...requests.at(-1).headers.keys()], ["x-cfzt-nonce"]);
});

test("malformed Access secrets and unsafe hostnames fail closed before networking", async (t) => {
  const { env, call, requests } = fixture(t);
  for (const value of [
    "", "malformed", "null", "[]", {},
    JSON.stringify({ [hostname.toUpperCase()]: access }),
    JSON.stringify({ [`${hostname}.`]: access }),
    JSON.stringify({ "*.apps.example.com": access }),
    JSON.stringify({ [hostname]: { clientId: access.clientId } }),
    JSON.stringify({ [hostname]: { ...access, clientSecret: "" } }),
    JSON.stringify({ [hostname]: { ...access, clientSecret: "secret\n" } }),
    JSON.stringify({ [hostname]: { ...access, Authorization: "fallback" } }),
    JSON.stringify({ [hostname]: access, "other.example.com": { clientId: 5, clientSecret: "secret" } }),
  ]) {
    env.SWITCHOVER_ACCESS_JSON = value;
    assert.equal(await call(), false);
  }
  delete env.SWITCHOVER_ACCESS_JSON;
  for (const Hostname of ["*.apps.example.com", "apps.example.com/path", "apps.example.com@foreign.example", "127.0.0.1", "127.1", "0x7f.0x01", "[::1]"]) {
    assert.equal(await call({ ...scope, Hostname }), false, Hostname);
  }
  assert.equal(await call({ ...scope, Group: "" }), false);
  assert.deepEqual(requests, []);
});

test("public verification requires unique, in-account, active, group-owned tunnel DNS", async (t) => {
  const failures = {
    "no record": (state) => { state.records = []; },
    "unmanaged record": (state) => { state.records = [{ ...dnsRecord, comment: `source-uid=${group}` }]; },
    "foreign owner": (state) => { state.records = [{ ...dnsRecord, comment: "managed-by=cfzt-operator source-uid=foreign-group" }]; },
    "duplicate owners": (state) => { state.records = [{ ...dnsRecord, comment: `${dnsRecord.comment} source-uid=other-group` }]; },
    "contradicting binding": (_, bindings) => { bindings.set(`public-resource:dns:${dnsRecord.id}`, { owner: { hostname, group: "other-group" } }); },
    "unproxied record": (state) => { state.records = [{ ...dnsRecord, proxied: false }]; },
    "other tunnel": (state) => { state.records = [{ ...dnsRecord, content: "other-tunnel.cfargotunnel.com" }]; },
    "unrelated record name": (state) => { state.records = [{ ...dnsRecord, name: `other.${hostname}` }]; },
    "unrelated type": (state) => { state.records = [{ ...dnsRecord, type: "A" }]; },
    "duplicate record": (state) => { state.records = [dnsRecord, { ...dnsRecord, id: "second-record" }]; },
    "invalid duplicate": (state) => { state.records = [dnsRecord, { ...dnsRecord, id: "" }]; },
    "second DNS page": (state) => {
      state.readRecords = (url) => {
        const page = Number(url.searchParams.get("page") ?? 1);
        return { result: [{ ...dnsRecord, id: `record-${page}` }], result_info: { page, total_pages: 2 } };
      };
    },
    "inactive zone": (state) => { state.zones[1].status = "pending"; },
    "paused zone": (state) => { state.zones[1].paused = true; },
    "partial zone": (state) => { state.zones[1].type = "partial"; },
    "duplicate zone": (state) => { state.zones.push({ ...state.zones[1], id: "other-child-zone" }); },
    "foreign zone": (state) => { state.zones = [state.zones[2]]; },
    "exact NS delegation": (state) => { state.nsRecords = [{ ...nsRecord, name: hostname }]; },
    "delegation above the host": (state) => { state.zones.splice(1, 1); state.nsRecords = [nsRecord]; },
    "invalid nameserver": (state) => { state.nsRecords = [{ ...nsRecord, content: "" }]; },
    "unrelated NS owner": (state) => { state.nsRecords = [{ ...nsRecord, name: "unrelated.example.net" }]; },
    "duplicate NS row": (state) => { state.nsRecords = [nsRecord, nsRecord]; },
    "delegation on later NS page": (state) => {
      state.readNSRecords = (url) => {
        const page = Number(url.searchParams.get("page") ?? 1);
        const record = page === 1 ? nsRecord : { ...nsRecord, id: "delegation", name: hostname };
        return { result: [record], result_info: { page, total_pages: 2 } };
      };
    },
  };
  for (const [name, configure] of Object.entries(failures)) {
    await t.test(name, async (t) => {
      const { env, call, requests, state, bindings } = fixture(t);
      env.SWITCHOVER_ACCESS_JSON = JSON.stringify({ [hostname]: access });
      configure(state, bindings);
      assert.equal(await call(), false);
      assert.ok(requests.length > 0);
      assert.ok(requests.every(({ url }) => new URL(url).origin === "https://api.cloudflare.com"));
    });
  }
});

test("verification rejects redirects, generic successes, wrong site, and stale challenges", async (t) => {
  const responses = {
    "redirect": () => Response.redirect("https://login.example.com/", 302),
    "already followed redirect": (headers) => Object.defineProperty(proof(headers), "redirected", { value: true }),
    "generic success": () => new Response(null, { status: 200 }),
    "different status": (headers) => proof(headers, { status: 202 }),
    "different site": (headers) => proof(headers, { siteID: "Site-one" }),
    "ambiguous site": (headers) => proof(headers, { siteID: `${site}, ${site}` }),
    "stale nonce": (headers) => proof(headers, { nonce: "old-challenge" }),
    "fetch failure": () => { throw new Error("upstream details"); },
  };
  for (const [name, respond] of Object.entries(responses)) {
    await t.test(name, async (t) => {
      const { call, requests, state } = fixture(t);
      state.respond = respond;
      assert.equal(await call(), false);
      assert.equal(requests.length, 4);
    });
  }
});

test("the public probe honors the remaining request budget and a three-second maximum", async (t) => {
  const { env, call, requests, state } = fixture(t);
  let now = Date.now();
  t.mock.method(Date, "now", () => now);
  const signalTimeout = AbortSignal.timeout;
  const timeouts = [];
  t.mock.method(AbortSignal, "timeout", (duration) => {
    const signal = signalTimeout(duration);
    timeouts.push({ signal, duration });
    return signal;
  });
  assert.equal(await call(), true);
  assert.deepEqual(timeouts.at(-1), { signal: requests.at(-1).options.signal, duration: 3000 });
  env.cfDeadline = now + 100;
  state.respond = (headers) => {
    now = env.cfDeadline;
    return proof(headers);
  };
  assert.equal(await call(), false);
  assert.deepEqual(timeouts.at(-1), { signal: requests.at(-1).options.signal, duration: 100 });
  const calls = requests.length;
  assert.equal(await call(), false);
  assert.equal(requests.length, calls);
  now += 1000;
  env.cfDeadline = now + 100;
  state.readRecords = () => {
    now = env.cfDeadline;
    return { result: state.records };
  };
  assert.equal(await call(), false);
  assert.equal(requests.length, calls + 3);
});
