import { api, list } from "./api.js";
import { Fault } from "./fault.js";
import { authorizesHostname, canonicalHostname, isID, isObject } from "./validation.js";

const stagingName = /^cfzt-pending-[0-9a-f-]{36}$/;
const account = (env) => `/accounts/${env.ACCOUNT_ID}`;
const tunnelPath = (env) => `${account(env)}/cfd_tunnel`;
const routePath = (env) => `${account(env)}/teamnet/routes`;
const tunnelKey = (id) => `tunnel:${id}`;
const deletedKey = (id) => `tunnel-deleted:${id}`;
const pendingKey = (site, uid) => `tunnel-create:${site.id}:${uid}`;
const renameKey = (id) => `tunnel-rename:${id}`;
const routeKey = (id) => `route:${id}`;
const routePendingKey = (site, uid) => `route-create:${site.id}:${uid}`;
const ownedPrefix = (kind, site, uid) => `${kind}-owner:${site.id}:${uid}:`;

function checkID(id) {
  if (!isID(id)) throw new Fault("Invalid");
  return id;
}

function validName(name) {
  return typeof name === "string" && name.trim().length > 0 &&
    Array.from(name).length <= 120 && !/[\x00-\x1f\x7f]/.test(name) && !stagingName.test(name);
}

function owns(binding, site, uid) {
  return binding?.site === site.id && (uid === undefined || binding.uid === uid);
}

function tunnelFromResult(env, item) {
  if (!isID(item?.id) || typeof item.name !== "string" || !item.name ||
      (item.account_tag && item.account_tag !== env.ACCOUNT_ID)) throw new Fault("Unavailable");
  return {ID: item.id, Name: item.name};
}

function remoteManaged(item) {
  return (item.remote_config === true || item.config_src === "cloudflare") &&
    (!item.tun_type || item.tun_type === "cfd_tunnel");
}

async function liveTunnel(env, id) {
  const item = await api(env, `${tunnelPath(env)}/${id}`);
  if (item?.deleted_at) throw new Fault("NotFound");
  const tunnel = tunnelFromResult(env, item);
  if (tunnel.ID !== id) throw new Fault("Unavailable");
  if (!remoteManaged(item)) throw new Fault("Conflict");
  return tunnel;
}

async function matchingTunnels(env, name) {
  const query = new URLSearchParams({is_deleted: "false"});
  if (name) query.set("name", name);
  const records = await list(env, `${tunnelPath(env)}?${query}`);
  return records.filter((item) => !item?.deleted_at && (!name || item?.name === name));
}

async function saveTunnel(storage, tunnel, site, uid) {
  const owner = await storage.get(tunnelKey(tunnel.ID));
  if (owner && !owns(owner, site, uid)) throw new Fault("Conflict");
  if (await storage.get(deletedKey(tunnel.ID))) throw new Fault("Conflict");
  await storage.put({
    [tunnelKey(tunnel.ID)]: {site: site.id, uid, name: tunnel.Name},
    [ownedPrefix("tunnel", site, uid) + tunnel.ID]: tunnel.ID,
  });
}

async function clearPending(storage, tunnel, site, uid) {
  const key = pendingKey(site, uid);
  const pending = await storage.get(key);
  if (pending?.id === tunnel.ID && pending.name === tunnel.Name) {
    await saveTunnel(storage, tunnel, site, uid);
    await storage.delete(key);
  }
}

async function recordDeletion(storage, id, site, uid) {
  const ownerKey = ownedPrefix("tunnel", site, uid) + id;
  await storage.put({[deletedKey(id)]: {site: site.id, uid}, [tunnelKey(id)]: null, [ownerKey]: null});
  await storage.delete(tunnelKey(id));
  await storage.delete(renameKey(id));
  await storage.delete(ownerKey);
  const key = pendingKey(site, uid);
  if ((await storage.get(key))?.id === id) await storage.delete(key);
}

export async function requireTunnel(storage, env, id, site, uid) {
  checkID(id);
  const deleted = await storage.get(deletedKey(id));
  if (owns(deleted, site, uid)) throw new Fault("NotFound");
  const owner = await storage.get(tunnelKey(id));
  if (deleted || !owns(owner, site, uid)) throw new Fault("Conflict");
  const tunnel = await liveTunnel(env, id);
  if (tunnel.Name !== owner.name || stagingName.test(tunnel.Name)) throw new Fault("Conflict");
  return tunnel;
}

