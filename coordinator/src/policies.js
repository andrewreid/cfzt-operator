import { api, list } from "./api.js";
import { conditionalBypassRules, sharedBypassPolicyPrefix } from "./bypass-policy.js";
import { Fault } from "./fault.js";
import { isProviderID } from "./identity-providers.js";
import { isID, isObject } from "./validation.js";

const decisions = new Set(["allow", "deny", "bypass", "non_identity"]);
const isAuthenticationMethod = (value) => typeof value === "string" && /^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$(?![\s\S])/.test(value);
const variants = [
  ["Email", "email", "email"],
  ["EmailDomain", "email_domain", "domain"],
  ["IP", "ip", "ip"],
  ["Everyone", "everyone"],
  ["ServiceToken", "service_token", "token_id"],
  ["GeoCountryCode", "geo", "country_code"],
  ["LoginMethod", "login_method", "id", isProviderID],
  ["AuthenticationMethod", "auth_method", "auth_method", isAuthenticationMethod],
];
const ruleGroups = [["Include", "include"], ["Exclude", "exclude"], ["Require", "require"]];

function managedName(name) {
  return typeof name === "string" && /^[a-zA-Z0-9._ -]{1,253}-cfzt$/.test(name);
}

function encodeRules(rules, allowIdentity) {
  if (rules == null) return [];
  if (!Array.isArray(rules)) throw new Fault("Invalid");
  return rules.map((rule) => {
    if (!isObject(rule)) throw new Fault("Invalid");
    const selected = variants.filter(([field]) => rule[field] !== undefined && rule[field] !== "" && rule[field] !== false);
    if (selected.length !== 1 || Object.keys(rule).some((field) => !variants.some(([known]) => known === field))) {
      throw new Fault("Invalid");
    }
    const [[field, variant, property, identityValidator]] = selected;
    const value = rule[field];
    if (property ? typeof value !== "string" : value !== true) throw new Fault("Invalid");
    if (identityValidator && (!allowIdentity || !identityValidator(value))) throw new Fault("Invalid");
    return { [variant]: property ? { [property]: field === "LoginMethod" ? value.toLowerCase() : value } : {} };
  });
}

function decodeRules(rules, allowIdentity) {
  if (rules == null) return [];
  if (!Array.isArray(rules)) throw new Fault("UnsupportedAccessRule");
  return rules.map((rule) => {
    if (!isObject(rule)) throw new Fault("UnsupportedAccessRule");
    const keys = Object.keys(rule);
    const selected = variants.find(([, variant]) => keys[0] === variant);
    if (keys.length !== 1 || !selected) throw new Fault("UnsupportedAccessRule");
    const [field, variant, property, identityValidator] = selected;
    const value = rule[variant];
    if (!isObject(value) || property && (typeof value[property] !== "string" || !value[property])) {
      throw new Fault("UnsupportedAccessRule");
    }
    if (identityValidator && (!allowIdentity || Object.keys(value).length !== 1 || !identityValidator(value[property]))) {
      throw new Fault("UnsupportedAccessRule");
    }
    return { [field]: property ? field === "LoginMethod" ? value[property].toLowerCase() : value[property] : true };
  });
}

function usesIdentity(decision) {
  return decision === "allow" || decision === "deny";
}

function policyBody(input, withIdentity) {
  if (!isObject(input) || !managedName(input.Name) || !decisions.has(input.Decision)
    || typeof input.SessionDuration !== "string" && input.SessionDuration !== undefined
    || typeof input.PurposeJustificationRequired !== "boolean" && input.PurposeJustificationRequired !== undefined
    || typeof input.PurposeJustificationPrompt !== "string" && input.PurposeJustificationPrompt !== undefined) {
    throw new Fault("Invalid");
  }
  const body = {
    name: input.Name,
    decision: input.Decision,
    session_duration: input.SessionDuration ?? "",
    purpose_justification_required: input.PurposeJustificationRequired ?? false,
    purpose_justification_prompt: input.PurposeJustificationPrompt ?? "",
  };
  for (const [field, group] of ruleGroups) body[group] = encodeRules(input[field], withIdentity && usesIdentity(input.Decision));
  return body;
}

