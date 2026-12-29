import { accessChallengesReady, validAccessDecision } from "./access-propagation.js";
import { api, list } from "./api.js";
import { authenticationBody, authenticationFromApp, authenticationInput, defaultAuthentication, matchesAuthentication } from "./application-authentication.js";
import { conditionalBypassRules, sharedBypassPolicyPrefix } from "./bypass-policy.js";
import { validIngressLiteral } from "./configurations.js";
import { Fault } from "./fault.js";
import { resolveIdentityProviders } from "./identity-providers.js";
import { policies } from "./policies.js";
import { readRouteBypass, routeAccessKey, routeBypassKey, routeBypassStateKey, validAccessAud, validAccessTeam } from "./route-access.js";
import { requireTunnel } from "./tunnels.js";
import { authorizesHostname, canonicalHostname, isID, isObject } from "./validation.js";

const managedTag = "managed-by=cfzt-operator";
const sourceUID = "source-uid=";
const dnsType = "CNAME";
const stagedContent = "00000000-0000-0000-0000-000000000000.cfargotunnel.com";
const accessSettleMs = 30_000;

function requireID(id) {
  if (!isID(id)) throw new Fault("Invalid");
  return id;
}

function ownedScope(scope, site) {
  const hostname = canonicalHostname(scope.Hostname);
  return scope.Group
    ? { hostname, group: scope.Group }
    : { hostname, site: site.id, uid: scope.UID };
}

function sameOwner(left, right) {
  return left.hostname === right.hostname && left.group === right.group
    && left.site === right.site && left.uid === right.uid;
}

function ownerUID(owner) {
  return owner.group || owner.uid;
}

function lookupHostname(value) {
  return typeof value === "string" ? value.toLowerCase().replace(/\.$/, "") : "";
}

function hostnameWithin(hostname, zone) {
  return hostname === zone || hostname.endsWith(`.${zone}`);
}

async function accountZones(env) {
  const query = new URLSearchParams({ "account.id": env.ACCOUNT_ID });
  const zones = await list(env, `/zones?${query}`);
  return zones.filter((zone) => zone?.account?.id === env.ACCOUNT_ID
    && isID(zone.id) && typeof zone.name === "string" && zone.name.length > 0);
}

async function zonesForHost(env, hostname) {
  const zones = await accountZones(env);
  return zones.filter((zone) => hostnameWithin(hostname, lookupHostname(zone.name)))
    .sort((left, right) => lookupHostname(right.name).length - lookupHostname(left.name).length);
}

async function resolveZone(env, hostname) {
  return (await zonesForHost(env, hostname))[0];
}

function zoneResult(zone) {
  return { ID: zone.id, Name: zone.name };
}

function resourceKey(kind, id) {
  return `public-resource:${kind}:${id}`;
}

function hostPrefix(hostname) {
  return `public-host:${hostname}:`;
}

function hostKey(hostname, kind, id) {
  return `${hostPrefix(hostname)}${kind}:${id}`;
}

async function knownOwnerMatches(storage, owner, kind, id) {
  const known = await storage.get(resourceKey(kind, id));
  return !known || sameOwner(known.owner, owner);
}

async function rememberResource(storage, owner, kind, id, zoneID, authenticationManaged = false) {
  const previous = kind === "app" ? await storage.get(resourceKey(kind, id)) : undefined;
  const binding = { owner, kind, id, zoneID };
  if (authenticationManaged || previous?.authenticationManaged && sameOwner(previous.owner, owner)) binding.authenticationManaged = true;
  await storage.put({ [resourceKey(kind, id)]: binding, [hostKey(owner.hostname, kind, id)]: binding });
  return binding;
}

async function forgetResource(storage, owner, kind, id) {
  const known = await storage.get(resourceKey(kind, id));
  if (known && sameOwner(known.owner, owner)) {
    await storage.delete([resourceKey(kind, id), hostKey(owner.hostname, kind, id)]);
  }
}

function ownershipComment(owner) {
  return `${managedTag} ${sourceUID}${ownerUID(owner)}`;
}

function ownsDNS(record, owner) {
  if (record.type !== dnsType || lookupHostname(record.name) !== owner.hostname || typeof record.comment !== "string") {
    return false;
  }
  const fields = record.comment.split(" | ", 1)[0].split(/\s+/);
  const markers = fields.filter((field) => field.startsWith(sourceUID));
  return (fields.includes(managedTag) || fields.includes("managed-by=cfzt"))
    && markers.length === 1 && markers[0] === `${sourceUID}${ownerUID(owner)}`;
}

function dnsResult(record, zoneID, owned = true) {
  return {
    ID: record.id, ZoneID: zoneID, Name: record.name, Type: record.type,
    Content: owned ? record.content ?? "" : "",
    Proxied: owned && record.proxied === true,
    Comment: owned ? record.comment ?? "" : "",
  };
}

function dnsPath(zoneID) {
  return `/zones/${zoneID}/dns_records`;
}

function listCNAMEsAt(env, zoneID, hostname) {
  const query = new URLSearchParams({ "name.exact": hostname, type: dnsType });
  return list(env, `${dnsPath(zoneID)}?${query}`);
}

async function recordsAt(env, zoneID, hostname, strict = false) {
  const listed = await listCNAMEsAt(env, zoneID, hostname);
  const records = listed.filter((record) => isID(record?.id) && record.type === dnsType
    && lookupHostname(record.name) === hostname);
  if (strict && records.length !== listed.length) throw new Fault("Conflict");
  return records;
}

async function isAuthoritative(env, zone, next, hostname) {
  return zone?.type === "full" && zone.status === "active" && zone.paused !== true
    && lookupHostname(zone.name) !== lookupHostname(next?.name) && await isUndelegated(env, zone, hostname);
}

