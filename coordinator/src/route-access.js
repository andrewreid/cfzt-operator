import { ingressPathLiteral } from "./configurations.js";
import { Fault } from "./fault.js";

const teamPattern = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$(?![\s\S])/;
const audPattern = /^[a-f0-9]{64}$(?![\s\S])/;

export const validAccessTeam = (team) => typeof team === "string" && teamPattern.test(team);
export const validAccessAud = (aud) => typeof aud === "string" && audPattern.test(aud);

export function routeAccessKey(tunnelID, hostname, appID) {
  return `route-access:${tunnelID}:${hostname}:${appID}`;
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
    const key = routeAccessKey(tunnelID, rule.hostname, rule.AccessAppID);
    if (!proofs.has(key)) proofs.set(key, await storage.get(key));
    const proof = proofs.get(key);
    if (!validAccessTeam(proof?.teamName) || !validAccessAud(proof?.aud) ||
        !Array.isArray(proof.domains) || !coversIngress(proof.domains, rule.hostname, rule.path)) {
      throw new Fault("AccessPending");
    }
    rule.originRequest = {...rule.originRequest, access: {required: true, teamName: proof.teamName, audTag: [proof.aud]}};
    delete rule.AccessAppID;
  }
}
