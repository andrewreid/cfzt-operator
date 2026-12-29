import { Fault } from "./fault.js";
import { acquisitionAllowed, configurationResult, evidenceResult, hasFingerprint, parseEvidence, propose } from "./failover-evidence.js";
import { canPublish, cooldownUntil, decideHealth, parseHealth, publicationDeadline } from "./failover-health.js";
import { acquireOwner, acquisitionGeneration, fenceOwner, groupKey, hostKey, isLive, renewOwner } from "./failover-lease.js";
import { assertPublicReleased, publish } from "./public.js";
import { pendingSwitchover, switchover, transferSwitchover } from "./switchover.js";
import { tunnels } from "./tunnels.js";
import { authorizesGroup, authorizesHostname, canonicalHostname, isGroup, isID, isObject } from "./validation.js";

export { Fault } from "./fault.js";

const operations = new Map([
  ["Tunnel", ["Tunnels.Create", "Tunnels.Rename", "Tunnels.List", "Tunnels.Get", "Tunnels.Delete", "Tunnels.Token", "Tunnels.CleanupPending", "Configurations.Update", "Configurations.UpdateV2", "Configurations.UpdateV3"]],
  ["TunnelRoute", ["TunnelRoutes.List", "TunnelRoutes.Create", "TunnelRoutes.Get", "TunnelRoutes.Edit", "TunnelRoutes.Delete", "TunnelRoutes.CleanupPending"]],
  ["AccessPolicy", ["AccessPolicies.List", "AccessPolicies.GetMetadata", "AccessPolicies.Get", "AccessPolicies.Create", "AccessPolicies.Update",
    "AccessPolicies.CreateWithIdentity", "AccessPolicies.UpdateWithIdentity", "AccessPolicies.Delete", "AccessPolicies.CleanupPending", "IdentityProviders.Resolve"]],
  ["Exposure", [
    "Zones.Resolve", "Zones.List", "DNSRecords.List", "DNSRecords.Create", "DNSRecords.Update", "DNSRecords.Delete",
    "DNSRecords.CreateProtected", "DNSRecords.UpdateProtected", "DNSRecords.CreateAuthenticated", "DNSRecords.UpdateAuthenticated",
    "AccessApplications.List", "AccessApplications.Create", "AccessApplications.Update", "AccessApplications.Delete", "AccessApplications.Verify",
    "AccessApplications.CreateAuthenticated", "AccessApplications.UpdateAuthenticated", "AccessApplications.VerifyAuthentication", "IdentityProviders.Resolve",
    "AccessTags.Ensure", "AccessTags.Delete", "Failover.Decide", "Failover.DecideV2", "Failover.DecideV3", "Failover.Confirm", "Failover.Renew",
    "Failover.Inspect", "Failover.Release", "Failover.Switchover", "Groups.Unreserve",
  ]],
]);

const publicReads = new Set(["Zones.Resolve", "Zones.List", "DNSRecords.List", "AccessApplications.List", "IdentityProviders.Resolve"]);
const publicDeletes = new Set(["DNSRecords.Delete", "AccessApplications.Delete", "AccessTags.Delete"]);
const conflictingGroup = Symbol();
const forwardClockToleranceMillis = 30_000;
// Health evidence lasts at most two probe intervals (1h each) plus a 30s timeout.
const maxHealthFreshnessMillis = (2 * 60 * 60 + 30) * 1000;
const maxGateFreshnessMillis = 24 * 60 * 60 * 1000;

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
  if ((scope.ConfigurationFingerprint !== undefined && scope.ConfigurationFingerprint !== "" && !hasFingerprint(scope.ConfigurationFingerprint)) ||
      (scope.Cleanup !== undefined && typeof scope.Cleanup !== "boolean")) throw new Fault("Invalid");
  const group = scope.Group ?? "";
  if (group !== "") {
    if (!isGroup(group)) throw new Fault("Invalid");
    if (!authorizesGroup(site, group)) throw new Fault("Forbidden");
  } else if (generation) {
    throw new Fault("Invalid");
  } else if ((site.accountGroups ?? site.groups).includes(scope.UID)) {
    throw new Fault("Forbidden");
  }
  return { ...req, Scope: { ...scope, Hostname: hostname, Group: group, Generation: generation } };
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

function matchesOwner(state, scope, site) {
  return state?.owner === site.id && state.uid === scope.UID && state.tunnelID === scope.TunnelID;
}

function matchesClaim(claim, scope, site) {
  return scope.Group ? claim.group === scope.Group : claim.site === site.id && claim.uid === scope.UID;
}