export async function hasManagedTunnelCNAME(storage, env, hostname, group, tunnelID) {
  const [zone, next] = await zonesForHost(env, hostname);
  if (!await isAuthoritative(env, zone, next, hostname)) return false;
  const records = await listCNAMEsAt(env, zone.id, hostname);
  const [record] = records;
  const owner = { hostname, group };
  return records.length === 1 && isID(record?.id) && ownsDNS(record, owner)
    && record.proxied === true && lookupHostname(record.content) === `${tunnelID.toLowerCase()}.cfargotunnel.com`
    && await knownOwnerMatches(storage, owner, "dns", record.id);
}

async function isUndelegated(env, zone, hostname) {
  const apex = canonicalHostname(zone.name);
  const records = await list(env, `${dnsPath(zone.id)}?type=NS`);
  const ids = new Set();
  for (const record of records) {
    if (!isID(record?.id) || record.type !== "NS" || ids.has(record.id)) return false;
    const name = canonicalHostname(record.name);
    const content = canonicalHostname(record.content);
    if (name.startsWith("*.") || content.startsWith("*.") || !hostnameWithin(name, apex)) return false;
    // Apex NS records describe this zone. NS records below it may delegate the
    // hostname to another DNS service, making this zone's CNAME non-authoritative.
    if (name !== apex && hostnameWithin(hostname, name)) return false;
    ids.add(record.id);
  }
  return true;
}

async function readOrMissing(env, path) {
  try {
    const result = await api(env, path);
    if (!isObject(result)) throw new Fault("Unavailable");
    return result;
  } catch (err) {
    if (err instanceof Fault && err.code === "NotFound") return null;
    throw err;
  }
}

function isStagedDNS(record) {
  return lookupHostname(record?.content) === stagedContent;
}

function dnsAuthenticationInput(input, appIDs) {
  const entries = input.AccessAppAuthentication;
  if (!Array.isArray(entries) || !entries.length || entries.length > appIDs.length) throw new Fault("Invalid");
  const expected = new Map();
  for (const entry of entries) {
    if (!isObject(entry) || Object.keys(entry).length !== 2 || !appIDs.includes(entry.ID) || expected.has(entry.ID)) {
      throw new Fault("Invalid");
    }
    expected.set(entry.ID, authenticationInput(entry.Authentication, true));
  }
  return expected;
}

async function dns(storage, env, req, site, beforeWrite) {
  const owner = ownedScope(req.Scope, site);
  const isList = req.Op === "DNSRecords.List";
  const isDelete = req.Op === "DNSRecords.Delete";
  const isCreate = ["DNSRecords.Create", "DNSRecords.CreateProtected", "DNSRecords.CreateAuthenticated"].includes(req.Op);
  const isAuthenticated = req.Op === "DNSRecords.CreateAuthenticated" || req.Op === "DNSRecords.UpdateAuthenticated";
  const isProtected = isAuthenticated || req.Op === "DNSRecords.CreateProtected" || req.Op === "DNSRecords.UpdateProtected";
  const input = isList || isDelete ? req : req.Input;
  if (!isObject(input)) throw new Fault("Invalid");
  const appIDs = input.AccessAppIDs;
  if (isProtected && (!Array.isArray(appIDs) || !appIDs.length || !appIDs.every(isID)
    || new Set(appIDs).size !== appIDs.length)) throw new Fault("Invalid");
  if (!isAuthenticated && Object.hasOwn(input, "AccessAppAuthentication")) throw new Fault("Invalid");
  const auth = isAuthenticated ? dnsAuthenticationInput(input, appIDs) : new Map();
  const zoneID = requireID(input.ZoneID);
  const id = isList || isCreate ? undefined : requireID(req.ID);
  if (!isDelete && (canonicalHostname(input.Name) !== owner.hostname || input.Type !== dnsType)) {
    throw new Fault("Invalid");
  }
  const content = isList || isDelete ? "" : `${requireID(req.Scope.TunnelID)}.cfargotunnel.com`;
  if (!isList && !isDelete && (content === stagedContent || input.Proxied !== true
    || input.Content !== content || input.Comment !== ownershipComment(owner))) {
    throw new Fault("Invalid");
  }
  const [zone, next] = await zonesForHost(env, owner.hostname);
  if (!zone) throw new Fault("NotFound");
  if (zone.id !== zoneID) throw new Fault("Forbidden");
  const records = await recordsAt(env, zoneID, owner.hostname, isProtected);
  const ownsRecord = async (record) => ownsDNS(record, owner) && knownOwnerMatches(storage, owner, "dns", record.id);
  if (isList) {
    return Promise.all(records.map(async (record) => dnsResult(record, zoneID, await ownsRecord(record))));
  }
  if (!isDelete && (records.length > 1 || records.length === 1 && !await ownsRecord(records[0]))) {
    throw new Fault("Conflict");
  }
  const [listed] = records;
  const path = dnsPath(zoneID);
  const writeID = id ?? (isProtected && isStagedDNS(listed) ? listed.id : undefined);
  let live;
  if (writeID) {
    if (!records.some((record) => record.id === writeID)) throw new Fault("NotFound");
    live = await api(env, `${path}/${writeID}`);
    if (live?.id !== writeID || !await ownsRecord(live)) throw new Fault("Conflict");
    if (isDelete) {
      await beforeWrite();
      await rememberResource(storage, owner, "dns", id, zoneID);
      await api(env, `${path}/${id}`, "DELETE");
      await forgetResource(storage, owner, "dns", id);
      return null;
    }
  }
  await requireTunnel(storage, env, req.Scope.TunnelID, site);
  const body = { name: owner.hostname, type: dnsType, ttl: 1, content, proxied: true, comment: input.Comment };
  const staged = isStagedDNS(listed) || isStagedDNS(live);
  if (staged) {
    if (!isStagedDNS(listed) || !isStagedDNS(live) || listed.proxied !== true || live.proxied !== true
      || listed.comment !== body.comment || live.comment !== body.comment) throw new Fault("Conflict");
    if (isProtected) {
      const createdOn = listed.created_on === live.created_on ? live.created_on : undefined;
      const authorizeProbe = () => zone.paused === false && isAuthoritative(env, zone, next, owner.hostname);
      await verifyStagedAccess(storage, env, owner, appIDs, createdOn, authorizeProbe, auth);
    } else {
      if ((await appsAt(env, owner.hostname, true)).length) throw new Fault("Conflict");
      await assertKnownPublicReleased(storage, env, owner, false, true);
    }
  } else if (isCreate && listed) {
    if (listed.content !== content || listed.proxied !== true || listed.comment !== input.Comment) throw new Fault("Conflict");
    if (isAuthenticated) await verifyDNSAuthentication(storage, env, owner, appIDs, auth, true);
    await beforeWrite();
    await rememberResource(storage, owner, "dns", listed.id, zoneID);
    return dnsResult(listed, zoneID);
  } else {
    if (isAuthenticated) await verifyDNSAuthentication(storage, env, owner, appIDs, auth, !isCreate);
    else if (isProtected && isCreate) await protectedApps(storage, env, owner, appIDs);
    if (isProtected && isCreate) body.content = stagedContent;
  }
  await beforeWrite();
  if (writeID) await rememberResource(storage, owner, "dns", writeID, zoneID);
  // A staged cutover may outlast its lease during proof or durable storage I/O.
  if (staged) await beforeWrite();
  const result = await api(env, writeID ? `${path}/${writeID}` : path, writeID ? "PUT" : "POST", body);
  if (!isID(result?.id) || writeID && result.id !== writeID) throw new Fault("Unavailable");
  await rememberResource(storage, owner, "dns", result.id, zoneID);
  if (!ownsDNS(result, owner) || result.content !== body.content || result.proxied !== true) throw new Fault("Unavailable");
  if (body.content === stagedContent) throw new Fault("AccessPending");
  return dnsResult(result, zoneID);
}