function migration(env, id, site, uid) {
  if (!env.TUNNEL_MIGRATIONS_JSON) return undefined;
  let entries;
  try {
    entries = JSON.parse(env.TUNNEL_MIGRATIONS_JSON);
  } catch {
    throw new Fault("Unavailable");
  }
  if (!Array.isArray(entries)) throw new Fault("Unavailable");
  const matching = entries.filter((entry) => entry?.id === id);
  if (matching.length !== 1) return undefined;
  const entry = matching[0];
  return entry.site === site.id && entry.uid === uid && validName(entry.name) ? entry : undefined;
}

async function getTunnel(storage, env, id, site, uid) {
  const owner = await storage.get(tunnelKey(id));
  const deleted = await storage.get(deletedKey(id));
  if (deleted) throw new Fault(owns(deleted, site, uid) ? "NotFound" : "Conflict");
  if (owner && !owns(owner, site, uid)) throw new Fault("Conflict");
  const grant = owner ? undefined : migration(env, id, site, uid);
  if (!owner && !grant) throw new Fault("Conflict");
  try {
    const tunnel = await liveTunnel(env, id);
    if (grant) {
      if (tunnel.Name !== grant.name) throw new Fault("Conflict");
      await saveTunnel(storage, tunnel, site, uid);
    }
    if (await storage.get(renameKey(id)) === tunnel.Name) {
      await saveTunnel(storage, tunnel, site, uid);
      await storage.delete(renameKey(id));
    }
    await clearPending(storage, tunnel, site, uid);
    return tunnel;
  } catch (error) {
    if (error.code === "NotFound") await recordDeletion(storage, id, site, uid);
    throw error;
  }
}

async function listTunnels(storage, env, name, site, uid) {
  if (name && !validName(name)) throw new Fault("Invalid");
  const records = await matchingTunnels(env, name);
  if (name && records.length > 1) throw new Fault("Conflict");
  const result = [];
  for (const item of records) {
    const tunnel = tunnelFromResult(env, item);
    if (stagingName.test(tunnel.Name)) continue;
    if (name) {
      const current = await getTunnel(storage, env, tunnel.ID, site, uid);
      if (current.Name !== name) throw new Fault("Conflict");
      result.push(current);
    } else if (remoteManaged(item) && owns(await storage.get(tunnelKey(tunnel.ID)), site, uid) &&
        !await storage.get(deletedKey(tunnel.ID))) {
      result.push(tunnel);
    }
  }
  return result;
}

async function renameTunnel(storage, env, tunnel, name, site, uid) {
  if (tunnel.Name !== name) {
    const matches = await matchingTunnels(env, name);
    if (matches.some((item) => item.id !== tunnel.ID) || matches.length > 1) throw new Fault("Conflict");
    await storage.put(renameKey(tunnel.ID), name);
    const item = await api(env, `${tunnelPath(env)}/${tunnel.ID}`, "PATCH", {name});
    const renamed = tunnelFromResult(env, item);
    if (renamed.ID !== tunnel.ID || renamed.Name !== name || item.deleted_at) throw new Fault("Unavailable");
    tunnel = renamed;
  }
  await saveTunnel(storage, tunnel, site, uid);
  await storage.delete(renameKey(tunnel.ID));
  await clearPending(storage, tunnel, site, uid);
  return tunnel;
}

async function postWithIntent(storage, key, pending, create) {
  if (!pending.attempted) await storage.put(key, {...pending, attempted: true});
  try {
    return await create();
  } catch (error) {
    // An explicit rejection settles this attempt. An earlier ambiguous attempt
    // still needs upstream evidence before it can be cleared.
    if (!pending.attempted && (error.routeCreateRejected ||
        ["Invalid", "Forbidden", "RateLimited", "NotFound"].includes(error.code))) {
      await storage.delete(key);
    }
    throw error;
  }
}