async function readGroup(storage, scope, site, redactConflict = false) {
  if (await storage.get(unreservedKey(scope))) throw new Fault("Conflict");
  const claim = await storage.get(hostKey(scope));
  const state = await storage.get(groupKey(scope));
  if (((claim?.group || claim?.site) && !matchesClaim(claim, scope, site)) ||
      (state?.hostname && state.hostname !== scope.Hostname)) {
    if (redactConflict) return conflictingGroup;
    throw new Fault("Conflict");
  }
  return state;
}

function groupResult(state, action, retryAfterSeconds = 0) {
  return {
    Owner: state?.owner ?? "",
    TunnelID: state?.tunnelID ?? "",
    Generation: state?.generation ?? 0,
    ...(state?.owner ? { AcquisitionGeneration: acquisitionGeneration(state) } : {}),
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

function healthResult(result, decision, cooldown) {
  const response = { ...result, HealthDecision: decision };
  if (cooldown) response.CooldownUntil = cooldown;
  return response;
}

async function forceKey(scope, site, forceToken) {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(forceToken));
  const encoded = Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("");
  return `force:${scope.Group}:${site.id}:${encoded}`;
}

async function persistDecision(storage, scope, state, next, action, tokenKey, reserve = false, receiptWrite) {
  const writes = {};
  if (!state?.hostname && (action === "Acquire" || reserve)) {
    writes[hostKey(scope)] = { group: scope.Group };
    next = { ...(next ?? { generation: 0 }), hostname: scope.Hostname };
  }
  if (next !== state) writes[groupKey(scope)] = next;
  if (action === "Acquire" && state?.tunnelID !== next.tunnelID) {
    if (state?.tunnelID) writes[tunnelGroupKey(state.tunnelID, scope.Group)] = false;
    writes[tunnelGroupKey(next.tunnelID, scope.Group)] = true;
  }
  if (tokenKey) writes[tokenKey] = true;
  if (receiptWrite) writes[receiptWrite[0]] = receiptWrite[1];
  if (Object.keys(writes).length) await storage.put(writes);
  return next;
}

async function decide(storage, env, req, site, state) {
  const scope = req.Scope;
  const input = req.Input ?? {};
  if (!isObject(input)) throw new Fault("Invalid");
  const v3 = req.Op === "Failover.DecideV3";
  const policy = input.Policy || "Automatic";
  const seconds = input.LeaseSeconds === 0 || input.LeaseSeconds === undefined ? 60 : input.LeaseSeconds;
  const token = input.ForceToken ?? "";
  if ((v3 ? policy !== "HealthAware" : policy !== "Automatic" && policy !== "Manual") || !Number.isSafeInteger(seconds) ||
      seconds < 30 || seconds > 600 || typeof token !== "string" || token.length > 1024) {
    throw new Fault("Invalid");
  }
  if (token && !site.force) throw new Fault("Forbidden");
  const evidence = req.Op === "Failover.Decide" ? undefined : parseEvidence(input);
  const health = v3 ? parseHealth(input, evidence) : undefined;
  if (await storage.get(retiredKey(scope, site))) throw new Fault("Conflict");
  await requireSiteTunnel(storage, scope, site);
  if (state === conflictingGroup) {
    const result = evidenceResult(groupResult(undefined, "Blocked", Math.ceil(seconds / 2)), undefined, "Mismatch");
    return v3 ? healthResult(result, "ConfigurationBlocked") : result;
  }

  if (!v3 && (state?.healthAware || state?.publicationSuspended && isLive(state, Math.floor(Date.now() / 1000)))) {
    const result = groupResult(state, "Blocked", Math.ceil(seconds / 2));
    return evidence ? evidenceResult(result, state, "Mismatch") : result;
  }
  const tokenKey = token ? await forceKey(scope, site, token) : "";
  const force = tokenKey && !(await storage.get(tokenKey));
  const planned = v3 && !force && state?.owner !== site.id ? await pendingSwitchover(storage, env, state, scope, site) : undefined;
  // Check freshness against coordinator time after the request waits for its slot and storage reads.
  const nowMillis = Date.now();
  if (evidence?.expiresAtMillis !== undefined && (evidence.expiresAtMillis <= nowMillis ||
      evidence.expiresAtMillis > nowMillis + maxGateFreshnessMillis + forwardClockToleranceMillis)) {
    evidence.blockAcquisition = true;
  }
  if (health && health.expiresAtMillis > nowMillis + maxHealthFreshnessMillis + forwardClockToleranceMillis) {
    health.expiresAtMillis = 0;
  }
  const now = Math.floor(nowMillis / 1000);
  const live = isLive(state, now);
  const own = matchesOwner(state, scope, site);
  if (live && state.owner === site.id && !own) throw new Fault("Conflict");
  if (v3) {
    const switchover = Boolean(planned && live && planned.binding.deadline > nowMillis && canPublish(state, nowMillis));
    const result = decideHealth(state, scope, site, evidence, health, { live, own, force, switchover, nowMillis, seconds });
    const transferred = switchover && result.action === "Acquire" ? transferSwitchover(state, result.next, planned) : undefined;
    const next = await persistDecision(storage, scope, state, transferred?.next ?? result.next, result.action,
      result.consumeForce && tokenKey, false, transferred?.write);
    const standard = evidenceResult(groupResult(next, result.action, result.retry), next, configurationResult(next, evidence));
    if (next?.cutoverPending && matchesOwner(next, scope, site)) standard.CutoverPending = true;
    return healthResult(standard, result.decision, cooldownUntil(next, site, now));
  }

  const wantsAcquisition = force || (!live && policy === "Automatic");
  let next = state;
  let action;
  let retry;
  if (live && own) {
    ({ next, action, retry } = renewOwner(state, now, seconds));
    next = propose(next, evidence);
    if (state.proposedFingerprint && state.proposedFingerprint !== next.proposedFingerprint) {
      // Fence requests issued before a replacement, even if that fingerprint is proposed again later.
      next = fenceOwner(next);
    }
  } else if (wantsAcquisition) {
    if (!acquisitionAllowed(state, evidence, live, own, force)) {
      return evidenceResult(groupResult(state, "Blocked", Math.ceil(seconds / 2)), state, configurationResult(state, evidence));
    }
    next = acquireOwner(state, scope, site, evidence, now, seconds);
    action = "Acquire";
    retry = Math.ceil(seconds / 2);
  } else if (live) {
    action = "Wait";
    retry = Math.min(state.expiresAt - now, Math.ceil(seconds / 2));
  } else {
    action = "AwaitingPromotion";
    retry = Math.ceil(seconds / 2);
  }

  const reserve = !state?.hostname && acquisitionAllowed(state, evidence, live, own, force);
  next = await persistDecision(storage, scope, state, next, action, force && tokenKey, reserve);
  return evidenceResult(groupResult(next, action, retry), next, configurationResult(next, evidence));
}

async function renewPublishedOwner(storage, req, site, state) {
  const {Scope: scope, Input: input} = req;
  if (!scope.Generation || !scope.TunnelID || scope.Cleanup || scope.ConfigurationFingerprint ||
      !isObject(input) || Object.keys(input).length !== 2 || !hasFingerprint(input.ConfigurationFingerprint) ||
      !Number.isSafeInteger(input.LeaseSeconds) || input.LeaseSeconds < 30 || input.LeaseSeconds > 600) throw new Fault("Invalid");
  await requireSiteTunnel(storage, scope, site);
  const claim = await storage.get(hostKey(scope));
  checkEpoch(state, scope, site);
  const nowMillis = Date.now();
  const pending = state.switchover;
  if (claim?.group !== scope.Group || state.hostname !== scope.Hostname || state.dns !== true ||
      state.confirmedFingerprint !== input.ConfigurationFingerprint || state.proposedFingerprint !== state.confirmedFingerprint ||
      state.proposalPending || state.cutoverPending || !canPublish(state, nowMillis) ||
      (pending?.generation === state.generation && pending.deadline > nowMillis)) throw new Fault("Conflict");

  const now = Math.floor(nowMillis / 1000);
  const {next, action, retry} = renewOwner(state, now, input.LeaseSeconds);
  if (action === "Renew" && next.expiresAt <= state.expiresAt) {
    return groupResult(state, "Hold", Math.min(retry, state.expiresAt - now));
  }
  if (next !== state) await storage.put(groupKey(scope), next);
  return groupResult(next, action, retry);
}

async function groupOperation(storage, env, req, site) {
  const scope = req.Scope;
  if (req.Op === "Groups.Unreserve") {
    if (!site.groupAdmin) throw new Fault("Forbidden");
    const unreserved = await storage.get(unreservedKey(scope));
    if (unreserved) return groupResult(unreserved, "Released");
  }
  const state = await readGroup(storage, scope, site, req.Op === "Failover.DecideV2" || req.Op === "Failover.DecideV3");
  switch (req.Op) {
    case "Failover.Decide":
    case "Failover.DecideV2":
    case "Failover.DecideV3":
      return decide(storage, env, req, site, state);
    case "Failover.Renew":
      return renewPublishedOwner(storage, req, site, state);
    case "Failover.Confirm": {
      const input = req.Input;
      if (!isObject(input) || !hasFingerprint(input.ConfigurationFingerprint)) throw new Fault("Invalid");
      await requireSiteTunnel(storage, scope, site);
      checkEpoch(state, scope, site);
      if (!canPublish(state, Date.now()) || state.proposedFingerprint !== input.ConfigurationFingerprint) throw new Fault("Conflict");
      if (state.proposalPending || state.cutoverPending) {
        const confirmed = { ...state, confirmedFingerprint: state.proposedFingerprint };
        delete confirmed.proposalPending;
        delete confirmed.cutoverPending;
        delete confirmed.gateExpiresAtMillis;
        await storage.put(groupKey(scope), confirmed);
      }
      return evidenceResult(groupResult(state, "Hold"), state, "Match");
    }
    case "Failover.Inspect": {
      // A last owner can clean up an expired epoch until an acquisition replaces it.
      const own = matchesOwner(state, scope, site);
      const action = own ? "Hold" : state?.released ? "Released" : "Wait";
      const result = groupResult(state, action);
      const now = Date.now();
      if (own && !scope.Cleanup && isLive(state, Math.floor(now / 1000)) && canPublish(state, now)) result.PublicationAllowed = true;
      return result;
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
      if (state.confirmedFingerprint) released.confirmedFingerprint = state.confirmedFingerprint;
      if (state.matchRequired) released.matchRequired = true;
      if (state.healthAware) released.healthAware = true;
      if (state.cooldowns) released.cooldowns = state.cooldowns;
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
  const deletion = publicDeletes.has(req.Op);
  const cleanup = scope.Cleanup === true;
  if (cleanup && !deletion) throw new Fault("Conflict");
  const allowExpired = deletion && (!state?.matchRequired || cleanup);
  checkEpoch(state, scope, site, allowExpired);
  await requireSiteTunnel(storage, scope, site);
  if (!cleanup && !canPublish(state, Date.now())) throw new Fault("Conflict");
  if (state.matchRequired && !cleanup) {
    const fingerprint = state.proposedFingerprint ?? state.confirmedFingerprint;
    if (!fingerprint || scope.ConfigurationFingerprint !== fingerprint) throw new Fault("Conflict");
  }
  const family = touchedFamily(req.Op);
  let touched = state[family];
  if (state.healthAware && !cleanup) env = { ...env, cfPublicationDeadline: publicationDeadline(state) };
  return publish(storage, env, req, site, async () => {
    checkEpoch(state, scope, site, allowExpired);
    if (!cleanup && !canPublish(state, Date.now())) throw new Fault("Conflict");
    if (!touched) {
      await storage.put(groupKey(scope), { ...state, [family]: true });
      touched = true;
    }
  });
}

async function standaloneOperation(storage, env, req, site) {
  const scope = req.Scope;
  if (req.Op === "Failover.Decide" || req.Op === "Failover.DecideV2" || req.Op === "Failover.DecideV3" || req.Op === "Failover.Confirm" ||
      req.Op === "Failover.Renew" || req.Op === "Groups.Unreserve") throw new Fault("Invalid");
  const retirementKey = retiredKey(scope, site);
  const retired = await storage.get(retirementKey);
  if (retired && (req.Op === "Failover.Inspect" || req.Op === "Failover.Release")) return groupResult(undefined, "Released");
  const claim = await storage.get(hostKey(scope));
  const claimed = Boolean(claim?.group || claim?.site);
  const own = claimed && matchesClaim(claim, scope, site);
  if (isGroup(scope.UID)) {
    const reserved = await storage.get(groupKey({ Group: scope.UID }));
    // DNS and Access ownership markers share a namespace for group IDs and standalone UIDs.
    // An existing standalone claim at another hostname can continue to use its UID.
    if (reserved !== undefined && (!own || reserved?.hostname === scope.Hostname)) throw new Fault("Forbidden");
  }
  if (req.Op === "Failover.Inspect") return groupResult(own ? claim : undefined, own ? "Hold" : "Wait");
  if (req.Op === "Failover.Release") {
    await assertPublicReleased(storage, env, req, site, releaseChecks(req, own ? claim : undefined));
    const writes = { [retirementKey]: true };
    if (own) writes[hostKey(scope)] = {};
    await storage.put(writes);
    return groupResult(undefined, "Released");
  }
  if (publicReads.has(req.Op)) return publish(storage, env, req, site);
  if (retired || (claimed && !own) || (scope.Cleanup && !publicDeletes.has(req.Op))) throw new Fault("Conflict");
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
    if (req.Op === "Failover.Switchover") return switchover(storage, env, req, site);
    return scope.Group ? groupOperation(storage, env, req, site) : standaloneOperation(storage, env, req, site);
  }
  if (scope.Kind === "AccessPolicy") return publish(storage, env, req, site);
  return tunnels(storage, env, req, site);
}
