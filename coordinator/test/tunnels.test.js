import assert from "node:assert/strict";
import { test } from "node:test";
import { routeAccessKey, routeBypassKey, routeBypassStateKey } from "../src/route-access.js";
import { requireTunnel, tunnels } from "../src/tunnels.js";

const home = {id: "home", suffixes: ["example.com"]};
const remote = {id: "remote", suffixes: ["remote.example.com"]};
const ok = (result) => Response.json({success: true, result});
const missing = () => Response.json({success: false}, {status: 404});
const tunnelRecord = (id, name) => ({id, name, remote_config: true, tun_type: "cfd_tunnel", deleted_at: null});

function storage() {
  const data = new Map();
  return {
    data,
    async get(key) { return data.get(key); },
    async put(key, value) {
      for (const [name, contents] of Object.entries(typeof key === "string" ? {[key]: value} : key)) data.set(name, contents);
    },
    async delete(key) { data.delete(key); },
    async list({prefix}) { return new Map([...data].filter(([key]) => key.startsWith(prefix))); },
  };
}

function run(db, env, Op, fields = {}, site = home, uid = "owner") {
  return tunnels(db, env, {Op, Scope: {UID: uid, TunnelID: fields.tunnelID}, ...fields}, site);
}

test("an ambiguous POST recovers its staging tunnel without adopting a foreign name", async (t) => {
  const env = {ACCOUNT_ID: "create", CF_API_TOKEN: "secret"};
  const db = storage();
  const records = new Map([["foreign", tunnelRecord("foreign", "occupied")]]);
  const posts = [];
  let patches = 0;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    const name = url.searchParams.get("name");
    const id = url.pathname.split("/").at(-1);
    if (url.pathname.endsWith("/teamnet/routes")) return ok([]);
    if (options.method === "DELETE") {
      records.delete(id);
      return ok({});
    }
    if (options.method === "POST") {
      const body = JSON.parse(options.body);
      posts.push(body);
      records.set("new-id", tunnelRecord("new-id", body.name));
      throw new Error("response lost after create");
    }
    if (options.method === "PATCH") {
      if (++patches === 1) throw new Error("rename never reached Cloudflare");
      const item = records.get(id);
      item.name = JSON.parse(options.body).name;
      throw new Error("response lost after rename");
    }
    if (id === "cfd_tunnel") return ok([...records.values()].filter((item) => !name || item.name === name));
    return ok(records.get(id));
  });
  const create = (Name, site = home) => run(db, env, "Tunnels.Create", {Input: {Name, ConfigSrc: "cloudflare"}}, site);
  await assert.rejects(create("occupied"), {code: "Conflict"});
  assert.equal(posts.length, 0);
  await assert.rejects(create("wanted"), {code: "Unavailable"});
  assert.match(posts[0].name, /^cfzt-pending-[0-9a-f-]+$/);
  await assert.rejects(create("wanted"), {code: "Unavailable"});
  await assert.rejects(requireTunnel(db, env, "new-id", home), {code: "Conflict"});
  await assert.rejects(create("wanted"), {code: "Unavailable"});
  assert.deepEqual(await create("wanted"), {ID: "new-id", Name: "wanted"});
  assert.deepEqual(await requireTunnel(db, env, "new-id", home), {ID: "new-id", Name: "wanted"});
  await assert.rejects(create("wanted", remote), {code: "Conflict"});
  assert.equal(posts.length, 1);
  assert.deepEqual([...db.data], [
    ["tunnel:new-id", {site: "home", uid: "owner", name: "wanted"}], ["tunnel-owner:home:owner:new-id", "new-id"],
  ]);
  assert.equal(await run(db, env, "Tunnels.CleanupPending"), null);
  assert.equal(records.has("new-id"), false);
  assert.equal(records.has("foreign"), true);
});

