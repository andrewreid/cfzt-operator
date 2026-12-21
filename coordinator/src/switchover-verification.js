import { hasManagedTunnelCNAME } from "./public.js";
import { canonicalHostname, isGroup, isID, isObject } from "./validation.js";

const probeTimeoutMs = 3000;

function endpoint(hostname) {
  if (hostname.startsWith("*.") || /^[\d.]+$/.test(hostname)) throw new Error();
  const url = new URL(`https://${hostname}/.well-known/cfzt-site`);
  // URL parsing can reinterpret dotted numeric names as IP addresses.
  if (url.hostname !== hostname) throw new Error();
  return url;
}

function accessHeaders(raw, hostname) {
  if (raw === undefined) return {};
  if (typeof raw !== "string") throw new Error();
  const tokens = JSON.parse(raw);
  if (!isObject(tokens)) throw new Error();
  for (const [host, token] of Object.entries(tokens)) {
    if (canonicalHostname(host) !== host || !isObject(token) || Object.keys(token).length !== 2
      || ![token.clientId, token.clientSecret].every((value) => typeof value === "string" && value.length > 0 && !/[^!-~]/.test(value))) {
      throw new Error();
    }
    endpoint(host);
  }
  if (!Object.hasOwn(tokens, hostname)) return {};
  const { clientId, clientSecret } = tokens[hostname];
  return { "CF-Access-Client-Id": clientId, "CF-Access-Client-Secret": clientSecret };
}

// The caller must establish current group authority before using this proof.
export async function verifySite(storage, env, scope, siteID, tunnelID) {
  try {
    const deadline = env.cfDeadline ?? Infinity;
    if (!isGroup(scope.Group) || !isID(siteID) || !isID(tunnelID) || Date.now() >= deadline) return false;
    const hostname = canonicalHostname(scope.Hostname);
    const url = endpoint(hostname);
    const credentials = accessHeaders(env.SWITCHOVER_ACCESS_JSON, hostname);
    if (!await hasManagedTunnelCNAME(storage, env, hostname, scope.Group, tunnelID)) return false;

    const nonce = crypto.randomUUID();
    const remaining = Math.min(probeTimeoutMs, deadline - Date.now());
    if (remaining <= 0) return false;
    const signal = AbortSignal.timeout(remaining);
    const response = await fetch(url, {
      method: "GET", headers: { ...credentials, "X-Cfzt-Nonce": nonce },
      redirect: "error", cache: "no-store", signal,
    });
    void response.body?.cancel().catch(() => {});
    return !signal.aborted && Date.now() < deadline && !response.redirected && response.status === 200
      && response.headers.get("X-Cfzt-Site") === siteID && response.headers.get("X-Cfzt-Nonce") === nonce;
  } catch {
    // Fetch and parsing errors can include upstream details or credentials.
    return false;
  }
}