function policyResult(policy, metadata = false) {
  const {decision, session_duration: duration, purpose_justification_required: justification,
    purpose_justification_prompt: prompt} = policy;
  if (!metadata && (decision != null && !decisions.has(decision) || duration != null && typeof duration !== "string" ||
      justification != null && typeof justification !== "boolean" || prompt != null && typeof prompt !== "string")) {
    throw new Fault("UnsupportedAccessRule");
  }
  const result = {
    ID: policy.id,
    Name: policy.name,
    Decision: typeof decision === "string" ? decision : "",
    SessionDuration: typeof duration === "string" ? duration : "",
    PurposeJustificationRequired: justification === true,
    PurposeJustificationPrompt: typeof prompt === "string" ? prompt : "",
  };
  if (!metadata && (policy.approval_required || policy.approval_groups?.length || policy.isolation_required)) {
    throw new Fault("UnsupportedAccessRule");
  }
  for (const [field, group] of ruleGroups) result[field] = metadata ? null : decodeRules(policy[group], usesIdentity(decision));
  return result;
}

function policyKey(id) {
  return `policy:${id}`;
}

function pendingKey(name) {
  return `policy-pending:${name}`;
}

function ownerKey(site, uid) {
  return `policy-owner:${site.id}:${uid}`;
}

function sameOwner(binding, site, uid) {
  return binding?.site === site.id && binding.uid === uid;
}

function configuredImport(env, id) {
  if (!env.POLICY_MIGRATIONS_JSON) return undefined;
  let imports;
  try {
    imports = JSON.parse(env.POLICY_MIGRATIONS_JSON);
  } catch {
    throw new Fault("Unavailable");
  }
  if (!Array.isArray(imports) || imports.some((entry) => !isObject(entry) || !isID(entry.id)
    || !isID(entry.site) || !isID(entry.uid) || !managedName(entry.name))) throw new Fault("Unavailable");
  const matches = imports.filter((entry) => entry.id === id);
  if (matches.length > 1) throw new Fault("Unavailable");
  return matches[0];
}

function verifyLive(policy, id, name) {
  if (policy?.id !== id || policy.name !== name || policy.reusable === false) throw new Fault("Conflict");
}

async function ownedPolicy(storage, env, path, id, site, uid) {
  const saved = await storage.get(policyKey(id));
  const binding = saved ?? configuredImport(env, id);
  if (!sameOwner(binding, site, uid)) throw new Fault("Conflict");
  const policy = await readOrMissing(env, `${path}/${id}`);
  if (!policy) {
    if (saved) await forgetOwner(storage, site, uid, saved.name, id);
    throw new Fault("NotFound");
  }
  verifyLive(policy, id, binding.name);
  if (!saved) {
    const key = ownerKey(site, uid);
    const owner = await storage.get(key);
    if (owner && owner.id !== id) throw new Fault("Conflict");
    await storage.put({ [policyKey(id)]: { site: site.id, uid, name: binding.name }, [key]: { name: binding.name, id } });
  }
  return policy;
}

async function finishCreate(storage, key, owner, name, id) {
  await storage.put(owner, { name, id });
  await storage.delete(key);
}