test("only the exact explicit import can bind a legacy tunnel and recover an ambiguous rename", async (t) => {
  const env = {ACCOUNT_ID: "import", CF_API_TOKEN: "secret"};
  const db = storage();
  const item = tunnelRecord("existing", "legacy");
  const fetch = t.mock.method(globalThis, "fetch", async (url, options) => {
    if (url.pathname.endsWith("/cfd_tunnel")) return ok(item.name === url.searchParams.get("name") ? [item] : []);
    if (options.method === "PATCH") {
      item.name = JSON.parse(options.body).name;
      throw new Error("response lost after rename");
    }
    if (url.pathname.endsWith("/existing/token")) return ok("tunnel-token-value");
    if (url.pathname.endsWith("/existing")) return ok(item);
    return missing();
  });
  const get = (site, uid) => run(db, env, "Tunnels.Get", {ID: "existing"}, site, uid);
  await assert.rejects(get(home, "owner"), {code: "Conflict"});
  env.TUNNEL_MIGRATIONS_JSON = JSON.stringify([{id: "existing", site: "home", uid: "owner", name: "wrong-name"}]);
  await assert.rejects(get(home, "owner"), {code: "Conflict"});
  env.TUNNEL_MIGRATIONS_JSON = JSON.stringify([{id: "existing", site: "home", uid: "owner", name: "legacy"}]);
  await assert.rejects(get(remote, "owner"), {code: "Conflict"});
  await assert.rejects(get(home, "other-uid"), {code: "Conflict"});
  await assert.rejects(run(db, env, "Tunnels.Token", {ID: "existing"}), {code: "Conflict"});
  assert.equal(fetch.mock.callCount(), 1);
  assert.deepEqual(await get(home, "owner"), {ID: "existing", Name: "legacy"});
  delete env.TUNNEL_MIGRATIONS_JSON;
  await assert.rejects(run(db, env, "Tunnels.Rename", {ID: "existing", Input: {Name: "desired"}}), {code: "Unavailable"});
  assert.deepEqual(await get(home, "owner"), {ID: "existing", Name: "desired"});
  assert.equal(await run(db, env, "Tunnels.Token", {ID: "existing"}), "tunnel-token-value");
  assert.deepEqual([...db.data], [
    ["tunnel:existing", {site: "home", uid: "owner", name: "desired"}], ["tunnel-owner:home:owner:existing", "existing"],
  ]);
});

test("tunnel ingress writes match site and UID and use the complete authorized document", async (t) => {
  const env = {ACCOUNT_ID: "config", CF_API_TOKEN: "secret"};
  const db = storage();
  await db.put("tunnel:owned-id", {site: "home", uid: "owner", name: "my-tunnel"});
  const fetch = t.mock.method(globalThis, "fetch", async (url, options) => {
    if (options.method === "GET") return ok(tunnelRecord("owned-id", "my-tunnel"));
    assert.equal(url.pathname, "/client/v4/accounts/config/cfd_tunnel/owned-id/configurations");
    assert.equal(options.method, "PUT");
    assert.deepEqual(JSON.parse(options.body), {config: {ingress: [
      {hostname: "app.example.com", service: "http://service:80"},
      {hostname: "withdrawn.example.com", service: "http_status:503"},
      {service: "http_status:404"},
    ]}});
    return ok({});
  });
  const ingress = (hostname, fallback = "http_status:404") => ({ID: "owned-id", Input: {Ingress: [
    {Hostname: hostname, Service: "http://service:80"},
    {Hostname: "withdrawn.example.com", Service: "http_status:503"},
    {Hostname: "", Service: fallback},
  ]}});
  await assert.rejects(run(db, env, "Configurations.Update", ingress("app.foreign.test")), {code: "Forbidden"});
  await assert.rejects(run(db, env, "Configurations.Update", ingress("app.example.com", "http://service:80")), {code: "Invalid"});
  await assert.rejects(run(db, env, "Configurations.Update", ingress("app.example.com"), home, "other-uid"), {code: "Conflict"});
  await assert.rejects(requireTunnel(db, env, "owned-id", remote), {code: "Conflict"});
  assert.equal(fetch.mock.callCount(), 0);
  assert.equal(await run(db, env, "Configurations.Update", ingress("App.Example.Com")), null);
  assert.equal(fetch.mock.callCount(), 2);
});

