const collectionMillis = 5000;

function sameBinding(left, right) {
  return left.uid === right.uid && left.tunnelID === right.tunnelID && left.fingerprint === right.fingerprint;
}

function highestPriority(candidates) {
  return candidates.reduce((best, candidate) => {
    if (!best || best.priority < candidate.priority || best.priority === candidate.priority && candidate.siteID < best.siteID) {
      return candidate;
    }
    return best;
  }, undefined);
}

export function removeCandidate(election, siteID) {
  if (!election?.candidates.some((candidate) => candidate.siteID === siteID)) return election;
  return { ...election, candidates: election.candidates.filter((candidate) => candidate.siteID !== siteID) };
}

export function elect(election, candidate, nowMillis, knownSites) {
  let start = election?.start ?? nowMillis;
  let candidates = election?.candidates ?? [];
  let collecting = nowMillis < start + collectionMillis;
  const eligible = candidates.filter((entry) => entry.validUntil > nowMillis &&
    (!knownSites || knownSites.includes(entry.siteID)) &&
    (entry.siteID !== candidate.siteID || collecting || sameBinding(entry, candidate)));
  if (eligible.length !== candidates.length) candidates = eligible;

  if (!collecting && (!candidates.length || nowMillis >= start + 2 * collectionMillis)) {
    start = nowMillis;
    candidates = [];
    collecting = true;
  }

  const close = start + collectionMillis;
  const end = close + collectionMillis;
  if (collecting) {
    const entry = { ...candidate, validUntil: Math.min(candidate.validUntil, end) };
    const previous = candidates.find((other) => other.siteID === candidate.siteID);
    if (!previous || !sameBinding(previous, entry) || previous.priority !== entry.priority || previous.validUntil !== entry.validUntil) {
      candidates = [...candidates.filter((other) => other.siteID !== candidate.siteID), entry];
    }
    return {
      election: election?.candidates === candidates ? election : { start, candidates },
      retry: Math.ceil((close - nowMillis) / 1000),
    };
  }

  const winner = highestPriority(candidates);
  return {
    election: election.candidates === candidates ? election : { start, candidates },
    won: winner.siteID === candidate.siteID,
    retry: Math.ceil((Math.min(end, winner.validUntil) - nowMillis) / 1000),
  };
}
