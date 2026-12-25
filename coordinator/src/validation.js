import { Fault } from "./fault.js";

const label = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const identifier = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$(?![\s\S])/;

export function isID(value) {
  return typeof value === "string" && identifier.test(value);
}

export function isGroup(value) {
  return typeof value === "string" && value.length >= 3 && label.test(value);
}

export function allowsAllGroups(groups) {
  return groups.length === 1 && groups[0] === "*";
}

export function authorizesGroup(site, group) {
  return isGroup(group) && Boolean(site && (allowsAllGroups(site.groups) || site.groups.includes(group)));
}

export function isObject(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

export function canonicalHostname(value) {
  if (typeof value !== "string" || value.length > 254 || /[^-*.a-zA-Z0-9]/.test(value)) {
    throw new Fault("Invalid");
  }
  const hostname = value.toLowerCase().replace(/\.$/, "");
  const labels = hostname.replace(/^\*\./, "").split(".");
  if (hostname.length > 253 || labels.length < 2 || !labels.every((part) => label.test(part))) {
    throw new Fault("Invalid");
  }
  return hostname;
}

export function authorizesHostname(site, hostname) {
  const domain = hostname.replace(/^\*\./, "");
  return site.suffixes.some((suffix) => domain === suffix || domain.endsWith(`.${suffix}`));
}