test("V3 sends canonical ingress paths and applies verified Access only on the original tunnel", async (t) => {
  const env = {ACCOUNT_ID: "routed-config", CF_API_TOKEN: "secret"};
  const db = storage();
  const hostname = "app.example.com";
  const aud = "a".repeat(64);
  await db.put("tunnel:owned-id", {site: "home", uid: "owner", name: "my-tunnel"});
  await db.put("tunnel:other-id", {site: "home", uid: "owner", name: "my-tunnel"});
  const exact = {Hostname: hostname, Path: String.raw`^/api/v1\.json$`, Service: "http://api:80", AccessAppID: "api-app"};
  const prefix = {Hostname: hostname, Path: String.raw`^/api(?:/[\s\S]*)?$`, Service: "http_status:503"};
  const fallback = {Hostname: hostname, Service: "http_status:404"};
  const last = {Service: "http_status:404"};
  const update = (Ingress, op = "Configurations.UpdateV3", ID = "owned-id") => run(db, env, op, {ID, Input: {Ingress}});
  const fetch = t.mock.method(globalThis, "fetch", async (url, options) => {
    if (options.method === "GET") return ok(tunnelRecord(url.pathname.split("/").at(-1), "my-tunnel"));
    assert.equal(url.pathname, "/client/v4/accounts/routed-config/cfd_tunnel/owned-id/configurations");
    assert.equal(options.method, "PUT");
    assert.deepEqual(JSON.parse(options.body), {config: {ingress: [
      {hostname, path: exact.Path, service: exact.Service, originRequest: {access: {required: true, teamName: "team", audTag: [aud]}}},
      {hostname, path: prefix.Path, service: prefix.Service},
      {hostname, service: fallback.Service},
      {service: last.Service},
    ]}});
    return ok({});
  });
  const paths = [exact, prefix, fallback, last];
  const invalid = [
    [prefix, exact, fallback, last], [prefix, last], [prefix, prefix, fallback, last],
    [{...prefix, Path: String.raw`^/api/.*$`}, fallback, last],
    [{...prefix, Path: String.raw`^/a\.\./\.\.$`}, fallback, last],
    [{...exact, AccessAppID: "app\n"}, fallback, last],
    [{...prefix, AccessAppID: "api-app"}, fallback, last],
    [{...prefix, Hostname: "*.example.com"}, {...fallback, Hostname: "*.example.com"}, last],
    [...Array.from({length: 9}, (_, index) => ({...prefix, Path: `^/route${index}$`})), fallback, last],
  ];
  for (const ingress of invalid) await assert.rejects(update(ingress), {code: "Invalid"});
  for (const op of ["Configurations.Update", "Configurations.UpdateV2"]) {
    await assert.rejects(update(paths, op), {code: "Invalid"});
  }
  assert.equal(fetch.mock.callCount(), 0);
  await assert.rejects(update(paths), {code: "AccessPending"});
  const binding = "route-access:owned-id:app.example.com:api-app";
  await db.put(binding, {aud, teamName: "team", domains: [`${hostname}/api2`]});
  await assert.rejects(update(paths), {code: "AccessPending"});
  await db.put(binding, {aud, teamName: "team", domains: [`${hostname}/api`]});
  await assert.rejects(update(paths, "Configurations.UpdateV3", "other-id"), {code: "AccessPending"});
  assert.equal(await update(paths), null);
  assert.equal(fetch.mock.calls.filter(({arguments: [, options]}) => options.method === "PUT").length, 1);
});

