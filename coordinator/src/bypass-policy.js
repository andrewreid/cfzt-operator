import { validIPv4, validIPv6 } from "./configurations.js";
import { isID, isObject } from "./validation.js";

function ipRange(value) {
  if (typeof value !== "string") return false;
  const [address, prefix, extra] = value.split("/");
  const width = validIPv4(address) ? 32 : validIPv6(address) ? 128 : 0;
  return width > 0 && extra === undefined && (prefix === undefined ||
    (/^(?:0|[1-9][0-9]{0,2})$(?![\s\S])/.test(prefix) && Number(prefix) <= width));
}

const selectors = new Map([
  ["geo", ["country_code", (value) => typeof value === "string" && /^[A-Z]{2}$(?![\s\S])/.test(value)]],
  ["ip", ["ip", ipRange]],
  ["ip_list", ["id", isID]],
  ["device_posture", ["integration_uid", isID]],
  ["common_name", ["common_name", (value) => typeof value === "string" && Boolean(value.trim())]],
  ["certificate", []],
  ["everyone", []],
]);

function validSelector(rule) {
  if (!isObject(rule)) return false;
  const keys = Object.keys(rule);
  const variant = selectors.get(keys[0]);
  const value = rule[keys[0]];
  if (keys.length !== 1 || !variant || !isObject(value)) return false;
  const [field, validate] = variant;
  const fields = Object.keys(value);
  return field ? fields.length === 1 && fields[0] === field && validate(value[field]) : !fields.length;
}

export function conditionalBypassRules(policy) {
  const { include, exclude = [], require = [] } = policy;
  if ([policy.approval_required, policy.purpose_justification_required, policy.isolation_required]
        .some((value) => value !== undefined && value !== false) ||
      (policy.approval_groups != null && (!Array.isArray(policy.approval_groups) || policy.approval_groups.length))) return;
  const groups = [include, exclude ?? [], require ?? []];
  if (!groups.every((rules) => Array.isArray(rules) && rules.every(validSelector)) || !include.length) return;
  // Include is OR. Everyone makes its entire group match, so only Exclude
  // or a restrictive Require selector can narrow that policy.
  if (include.some((rule) => rule.everyone) && !groups[1].length && groups[2].every((rule) => rule.everyone)) return;
  return groups;
}

export function sharedBypassPolicyPrefix(policyID) {
  return `shared-bypass-policy:${policyID}:`;
}