async function createTunnel(storage, env, input, site, uid) {
  const name = input?.Name;
  if (!validName(name) || input.ConfigSrc !== "cloudflare") throw new Fault("Invalid");
  const existing = await listTunnels(storage, env, name, site, uid);
  if (existing.length) return existing[0];
  const key = pendingKey(site, uid);
  let pending = await storage.get(key);
  if (!pending) {
    pending = {name, staging: `cfzt-pending-${crypto.randomUUID()}`};
    await storage.put(key, pending);
  }
  if (pending.name !== name) throw new Fault("Conflict");
  if (pending.id) {
    // The staging tunnel may already have been renamed before a lost response.
    const owner = await storage.get(tunnelKey(pending.id));
    const tunnel = owner ? await getTunnel(storage, env, pending.id, site, uid) : await liveTunnel(env, pending.id);
    if (tunnel.Name !== name && tunnel.Name !== pending.staging) throw new Fault("Conflict");
    if (!owner) {
      if (tunnel.Name !== pending.staging) throw new Fault("Conflict");
      await saveTunnel(storage, tunnel, site, uid);
    }
    return renameTunnel(storage, env, tunnel, name, site, uid);
  }
  // The random staging name exists only in durable state and Cloudflare. A
  // user-chosen name cannot prove which POST created a tunnel after a timeout.
  const matches = await matchingTunnels(env, pending.staging);
  if (matches.length > 1) throw new Fault("Conflict");
  const item = matches[0] ?? await postWithIntent(storage, key, pending,
    () => api(env, tunnelPath(env), "POST", {name: pending.staging, config_src: "cloudflare"}));
  const tunnel = tunnelFromResult(env, item);
  if (item.deleted_at || tunnel.Name !== pending.staging || !remoteManaged(item)) throw new Fault("Unavailable");
  await saveTunnel(storage, tunnel, site, uid);
  await storage.put(key, {...pending, id: tunnel.ID});
  return renameTunnel(storage, env, tunnel, name, site, uid);
}

async function updateConfiguration(storage, env, req, site) {
  const rules = req.Input?.Ingress;
  if (!Array.isArray(rules) || !rules.length) throw new Fault("Invalid");
  const hostnames = new Set();
  const ingress = rules.map((rule, index) => {
    if (!isObject(rule) || typeof rule.Service !== "string" || !rule.Service) throw new Fault("Invalid");
    if (index === rules.length - 1) {
      if ((rule.Hostname !== undefined && rule.Hostname !== "") || rule.Service !== "http_status:404") {
        throw new Fault("Invalid");
      }
      return {service: rule.Service};
    }
    const hostname = canonicalHostname(rule.Hostname);
    if (!authorizesHostname(site, hostname)) throw new Fault("Forbidden");
    if (hostnames.has(hostname)) throw new Fault("Invalid");
    hostnames.add(hostname);
    return {hostname, service: rule.Service};
  });
  const tunnel = await requireTunnel(storage, env, req.ID, site, req.Scope.UID);
  await api(env, `${tunnelPath(env)}/${tunnel.ID}/configurations`, "PUT", {config: {ingress}});
  return null;
}

async function deleteTunnel(storage, env, id, site, uid) {
  // Record a missing/deleted owned tunnel so an interrupted finalizer can retry.
  const tunnel = await getTunnel(storage, env, id, site, uid);
  if ((await storage.get(tunnelKey(id)))?.name !== tunnel.Name) throw new Fault("Conflict");
  return deleteVerifiedTunnel(storage, env, tunnel, site, uid);
}

async function deleteVerifiedTunnel(storage, env, tunnel, site, uid) {
  const id = tunnel.ID;
  const groups = await storage.list({prefix: `group-tunnel:${id}:`});
  if ([...groups.values()].some(Boolean)) throw new Fault("Conflict");
  if ((await matchingRoutes(env, {TunnelID: tunnel.ID})).length) throw new Fault("Conflict");
  try {
    await api(env, `${tunnelPath(env)}/${id}`, "DELETE");
  } catch (error) {
    if (error.code !== "NotFound") throw error;
  }
  await recordDeletion(storage, id, site, uid);
  return null;
}