test("V3 omits connector JWT enforcement only for an explicitly marked app with a matching Bypass proof", async (t) => {
  const env = {ACCOUNT_ID: "bypass-ingress", CF_API_TOKEN: "secret"};
  const db = storage();
  const hostname = "app.example.com";
  const aud = "b".repeat(64);
  await db.put("tunnel:owned-id", {site: "home", uid: "owner", name: "my-tunnel"});
  await db.put("tunnel:other-id", {site: "home", uid: "owner", name: "my-tunnel"});
  const bypass = {Hostname: hostname, Path: String.raw`^/au(?:/[\s\S]*)?$`, Service: "https://regional:443",
    AccessAppID: "au-app", AccessBypass: true, OriginRequest: {OriginServerName: "regional.example.com"}};
  const sibling = {Hostname: hostname, Path: "^/eu$", Service: "http://private:80", AccessAppID: "other-app"};
  const fallback = {Hostname: hostname, Service: "http_status:404"};
  const last = {Service: "http_status:404"};
  const update = (rule, ID = "owned-id", op = "Configurations.UpdateV3") => run(db, env, op,
    {ID, Input: {Ingress: [rule, sibling, fallback, last]}});
  const written = [];
  const fetch = t.mock.method(globalThis, "fetch", async (url, options) => {
    if (options.method === "GET") return ok(tunnelRecord(url.pathname.split("/").at(-1), "my-tunnel"));
    assert.equal(options.method, "PUT");
    written.push(JSON.parse(options.body).config.ingress);
    return ok({});
  });
  const {AccessAppID, ...missingApp} = bypass;
  const {AccessBypass, ...unmarked} = bypass;
  await assert.rejects(update(missingApp), {code: "Invalid"});
  await assert.rejects(update({...bypass, AccessBypass: false}), {code: "Invalid"});
  await assert.rejects(update(bypass, "owned-id", "Configurations.UpdateV2"), {code: "Invalid"});
  assert.equal(fetch.mock.callCount(), 0);
  await db.put(routeAccessKey("owned-id", hostname, "au-app"), {aud, teamName: "team", domains: [`${hostname}/au`]});
  await db.put(routeAccessKey("owned-id", hostname, "other-app"), {aud, teamName: "team", domains: [hostname]});
  const stateKey = routeBypassStateKey(hostname, "au-app");
  const approvalKey = routeBypassKey("owned-id", hostname, "au-app");
  const scope = {domains: [`${hostname}/au`], excludedDomains: [`${hostname}/au/private`]};
  await db.put(stateKey, {...scope, bypass: true, tunnelID: "other-id"});
  await assert.rejects(update(bypass), {code: "AccessPending"});
  assert.equal(await update(unmarked), null);
  await db.put(stateKey, {...scope, epoch: "current"});
  await db.put(approvalKey, "stale");
  await assert.rejects(update(bypass), {code: "AccessPending"});
  assert.equal(await update(unmarked), null);
  await db.put(approvalKey, "current");
  await assert.rejects(update({...bypass, Path: "^/aus$"}), {code: "AccessPending"});
  await assert.rejects(update({...bypass, Path: "^/au/private$"}), {code: "AccessPending"});
  await assert.rejects(update(bypass, "other-id"), {code: "AccessPending"});
  assert.equal(await update(bypass), null);
  const access = {required: true, teamName: "team", audTag: [aud]};
  const forwarded = {hostname, path: bypass.Path, service: bypass.Service, originRequest: {originServerName: "regional.example.com"}};
  const protectedRule = {...forwarded, originRequest: {...forwarded.originRequest, access}};
  const otherRules = [
    {hostname, path: sibling.Path, service: sibling.Service, originRequest: {access}},
    {hostname, service: fallback.Service}, {service: last.Service},
  ];
  assert.deepEqual(written, [[protectedRule, ...otherRules], [protectedRule, ...otherRules], [forwarded, ...otherRules]]);
});