function expectedTags(owner) {
  // Kubernetes UID and failover group values are ASCII. Cloudflare allows 35 bytes per tag.
  let remaining = ownerUID(owner);
  if (!isID(remaining)) throw new Fault("Invalid");
  const tags = [managedTag];
  for (let index = 0; remaining.length; index++) {
    const prefix = `source-uid-${index}=`;
    const length = 35 - prefix.length;
    tags.push(prefix + remaining.slice(0, length));
    remaining = remaining.slice(length);
  }
  return tags;
}

function ownsTags(tags, owner) {
  const expected = expectedTags(owner);
  if (!Array.isArray(tags) || !expected.every((tag) => tags.includes(tag))) return false;
  const chunks = tags.filter((tag) => typeof tag === "string" && tag.startsWith("source-uid-"));
  return chunks.length === expected.length - 1;
}

function appPath(env) {
  return `/accounts/${env.ACCOUNT_ID}/access/apps`;
}

function tagPath(env) {
  return `/accounts/${env.ACCOUNT_ID}/access/tags`;
}

function tagsFrom(app) {
  return Array.isArray(app.tags) ? app.tags.filter((tag) => typeof tag === "string") : [];
}

function domainsFrom(app) {
  const publicURIs = Array.isArray(app.destinations)
    ? app.destinations.filter((dest) => dest?.type === "public" && typeof dest.uri === "string" && dest.uri).map((dest) => dest.uri)
    : [];
  if (publicURIs.length) return publicURIs;
  const legacy = Array.isArray(app.self_hosted_domains) ? app.self_hosted_domains.filter((domain) => typeof domain === "string" && domain) : [];
  return legacy.length ? legacy : typeof app.domain === "string" && app.domain ? [app.domain] : [];
}