async function cleanupTunnel(storage, env, site, uid) {
  const key = pendingKey(site, uid);
  let pending = await storage.get(key);
  const owned = await storage.list({prefix: ownedPrefix("tunnel", site, uid)});
  const ids = new Set([...owned.values()].filter(isID));
  if (pending?.id) ids.add(pending.id);
  if (ids.size > 1) throw new Fault("Conflict");
  let [id] = ids;
  if (!id && pending?.attempted) {
    const matches = await matchingTunnels(env, pending.staging);
    if (!matches.length) throw new Fault("Unavailable");
    if (matches.length !== 1 || !remoteManaged(matches[0])) throw new Fault("Conflict");
    id = tunnelFromResult(env, matches[0]).ID;
  }
  if (id) {
    if (pending && !pending.id) {
      // A lost response to DELETE must be recognizable without listing a name.
      pending = {...pending, id};
      await storage.put(key, pending);
    }
    const owner = await storage.get(tunnelKey(id));
    if (owner && !owns(owner, site, uid)) throw new Fault("Conflict");
    if (!owner && id !== pending?.id) throw new Fault("Conflict");
    try {
      const tunnel = owner ? await getTunnel(storage, env, id, site, uid) : await liveTunnel(env, id);
      const name = owner ? (await storage.get(tunnelKey(id)))?.name : pending.staging;
      if (tunnel.Name !== name) throw new Fault("Conflict");
      await deleteVerifiedTunnel(storage, env, tunnel, site, uid);
    } catch (error) {
      if (error.code !== "NotFound") throw error;
      await recordDeletion(storage, id, site, uid);
    }
  }
  if (pending) await storage.delete(key);
  return null;
}

function routeFromResult(item) {
  if (!isID(item?.id) || !isID(item.tunnel_id) || typeof item.network !== "string" || !item.network ||
      (item.virtual_network_id != null && item.virtual_network_id !== "" && !isID(item.virtual_network_id))) {
    throw new Fault("Unavailable");
  }
  return {
    ID: item.id, Network: item.network, TunnelID: item.tunnel_id,
    VirtualNetworkID: (item.virtual_network_id ?? "").toLowerCase(), Comment: item.comment ?? "",
  };
}

function routeMarker(comment, uid) {
  if (typeof comment !== "string") return false;
  const fields = comment.split(" | ", 1)[0].trim().split(/\s+/);
  const managers = fields.filter((field) => field.startsWith("managed-by="));
  const uids = fields.filter((field) => field.startsWith("source-uid="));
  return managers.length === 1 && (managers[0] === "managed-by=cfzt" || managers[0] === "managed-by=cfzt-operator") &&
    uids.length === 1 && uids[0] === `source-uid=${uid}`;
}

async function matchingRoutes(env, filter) {
  const query = new URLSearchParams({is_deleted: "false", tun_types: "cfd_tunnel"});
  if (filter.Network) {
    query.set("network_subset", filter.Network);
    query.set("network_superset", filter.Network);
  }
  if (filter.TunnelID) query.set("tunnel_id", filter.TunnelID);
  if (filter.VirtualNetworkID) query.set("virtual_network_id", filter.VirtualNetworkID);
  const records = await list(env, `${routePath(env)}?${query}`);
  return records.filter((item) => !item?.deleted_at && (!item?.tun_type || item.tun_type === "cfd_tunnel"))
    .map(routeFromResult)
    .filter((route) => (!filter.Network || route.Network === filter.Network) &&
      (!filter.TunnelID || route.TunnelID === filter.TunnelID) &&
      (!filter.VirtualNetworkID || route.VirtualNetworkID === filter.VirtualNetworkID));
}

async function ownsRoute(storage, route, site, uid) {
  const owner = await storage.get(routeKey(route.ID));
  return (!owner || owns(owner, site, uid)) && routeMarker(route.Comment, uid) &&
    owns(await storage.get(tunnelKey(route.TunnelID)), site) && !await storage.get(deletedKey(route.TunnelID));
}

function matchesRouteInput(route, input) {
  return route.Network === input.Network && route.TunnelID === input.TunnelID && route.Comment === input.Comment &&
    (!input.VirtualNetworkID || route.VirtualNetworkID === input.VirtualNetworkID);
}

async function saveRoute(storage, route, site, uid) {
  await storage.put({
    [routeKey(route.ID)]: {site: site.id, uid},
    [ownedPrefix("route", site, uid) + route.ID]: route.ID,
  });
  const key = routePendingKey(site, uid);
  const pending = await storage.get(key);
  if (pending && matchesRouteInput(route, pending.input)) await storage.delete(key);
}