test("tunnel ingress validates the entire document before reading or mutating upstream state", async (t) => {
  const env = {ACCOUNT_ID: "config", CF_API_TOKEN: "secret"};
  const db = storage();
  const get = t.mock.method(db, "get");
  const fetch = t.mock.method(globalThis, "fetch");
  const valid = {Hostname: "app.example.com", Service: "https://service:8443"};
  const catchAll = {Service: "http_status:404"};
  const update = (rules, op = "Configurations.UpdateV2") => run(db, env, op, {ID: "owned-id", Input: {Ingress: rules}});

  for (const service of ["tcp://service:123", "http://service:0", "http://service:65536", "http://service:/",
    "http://user@service", "http://[fe80::1%eth0]", "http://2001:db8::1", "https://service/",
    "https://service/path", "https://service?query", "https://service#fragment", "http://service\n", "http://127.1"]) {
    await assert.rejects(update([{...valid, Service: service}, catchAll]), {code: "Invalid"}, service);
  }
  for (const originOptions of [null, [], {Unrecognized: true}, {caPool: "/tmp/ca.pem"}, {CAPool: "/tmp/ca.pem"},
    {CAPool: `/etc/cfzt/ca/${"a".repeat(64)}.pem\n`}, {CAPool: `/etc/cfzt/ca/${"A".repeat(64)}.pem`},
    {CAPool: `/etc/cfzt/ca/${"a".repeat(64)}.pem`, NoTLSVerify: true}, {NoTLSVerify: "true"},
    {OriginServerName: "*.internal.example"}, {OriginServerName: "192.0.2.1"}, {OriginServerName: "origin.test:443"},
    {HTTPHostHeader: "host\r\nX-Injected: yes"}, {HTTPHostHeader: "host%0A"}, {HTTPHostHeader: "host:0"},
    {ConnectTimeout: 0}, {ConnectTimeout: 1.5}, {ConnectTimeout: 3601}, {TLSTimeout: "10"}]) {
    await assert.rejects(update([{...valid, OriginRequest: originOptions}, catchAll]), {code: "Invalid"}, JSON.stringify(originOptions));
  }
  for (const options of [{OriginServerName: "origin.test"}, {NoTLSVerify: true}, {HTTP2Origin: false}, {TLSTimeout: 5}]) {
    await assert.rejects(update([{...valid, Service: "http://service:80", OriginRequest: options}, catchAll]), {code: "Invalid"});
  }
  await assert.rejects(update([{...valid, Hostname: "B.App.Example.Com."}, {...valid, Hostname: "b.app.example.com"}, catchAll]), {code: "Invalid"});
  await assert.rejects(update([{...valid, Hostname: "app.example.com\n"}, catchAll]), {code: "Invalid"});
  await assert.rejects(update([{...valid, Hostname: "app.notexample.com"}, catchAll]), {code: "Forbidden"});
  await assert.rejects(update([valid, {...catchAll, OriginRequest: {}}]), {code: "Invalid"});
  await assert.rejects(update([catchAll, valid]), {code: "Invalid"});
  await assert.rejects(update([{...valid, Service: "http_status:503", OriginRequest: {}}, catchAll]), {code: "Invalid"});
  await assert.rejects(update([{...valid, OriginRequest: {HTTP2Origin: true}}, catchAll], "Configurations.Update"), {code: "Invalid"});
  assert.equal(get.mock.callCount(), 0);
  assert.equal(fetch.mock.callCount(), 0);
});

test("private routes are fenced by tunnel site, route UID and live ownership markers", async (t) => {
  const env = {ACCOUNT_ID: "routes", CF_API_TOKEN: "secret"};
  const db = storage();
  await db.put({
    "tunnel:old": {site: "home", uid: "tunnel-owner-1", name: "old"},
    "tunnel:new": {site: "home", uid: "tunnel-owner-2", name: "new"},
    "tunnel:other": {site: "remote", uid: "tunnel-owner-3", name: "other"},
  });
  const comment = "managed-by=cfzt source-uid=owner | private network";
  const route = {id: "route-1", network: "2001:db8::/64", tunnel_id: "old", virtual_network_id: "vnet", comment};
  const foreign = {...route, id: "foreign", tunnel_id: "other", network: "192.168.0.0/24"};
  const records = new Map([[route.id, route], [foreign.id, foreign]]);
  const mutations = [];
  t.mock.method(globalThis, "fetch", async (url, options) => {
    const id = url.pathname.split("/").at(-1);
    if (url.pathname.includes("/cfd_tunnel/")) return ok(tunnelRecord(id, id));
    if (!url.pathname.includes("/teamnet/routes")) return missing();
    if (options.method === "GET" && id === "routes") {
      assert.equal(url.searchParams.get("is_deleted"), "false");
      assert.equal(url.searchParams.get("tun_types"), "cfd_tunnel");
      const cidr = url.searchParams.get("network_subset");
      if (cidr) assert.equal(cidr, url.searchParams.get("network_superset"));
      return ok([...records.values()]);
    }
    if (options.method === "GET") return records.has(id) ? ok(records.get(id)) : missing();
    mutations.push({method: options.method, id});
    if (options.method === "PATCH") {
      Object.assign(route, JSON.parse(options.body));
      return ok(route);
    }
    if (options.method === "DELETE") {
      records.delete(id);
      return ok({});
    }
    return missing();
  });
  const input = {Network: route.network, TunnelID: "new", VirtualNetworkID: "VNET", Comment: comment};
  await assert.rejects(run(db, env, "TunnelRoutes.Get", {ID: route.id}, remote), {code: "Conflict"});
  await assert.rejects(run(db, env, "TunnelRoutes.Edit", {ID: route.id, Input: {...input, TunnelID: "other"}}), {code: "Conflict"});
  await assert.rejects(run(db, env, "TunnelRoutes.List", {Input: {Network: foreign.network}, tunnelID: "new"}), {code: "Conflict"});
  await assert.rejects(run(db, env, "TunnelRoutes.Delete", {ID: route.id}, home, "other-uid"), {code: "Conflict"});
  assert.equal(mutations.length, 0);
  const edited = await run(db, env, "TunnelRoutes.Edit", {ID: route.id, Input: input, tunnelID: "new"});
  assert.deepEqual(edited, {ID: route.id, TunnelID: "new", Network: route.network, VirtualNetworkID: "vnet", Comment: comment});
  assert.deepEqual(await run(db, env, "TunnelRoutes.Create", {Input: input, tunnelID: "new"}), edited);
  route.comment = "ownership removed";
  await assert.rejects(run(db, env, "TunnelRoutes.Delete", {ID: route.id}), {code: "Conflict"});
  route.comment = comment;
  assert.equal(await run(db, env, "TunnelRoutes.Delete", {ID: route.id}), null);
  assert.deepEqual(mutations, [{method: "PATCH", id: route.id}, {method: "DELETE", id: route.id}]);
});

