import { Fault } from "./fault.js";
import { propose } from "./failover-evidence.js";

export function hostKey(scope) {
  return `host:${scope.Hostname}`;
}

export function groupKey(scope) {
  return `group:${scope.Group}`;
}

export function isLive(state, now) {
  return Boolean(state?.owner && state.expiresAt > now);
}

export function nextGeneration(state) {
  const generation = (state?.generation ?? 0) + 1;
  if (!Number.isSafeInteger(generation)) throw new Fault("Unavailable");
  return generation;
}

export function acquisitionGeneration(state) {
  return state.acquisitionGeneration ?? state.generation;
}

export function fenceOwner(state) {
  // An existing binding may predate acquisition generations. Anchor it at its
  // current generation before the first publication fence after the upgrade.
  return { ...state, acquisitionGeneration: acquisitionGeneration(state), generation: nextGeneration(state) };
}

export function renewOwner(state, now, seconds) {
  const retry = state.renewedAt + Math.ceil((state.expiresAt - state.renewedAt) / 2) - now;
  return retry > 0
    ? { next: state, action: "Hold", retry }
    : { next: { ...state, renewedAt: now, expiresAt: now + seconds }, action: "Renew", retry: Math.ceil(seconds / 2) };
}

export function acquireOwner(state, scope, site, evidence, now, seconds) {
  const generation = nextGeneration(state);
  let next = {
    hostname: scope.Hostname,
    owner: site.id,
    uid: scope.UID,
    tunnelID: scope.TunnelID,
    generation,
    acquisitionGeneration: generation,
    renewedAt: now,
    expiresAt: now + seconds,
    dns: true,
    access: state?.access === true,
  };
  if (evidence) {
    if (state?.confirmedFingerprint) next.confirmedFingerprint = state.confirmedFingerprint;
    if (state?.matchRequired) next.matchRequired = true;
    if (state?.proposalPending) next.proposalPending = true;
    next = propose(next, evidence);
  }
  return next;
}