async function getRoute(storage, env, id, site, uid, expected) {
  const owner = await storage.get(routeKey(id));
  if (owner && !owns(owner, site, uid)) throw new Fault("Conflict");
  try {
    const item = await api(env, `${routePath(env)}/${id}`);
    if (item?.deleted_at) throw new Fault("NotFound");
    const route = routeFromResult(item);
    if (route.ID !== id) throw new Fault("Unavailable");
    if (expected && !matchesRouteInput(route, expected)) throw new Fault("Conflict");
    if (!await ownsRoute(storage, route, site, uid)) throw new Fault("Conflict");
    await saveRoute(storage, route, site, uid);
    return route;
  } catch (error) {
    if (error.code === "NotFound") await storage.delete(ownedPrefix("route", site, uid) + id);
    throw error;
  }
}

function routeFilter(input) {
  if (!isObject(input) ||
      (input.Network !== undefined && input.Network !== "" &&
        (typeof input.Network !== "string" || !/^[a-f0-9:.]+\/\d{1,3}$/i.test(input.Network))) ||
      (input.TunnelID !== undefined && input.TunnelID !== "" && !isID(input.TunnelID)) ||
      (input.VirtualNetworkID !== undefined && input.VirtualNetworkID !== "" && !isID(input.VirtualNetworkID))) {
    throw new Fault("Invalid");
  }
  return {...input, VirtualNetworkID: input.VirtualNetworkID?.toLowerCase() ?? ""};
}

async function listRoutes(storage, env, req, site, uid) {
  const filter = routeFilter(req.Input ?? {});
  if (req.Scope.TunnelID) {
    if (filter.TunnelID && filter.TunnelID !== req.Scope.TunnelID) throw new Fault("Forbidden");
    // The desired route may drift to a different same-site tunnel. Scan the
    // full CIDR/VNet to detect conflicts before creating or editing it.
    await requireTunnel(storage, env, req.Scope.TunnelID, site);
  } else if (filter.TunnelID) {
    await requireTunnel(storage, env, filter.TunnelID, site);
  }
  const routes = [];
  for (const route of await matchingRoutes(env, filter)) {
    if (await ownsRoute(storage, route, site, uid)) {
      routes.push(route);
    } else if (filter.Network) {
      throw new Fault("Conflict");
    }
  }
  if (filter.Network && routes.length > 1) throw new Fault("Conflict");
  for (const route of routes) await saveRoute(storage, route, site, uid);
  return routes;
}

async function writeRoute(storage, env, req, site, uid, id) {
  const input = routeFilter(req.Input);
  const {Network, TunnelID, VirtualNetworkID, Comment} = input;
  if (!Network || !TunnelID || !routeMarker(Comment, uid) || Array.from(Comment).length > 100) throw new Fault("Invalid");
  if (req.Scope.TunnelID && req.Scope.TunnelID !== TunnelID) throw new Fault("Forbidden");
  await requireTunnel(storage, env, TunnelID, site);
  const key = routePendingKey(site, uid);
  const expected = {Network, TunnelID, VirtualNetworkID, Comment};
  const pending = !id ? await storage.get(key) : undefined;
  if (pending?.attempted && Object.keys(expected).some((name) => expected[name] !== pending.input[name])) {
    // Desired inputs can change after an ambiguous create. Resolve the old
    // intent before editing the resulting route or creating a second route.
    id = (await pendingRoute(storage, env, pending, site, uid)).ID;
    await getRoute(storage, env, id, site, uid, pending.input);
  } else if (id) {
    await getRoute(storage, env, id, site, uid);
  }
  const matches = await matchingRoutes(env, {Network, VirtualNetworkID});
  if (!id && matches.length === 1 && matchesRouteInput(matches[0], input) &&
      await ownsRoute(storage, matches[0], site, uid)) {
    await saveRoute(storage, matches[0], site, uid);
    return matches[0];
  }
  if (matches.some((route) => route.ID !== id)) throw new Fault("Conflict");
  const body = {network: Network, tunnel_id: TunnelID, comment: Comment};
  if (VirtualNetworkID) body.virtual_network_id = VirtualNetworkID;
  let item;
  if (id) {
    item = await api(env, `${routePath(env)}/${id}`, "PATCH", body);
  } else {
    item = await postWithIntent(storage, key, pending ?? {input: expected}, () => api(env, routePath(env), "POST", body));
  }
  const route = routeFromResult(item);
  if (item.deleted_at || (id && id !== route.ID) || !matchesRouteInput(route, input)) throw new Fault("Unavailable");
  if (!await ownsRoute(storage, route, site, uid)) throw new Fault("Conflict");
  await saveRoute(storage, route, site, uid);
  return route;
}