test("tunnel delete refuses active private routes and recognizes a completed deletion", async (t) => {
  const env = {ACCOUNT_ID: "delete", CF_API_TOKEN: "secret"};
  const db = storage();
  const item = tunnelRecord("old-id", "old-tunnel");
  await db.put("tunnel:old-id", {site: "home", uid: "owner", name: "old-tunnel"});
  let hasRoute = true;
  let deletes = 0;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    if (url.pathname.endsWith("/teamnet/routes")) {
      assert.equal(url.searchParams.get("tunnel_id"), "old-id");
      return ok(hasRoute ? [{id: "route-1", network: "10.0.0.0/8", tunnel_id: "old-id"}] : []);
    }
    if (options.method === "DELETE") {
      deletes++;
      item.deleted_at = "2026-01-01T00:00:00Z";
      throw new Error("response lost after deleting");
    }
    return ok(item);
  });
  const del = () => run(db, env, "Tunnels.Delete", {ID: "old-id"});
  await assert.rejects(del(), {code: "Conflict"});
  assert.equal(deletes, 0);
  hasRoute = false;
  await assert.rejects(del(), {code: "Unavailable"});
  await assert.rejects(del(), {code: "NotFound"});
  await assert.rejects(del(), {code: "NotFound"});
  assert.equal(deletes, 1);
  assert.equal(await db.get("tunnel:old-id"), undefined);
});

test("statusless tunnel cleanup deletes only its proven pending tunnel and respects active groups", async (t) => {
  const env = {ACCOUNT_ID: "tunnel-cleanup", CF_API_TOKEN: "secret"};
  const db = storage();
  let item;
  let visible = false;
  let deletes = 0;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    if (options.method === "POST") {
      item = tunnelRecord("created-id", JSON.parse(options.body).name);
      throw new Error("response lost after creating");
    }
    if (options.method === "DELETE") {
      deletes++;
      item.deleted_at = "2026-01-01T00:00:00Z";
      throw new Error("response lost after deleting");
    }
    if (url.pathname.endsWith("/teamnet/routes")) return ok([]);
    if (url.pathname.endsWith("/created-id")) return ok(item);
    if (url.pathname.endsWith("/cfd_tunnel")) return ok(visible && item?.name === url.searchParams.get("name") ? [item] : []);
    return missing();
  });
  await assert.rejects(run(db, env, "Tunnels.Create", {Input: {Name: "mine", ConfigSrc: "cloudflare"}}), {code: "Unavailable"});
  assert.equal(await run(db, env, "Tunnels.CleanupPending", {}, remote), null);
  await assert.rejects(run(db, env, "Tunnels.CleanupPending"), {code: "Unavailable"});
  visible = true;
  await db.put("group-tunnel:created-id:live", true);
  await assert.rejects(run(db, env, "Tunnels.CleanupPending"), {code: "Conflict"});
  assert.equal(deletes, 0);
  await db.put("group-tunnel:created-id:live", false);
  await assert.rejects(run(db, env, "Tunnels.CleanupPending"), {code: "Unavailable"});
  assert.equal(await run(db, env, "Tunnels.CleanupPending"), null);
  assert.equal(await run(db, env, "Tunnels.CleanupPending"), null);
  assert.equal(deletes, 1);
});

