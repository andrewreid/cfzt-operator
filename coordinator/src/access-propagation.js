import { api } from "./api.js";
import { canonicalHostname, isID } from "./validation.js";

const policyDecisions = new Set(["allow", "deny", "bypass", "non_identity"]);
const accessIssuer = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.cloudflareaccess\.com$/;
const probeBudgetMs = 6000;
const probeConcurrency = 3;

export const validAccessDecision = (decision) => policyDecisions.has(decision);

async function policyDecision(env, reads, policy) {
  if (!isID(policy?.id)) return undefined;
  if (Object.hasOwn(policy, "decision")) return policy.decision;
  if (!reads.has(policy.id)) {
    const live = await api(env, `/accounts/${env.ACCOUNT_ID}/access/policies/${policy.id}`);
    reads.set(policy.id, live?.id === policy.id ? live.decision : undefined);
  }
  return reads.get(policy.id);
}

function loginRedirect(response, hostname, aud) {
  if (response.redirected || response.status !== 302) return undefined;
  const location = new URL(response.headers.get("Location"));
  const kids = location.searchParams.getAll("kid");
  if (location.protocol === "https:" && accessIssuer.test(location.hostname)
    && !location.port && !location.username && !location.password && !location.hash
    && location.pathname === `/cdn-cgi/access/login/${hostname}`
    && kids.length === 1 && kids[0] === aud) return location.hostname.split(".")[0];
}

async function challenge(url, aud, signal) {
  try {
    if (signal.aborted) return undefined;
    url.searchParams.set("cfzt-probe", crypto.randomUUID());
    const response = await fetch(url, {
      method: "GET", redirect: "manual", cache: "no-store", credentials: "omit", signal,
    });
    void response.body?.cancel().catch(() => {});
    if (!signal.aborted) return loginRedirect(response, url.hostname, aud);
  } catch {
    // Upstream errors and redirects can contain sensitive details.
    return undefined;
  }
}

// The caller verifies the owned app set and that the authorized hostname has a
// proxied CNAME to the disconnected tunnel, then waits for the propagation floor.
export async function accessChallengesReady(env, hostname, apps, authorizeProbes, {observeTeam, probePrefixes = false, rejectUnmanagedBypass = false} = {}) {
  try {
    if (canonicalHostname(hostname) !== hostname || hostname.startsWith("*.") || /^[\d.]+$/.test(hostname)) return false;
    const origin = new URL(`https://${hostname}`);
    if (origin.hostname !== hostname || !Array.isArray(apps) || !apps.length) return false;

    const deadline = Math.min(Date.now() + probeBudgetMs, env.cfDeadline ?? Infinity, env.cfPublicationDeadline ?? Infinity);
    const policyEnv = { ...env, cfDeadline: deadline };
    const reads = new Map();
    const targets = new Map();
    let bareRoot;
    for (const app of apps) {
      if (!Array.isArray(app?.domains) || !app.domains.length || !Array.isArray(app.policies) || !app.policies.length) return false;
      const decisions = new Set();
      for (const policy of app.policies) {
        const decision = await policyDecision(policyEnv, reads, policy);
        if (!validAccessDecision(decision)) return false;
        decisions.add(decision);
      }
      if (rejectUnmanagedBypass && decisions.has("bypass") && !app.public && !app.verifiedBypass) return false;
      // Bypass and Service Auth precede Allow. This anonymous request can match
      // those policies, and a deny-only app has no browser login to prove.
      const needsLogin = decisions.has("allow") && !decisions.has("bypass") && !decisions.has("non_identity");

      for (const domain of app.domains) {
        if (typeof domain !== "string" || /[\s\\?#:\x00-\x1f\x7f]/.test(domain)) return false;
        const slash = domain.indexOf("/");
        const configuredPath = slash < 0 ? "" : domain.slice(slash);
        if (canonicalHostname(slash < 0 ? domain : domain.slice(0, slash)) !== hostname) return false;
        const bare = configuredPath === "" || configuredPath === "/*";
        const path = bare ? "/" : configuredPath;
        if (/\*[^/]*\*/.test(path) || path.split("/").some((part) => /^(?:\.|%2e){1,2}$/i.test(part))) return false;
        // A wildcard has no fixed effective URL. Guessing a member can probe a
        // different application, so wildcard paths use the propagation floor.
        if (path.includes("*")) continue;
        const url = new URL(origin);
        url.pathname = path;
        const target = { url, app, needsLogin };
        if (bare) {
          if (bareRoot && bareRoot.app !== app) return false;
          bareRoot = target;
          continue;
        }
        const previous = targets.get(url.pathname);
        if (previous && previous.app !== app) return false;
        targets.set(url.pathname, target);
        if (probePrefixes && needsLogin) {
          const child = new URL(origin);
          child.pathname = `${path}/cfzt-access-${crypto.randomUUID()}`;
          if (targets.has(child.pathname)) return false;
          targets.set(child.pathname, {url: child, app, needsLogin});
        }
      }
    }

    const probes = [...targets.values()].filter(({ needsLogin }) => needsLogin);
    if (bareRoot?.needsLogin && targets.get("/")?.app !== bareRoot.app) {
      if (targets.has("/")) {
        // The explicit root path takes precedence at /. Find proof for the
        // bare app at a separate URL on the still-disconnected hostname.
        bareRoot.url.pathname = `/cfzt-access-${crypto.randomUUID()}`;
        if (targets.has(bareRoot.url.pathname)) return false;
      }
      probes.unshift(bareRoot);
    }
    if (probes.some(({ app }) => typeof app.aud !== "string" || !app.aud.trim())) return false;
    if (Date.now() >= deadline) return false;
    if (!probes.length) return true;
    if (typeof authorizeProbes !== "function" || !await authorizeProbes()) return false;
    const remaining = deadline - Date.now();
    if (remaining <= 0) return false;
    const signal = AbortSignal.timeout(remaining);
    let teamName;
    for (let index = 0; index < probes.length; index += probeConcurrency) {
      const responses = await Promise.all(probes.slice(index, index + probeConcurrency)
        .map(({ url, app }) => challenge(url, app.aud, signal)));
      if (!responses.every(Boolean)) return false;
      if (observeTeam) {
        teamName ??= responses[0];
        if (!responses.every((team) => team === teamName)) return false;
      }
    }
    if (observeTeam) observeTeam(teamName);
    return Date.now() < deadline;
  } catch {
    return false;
  }
}
