import { Fault } from "./fault.js";
import { isProviderID } from "./identity-providers.js";
import { isObject } from "./validation.js";

function normalizedIDs(ids) {
  if (!Array.isArray(ids) || !ids.every(isProviderID)) return;
  const normalized = ids.map((id) => id.toLowerCase());
  if (new Set(normalized).size === normalized.length) return normalized;
}

export const defaultAuthentication = {AllowedIdPs: [], InstantAuth: false};

export function authenticationInput(value, allowDefault = false) {
  if (!isObject(value) || Object.keys(value).some((name) => name !== "AllowedIdPs" && name !== "InstantAuth")) {
    throw new Fault("Invalid");
  }
  const ids = normalizedIDs(value.AllowedIdPs);
  const instant = value.InstantAuth;
  if (!ids || (!ids.length && !allowDefault) || ids.length > 50 || typeof instant !== "boolean" || (instant && ids.length !== 1)) {
    throw new Fault("Invalid");
  }
  return {AllowedIdPs: ids, InstantAuth: instant};
}

export function authenticationFromApp(app) {
  const ids = normalizedIDs(app.allowed_idps ?? []);
  const instant = app.auto_redirect_to_identity ?? false;
  if (!ids || typeof instant !== "boolean" || (instant && ids.length !== 1)) throw new Fault("Conflict");
  if (ids.length) return {AllowedIdPs: ids, InstantAuth: instant};
}

export function matchesAuthentication(app, expected) {
  if (!expected) return true;
  const actual = authenticationFromApp(app) ?? defaultAuthentication;
  return actual.InstantAuth === expected.InstantAuth && actual.AllowedIdPs.length === expected.AllowedIdPs.length &&
    expected.AllowedIdPs.every((id) => actual.AllowedIdPs.includes(id));
}

export function authenticationBody(auth) {
  return auth ? {allowed_idps: auth.AllowedIdPs, auto_redirect_to_identity: auth.InstantAuth} : {};
}