test("statusless route cleanup retries an ambiguous create and checks the live route before deletion", async (t) => {
  const env = {ACCOUNT_ID: "route-cleanup", CF_API_TOKEN: "secret"};
  const db = storage();
  await db.put("tunnel:owned", {site: "home", uid: "tunnel-owner", name: "owned"});
  const Input = {Network: "10.12.0.0/16", TunnelID: "owned", Comment: "managed-by=cfzt source-uid=owner"};
  let route;
  let drift = false;
  let deletes = 0;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    if (url.pathname.includes("/cfd_tunnel")) return ok(tunnelRecord("owned", "owned"));
    if (options.method === "POST") {
      route = {id: "created-route", ...JSON.parse(options.body)};
      throw new Error("response lost after creating");
    }
    if (options.method === "DELETE") {
      deletes++;
      route = undefined;
      throw new Error("response lost after deleting");
    }
    if (url.pathname.endsWith("/teamnet/routes")) return ok(route ? [route] : []);
    if (route) return ok(drift ? {...route, network: "10.13.0.0/16"} : route);
    return missing();
  });
  await assert.rejects(run(db, env, "TunnelRoutes.Create", {Input}), {code: "Unavailable"});
  assert.equal(await run(db, env, "TunnelRoutes.CleanupPending", {}, remote), null);
  drift = true;
  await assert.rejects(run(db, env, "TunnelRoutes.CleanupPending"), {code: "Conflict"});
  assert.equal(deletes, 0);
  drift = false;
  await assert.rejects(run(db, env, "TunnelRoutes.CleanupPending"), {code: "Unavailable"});
  assert.equal(await run(db, env, "TunnelRoutes.CleanupPending"), null);
  assert.equal(await run(db, env, "TunnelRoutes.CleanupPending"), null);
  assert.equal(deletes, 1);
});

test("an overlapping-route rejection settles a fresh intent but preserves an earlier ambiguous attempt", async (t) => {
  const env = {ACCOUNT_ID: "route-overlap", CF_API_TOKEN: "secret"};
  const db = storage();
  await db.put("tunnel:owned", {site: "home", uid: "tunnel-owner", name: "owned"});
  const Input = {Network: "100.64.1.0/24", TunnelID: "owned", Comment: "managed-by=cfzt source-uid=owner"};
  const methods = [];
  let loseResponse = false;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    methods.push(options.method);
    if (url.pathname.includes("/cfd_tunnel")) return ok(tunnelRecord("owned", "owned"));
    if (options.method === "POST") {
      if (loseResponse) throw new Error("route create outcome unknown");
      return Response.json({success: false, errors: [{code: 1099}]}, {status: 409});
    }
    return ok([{id: "foreign", network: "100.64.0.0/12", tunnel_id: "another-tunnel"}]);
  });
  const create = () => run(db, env, "TunnelRoutes.Create", {Input});
  const cleanup = () => run(db, env, "TunnelRoutes.CleanupPending");
  await assert.rejects(create(), {code: "Conflict"});
  assert.equal(await db.get("route-create:home:owner"), undefined);
  await cleanup();
  assert.deepEqual(methods, ["GET", "GET", "POST"]);

  loseResponse = true;
  await assert.rejects(create(), {code: "Unavailable"});
  loseResponse = false;
  await assert.rejects(create(), {code: "Conflict"});
  assert.equal((await db.get("route-create:home:owner")).attempted, true);
  await assert.rejects(cleanup(), {code: "Unavailable"});
  assert.equal(methods.includes("DELETE"), false);
});
