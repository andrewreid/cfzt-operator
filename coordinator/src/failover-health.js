import { Fault } from "./fault.js";
import { elect, removeCandidate } from "./failover-election.js";
import { acquisitionAllowed, propose } from "./failover-evidence.js";
import { acquireOwner, nextGeneration, renewOwner } from "./failover-lease.js";

export function parseHealth(input, evidence) {
  const healthState = input.HealthState === undefined ? "Unknown" : input.HealthState;
  const expiresAtMillis = input.HealthExpiresAtMillis === undefined ? 0 : input.HealthExpiresAtMillis;
  const priority = input.Priority === undefined ? 0 : input.Priority;
  const cooldownSeconds = input.CooldownSeconds;
  const maintenance = input.Maintenance === undefined ? false : input.Maintenance;
  if (!evidence.requireMatch || !["Healthy", "Unhealthy", "Unknown", ""].includes(healthState) ||
      !Number.isSafeInteger(expiresAtMillis) || expiresAtMillis < 0 ||
      !Number.isSafeInteger(priority) || priority < 0 || priority > 1000 ||
      !Number.isSafeInteger(cooldownSeconds) || cooldownSeconds < 1 || cooldownSeconds > 86400 ||
      typeof maintenance !== "boolean") throw new Fault("Invalid");
  return { healthState, expiresAtMillis, priority, cooldownSeconds, maintenance };
}

export function publicationDeadline(state) {
  return Math.min(state.healthExpiresAtMillis ?? 0, state.cutoverPending ? state.gateExpiresAtMillis ?? Infinity : Infinity);
}

export function canPublish(state, nowMillis) {
  return !state.publicationSuspended && !state.draining && (!state.healthAware || publicationDeadline(state) > nowMillis);
}

export function cooldownUntil(state, site, now) {
  const until = state?.cooldowns?.find((entry) => entry.siteID === site.id)?.until;
  return until > now ? until : 0;
}

function suspendPublication(state) {
  if (state.publicationSuspended) return state;
  const next = { ...state, publicationSuspended: true, generation: nextGeneration(state) };
  delete next.healthExpiresAtMillis;
  delete next.gateExpiresAtMillis;
  return next;
}

function maintainOwner(state, evidence, health, assessment, nowMillis, now, seconds, retryLive, force) {
  if (state.draining || assessment === "Unhealthy") {
    const next = state.draining ? state : { ...suspendPublication(state), draining: true };
    return { next, action: "Drain", retry: retryLive, decision: "Draining", consumeForce: force };
  }

  let decision;
  if (assessment !== "Healthy") decision = "HealthUnknown";
  else if (!evidence.fingerprint || state.cutoverPending && evidence.fingerprint !== state.proposedFingerprint) {
    decision = "ConfigurationBlocked";
  } else if (state.cutoverPending && (evidence.blockAcquisition || health.maintenance)) decision = "Ineligible";
  const lease = decision && state.cutoverPending
    ? { next: state, action: "Hold", retry: retryLive }
    : renewOwner(state, now, seconds);
  if (decision) {
    return { ...lease, next: suspendPublication(lease.next), decision, consumeForce: force };
  }

  const proposed = propose(lease.next, evidence);
  const replaced = state.proposedFingerprint && state.proposedFingerprint !== proposed.proposedFingerprint;
  const fence = !state.healthAware || !canPublish(state, nowMillis) || replaced;
  const gateExpiry = state.cutoverPending ? evidence.expiresAtMillis : undefined;
  let next = proposed;
  if (fence || health.expiresAtMillis !== state.healthExpiresAtMillis || health.cooldownSeconds !== state.cooldownSeconds ||
      gateExpiry !== state.gateExpiresAtMillis) {
    next = { ...proposed, healthAware: true, healthExpiresAtMillis: health.expiresAtMillis, cooldownSeconds: health.cooldownSeconds };
    delete next.publicationSuspended;
    if (gateExpiry === undefined) delete next.gateExpiresAtMillis;
    else next.gateExpiresAtMillis = gateExpiry;
    if (fence) next.generation = nextGeneration(state);
  }
  return { ...lease, next, decision: "Serving", consumeForce: force };
}

function dropCandidate(state, siteID) {
  const election = removeCandidate(state?.election, siteID);
  return election === state?.election ? state : { ...state, election };
}

function acquire(state, scope, site, evidence, health, now, seconds, force) {
  const next = {
    ...acquireOwner(state, scope, site, evidence, now, seconds),
    healthAware: true,
    healthExpiresAtMillis: health.expiresAtMillis,
    cooldownSeconds: health.cooldownSeconds,
    cutoverPending: true,
  };
  if (evidence.expiresAtMillis !== undefined) next.gateExpiresAtMillis = evidence.expiresAtMillis;
  const knownSites = site.accountSiteIDs;
  const cooldowns = (state?.cooldowns ?? []).filter((entry) => entry.until > now && entry.siteID !== site.id &&
    entry.siteID !== state.owner && (!knownSites || knownSites.includes(entry.siteID)));
  if (state?.healthAware && state.owner && state.owner !== site.id && (!knownSites || knownSites.includes(state.owner))) {
    cooldowns.push({ siteID: state.owner, until: now + state.cooldownSeconds });
  }
  if (cooldowns.length) next.cooldowns = cooldowns;
  return { next, action: "Acquire", retry: Math.ceil(seconds / 2), decision: "Serving", consumeForce: force };
}

export function decideHealth(state, scope, site, evidence, health, { live, own, force, switchover, nowMillis, seconds }) {
  const now = Math.floor(nowMillis / 1000);
  const assessment = health.expiresAtMillis > nowMillis ? health.healthState : "Unknown";
  const retry = Math.ceil(seconds / 2);
  const retryLive = live ? Math.min(state.expiresAt - now, retry) : retry;
  if (live && own) return maintainOwner(state, evidence, health, assessment, nowMillis, now, seconds, retryLive, force);

  if (assessment !== "Healthy" || health.maintenance || evidence.blockAcquisition) {
    return { next: dropCandidate(state, site.id), action: "Blocked", retry: retryLive, decision: "Ineligible" };
  }
  const canMigrate = state?.healthAware || (!state?.confirmedFingerprint && force);
  if (!canMigrate || !acquisitionAllowed(state, evidence, live, own, force)) {
    return { next: dropCandidate(state, site.id), action: "Blocked", retry: retryLive, decision: "ConfigurationBlocked" };
  }
  if (force || switchover) return acquire(state, scope, site, evidence, health, now, seconds, force);

  const cooldown = cooldownUntil(state, site, now);
  if (cooldown) {
    return { next: dropCandidate(state, site.id), action: "Blocked", retry: Math.min(cooldown - now, 5), decision: "Cooldown" };
  }
  if (live) return { next: state, action: "Wait", retry: retryLive, decision: "Waiting" };

  const candidate = {
    siteID: site.id,
    uid: scope.UID,
    tunnelID: scope.TunnelID,
    fingerprint: evidence.fingerprint,
    priority: health.priority,
    validUntil: Math.min(health.expiresAtMillis, evidence.expiresAtMillis ?? Infinity),
  };
  const election = elect(state.election, candidate, nowMillis, site.accountSiteIDs);
  if (election.won) return acquire(state, scope, site, evidence, health, now, seconds, force);
  return {
    next: election.election === state.election ? state : { ...state, election: election.election },
    action: "Blocked",
    retry: election.retry,
    decision: "Electing",
  };
}
