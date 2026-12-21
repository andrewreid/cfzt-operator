import { Fault } from "./fault.js";
import { allowsAllGroups, authorizesGroup, authorizesHostname, canonicalHostname, isGroup, isID, isObject } from "./validation.js";

function configuredSites(env) {
  if (!isID(env.ACCOUNT_ID) || typeof env.SITES_JSON !== "string") throw new Fault("Unavailable");
  try {
    const sites = JSON.parse(env.SITES_JSON);
    const ids = new Set();
    const digests = new Set();
    if (!Array.isArray(sites) || sites.length === 0) throw new Error();
    return sites.map((entry) => {
      if (!isObject(entry) || !isID(entry.id) || ids.has(entry.id) ||
          typeof entry.tokenSHA256 !== "string" || !/^[0-9a-f]{64}$/.test(entry.tokenSHA256) || digests.has(entry.tokenSHA256) ||
          !Array.isArray(entry.groups) || !(allowsAllGroups(entry.groups) || entry.groups.every(isGroup)) || !Array.isArray(entry.suffixes)) {
        throw new Error();
      }
      const suffixes = entry.suffixes.map(canonicalHostname);
      if (suffixes.some((suffix) => suffix.startsWith("*.")) ||
          [entry.policyAdmin, entry.force, entry.groupAdmin, entry.switchover].some((flag) => flag !== undefined && typeof flag !== "boolean")) {
        throw new Error();
      }
      ids.add(entry.id);
      digests.add(entry.tokenSHA256);
      return {
        id: entry.id,
        groups: entry.groups,
        suffixes,
        policyAdmin: entry.policyAdmin === true,
        force: entry.force === true,
        groupAdmin: entry.groupAdmin === true,
        switchover: entry.switchover === true,
        digest: Uint8Array.from(entry.tokenSHA256.match(/../g), (byte) => Number.parseInt(byte, 16)),
      };
    });
  } catch {
    throw new Fault("Unavailable");
  }
}

export function authorizesSwitchover(env, scope, sourceID, targetID) {
  const sites = configuredSites(env);
  const permitsScope = (site) => authorizesGroup(site, scope.Group) && authorizesHostname(site, scope.Hostname);
  const source = sites.find((site) => site.id === sourceID);
  const target = sites.find((site) => site.id === targetID);
  return source?.switchover === true && permitsScope(source) && permitsScope(target);
}

function equalDigests(left, right) {
  // Workers provides this Web Crypto extension. Keep Node's test path portable.
  if (crypto.subtle.timingSafeEqual) return crypto.subtle.timingSafeEqual(left, right);
  let difference = 0;
  for (let i = 0; i < left.length; i++) difference |= left[i] ^ right[i];
  return difference === 0;
}

export async function authorize(env, authorization) {
  const token = /^Bearer ([a-zA-Z0-9_-]{43,128})$/i.exec(authorization ?? "")?.[1];
  if (!token) throw new Fault("Forbidden");
  const sites = configuredSites(env);
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(token)));
  let authenticated;
  for (const { digest: expected, ...site } of sites) {
    if (equalDigests(digest, expected)) authenticated = site;
  }
  if (!authenticated) throw new Fault("Forbidden");
  return {
    ...authenticated,
    accountGroups: [...new Set(sites.flatMap((site) => site.groups).filter(isGroup))],
    accountSiteIDs: sites.map((site) => site.id),
  };
}
