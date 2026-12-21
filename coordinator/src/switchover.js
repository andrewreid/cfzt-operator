import { authorizesSwitchover } from "./auth.js";
import { hasFingerprint } from "./failover-evidence.js";
import { canPublish, publicationDeadline } from "./failover-health.js";
import { groupKey, hostKey, isLive } from "./failover-lease.js";
import { Fault } from "./fault.js";
import { verifySite } from "./switchover-verification.js";
import { isID, isObject } from "./validation.js";

const maxDurationMs = 60 * 60 * 1000;
const proofBudgetMs = 5000;

function parseInput(req, site) {
  const input = req.Input;
  const scope = req.Scope;
  if (!site.switchover) throw new Fault("Forbidden");
  if (!isObject(input) || Object.keys(input).length !== 4 || !["Start", "Poll", "Cancel"].includes(input.Action) ||
      !isID(input.RequestID) || !isID(input.TargetSite) || input.TargetSite === site.id ||
      !Number.isSafeInteger(input.DeadlineMillis) || input.DeadlineMillis <= 0 || !scope.Group ||
      !scope.Generation || !scope.TunnelID || !hasFingerprint(scope.ConfigurationFingerprint) ||
      scope.Cleanup === true || scope.Hostname.startsWith("*.")) throw new Fault("Invalid");
  return {
    action: input.Action,
    key: `switchover:${site.id}:${input.RequestID}`,
    binding: {
      scope: {
        Kind: scope.Kind, UID: scope.UID, TunnelID: scope.TunnelID, Hostname: scope.Hostname, Group: scope.Group,
        Generation: scope.Generation, ConfigurationFingerprint: scope.ConfigurationFingerprint,
      },
      sourceID: site.id,
      targetID: input.TargetSite,
      deadline: input.DeadlineMillis,
    },
  };
}

function sameBinding(left, right) {
  return left.sourceID === right.sourceID && left.targetID === right.targetID && left.deadline === right.deadline &&
    Object.keys(right.scope).every((key) => left.scope[key] === right.scope[key]);
}

function result(receipt, reason = receipt.reason) {
  return {
    Phase: receipt.phase,
    Reason: reason,
    TargetTunnelID: receipt.target?.tunnelID ?? "",
    TargetGeneration: receipt.target?.generation ?? 0,
  };
}

function matches(state, scope, siteID, now) {
  return isLive(state, Math.floor(now / 1000)) && state.hostname === scope.Hostname && state.owner === siteID &&
    state.uid === scope.UID && state.tunnelID === scope.TunnelID && state.generation === scope.Generation;
}

function confirmed(state, scope, now) {
  return state?.healthAware === true && state.matchRequired === true && state.dns === true &&
    !state.cutoverPending && !state.proposalPending && canPublish(state, now) &&
    state.confirmedFingerprint === scope.ConfigurationFingerprint && state.proposedFingerprint === scope.ConfigurationFingerprint;
}

async function inspect(storage, scope, siteID) {
  const [state, claim, tunnel] = await Promise.all([
    storage.get(groupKey(scope)), storage.get(hostKey(scope)), storage.get(`tunnel:${scope.TunnelID}`),
  ]);
  return { state, owned: claim?.group === scope.Group && tunnel?.site === siteID };
}

async function prove(storage, env, scope, siteID, state, deadline) {
  // Keep the account slot available for lease renewals between proof attempts.
  const cfDeadline = Math.min(Date.now() + proofBudgetMs, env.cfDeadline ?? Infinity, deadline,
    state.expiresAt * 1000, publicationDeadline(state));
  return verifySite(storage, { ...env, cfDeadline }, scope, siteID, scope.TunnelID);
}

async function finish(storage, key, receipt, state, phase, reason) {
  const completed = { ...receipt, phase, reason };
  const writes = { [key]: completed };
  if (state?.switchover?.key === key) {
    const { switchover, ...next } = state;
    writes[groupKey(receipt.binding.scope)] = next;
  }
  await storage.put(writes);
  return result(completed);
}

function expire(storage, key, receipt, state) {
  return receipt.target
    ? finish(storage, key, receipt, state, "Uncertain", "VerificationDeadlineExceeded")
    : finish(storage, key, receipt, state, "TimedOut", "DeadlineExceeded");
}

