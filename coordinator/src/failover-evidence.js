import { Fault } from "./fault.js";

export function hasFingerprint(value) {
  return typeof value === "string" && value.length === 67 && /^v1:[0-9a-f]{64}$/.test(value);
}

export function parseEvidence(input) {
  const fingerprint = input.ConfigurationFingerprint === undefined ? "" : input.ConfigurationFingerprint;
  const expiresAtMillis = input.EvidenceExpiresAtMillis;
  if ((fingerprint !== "" && !hasFingerprint(fingerprint)) ||
      (input.RequireMatch !== undefined && typeof input.RequireMatch !== "boolean") ||
      (input.BlockAcquisition !== undefined && typeof input.BlockAcquisition !== "boolean") ||
      (expiresAtMillis !== undefined && (!Number.isSafeInteger(expiresAtMillis) || expiresAtMillis <= 0))) {
    throw new Fault("Invalid");
  }
  return { fingerprint, requireMatch: input.RequireMatch === true, blockAcquisition: input.BlockAcquisition === true, expiresAtMillis };
}

export function configurationResult(state, evidence) {
  if (!evidence) return undefined;
  if (!evidence.fingerprint) return "Unknown";
  if (state?.matchRequired && !evidence.requireMatch) return "Mismatch";
  if (state?.proposalPending) return "Pending";
  if (!state?.confirmedFingerprint) return evidence.requireMatch ? "BootstrapRequired" : "Unknown";
  return state.confirmedFingerprint === evidence.fingerprint ? "Match" : "Mismatch";
}

export function evidenceResult(result, state, configuration) {
  if (!configuration) return result;
  return { ...result, ConfigurationResult: configuration, MatchRequired: state?.matchRequired === true };
}

export function acquisitionAllowed(state, evidence, live, own, force) {
  if (!evidence) return !state?.matchRequired;
  if (!evidence.fingerprint || evidence.blockAcquisition || (state?.matchRequired && !evidence.requireMatch)) return false;
  if (!evidence.requireMatch) return true;
  const result = configurationResult(state, evidence);
  if (result === "Pending") return !live && own && state.proposedFingerprint === evidence.fingerprint;
  return result === "Match" || (result === "BootstrapRequired" && !live && force);
}

export function propose(state, evidence) {
  if (!evidence?.fingerprint || (state.matchRequired && !evidence.requireMatch)) return state;
  if (state.proposedFingerprint === evidence.fingerprint && (!evidence.requireMatch || state.matchRequired)) return state;
  const proposed = { ...state, proposedFingerprint: evidence.fingerprint };
  // A partial publication remains pending even if the owner reverts to the last confirmed fingerprint.
  if (state.proposalPending || state.confirmedFingerprint !== evidence.fingerprint) proposed.proposalPending = true;
  if (evidence.requireMatch) proposed.matchRequired = true;
  return proposed;
}
