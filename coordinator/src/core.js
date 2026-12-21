import { Fault } from "./fault.js";
import { assertPublicReleased, publish } from "./public.js";
import { tunnels } from "./tunnels.js";
import { authorizesHostname, canonicalHostname, isGroup, isID, isObject } from "./validation.js";

export { Fault } from "./fault.js";

const operations = new Map([
  ["Tunnel", ["Tunnels.Create", "Tunnels.Rename", "Tunnels.List", "Tunnels.Get", "Tunnels.Delete", "Tunnels.Token", "Tunnels.CleanupPending", "Configurations.Update", "Configurations.UpdateV2"]],
  ["TunnelRoute", ["TunnelRoutes.List", "TunnelRoutes.Create", "TunnelRoutes.Get", "TunnelRoutes.Edit", "TunnelRoutes.Delete", "TunnelRoutes.CleanupPending"]],
  ["AccessPolicy", ["AccessPolicies.List", "AccessPolicies.GetMetadata", "AccessPolicies.Get", "AccessPolicies.Create", "AccessPolicies.Update", "AccessPolicies.Delete", "AccessPolicies.CleanupPending"]],
  ["Exposure", [
    "Zones.Resolve", "Zones.List", "DNSRecords.List", "DNSRecords.Create", "DNSRecords.Update", "DNSRecords.Delete",
    "AccessApplications.List", "AccessApplications.Create", "AccessApplications.Update", "AccessApplications.Delete",
    "AccessTags.Ensure", "AccessTags.Delete", "Failover.Decide", "Failover.Inspect", "Failover.Release", "Groups.Unreserve",
  ]],
]);

const publicReads = new Set(["Zones.Resolve", "Zones.List", "DNSRecords.List", "AccessApplications.List"]);
const publicDeletes = new Set(["DNSRecords.Delete", "AccessApplications.Delete", "AccessTags.Delete"]);

function scopedRequest(env, req, site) {
  if (!isObject(req) || !isObject(req.Scope)) throw new Fault("Invalid");
  if (req.AccountID !== env.ACCOUNT_ID || req.SiteID !== site.id) throw new Fault("Forbidden");

  const scope = req.Scope;
  if (!operations.get(scope.Kind)?.includes(req.Op) || !isID(scope.UID)) throw new Fault("Invalid");
  if (scope.TunnelID !== undefined && scope.TunnelID !== "" && !isID(scope.TunnelID)) throw new Fault("Invalid");

  const generation = scope.Generation ?? 0;
  if (!Number.isSafeInteger(generation) || generation < 0) throw new Fault("Invalid");
  if (scope.Kind !== "Exposure") {
    if (scope.Hostname || scope.Group || generation) throw new Fault("Invalid");
    if (scope.Kind === "AccessPolicy" && !site.policyAdmin) throw new Fault("Forbidden");
    return req;
  }

  const hostname = canonicalHostname(scope.Hostname);
  if (!authorizesHostname(site, hostname)) throw new Fault("Forbidden");
  const group = scope.Group ?? "";
  if (group !== "") {
    if (!isGroup(group)) throw new Fault("Invalid");
    if (!site.groups.includes(group)) throw new Fault("Forbidden");
  } else if (generation) {
    throw new Fault("Invalid");
  } else if ((site.accountGroups ?? site.groups).includes(scope.UID)) {
    throw new Fault("Forbidden");
  }
  return { ...req, Scope: { ...scope, Hostname: hostname, Group: group, Generation: generation } };
}

function hostKey(scope) {
  return `host:${scope.Hostname}`;
}

function groupKey(scope) {
  return `group:${scope.Group}`;
}

function retiredKey(scope, site) {
  return `retired:${scope.Group}:${scope.Hostname}:${site.id}:${scope.UID}`;
}

function unreservedKey(scope) {
  return `unreserved:${scope.Group}:${scope.Hostname}`;
}

function tunnelGroupKey(tunnelID, group) {
  return `group-tunnel:${tunnelID}:${group}`;
}

function isLive(state, now) {
  return Boolean(state?.owner && state.expiresAt > now);
}

function matchesOwner(state, scope, site) {
  return state?.owner === site.id && state.uid === scope.UID && state.tunnelID === scope.TunnelID;
}

function matchesClaim(claim, scope, site) {
  return scope.Group ? claim.group === scope.Group : claim.site === site.id && claim.uid === scope.UID;
}

async function readGroup(storage, scope, site) {
  if (await storage.get(unreservedKey(scope))) throw new Fault("Conflict");
  const claim = await storage.get(hostKey(scope));
  const state = await storage.get(groupKey(scope));
  if ((claim?.group || claim?.site) && !matchesClaim(claim, scope, site)) throw new Fault("Conflict");
  if (state?.hostname && state.hostname !== scope.Hostname) throw new Fault("Conflict");
  return state;
}

