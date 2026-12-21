import assert from "node:assert/strict";
import test from "node:test";
import { accessChallengesReady as checkAccess } from "../src/access-propagation.js";

const hostname = "portal.apps.example.com";
const env = { ACCOUNT_ID: "test-account", CF_API_TOKEN: "management-token" };
const rootAud = "1".repeat(64);
const adminAud = "2".repeat(64);
const allow = { id: "allow-policy", decision: "allow" };
const deny = { id: "deny-policy", decision: "deny" };
const bypass = { id: "bypass-policy", decision: "bypass" };
const serviceAuth = { id: "service-policy", decision: "non_identity" };
const app = (aud, policies, ...paths) => ({ aud, policies, domains: paths.map((path) => hostname + path) });
const accessChallengesReady = (env, hostname, apps) => checkAccess(env, hostname, apps, async () => true);

function login(aud, path = "/") {
  const url = new URL(`https://test-team.cloudflareaccess.com/cdn-cgi/access/login/${hostname}`);
  url.search = new URLSearchParams({ kid: aud, meta: "example", redirect_url: path });
  return url;
}

test("challenges each concrete path with its own effective application audience", async (t) => {
  const apps = [
    app(rootAud, [allow], "", "/alerts"),
    app(adminAud, [deny, allow], "/admin"),
    app(undefined, [bypass], "/admin/health"),
  ];
  const fetch = t.mock.method(globalThis, "fetch", async (url) => {
    return Response.redirect(login(url.pathname === "/admin" ? adminAud : rootAud, url.pathname), 302);
  });
  assert.equal(await accessChallengesReady(env, hostname, apps), true);
  assert.deepEqual(fetch.mock.calls.map(({ arguments: [url] }) => url.pathname), ["/", "/alerts", "/admin"]);
  for (const { arguments: [url, options] } of fetch.mock.calls) {
    assert.equal(url.origin, `https://${hostname}`);
    assert.match(url.search, /^\?cfzt-probe=[a-f0-9-]{36}$/);
    assert.equal(options.method, "GET");
    assert.equal(options.redirect, "manual");
    assert.equal(options.cache, "no-store");
    assert.equal(options.credentials, "omit");
    assert.deepEqual([...new Headers(options.headers).keys()], []);
    assert.ok(options.signal instanceof AbortSignal);
  }
});

test("rejects generic responses and redirects that do not prove the expected app", async (t) => {
  let respond;
  const fetch = t.mock.method(globalThis, "fetch", async (url) => url.pathname === "/"
    ? Response.redirect(login(rootAud), 302)
    : respond());
  const expected = login(adminAud, "/admin").href;
  const failures = {
    "unprotected origin": () => new Response(null, { status: 200 }),
    "generic forbidden": () => new Response(null, { status: 403 }),
    "disconnected tunnel": () => new Response(null, { status: 530 }),
    "wrong status": () => Response.redirect(expected, 307),
    "missing location": () => new Response(null, { status: 302 }),
    "followed redirect": () => Object.defineProperty(Response.redirect(expected, 302), "redirected", { value: true }),
    "different application": () => Response.redirect(login(rootAud, "/admin"), 302),
    "different issuer": () => Response.redirect(expected.replace("test-team.cloudflareaccess.com", "login.example.com"), 302),
    "lookalike issuer": () => Response.redirect(expected.replace(".com/", ".com.example.com/"), 302),
    "wrong login route": () => Response.redirect(expected.replace("/login/", "/logout/"), 302),
    "wrong target host": () => Response.redirect(expected.replace(hostname, "elsewhere.example.com"), 302),
    "duplicate audience": () => Response.redirect(`${expected}&kid=${adminAud}`, 302),
    "audience outside kid": () => Response.redirect(expected.replace("kid=", "other="), 302),
    "transport failure": () => { throw new Error("upstream details"); },
  };
  const apps = [app(rootAud, [allow], ""), app(adminAud, [allow], "/admin")];
  for (const [name, response] of Object.entries(failures)) {
    respond = response;
    assert.equal(await accessChallengesReady(env, hostname, apps), false, name);
  }
  assert.equal(fetch.mock.callCount(), Object.keys(failures).length * 2);
});

test("proves bare-host and explicit root applications at separate URLs", async (t) => {
  let bareChallenge = rootAud;
  const fetch = t.mock.method(globalThis, "fetch", async (url) => {
    return Response.redirect(login(url.pathname === "/" ? adminAud : bareChallenge, url.pathname), 302);
  });
  const apps = [app(adminAud, [allow], "/"), app(rootAud, [allow], "")];
  assert.equal(await accessChallengesReady(env, hostname, apps), true);
  const [bare, explicitRoot] = fetch.mock.calls.map(({ arguments: [url] }) => url.pathname);
  assert.match(bare, /^\/cfzt-access-[a-f0-9-]{36}$/);
  assert.equal(explicitRoot, "/");
  bareChallenge = adminAud;
  assert.equal(await accessChallengesReady(env, hostname, apps), false);
});