async function start(storage, env, key, binding) {
  const { scope, sourceID, targetID, deadline } = binding;
  if (!authorizesSwitchover(env, scope, sourceID, targetID)) throw new Fault("Forbidden");
  const receipt = { binding, phase: "AwaitingTarget", reason: "WaitingForTarget" };
  const before = await inspect(storage, scope, sourceID);
  const now = Date.now();
  if (now >= deadline) return expire(storage, key, receipt, before.state);
  if (!before.owned || !matches(before.state, scope, sourceID, now) || !confirmed(before.state, scope, now)) {
    return finish(storage, key, receipt, before.state, "Failed", "SourceNotServing");
  }
  const previous = before.state.switchover;
  if (previous?.deadline > now && previous.generation === before.state.generation) {
    return finish(storage, key, receipt, before.state, "Failed", "SwitchoverInProgress");
  }

  const verified = await prove(storage, env, scope, sourceID, before.state, deadline);
  const after = await inspect(storage, scope, sourceID);
  const createdAt = Date.now();
  if (createdAt >= deadline) return expire(storage, key, receipt, after.state);
  if (!after.owned || !matches(after.state, scope, sourceID, createdAt) || !confirmed(after.state, scope, createdAt)) {
    return finish(storage, key, receipt, after.state, "Failed", "SourceChanged");
  }
  if (!verified) return finish(storage, key, receipt, after.state, "Failed", "SourceVerificationFailed");
  await storage.put({
    [key]: receipt,
    [groupKey(scope)]: { ...after.state, switchover: { key, sourceID, targetID, deadline, createdAt, generation: scope.Generation } },
  });
  return result(receipt);
}

async function progress(storage, env, key, receipt) {
  const { binding, target } = receipt;
  const { sourceID, targetID, deadline } = binding;
  const siteID = target ? targetID : sourceID;
  const scope = target
    ? { ...binding.scope, UID: target.uid, TunnelID: target.tunnelID, Generation: target.generation }
    : binding.scope;
  const before = await inspect(storage, scope, siteID);
  const now = Date.now();
  if (now >= deadline) return expire(storage, key, receipt, before.state);
  const exact = before.owned && matches(before.state, scope, siteID, now);
  const stable = confirmed(before.state, scope, now);
  if (!target) {
    if (!exact || !stable || before.state.switchover?.key !== key) {
      return finish(storage, key, receipt, before.state, "Failed", "SourceChanged");
    }
    return result(receipt);
  }
  if (!exact) return finish(storage, key, receipt, before.state, "Uncertain", "TargetSuperseded");
  if (!stable) return result(receipt, "WaitingForConfirmation");

  const verified = await prove(storage, env, scope, siteID, before.state, deadline);
  const after = await inspect(storage, scope, siteID);
  const doneAt = Date.now();
  if (doneAt >= deadline) return expire(storage, key, receipt, after.state);
  if (!after.owned || !matches(after.state, scope, siteID, doneAt)) {
    return finish(storage, key, receipt, after.state, "Uncertain", "TargetSuperseded");
  }
  if (!verified || !confirmed(after.state, scope, doneAt)) return result(receipt, "TargetVerificationPending");
  return finish(storage, key, receipt, after.state, "Succeeded", "SwitchoverVerified");
}

export async function switchover(storage, env, req, site) {
  const { action, key, binding } = parseInput(req, site);
  const receipt = await storage.get(key);
  if (!receipt) {
    if (action === "Poll") throw new Fault("NotFound");
    if (binding.deadline - Date.now() > maxDurationMs) throw new Fault("Invalid");
    if (action === "Start") return start(storage, env, key, binding);
    return finish(storage, key, { binding }, undefined, "Cancelled", "Cancelled");
  }
  if (!sameBinding(receipt.binding, binding)) throw new Fault("Conflict");
  if (receipt.phase !== "AwaitingTarget" && receipt.phase !== "Verifying") return result(receipt);
  if (action !== "Cancel") return progress(storage, env, key, receipt);
  const state = await storage.get(groupKey(binding.scope));
  if (Date.now() >= binding.deadline) return expire(storage, key, receipt, state);
  return receipt.target
    ? finish(storage, key, receipt, state, "Uncertain", "CancelledAfterTransfer")
    : finish(storage, key, receipt, state, "Cancelled", "Cancelled");
}

export async function pendingSwitchover(storage, env, state, scope, site) {
  const pending = state?.switchover;
  // A decision queued during source verification needs to retry after the intent is durable.
  if (!pending || pending.targetID !== site.id || pending.generation !== state.generation ||
      pending.deadline <= Date.now() || (env.cfRequestStartedAt ?? Infinity) <= pending.createdAt ||
      !authorizesSwitchover(env, scope, pending.sourceID, site.id)) return;

  const receipt = await storage.get(pending.key);
  if (receipt?.phase !== "AwaitingTarget") return;
  const { scope: source, sourceID, deadline } = receipt.binding;
  const tunnel = await storage.get(`tunnel:${source.TunnelID}`);
  const now = Date.now();
  if (tunnel?.site !== sourceID || deadline <= now || !matches(state, source, sourceID, now) || !confirmed(state, source, now)) return;
  return receipt;
}

export function transferSwitchover(state, next, receipt) {
  const { key } = state.switchover;
  return {
    next: { ...next, switchover: { ...state.switchover, generation: next.generation } },
    write: [key, {
      ...receipt, phase: "Verifying", reason: "WaitingForConfirmation",
      target: { uid: next.uid, tunnelID: next.tunnelID, generation: next.generation },
    }],
  };
}