async function createPolicy(storage, env, path, body, site, uid) {
  const key = pendingKey(body.name);
  const owner = ownerKey(site, uid);
  const pending = await storage.get(key);
  if (pending && !sameOwner(pending, site, uid)) throw new Fault("Conflict");
  const pointer = await storage.get(owner);
  if (pointer && pointer.name !== body.name && (!pointer.id || await storage.get(pendingKey(pointer.name)))) {
    throw new Fault("Conflict");
  }
  if (pointer?.id && !pending) {
    try {
      const existing = await ownedPolicy(storage, env, path, pointer.id, site, uid);
      if (existing.name !== body.name) throw new Fault("Conflict");
      return policyResult(existing);
    } catch (err) {
      if (!(err instanceof Fault) || err.code !== "NotFound") throw err;
    }
  }
  const existing = await list(env, path);
  const matches = existing.filter((policy) => policy?.name === body.name);
  if (matches.length) {
    const [policy] = matches;
    if (matches.length !== 1 || !isID(policy.id)) throw new Fault("Conflict");
    const result = await ownedPolicy(storage, env, path, policy.id, site, uid);
    if (pending?.id === policy.id) await finishCreate(storage, key, owner, body.name, policy.id);
    return policyResult(result);
  }

  // Reusable policies have no upstream ownership field. Record an unguessable
  // temporary name first so a lost POST response can be reconciled safely.
  const intent = pending ?? { site: site.id, uid, name: body.name, temporary: `cfzt-pending-${crypto.randomUUID()}` };
  if (!pending) await storage.put({ [key]: intent, [owner]: { name: body.name } });
  if (!intent.id) {
    const candidates = existing.filter((policy) => policy?.name === intent.temporary);
    if (candidates.length > 1) throw new Fault("Conflict");
    let created = candidates[0];
    if (!created) {
      try {
        created = await api(env, path, "POST", { ...body, name: intent.temporary });
      } catch (err) {
        if (!pending && err instanceof Fault && ["Invalid", "Forbidden", "RateLimited"].includes(err.code)) {
          await storage.delete([key, owner]);
        }
        throw err;
      }
    }
    if (!isID(created?.id) || created.name !== intent.temporary || created.reusable === false) throw new Fault("Unavailable");
    const binding = await storage.get(policyKey(created.id));
    if (binding && (!sameOwner(binding, site, uid) || binding.name !== body.name)) throw new Fault("Conflict");
    intent.id = created.id;
    await storage.put({
      [key]: intent, [owner]: { name: body.name, id: intent.id },
      [policyKey(intent.id)]: { site: site.id, uid, name: body.name },
    });
  }
  const current = await api(env, `${path}/${intent.id}`);
  let result = current;
  if (current?.name !== body.name) {
    verifyLive(current, intent.id, intent.temporary);
    result = await api(env, `${path}/${intent.id}`, "PUT", body);
  }
  verifyLive(result, intent.id, body.name);
  await finishCreate(storage, key, owner, body.name, intent.id);
  return policyResult(result);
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

async function guardSharedBypassUpdate(storage, env, current, body) {
  if (body.decision !== "bypass") return;
  const conditional = conditionalBypassRules(body);
  const prefix = sharedBypassPolicyPrefix(current.id);
  for (const [key, decision] of await storage.list({prefix})) {
    if (conditional && decision === "bypass") continue;
    const appID = key.slice(prefix.length);
    if (!isID(appID) || !decisions.has(decision)) throw new Fault("Unavailable");
    // A peer may still be serving this Access application. Keep the dependency
    // even when an app mutation revokes its approval before the result is known.
    const app = await readOrMissing(env, `/accounts/${env.ACCOUNT_ID}/access/apps/${appID}`);
    if (app) {
      if (app.id !== appID || !Array.isArray(app.policies) || app.policies.some((policy) => !isID(policy?.id))) {
        throw new Fault("Unavailable");
      }
      if (app.policies.some((policy) => policy.id === current.id)) throw new Fault("AccessPending");
    }
    await storage.delete(key);
  }
}

async function deletePolicy(env, path, current) {
  if (current.app_count > 0) throw new Fault("Conflict");
  try {
    await api(env, path, "DELETE");
  } catch (err) {
    if (!(err instanceof Fault) || err.code !== "NotFound") throw err;
  }
}

async function forgetOwner(storage, site, uid, name, id) {
  const owner = ownerKey(site, uid);
  const key = pendingKey(name);
  const keys = [];
  if ((await storage.get(owner))?.id === id) keys.push(owner);
  if ((await storage.get(key))?.id === id) keys.push(key);
  if (keys.length) await storage.delete(keys);
}

async function cleanupPending(storage, env, path, site, uid) {
  const owner = ownerKey(site, uid);
  const pointer = await storage.get(owner);
  if (!pointer) return null;
  const key = pendingKey(pointer.name);
  let pending = await storage.get(key);
  if (pending && !sameOwner(pending, site, uid)) throw new Fault("Conflict");

  let id = pointer.id;
  if (!id && pending) {
    const candidates = (await list(env, path)).filter((policy) => policy?.name === pending.temporary);
    if (!candidates.length) throw new Fault("Unavailable");
    if (candidates.length > 1 || candidates.length === 1 && !isID(candidates[0].id)) throw new Fault("Conflict");
    id = candidates[0].id;
    const binding = await storage.get(policyKey(id));
    if (binding && (!sameOwner(binding, site, uid) || binding.name !== pointer.name)) throw new Fault("Conflict");
    pending = { ...pending, id };
    await storage.put({
      [key]: pending, [owner]: { ...pointer, id },
      [policyKey(id)]: { site: site.id, uid, name: pointer.name },
    });
  }
  if (id) {
    const binding = await storage.get(policyKey(id));
    if (!sameOwner(binding, site, uid) || binding.name !== pointer.name) throw new Fault("Conflict");
    const url = `${path}/${id}`;
    const live = await readOrMissing(env, url);
    if (live) {
      const name = pending?.id === id && live.name === pending.temporary ? pending.temporary : pointer.name;
      verifyLive(live, id, name);
      await deletePolicy(env, url, live);
    }
  }
  await storage.delete(pending ? [key, owner] : owner);
  return null;
}

export async function policies(storage, env, req, site) {
  if (!site.policyAdmin) throw new Fault("Forbidden");
  const path = `/accounts/${env.ACCOUNT_ID}/access/policies`;
  if (req.Op === "AccessPolicies.List") {
    return (await list(env, path)).filter((policy) => isID(policy?.id) && managedName(policy.name))
      .map((policy) => policyResult(policy, true));
  }
  const uid = req.Scope.UID;
  if (req.Op === "AccessPolicies.CleanupPending") return cleanupPending(storage, env, path, site, uid);
  if (req.Op === "AccessPolicies.Create" || req.Op === "AccessPolicies.CreateWithIdentity") {
    const withIdentity = req.Op === "AccessPolicies.CreateWithIdentity";
    return createPolicy(storage, env, path, policyBody(req.Input, withIdentity), site, uid);
  }
  if (!isID(req.ID)) throw new Fault("Invalid");
  const current = await ownedPolicy(storage, env, path, req.ID, site, uid);
  const url = `${path}/${req.ID}`;
  switch (req.Op) {
    case "AccessPolicies.Get":
      return policyResult(current);
    case "AccessPolicies.GetMetadata":
      return policyResult(current, true);
    case "AccessPolicies.Update":
    case "AccessPolicies.UpdateWithIdentity": {
      const withIdentity = req.Op === "AccessPolicies.UpdateWithIdentity";
      const body = policyBody(req.Input, withIdentity);
      if (body.name !== current.name) throw new Fault("Conflict");
      const before = policyResult(current);
      if (!withIdentity && ruleGroups.some(([field]) => before[field].some((rule) => rule.LoginMethod || rule.AuthenticationMethod))) {
        throw new Fault("UnsupportedAccessRule");
      }
      await guardSharedBypassUpdate(storage, env, current, body);
      const result = await api(env, url, "PUT", body);
      verifyLive(result, req.ID, body.name);
      return policyResult(result);
    }
    case "AccessPolicies.Delete": {
      await deletePolicy(env, url, current);
      await forgetOwner(storage, site, uid, current.name, req.ID);
      return null;
    }
    default:
      throw new Fault("Invalid");
  }
}