function groupResult(state, action, retryAfterSeconds = 0) {
  return {
    Owner: state?.owner ?? "",
    TunnelID: state?.tunnelID ?? "",
    Generation: state?.generation ?? 0,
    RenewedAt: state?.renewedAt ?? 0,
    ExpiresAt: state?.expiresAt ?? 0,
    Action: action,
    RetryAfterSeconds: retryAfterSeconds,
    DNSClaimed: state?.dns === true,
    AccessClaimed: state?.access === true,
  };
}

function touchedFamily(op) {
  return op.startsWith("DNSRecords.") ? "dns" : "access";
}

function releaseChecks(req, state) {
  const input = req.Input ?? {};
  if (!isObject(input) || (input.CheckDNS !== undefined && typeof input.CheckDNS !== "boolean") ||
      (input.CheckAccess !== undefined && typeof input.CheckAccess !== "boolean")) {
    throw new Fault("Invalid");
  }
  return { dns: state?.dns === true || input.CheckDNS === true, access: state?.access === true || input.CheckAccess === true };
}

async function requireSiteTunnel(storage, scope, site) {
  if (!scope.TunnelID) throw new Fault("Invalid");
  const binding = await storage.get(`tunnel:${scope.TunnelID}`);
  if (binding?.site !== site.id) throw new Fault("Forbidden");
}

function checkEpoch(state, scope, site, allowExpired = false) {
  if (!scope.Generation || state?.generation !== scope.Generation || !matchesOwner(state, scope, site) ||
      (!allowExpired && !isLive(state, Math.floor(Date.now() / 1000)))) {
    throw new Fault("Conflict");
  }
}

async function forceKey(scope, site, forceToken) {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(forceToken));
  const encoded = Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("");
  return `force:${scope.Group}:${site.id}:${encoded}`;
}

async function decide(storage, req, site, state) {
  const scope = req.Scope;
  const input = req.Input ?? {};
  if (!isObject(input)) throw new Fault("Invalid");
  const policy = input.Policy || "Automatic";
  const seconds = input.LeaseSeconds === 0 || input.LeaseSeconds === undefined ? 60 : input.LeaseSeconds;
  const token = input.ForceToken ?? "";
  if ((policy !== "Automatic" && policy !== "Manual") || !Number.isSafeInteger(seconds) ||
      seconds < 30 || seconds > 600 || typeof token !== "string" || token.length > 1024) {
    throw new Fault("Invalid");
  }
  if (token && !site.force) throw new Fault("Forbidden");
  if (await storage.get(retiredKey(scope, site))) throw new Fault("Conflict");
  await requireSiteTunnel(storage, scope, site);

  const tokenKey = token ? await forceKey(scope, site, token) : "";
  const force = tokenKey && !(await storage.get(tokenKey));
  const writes = {};
  const now = Math.floor(Date.now() / 1000);
  const live = isLive(state, now);
  if (live && state.owner === site.id && !matchesOwner(state, scope, site)) throw new Fault("Conflict");

  let next = state;
  let action;
  let retry;
  if (live && matchesOwner(state, scope, site)) {
    retry = state.renewedAt + Math.ceil((state.expiresAt - state.renewedAt) / 2) - now;
    action = retry > 0 ? "Hold" : "Renew";
    if (action === "Renew") {
      next = { ...state, renewedAt: now, expiresAt: now + seconds };
      retry = Math.ceil(seconds / 2);
    }
  } else if (force || (!live && policy === "Automatic")) {
    const generation = (state?.generation ?? 0) + 1;
    if (!Number.isSafeInteger(generation)) throw new Fault("Unavailable");
    next = {
      hostname: scope.Hostname,
      owner: site.id,
      uid: scope.UID,
      tunnelID: scope.TunnelID,
      generation,
      renewedAt: now,
      expiresAt: now + seconds,
      dns: true,
      access: state?.access === true,
    };
    action = "Acquire";
    retry = Math.ceil(seconds / 2);
  } else if (live) {
    action = "Wait";
    retry = Math.min(state.expiresAt - now, Math.ceil(seconds / 2));
  } else {
    action = "AwaitingPromotion";
    retry = Math.ceil(seconds / 2);
  }

  if (!state?.hostname) {
    writes[hostKey(scope)] = { group: scope.Group };
    next ??= { generation: 0 };
    next = { ...next, hostname: scope.Hostname };
  }
  if (next !== state) writes[groupKey(scope)] = next;
  if (action === "Acquire" && state?.tunnelID !== next.tunnelID) {
    if (state?.tunnelID) writes[tunnelGroupKey(state.tunnelID, scope.Group)] = false;
    writes[tunnelGroupKey(next.tunnelID, scope.Group)] = true;
  }
  if (force) writes[tokenKey] = true;
  if (Object.keys(writes).length) await storage.put(writes);
  return groupResult(next, action, retry);
}