async function deleteRoute(storage, env, id, site, uid, expected) {
  try {
    await getRoute(storage, env, id, site, uid, expected);
    await api(env, `${routePath(env)}/${id}`, "DELETE");
  } catch (error) {
    if (error.code !== "NotFound") throw error;
    await storage.delete(ownedPrefix("route", site, uid) + id);
    throw error;
  }
  await storage.delete(ownedPrefix("route", site, uid) + id);
  return null;
}

async function pendingRoute(storage, env, pending, site, uid) {
  const candidates = (await matchingRoutes(env, pending.input)).filter((route) => matchesRouteInput(route, pending.input));
  if (candidates.length !== 1) throw new Fault(candidates.length ? "Conflict" : "Unavailable");
  const candidate = candidates[0];
  if (!await ownsRoute(storage, candidate, site, uid)) throw new Fault("Conflict");
  return candidate;
}

async function cleanupRoute(storage, env, site, uid) {
  const key = routePendingKey(site, uid);
  const pending = await storage.get(key);
  const owned = await storage.list({prefix: ownedPrefix("route", site, uid)});
  const ids = new Set(owned.values());
  if (ids.size > 1) throw new Fault("Conflict");
  let [id] = ids;
  if (pending?.attempted) {
    const candidate = await pendingRoute(storage, env, pending, site, uid);
    if (id && candidate.ID !== id) throw new Fault("Conflict");
    id = candidate.ID;
  }
  if (id) {
    try {
      await deleteRoute(storage, env, id, site, uid, pending?.attempted ? pending.input : undefined);
    } catch (error) {
      if (error.code !== "NotFound") throw error;
    }
  }
  if (pending) await storage.delete(key);
  return null;
}

export async function tunnels(storage, env, req, site) {
  const uid = checkID(req.Scope?.UID);
  switch (req.Op) {
    case "Tunnels.Create": return createTunnel(storage, env, req.Input, site, uid);
    case "Tunnels.List": return listTunnels(storage, env, req.Name ?? "", site, uid);
    case "Tunnels.Get": return getTunnel(storage, env, checkID(req.ID), site, uid);
    case "Tunnels.Rename": {
      const name = req.Input?.Name;
      if (!validName(name)) throw new Fault("Invalid");
      return renameTunnel(storage, env, await getTunnel(storage, env, checkID(req.ID), site, uid), name, site, uid);
    }
    case "Tunnels.Delete": return deleteTunnel(storage, env, checkID(req.ID), site, uid);
    case "Tunnels.CleanupPending": return cleanupTunnel(storage, env, site, uid);
    case "Tunnels.Token": {
      const tunnel = await requireTunnel(storage, env, req.ID, site, uid);
      const token = await api(env, `${tunnelPath(env)}/${tunnel.ID}/token`);
      if (typeof token !== "string" || !token) throw new Fault("Unavailable");
      return token;
    }
    case "Configurations.Update": return updateConfiguration(storage, env, req, site);
    case "TunnelRoutes.List": return listRoutes(storage, env, req, site, uid);
    case "TunnelRoutes.Get": return getRoute(storage, env, checkID(req.ID), site, uid);
    case "TunnelRoutes.Create": return writeRoute(storage, env, req, site, uid);
    case "TunnelRoutes.Edit": return writeRoute(storage, env, req, site, uid, checkID(req.ID));
    case "TunnelRoutes.Delete": return deleteRoute(storage, env, checkID(req.ID), site, uid);
    case "TunnelRoutes.CleanupPending": return cleanupRoute(storage, env, site, uid);
    default: throw new Fault("Invalid");
  }
}