function domainAt(hostname, domain) {
  if (typeof domain !== "string" || /[\s\\?#:\u0000-\u001f\u007f]/.test(domain)) return false;
  const host = domain.split("/", 1)[0];
  return lookupHostname(host) === hostname;
}

function allDomains(app) {
  const domains = domainsFrom(app);
  return app.domain ? [...new Set([app.domain, ...domains])] : domains;
}

function appAt(app, hostname) {
  return allDomains(app).some((domain) => domainAt(hostname, domain));
}

function wildcardCovers(wildcard, hostname) {
  if (!wildcard.startsWith("*.") || hostname.startsWith("*.")) return false;
  return hostname.slice(hostname.indexOf(".") + 1) === wildcard.slice(2);
}

async function checkWildcardOverlap(env, hostname) {
  if (hostname.startsWith("*.")) {
    const apps = await list(env, appPath(env));
    if (apps.some((app) => app && allDomains(app).some((domain) => typeof domain === "string"
      && wildcardCovers(hostname, lookupHostname(domain.split("/", 1)[0]))))) throw new Fault("Conflict");
    return;
  }
  const wildcard = `*.${hostname.slice(hostname.indexOf(".") + 1)}`;
  if (!wildcard.slice(2).includes(".")) return;
  if ((await appsAt(env, wildcard)).length) throw new Fault("Conflict");
}

function ownsApp(app, owner) {
  const domains = allDomains(app);
  const destinations = app.destinations;
  return app.type === "self_hosted" && domains.length > 0 && domains.every((domain) => domainAt(owner.hostname, domain))
    && (!Array.isArray(destinations) || destinations.every((dest) => dest?.type === "public" && domainAt(owner.hostname, dest.uri)))
    && ownsTags(app.tags, owner);
}

function appPolicyIDs(app) {
  return Array.isArray(app.policies)
    ? [...app.policies].sort((left, right) => (left?.precedence ?? 0) - (right?.precedence ?? 0)).flatMap((policy) => isID(policy?.id) ? [policy.id] : [])
    : [];
}

function appResult(app, hostname, owned = true, publicPolicyID, authenticationManaged = false) {
  const domains = domainsFrom(app).filter((domain) => domainAt(hostname, domain));
  const domain = domainAt(hostname, app.domain) ? app.domain : domains[0] || "";
  const policies = owned ? appPolicyIDs(app) : [];
  const auth = owned ? authenticationFromApp(app) : undefined;
  return { ID: app.id, Name: owned ? app.name ?? "" : "", Domain: domain, Domains: domains, PolicyUUIDs: policies,
    Tags: owned ? tagsFrom(app) : [], ...(policies.length === 1 && policies[0] === publicPolicyID ? { Public: true } : {}),
    ...(auth && {Authentication: auth}), ...(owned && authenticationManaged ? {AuthenticationManaged: true} : {}) };
}

async function appsAt(env, hostname, includeInvalidIDs = false) {
  const query = new URLSearchParams({ domain: hostname });
  const apps = await list(env, `${appPath(env)}?${query}`);
  return apps.filter((app) => app && (includeInvalidIDs || isID(app.id)) && appAt(app, hostname));
}

function validProtectedApp(app, owner) {
  return ownsApp(app, owner) && Array.isArray(app.policies) && app.policies.length > 0
    && app.policies.every((policy) => isID(policy?.id));
}

async function protectedApps(storage, env, owner, appIDs, missingCode = "AccessPending", allowUnrelated = false) {
  const listed = await appsAt(env, owner.hostname, true);
  const apps = allowUnrelated ? listed.filter((app) => appIDs.includes(app.id)) : listed;
  const remaining = new Set(appIDs);
  for (const app of apps) {
    if (!remaining.delete(app.id) || !validProtectedApp(app, owner)
      || !await knownOwnerMatches(storage, owner, "app", app.id)) throw new Fault("Conflict");
  }
  if (remaining.size) throw new Fault(missingCode);
  if (allowUnrelated) {
    const covered = new Set(apps.flatMap(allDomains).map((domain) => coverage(domain, owner.hostname)));
    if (listed.some((app) => !appIDs.includes(app.id) && allDomains(app).some((domain) =>
      domainAt(owner.hostname, domain) && covered.has(coverage(domain, owner.hostname))))) throw new Fault("Conflict");
  }
  return apps;
}

function accessTimestamp(value) {
  if (typeof value !== "string" || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z$(?![\s\S])/.test(value)) return false;
  const time = Date.parse(value);
  return Number.isFinite(time) && new Date(time).toISOString().slice(0, 19) === value.slice(0, 19) ? time : false;
}

function settled(value) {
  const time = accessTimestamp(value);
  return time !== false && time <= Date.now() - accessSettleMs;
}

async function verifyDNSAuthentication(storage, env, owner, appIDs, auth, active) {
  const apps = await protectedApps(storage, env, owner, appIDs, "AccessPending", active);
  await Promise.all(apps.filter((app) => active || auth.has(app.id)).map(async (app) => {
    const expected = auth.get(app.id);
    if (!matchesAuthentication(app, expected)) throw new Fault("Conflict");
    const current = await readOrMissing(env, `${appPath(env)}/${app.id}`);
    if (!current) throw new Fault("AccessPending");
    if (current.id !== app.id || !validProtectedApp(current, owner) || !matchesAuthentication(current, expected) ||
        !sameArray(allDomains(app).sort(), allDomains(current).sort())) throw new Fault("Conflict");
  }));
}

async function verifyStagedAccess(storage, env, owner, appIDs, createdOn, authorizeProbe, auth) {
  const apps = await protectedApps(storage, env, owner, appIDs);
  if (!settled(createdOn) || !apps.every((app) => settled(app.updated_at))) throw new Fault("AccessPending");
  const currentApps = await Promise.all(apps.map(async (app) => {
    const expected = auth.get(app.id);
    if (!matchesAuthentication(app, expected)) throw new Fault("Conflict");
    const current = await readOrMissing(env, `${appPath(env)}/${app.id}`);
    if (!current || current.updated_at !== app.updated_at) throw new Fault("AccessPending");
    if (current.id !== app.id || !validProtectedApp(current, owner) || !matchesAuthentication(current, expected)) throw new Fault("Conflict");
    return { ...current, domains: allDomains(current) };
  }));
  if (owner.hostname.startsWith("*.")) {
    await checkWildcardOverlap(env, owner.hostname);
  } else if (!await accessChallengesReady(env, owner.hostname, currentApps, authorizeProbe)) {
    throw new Fault("AccessPending");
  }
}

async function verifiedPublicPolicy(env) {
  const id = env.PUBLIC_BYPASS_POLICY_ID;
  if (!isID(id)) throw new Fault("Unavailable");
  const policy = await readOrMissing(env, `/accounts/${env.ACCOUNT_ID}/access/policies/${id}`);
  const rule = policy?.include?.[0];
  if (policy?.id !== id || policy.decision !== "bypass" || !Array.isArray(policy.include) || policy.include.length !== 1 ||
      !isObject(rule) || Object.keys(rule).length !== 1 || !isObject(rule.everyone) || Object.keys(rule.everyone).length ||
      [policy.exclude, policy.require].some((rules) => rules != null && (!Array.isArray(rules) || rules.length)) ||
      policy.approval_required === true) throw new Fault("Conflict");
  return id;
}

function applicationPolicies(input, publicPolicyID) {
  if (input.Public === true) {
    if (input.PolicyUUIDs != null && (!Array.isArray(input.PolicyUUIDs) || input.PolicyUUIDs.length)) throw new Fault("Invalid");
    if (!isID(publicPolicyID)) throw new Fault("Unavailable");
    return [publicPolicyID];
  }
  if ((input.Public !== undefined && input.Public !== false) ||
      !Array.isArray(input.PolicyUUIDs) || !input.PolicyUUIDs.length || input.PolicyUUIDs.length > 3 ||
      !input.PolicyUUIDs.every(isID)) throw new Fault("Invalid");
  return input.PolicyUUIDs;
}

function verifyApplicationInput(input, owner, publicPolicyID, verifyAuthentication) {
  if (!isObject(input) || Object.keys(input).some((field) => !["Applications", "RecheckBypass"].includes(field)) ||
      (Object.hasOwn(input, "RecheckBypass") && input.RecheckBypass !== true) ||
      !Array.isArray(input.Applications) || !input.Applications.length || input.Applications.length > 9 ||
      owner.hostname.startsWith("*.")) throw new Fault("Invalid");
  const expected = new Map();
  const destinations = new Set();
  const appFields = ["ID", "Domains", "PolicyUUIDs", "Public", "BypassPolicyUUIDs"];
  if (verifyAuthentication) appFields.push("Authentication");
  for (const app of input.Applications) {
    if (!isObject(app) || Object.keys(app).some((field) => !appFields.includes(field)) ||
        !isID(app.ID) || expected.has(app.ID) || !Array.isArray(app.Domains) || !app.Domains.length || app.Domains.length > 3) {
      throw new Fault("Invalid");
    }
    for (const domain of app.Domains) {
      if (!domainAt(owner.hostname, domain)) throw new Fault("Forbidden");
      if (domain !== owner.hostname && (!domain.startsWith(`${owner.hostname}/`) ||
          !validIngressLiteral(domain.slice(owner.hostname.length), false))) throw new Fault("Invalid");
      if (destinations.has(domain)) throw new Fault("Invalid");
      destinations.add(domain);
    }
    const policyIDs = applicationPolicies(app, publicPolicyID);
    if (new Set(policyIDs).size !== policyIDs.length) throw new Fault("Invalid");
    if (app.Public !== true && policyIDs.includes(publicPolicyID)) throw new Fault("Conflict");
    const bypass = Object.hasOwn(app, "BypassPolicyUUIDs") ? app.BypassPolicyUUIDs : [];
    if (!Array.isArray(bypass) || new Set(bypass).size !== bypass.length ||
        bypass.some((id) => !policyIDs.includes(id)) || (Object.hasOwn(app, "BypassPolicyUUIDs") && (!bypass.length || app.Public === true))) {
      throw new Fault("Invalid");
    }
    const auth = Object.hasOwn(app, "Authentication") ? authenticationInput(app.Authentication, true) : undefined;
    if (auth?.AllowedIdPs.length && app.Public === true) throw new Fault("Invalid");
    expected.set(app.ID, {domains: app.Domains, policyIDs, public: app.Public === true, bypass, auth});
  }
  if (input.RecheckBypass && ![...expected.values()].some((app) => app.bypass.length)) throw new Fault("Invalid");
  return expected;
}

function matchesVerifiedApplication(app, expected, owner) {
  if (!validProtectedApp(app, owner) || !matchesAuthentication(app, expected.auth)) return false;
  if (expected.bypass.length && app.policies.length > 1) {
    const order = app.policies.map((policy) => policy.precedence);
    if (order.some((value) => !Number.isSafeInteger(value) || value < 0) || new Set(order).size !== order.length) return false;
  }
  const domains = allDomains(app);
  return domains.length === expected.domains.length &&
    domains.every((domain) => expected.domains.includes(domain)) && sameArray(appPolicyIDs(app), expected.policyIDs);
}

async function requiredRead(env, path) {
  try {
    const result = await api(env, path);
    if (!isObject(result)) throw new Fault("Conflict");
    return result;
  } catch (error) {
    if (error instanceof Fault && error.code === "NotFound") throw new Fault("Conflict");
    throw error;
  }
}

async function verifiedBypassPolicies(env, reads, app, expected, recheck) {
  const results = await Promise.all(expected.policyIDs.map(async (id) => {
    if (!reads.has(id)) reads.set(id, requiredRead(env, `/accounts/${env.ACCOUNT_ID}/access/policies/${id}`));
    const policy = await reads.get(id);
    const decision = policy.decision;
    const attached = app.policies.find((entry) => entry.id === id);
    if (policy.id !== id || (policy.reusable !== undefined && policy.reusable !== true) || !validAccessDecision(decision) ||
        (Object.hasOwn(attached, "decision") && attached.decision !== decision) ||
        (decision === "bypass") !== expected.bypass.includes(id)) throw new Fault("Conflict");
    if (decision !== "bypass") return {id, decision};
    const groups = conditionalBypassRules(policy);
    if (!groups || accessTimestamp(policy.updated_at) === false) throw new Fault("Conflict");
    if (!recheck && !settled(policy.updated_at)) throw new Fault("AccessPending");
    return {id, decision, updatedAt: policy.updated_at, groups};
  }));
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(JSON.stringify(results)));
  const signature = Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("");
  return { policies: results.map(({id, decision}) => ({id, decision})), signature };
}

function bypassSnapshot(owner, app, expected, signature) {
  const domains = expected.get(app.id).domains;
  const excludedDomains = [...expected.entries()].filter(([id]) => id !== app.id).flatMap(([, other]) => other.domains)
    .filter((domain) => domains.some((covered) => domain.startsWith(`${covered}/`)));
  return {owner, domains: [...domains].sort(), excludedDomains: excludedDomains.sort(), appUpdatedAt: app.updated_at, signature};
}

function matchingBypassSnapshot(saved, desired) {
  return isID(saved?.epoch) && saved.owner && sameOwner(saved.owner, desired.owner) &&
    saved.appUpdatedAt === desired.appUpdatedAt && saved.signature === desired.signature &&
    Array.isArray(saved.domains) && sameArray(saved.domains, desired.domains) &&
    Array.isArray(saved.excludedDomains) && sameArray(saved.excludedDomains, desired.excludedDomains);
}

async function verifyActiveBypass(storage, env, owner, tunnelID, expected) {
  const apps = await protectedApps(storage, env, owner, [...expected.keys()], "Conflict");
  const reads = new Map();
  await Promise.all(apps.map(async (app) => {
    const wanted = expected.get(app.id);
    if (!matchesVerifiedApplication(app, wanted, owner)) throw new Fault("Conflict");
    if (!wanted.bypass.length && !wanted.auth) return;
    const live = await requiredRead(env, `${appPath(env)}/${app.id}`);
    if (live.id !== app.id || !matchesVerifiedApplication(live, wanted, owner)) throw new Fault("Conflict");
    if (!wanted.bypass.length) return;
    const {signature} = await verifiedBypassPolicies(env, reads, live, wanted, true);
    const proof = await readRouteBypass(storage, tunnelID, owner.hostname, app.id);
    if (!matchingBypassSnapshot(proof, bypassSnapshot(owner, live, expected, signature))) throw new Fault("Conflict");
  }));
}

async function verifyPublishedRecord(storage, env, owner, tunnelID) {
  const [zone, next] = await zonesForHost(env, owner.hostname);
  if (zone?.paused !== false || !await isAuthoritative(env, zone, next, owner.hostname)) throw new Fault("Conflict");
  const records = await recordsAt(env, zone.id, owner.hostname, true);
  if (!records.length) throw new Fault("AccessPending");
  const [record] = records;
  const owns = async (candidate) => ownsDNS(candidate, owner) && candidate.proxied === true &&
    await knownOwnerMatches(storage, owner, "dns", candidate.id);
  if (records.length !== 1 || !await owns(record)) throw new Fault("Conflict");
  const target = `${tunnelID.toLowerCase()}.cfargotunnel.com`;
  if (lookupHostname(record.content) !== target) throw new Fault("AccessPending");
  const live = await readOrMissing(env, `${dnsPath(zone.id)}/${record.id}`);
  if (!live || lookupHostname(live.content) !== target) throw new Fault("AccessPending");
  if (live.id !== record.id || !await owns(live)) throw new Fault("Conflict");
}

async function verifyPublishedAccess(storage, env, req, site, beforeWrite) {
  const owner = ownedScope(req.Scope, site);
  const expected = verifyApplicationInput(req.Input, owner, env.PUBLIC_BYPASS_POLICY_ID, req.Op === "AccessApplications.VerifyAuthentication");
  const tunnel = await requireTunnel(storage, env, requireID(req.Scope.TunnelID), site);
  const scopedEnv = {...env, cfDeadline: Math.min(env.cfDeadline ?? Infinity, env.cfPublicationDeadline ?? Infinity)};
  if (req.Input.RecheckBypass) {
    await verifyActiveBypass(storage, scopedEnv, owner, tunnel.ID, expected);
    return null;
  }
  await verifyPublishedRecord(storage, scopedEnv, owner, tunnel.ID);
  await checkWildcardOverlap(scopedEnv, owner.hostname);
  if ([...expected.values()].some((app) => app.public)) await verifiedPublicPolicy(scopedEnv);
  const apps = await protectedApps(storage, scopedEnv, owner, [...expected.keys()]);
  const reads = new Map();
  const currentApps = await Promise.all(apps.map(async (app) => {
    const wanted = expected.get(app.id);
    if (!matchesVerifiedApplication(app, wanted, owner)) throw new Fault("Conflict");
    if (!settled(app.updated_at)) throw new Fault("AccessPending");
    const live = await readOrMissing(scopedEnv, `${appPath(scopedEnv)}/${app.id}`);
    if (!live || live.updated_at !== app.updated_at) throw new Fault("AccessPending");
    const bypass = wanted.bypass.length > 0;
    if (live.id !== app.id || !matchesVerifiedApplication(live, wanted, owner) ||
        (!wanted.public && !bypass && !validAccessAud(live.aud))) throw new Fault("Conflict");
    const verified = bypass ? await verifiedBypassPolicies(scopedEnv, reads, live, wanted, false) : undefined;
    return {...live, domains: allDomains(live), public: wanted.public, verifiedBypass: bypass,
      ...(verified && {policies: verified.policies, signature: verified.signature})};
  }));
  let observedTeam;
  const ready = await accessChallengesReady(scopedEnv, owner.hostname, currentApps, async () => true, {
    observeTeam: (team) => { observedTeam = team; }, probePrefixes: true, rejectUnmanagedBypass: true,
  });
  if (!ready) throw new Fault("AccessPending");
  const protectedAppsForIngress = currentApps.filter((app) => !app.public && !app.verifiedBypass);
  const configuredTeam = env.ACCESS_TEAM_NAME;
  if (configuredTeam !== undefined && (!validAccessTeam(configuredTeam) || observedTeam && observedTeam !== configuredTeam)) {
    throw new Fault("Conflict");
  }
  const teamName = configuredTeam ?? observedTeam ?? await storage.get("access-team-name");
  if (protectedAppsForIngress.length && !validAccessTeam(teamName)) throw new Fault("AccessPending");
  const writes = Object.fromEntries(protectedAppsForIngress.map((app) => [
    routeAccessKey(tunnel.ID, owner.hostname, app.id), {aud: app.aud, domains: app.domains, teamName},
  ]));
  for (const app of currentApps.filter((app) => app.verifiedBypass)) {
    const stateKey = routeBypassStateKey(owner.hostname, app.id);
    const saved = await storage.get(stateKey);
    const desired = bypassSnapshot(owner, app, expected, app.signature);
    const epoch = matchingBypassSnapshot(saved, desired) ? saved.epoch : crypto.randomUUID();
    if (epoch !== saved?.epoch) writes[stateKey] = {...desired, epoch};
    writes[routeBypassKey(tunnel.ID, owner.hostname, app.id)] = epoch;
    if (owner.group) {
      for (const {id, decision} of app.policies) writes[`${sharedBypassPolicyPrefix(id)}${app.id}`] = decision;
    }
  }
  if (observedTeam) writes["access-team-name"] = observedTeam;
  await beforeWrite();
  const oldBypass = currentApps.filter((app) => !app.verifiedBypass).map((app) => routeBypassStateKey(owner.hostname, app.id));
  if (oldBypass.length) await storage.delete(oldBypass);
  if (Object.keys(writes).length) await storage.put(writes);
  return null;
}

async function ensureTag(storage, env, name, owner, beforeWrite) {
  const path = tagPath(env);
  const current = await readOrMissing(env, `${path}/${encodeURIComponent(name)}`);
  if (current) return;
  let tag;
  await beforeWrite();
  try {
    tag = await api(env, path, "POST", { name });
  } catch (err) {
    if (!(err instanceof Fault) || err.code !== "Conflict" || !await readOrMissing(env, `${path}/${encodeURIComponent(name)}`)) throw err;
    return;
  }
  if (tag?.name !== name) throw new Fault("Unavailable");
  if (name !== managedTag && typeof tag.created_at === "string" && tag.created_at) {
    await storage.put(`access-tag:${name}`, { owner, createdAt: tag.created_at });
  }
}

async function accessTags(storage, env, req, site, beforeWrite) {
  const owner = ownedScope(req.Scope, site);
  if (!expectedTags(owner).includes(req.Name)) throw new Fault("Forbidden");
  if (req.Op === "AccessTags.Ensure") {
    await ensureTag(storage, env, req.Name, owner, beforeWrite);
    return null;
  }
  if (req.Name === managedTag) throw new Fault("Forbidden");
  const key = `access-tag:${req.Name}`;
  const binding = await storage.get(key);
  if (!binding || !sameOwner(binding.owner, owner)) return null;
  const path = `${tagPath(env)}/${encodeURIComponent(req.Name)}`;
  const tag = await readOrMissing(env, path);
  if (tag && tag.name === req.Name && tag.created_at === binding.createdAt) {
    if (!Number.isSafeInteger(tag.app_count) || tag.app_count < 0) throw new Fault("Unavailable");
    if (tag.app_count > 0) return null;
    await beforeWrite();
    await api(env, path, "DELETE");
  }
  await storage.delete(key);
  return null;
}

function applicationBody(input, owner, publicPolicyID) {
  if (!input || typeof input.Name !== "string" || !input.Name.endsWith("-cfzt") || input.Name.length > 350
    || !Array.isArray(input.Domains) || input.Domains.length === 0 || input.Domains.length > 3
    || !ownsTags(input.Tags, owner)) throw new Fault("Invalid");
  const policyIDs = applicationPolicies(input, publicPolicyID);
  const tags = expectedTags(owner);
  if (input.Tags.length !== tags.length) throw new Fault("Invalid");
  if (!input.Domains.every((domain) => domainAt(owner.hostname, domain))) throw new Fault("Forbidden");
  if (new Set(input.Domains.map((domain) => coverage(domain, owner.hostname))).size !== input.Domains.length) throw new Fault("Invalid");
  return {
    name: input.Name, domain: input.Domains[0], type: "self_hosted", tags,
    destinations: input.Domains.map((uri) => ({ type: "public", uri })),
    // Cloudflare expects one-based precedence for reusable policy links.
    policies: policyIDs.map((id, index) => ({ id, precedence: index + 1 })),
  };
}

function coverage(domain, hostname) {
  const slash = domain.indexOf("/");
  const path = slash < 0 ? "" : domain.slice(slash);
  return path === "/*" ? hostname : hostname + path;
}

function sameArray(left, right) {
  return left.length === right.length && left.every((value, index) => value === right[index]);
}

async function accessApplications(storage, env, req, site, beforeWrite) {
  const owner = ownedScope(req.Scope, site);
  const isList = req.Op === "AccessApplications.List";
  const isCreate = req.Op === "AccessApplications.Create" || req.Op === "AccessApplications.CreateAuthenticated";
  const isAuthenticated = req.Op === "AccessApplications.CreateAuthenticated" || req.Op === "AccessApplications.UpdateAuthenticated";
  const isDelete = req.Op === "AccessApplications.Delete";
  if (isList && canonicalHostname(req.Hostname) !== owner.hostname) throw new Fault("Forbidden");
  const id = isList || isCreate ? undefined : requireID(req.ID);
  const publicPolicyID = env.PUBLIC_BYPASS_POLICY_ID;
  const body = isList || isDelete ? null : applicationBody(req.Input, owner, publicPolicyID);
  let auth;
  if (body) {
    const supplied = Object.hasOwn(req.Input, "Authentication");
    if (supplied && !isAuthenticated) throw new Fault("Invalid");
    if (isAuthenticated) {
      if (supplied) auth = authenticationInput(req.Input.Authentication);
      else if (isCreate) throw new Fault("Invalid");
      else auth = defaultAuthentication;
      if (req.Input.Public === true && auth.AllowedIdPs.length) throw new Fault("Invalid");
    }
  }
  if (body && req.Input.Public === true) await verifiedPublicPolicy(env);
  const apps = await appsAt(env, owner.hostname);
  const appBinding = async (app) => {
    if (!ownsApp(app, owner)) return;
    const binding = await storage.get(resourceKey("app", app.id));
    if (!binding || sameOwner(binding.owner, owner)) return binding ?? {};
  };
  if (isList) return Promise.all(apps.map(async (app) => {
    const binding = await appBinding(app);
    return appResult(app, owner.hostname, Boolean(binding), publicPolicyID, binding?.authenticationManaged);
  }));
  const path = appPath(env);
  if (!isCreate) {
    if (!apps.some((app) => app.id === id)) throw new Fault("NotFound");
    const live = await api(env, `${path}/${id}`);
    const binding = live?.id === id ? await appBinding(live) : undefined;
    if (!binding) throw new Fault("Conflict");
    if (isDelete) {
      await beforeWrite();
      await rememberResource(storage, owner, "app", id);
      await storage.delete(routeBypassStateKey(owner.hostname, id));
      await api(env, `${path}/${id}`, "DELETE");
      await forgetResource(storage, owner, "app", id);
      return null;
    }
    // Legacy publishers do not manage login methods. Preserve them through the
    // upstream PUT, which also handles writes made by an older operator.
    if (!isAuthenticated) auth = authenticationFromApp(live);
  }
  const wantedDomains = body.destinations.map((dest) => dest.uri);
  const wantedCoverage = new Set(wantedDomains.map((domain) => coverage(domain, owner.hostname)));
  const overlaps = apps.filter((app) => app.id !== id && allDomains(app).some((domain) => domainAt(owner.hostname, domain)
    && wantedCoverage.has(coverage(domain, owner.hostname))));
  if (overlaps.length) {
    const [app] = overlaps;
    if (!isCreate || overlaps.length !== 1 || !await appBinding(app)) throw new Fault("Conflict");
    const live = auth ? await requiredRead(env, `${path}/${app.id}`) : app;
    const binding = live.id === app.id ? await appBinding(live) : undefined;
    if (!binding || !matchesAuthentication(live, auth) || live.name !== body.name || !sameArray(domainsFrom(live), wantedDomains) ||
        !sameArray(appPolicyIDs(live), body.policies.map(({id}) => id))) throw new Fault("Conflict");
    await beforeWrite();
    const saved = await rememberResource(storage, owner, "app", app.id, undefined, isAuthenticated);
    return appResult(live, owner.hostname, true, publicPolicyID, saved.authenticationManaged);
  }
  await checkWildcardOverlap(env, owner.hostname);
  for (const tag of body.tags) await ensureTag(storage, env, tag, owner, beforeWrite);
  await beforeWrite();
  if (id) {
    await rememberResource(storage, owner, "app", id);
    await storage.delete(routeBypassStateKey(owner.hostname, id));
  }
  const result = await api(env, isCreate ? path : `${path}/${id}`, isCreate ? "POST" : "PUT", {...body, ...authenticationBody(auth)});
  if (!isID(result?.id) || id && result.id !== id) throw new Fault("Unavailable");
  if (!await knownOwnerMatches(storage, owner, "app", result.id)) throw new Fault("Conflict");
  let saved = await rememberResource(storage, owner, "app", result.id);
  if (!ownsApp(result, owner)) throw new Fault("Unavailable");
  // Keep confirmed authentication ownership even if the separate GET fails.
  if (isAuthenticated && matchesAuthentication(result, auth)) {
    saved = await rememberResource(storage, owner, "app", result.id, undefined, true);
  }
  const live = auth ? await readOrMissing(env, `${path}/${result.id}`) : result;
  if (!live || live.id !== result.id || !await appBinding(live) || !matchesAuthentication(live, auth)) throw new Fault("AccessPending");
  if (isAuthenticated && !saved.authenticationManaged) {
    saved = await rememberResource(storage, owner, "app", result.id, undefined, true);
  }
  return appResult(live, owner.hostname, true, publicPolicyID, saved.authenticationManaged);
}

export async function assertPublicReleased(storage, env, req, site, { dns = true, access = true } = {}) {
  if (!dns && !access) return;
  const owner = ownedScope(req.Scope, site);
  if (dns) {
    const zone = await resolveZone(env, owner.hostname);
    if (zone && (await recordsAt(env, zone.id, owner.hostname)).some((record) => ownsDNS(record, owner))) {
      throw new Fault("Conflict");
    }
  }
  if (access && (await appsAt(env, owner.hostname)).some((app) => ownsTags(app.tags, owner))) throw new Fault("Conflict");
  await assertKnownPublicReleased(storage, env, owner, dns, access);
}

async function assertKnownPublicReleased(storage, env, owner, dns, access) {
  for (const binding of (await storage.list({ prefix: hostPrefix(owner.hostname) })).values()) {
    if (!sameOwner(binding.owner, owner)) continue;
    if (binding.kind === "dns" ? !dns : !access) continue;
    const path = binding.kind === "dns" ? dnsPath(binding.zoneID) : appPath(env);
    if (await readOrMissing(env, `${path}/${binding.id}`)) throw new Fault("Conflict");
    await forgetResource(storage, owner, binding.kind, binding.id);
  }
}

export async function publish(storage, env, req, site, beforeWrite = async () => {}) {
  switch (req.Op) {
    case "Zones.List":
      return (await accountZones(env)).filter((zone) => authorizesHostname(site, lookupHostname(zone.name))).map(zoneResult);
    case "Zones.Resolve": {
      const hostname = canonicalHostname(req.Hostname);
      if (hostname !== canonicalHostname(req.Scope.Hostname)) throw new Fault("Forbidden");
      const zone = await resolveZone(env, hostname);
      if (!zone) throw new Fault("NotFound");
      return zoneResult(zone);
    }
    case "DNSRecords.List":
    case "DNSRecords.Create":
    case "DNSRecords.Update":
    case "DNSRecords.CreateProtected":
    case "DNSRecords.UpdateProtected":
    case "DNSRecords.CreateAuthenticated":
    case "DNSRecords.UpdateAuthenticated":
    case "DNSRecords.Delete":
      return dns(storage, env, req, site, beforeWrite);
    case "AccessApplications.List":
    case "AccessApplications.Create":
    case "AccessApplications.Update":
    case "AccessApplications.CreateAuthenticated":
    case "AccessApplications.UpdateAuthenticated":
    case "AccessApplications.Delete":
      return accessApplications(storage, env, req, site, beforeWrite);
    case "AccessApplications.Verify":
    case "AccessApplications.VerifyAuthentication":
      return verifyPublishedAccess(storage, env, req, site, beforeWrite);
    case "AccessTags.Ensure":
    case "AccessTags.Delete":
      return accessTags(storage, env, req, site, beforeWrite);
    case "AccessPolicies.List":
    case "AccessPolicies.Get":
    case "AccessPolicies.GetMetadata":
    case "AccessPolicies.Create":
    case "AccessPolicies.Update":
    case "AccessPolicies.CreateWithIdentity":
    case "AccessPolicies.UpdateWithIdentity":
    case "AccessPolicies.Delete":
    case "AccessPolicies.CleanupPending":
      return policies(storage, env, req, site);
    case "IdentityProviders.Resolve":
      return resolveIdentityProviders(env, req.Input);
    default:
      throw new Fault("Invalid");
  }
}