async function groupOperation(storage, env, req, site) {
  const scope = req.Scope;
  if (req.Op === "Groups.Unreserve") {
    if (!site.groupAdmin) throw new Fault("Forbidden");
    const unreserved = await storage.get(unreservedKey(scope));
    if (unreserved) return groupResult(unreserved, "Released");
  }
  const state = await readGroup(storage, scope, site);
  switch (req.Op) {
    case "Failover.Decide":
      return decide(storage, req, site, state);
    case "Failover.Inspect": {
      // A last owner can clean up an expired epoch until an acquisition replaces it.
      const action = matchesOwner(state, scope, site) ? "Hold" : state?.released ? "Released" : "Wait";
      return groupResult(state, action);
    }
    case "Failover.Release": {
      const retired = await storage.get(retiredKey(scope, site));
      if (state?.released && state.generation === scope.Generation && retired?.generation === scope.Generation &&
          retired.tunnelID === scope.TunnelID) {
        return groupResult(state, "Released");
      }
      checkEpoch(state, scope, site, true);
      await assertPublicReleased(storage, env, req, site, releaseChecks(req, state));
      const released = { hostname: scope.Hostname, generation: state.generation, released: true };
      await storage.put({
        [groupKey(scope)]: released,
        [retiredKey(scope, site)]: { generation: state.generation, tunnelID: state.tunnelID },
        [tunnelGroupKey(state.tunnelID, scope.Group)]: false,
      });
      return groupResult(released, "Released");
    }
    case "Groups.Unreserve": {
      if (!state?.hostname) return groupResult(state, "Released");
      if (isLive(state, Math.floor(Date.now() / 1000))) throw new Fault("Conflict");
      await assertPublicReleased(storage, env, req, site, releaseChecks(req, state));
      const released = { generation: state.generation, released: true };
      const writes = { [hostKey(scope)]: {}, [groupKey(scope)]: released, [unreservedKey(scope)]: released };
      if (state.tunnelID) writes[tunnelGroupKey(state.tunnelID, scope.Group)] = false;
      await storage.put(writes);
      return groupResult(released, "Released");
    }
  }
  if (publicReads.has(req.Op)) return publish(storage, env, req, site);
  checkEpoch(state, scope, site, publicDeletes.has(req.Op));
  await requireSiteTunnel(storage, scope, site);
  const family = touchedFamily(req.Op);
  let touched = state[family];
  return publish(storage, env, req, site, async () => {
    checkEpoch(state, scope, site, publicDeletes.has(req.Op));
    if (!touched) {
      await storage.put(groupKey(scope), { ...state, [family]: true });
      touched = true;
    }
  });
}

async function standaloneOperation(storage, env, req, site) {
  const scope = req.Scope;
  if (req.Op === "Failover.Decide" || req.Op === "Groups.Unreserve") throw new Fault("Invalid");
  const claim = await storage.get(hostKey(scope));
  const claimed = Boolean(claim?.group || claim?.site);
  const own = claimed && matchesClaim(claim, scope, site);
  if (req.Op === "Failover.Inspect") return groupResult(own ? claim : undefined, own ? "Hold" : "Wait");
  const retired = await storage.get(retiredKey(scope, site));
  if (req.Op === "Failover.Release") {
    if (!retired) {
      await assertPublicReleased(storage, env, req, site, releaseChecks(req, own ? claim : undefined));
      const writes = { [retiredKey(scope, site)]: true };
      if (own) writes[hostKey(scope)] = {};
      await storage.put(writes);
    }
    return groupResult(undefined, "Released");
  }
  if (publicReads.has(req.Op)) return publish(storage, env, req, site);
  if (retired || (claimed && !own)) throw new Fault("Conflict");
  if (scope.TunnelID || !publicDeletes.has(req.Op)) await requireSiteTunnel(storage, scope, site);
  const family = touchedFamily(req.Op);
  let touched = claim?.[family];
  return publish(storage, env, req, site, async () => {
    if (!touched) {
      await storage.put(hostKey(scope), { ...claim, site: site.id, uid: scope.UID, [family]: true });
      touched = true;
    }
  });
}

export async function dispatch(storage, env, request, site) {
  const req = scopedRequest(env, request, site);
  const scope = req.Scope;
  if (scope.Kind === "Exposure") {
    return scope.Group ? groupOperation(storage, env, req, site) : standaloneOperation(storage, env, req, site);
  }
  if (scope.Kind === "AccessPolicy") return publish(storage, env, req, site);
  return tunnels(storage, env, req, site);
}
