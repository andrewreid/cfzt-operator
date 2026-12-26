import { ingressPathLiteral } from "./configurations.js";
import { Fault } from "./fault.js";
import { isID } from "./validation.js";

const teamPattern = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$(?![\s\S])/;
const audPattern = /^[a-f0-9]{64}$(?![\s\S])/;

export const validAccessTeam = (team) => typeof team === "string" && teamPattern.test(team);
export const validAccessAud = (aud) => typeof aud === "string" && audPattern.test(aud);

export function routeAccessKey(tunnelID, hostname, appID) {
  return `route-access:${tunnelID}:${hostname}:${appID}`;
}

export function routeBypassStateKey(hostname, appID) {
  return `route-bypass:${hostname}:${appID}`;
}

export function routeBypassKey(tunnelID, hostname, appID) {
  return `${routeBypassStateKey(hostname, appID)}:${tunnelID}`;
}

export async function readRouteBypass(storage, tunnelID, hostname, appID) {
  const [approvedEpoch, state] = await Promise.all([
    storage.get(routeBypassKey(tunnelID, hostname, appID)), storage.get(routeBypassStateKey(hostname, appID)),
  ]);
  // A matching app snapshot can be approved by several tunnels over time.
  // Replacing or deleting the epoch revokes all earlier approvals at once.
  if (isID(approvedEpoch) && approvedEpoch === state?.epoch) return state;
}

function coversIngress(domains, hostname, path) {
  if (domains.includes(hostname)) return true;
  if (!path) return false;
  const {literal} = ingressPathLiteral(path);
  const target = `${hostname}${literal}`;
  return domains.some((domain) => target === domain || target.startsWith(`${domain}/`));
}

export async function applyIngressAccess(storage, tunnelID, ingress) {
  const proofs = new Map();
  for (const rule of ingress) {
    if (!rule.AccessAppID) continue;
    const key = rule.AccessBypass ? routeBypassKey(tunnelID, rule.hostname, rule.AccessAppID) :
      routeAccessKey(tunnelID, rule.hostname, rule.AccessAppID);
    if (!proofs.has(key)) {
      const proof = rule.AccessBypass ? await readRouteBypass(storage, tunnelID, rule.hostname, rule.AccessAppID) : await storage.get(key);
      proofs.set(key, proof);
    }
    const proof = proofs.get(key);
    if (!Array.isArray(proof?.domains) || !coversIngress(proof.domains, rule.hostname, rule.path)) {
      throw new Fault("AccessPending");
    }
    if (rule.AccessBypass) {
      if (!Array.isArray(proof.excludedDomains) ||
          coversIngress(proof.excludedDomains, rule.hostname, rule.path)) throw new Fault("AccessPending");
    } else {
      if (!validAccessTeam(proof.teamName) || !validAccessAud(proof.aud)) throw new Fault("AccessPending");
      rule.originRequest = {...rule.originRequest, access: {required: true, teamName: proof.teamName, audTag: [proof.aud]}};
    }
    delete rule.AccessAppID;
    delete rule.AccessBypass;
  }
}