test("uses the propagation floor for explicitly exempt policies or wildcard paths", async (t) => {
  const fetch = t.mock.method(globalThis, "fetch", async () => new Response(null, { status: 530 }));
  for (const policies of [[deny], [bypass], [serviceAuth], [allow, bypass], [allow, serviceAuth]]) {
    assert.equal(await accessChallengesReady(env, hostname, [app(undefined, policies, "")]), true);
  }
  assert.equal(await accessChallengesReady(env, hostname, [app(undefined, [allow], "/things-*/admin")]), true);
  assert.equal(await accessChallengesReady(env, hostname, [app(rootAud, [allow], "", "/things-*/admin")]), false);
  assert.equal(await accessChallengesReady(env, hostname, [app(rootAud, [allow], "/*")]), false);
  assert.deepEqual(fetch.mock.calls.map(({ arguments: [url] }) => url.pathname), ["/", "/"]);
  assert.notEqual(fetch.mock.calls[0].arguments[0].search, fetch.mock.calls[1].arguments[0].search);
});

test("requires current hostname authority exactly when HTTPS probes are needed", async (t) => {
  const fetch = t.mock.method(globalThis, "fetch", async () => Response.redirect(login(rootAud), 302));
  const authorize = t.mock.fn(async () => false);
  assert.equal(await checkAccess(env, hostname, [app(rootAud, [allow], "")]), false);
  assert.equal(await checkAccess(env, hostname, [app(rootAud, [allow], "")], authorize), false);
  assert.equal(await checkAccess(env, hostname, [app(rootAud, [bypass], "")], authorize), true);
  assert.equal(authorize.mock.callCount(), 1);
  assert.equal(fetch.mock.callCount(), 0);
});

test("reads missing decisions by policy ID and never treats unresolved policy data as exempt", async (t) => {
  let policy = allow;
  const fetch = t.mock.method(globalThis, "fetch", async (url) => url.hostname === "api.cloudflare.com"
    ? Response.json({ success: true, result: policy })
    : Response.redirect(login(rootAud, url.pathname), 302));
  const unexpanded = app(rootAud, [{ id: allow.id }], "", "/admin");
  assert.equal(await accessChallengesReady(env, hostname, [unexpanded]), true);
  const [lookup, ...probes] = fetch.mock.calls;
  assert.equal(lookup.arguments[0].href, `https://api.cloudflare.com/client/v4/accounts/${env.ACCOUNT_ID}/access/policies/${allow.id}`);
  assert.equal(lookup.arguments[1].method, "GET");
  assert.equal(lookup.arguments[1].headers.Authorization, `Bearer ${env.CF_API_TOKEN}`);
  assert.ok(probes.every(({ arguments: [, options] }) => options.headers === undefined));

  for (const malformed of [null, { id: "different-policy", decision: "bypass" }, { id: allow.id }]) {
    policy = malformed;
    assert.equal(await accessChallengesReady(env, hostname, [unexpanded]), false);
  }
  for (const policies of [[], [null], [{ ...allow, decision: null }], [bypass, { ...allow, decision: "unexpected" }]]) {
    assert.equal(await accessChallengesReady(env, hostname, [app(rootAud, policies, "")]), false);
  }
  assert.equal(fetch.mock.callCount(), 6);
});

test("fails closed for invalid targets, missing proof metadata and exhausted deadlines", async (t) => {
  const fetch = t.mock.method(globalThis, "fetch", async () => Response.redirect(login(rootAud), 302));
  const apps = [app(rootAud, [allow], "")];
  for (const host of ["*.apps.example.com", "127.0.0.1", "127.1", "0x7f.0x01", `${hostname}/admin`]) {
    assert.equal(await accessChallengesReady(env, host, apps), false);
  }
  for (const domain of ["foreign.example", `${hostname}\\@foreign.example`, `${hostname}/admin/%2e%2e`]) {
    assert.equal(await accessChallengesReady(env, hostname, [{ ...apps[0], domains: [domain] }]), false);
  }
  assert.equal(await accessChallengesReady(env, hostname, [app(undefined, [allow], "")]), false);
  assert.equal(await accessChallengesReady({ ...env, cfDeadline: Date.now() }, hostname, apps), false);
  assert.equal(await accessChallengesReady({ ...env, cfPublicationDeadline: Date.now() }, hostname, apps), false);
  assert.equal(fetch.mock.callCount(), 0);
});
