import assert from "node:assert/strict";
import { test } from "node:test";
import { api, list } from "../src/api.js";

const reply = (result, result_info) => Response.json({success: true, result, result_info});

test("API credentials go only to the configured account at the Cloudflare origin", async (t) => {
  const env = {ACCOUNT_ID: "test-account", CF_API_TOKEN: "sensitive"};
  const fetch = t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(url.href, "https://api.cloudflare.com/client/v4/accounts/test-account/cfd_tunnel");
    assert.equal(options.headers.Authorization, "Bearer sensitive");
    assert.equal(options.redirect, "error");
    assert.equal(options.cache, "no-store");
    assert.equal(options.method, "POST");
    assert.deepEqual(JSON.parse(options.body), {name: "example"});
    assert.ok(options.signal instanceof AbortSignal);
    return reply({id: "tunnel-id"});
  });
  await assert.rejects(api(env, "//malicious.test/zones"), {code: "Invalid"});
  await assert.rejects(api(env, "/accounts/other/cfd_tunnel"), {code: "Invalid"});
  await assert.rejects(api(env, "/accounts/test-account/../other/cfd_tunnel"), {code: "Invalid"});
  await assert.rejects(api(env, "/accounts/test-account/%2fother"), {code: "Invalid"});
  assert.deepEqual(await api(env, "/accounts/test-account/cfd_tunnel", "POST", {name: "example"}), {id: "tunnel-id"});
  assert.equal(fetch.mock.callCount(), 1);
});

test("Cloudflare failures use stable codes and writes run once", async (t) => {
  const env = {ACCOUNT_ID: "errors", CF_API_TOKEN: "token"};
  const path = "/accounts/errors/cfd_tunnel";
  const responses = [
    [404, 0, "NotFound"], [400, 81057, "Conflict"], [403, 0, "Forbidden"],
    [422, 0, "Invalid"], [503, 0, "Unavailable"], [429, 0, "RateLimited"],
  ];
  let index = 0;
  const fetch = t.mock.method(globalThis, "fetch", async () => {
    const [status, code] = responses[index++];
    return Response.json({success: false, errors: [{code, message: "upstream secret"}]}, {
      status, headers: {"Retry-After": "600"},
    });
  });
  for (const [, , code] of responses) {
    await assert.rejects(api(env, path, "POST", {}), {code, message: code});
  }
  await assert.rejects(api(env, path, "POST", {}), {code: "RateLimited"});
  await assert.rejects(api({...env, cfDeadline: Date.now() - 1}, path), {code: "Unavailable"});
  assert.equal(fetch.mock.callCount(), responses.length);
});

test("only a structured 409/1099 on route creation proves the request was rejected", async (t) => {
  const env = {ACCOUNT_ID: "route-errors", CF_API_TOKEN: "token"};
  const routes = "/accounts/route-errors/teamnet/routes";
  const overlap = {success: false, errors: [{code: 1099, message: "private details"}]};
  const responses = [[409, overlap], [409, overlap], [409, overlap], [503, overlap], [409, {success: false}]];
  t.mock.method(globalThis, "fetch", async () => {
    const [status, body] = responses.shift();
    return Response.json(body, {status});
  });
  await assert.rejects(api(env, routes, "POST", {}), {code: "Conflict", message: "Conflict", routeCreateRejected: true});
  for (const [path, method, code] of [
    [`${routes}/route-id`, "PATCH", "Conflict"], ["/accounts/route-errors/cfd_tunnel", "POST", "Conflict"],
    [routes, "POST", "Unavailable"], [routes, "POST", "Conflict"],
  ]) {
    await assert.rejects(api(env, path, method, {}), (error) => error.code === code && error.routeCreateRejected === undefined);
  }
});

test("pagination retains filters and follows numbered and cursor pages", async (t) => {
  const env = {ACCOUNT_ID: "pages", CF_API_TOKEN: "token"};
  const path = "/accounts/pages/cfd_tunnel?is_deleted=false";
  let calls = 0;
  const fetch = t.mock.method(globalThis, "fetch", async (url) => {
    assert.equal(url.searchParams.get("is_deleted"), "false");
    switch (++calls) {
      case 1: return reply([{id: 1}], {page: 1, per_page: 1, total_pages: 2});
      case 2:
        assert.equal(url.searchParams.get("page"), "2");
        return reply({items: [{id: 2}]}, {page: 2, per_page: 1, total_pages: 2});
      case 3: return reply([{id: 1}], {cursors: {after: "cursor+with/slash"}});
      case 4:
        assert.equal(url.searchParams.get("cursor"), "cursor+with/slash");
        return reply([{id: 2}], {cursors: {after: ""}});
      default: throw new Error("unexpected fetch");
    }
  });
  assert.deepEqual(await list(env, path), [{id: 1}, {id: 2}]);
  assert.deepEqual(await list(env, path), [{id: 1}, {id: 2}]);
  assert.equal(fetch.mock.callCount(), 4);
});

test("pagination fails closed on empty intermediate pages and repeated cursors", async (t) => {
  const env = {ACCOUNT_ID: "broken-pages", CF_API_TOKEN: "token"};
  const path = "/accounts/broken-pages/cfd_tunnel";
  let calls = 0;
  const fetch = t.mock.method(globalThis, "fetch", async () => ++calls === 1 ?
    reply([], {page: 1, total_pages: 2}) : reply([{}], {cursor: "duplicate"}));
  await assert.rejects(list(env, path), {code: "Unavailable"});
  await assert.rejects(list(env, path), {code: "Unavailable"});
  assert.equal(fetch.mock.callCount(), 3);
});
