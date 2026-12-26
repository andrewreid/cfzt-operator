import { Fault } from "./fault.js";
import { authorizesHostname, canonicalHostname, isID, isObject } from "./validation.js";

const legacyFields = ["Hostname", "Service"];
const v2Fields = [...legacyFields, "OriginRequest"];
const v3Fields = [...v2Fields, "Path", "AccessAppID", "AccessBypass"];
const ingressPrefixSuffix = String.raw`(?:/[\s\S]*)?$`;
const maxIngressPaths = 8;
const maxIngressPathLength = 128;
const tlsFields = ["OriginServerName", "CAPool", "NoTLSVerify", "HTTP2Origin", "TLSTimeout"];
const originFields = [...tlsFields, "HTTPHostHeader", "ConnectTimeout"];
const dnsLabel = /^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$(?![\s\S])/;
const caPoolPath = /^\/etc\/cfzt\/ca\/[a-f0-9]{64}\.pem$(?![\s\S])/;

function validDNSName(name) {
  return typeof name === "string" && name.length <= 253 && /[a-zA-Z]/.test(name) &&
    name.split(".").every((part) => dnsLabel.test(part));
}

export function validIPv4(value) {
  const octets = value.split(".");
  return octets.length === 4 && octets.every((octet) => /^(?:0|[1-9][0-9]{0,2})$(?![\s\S])/.test(octet) && Number(octet) <= 255);
}

export function validIPv6(value) {
  if (!value.includes(":") || /[^a-fA-F0-9:.]/.test(value)) return false;
  return URL.canParse(`http://[${value}]`);
}

function validAuthority(value) {
  if (typeof value !== "string") return false;
  const match = /^(?:\[([^\]]+)\]|([^:]+))(?::([0-9]{1,5}))?$(?![\s\S])/.exec(value);
  if (!match) return false;
  const [, ipv6, host, port] = match;
  if (port !== undefined && (Number(port) < 1 || Number(port) > 65535)) return false;
  if (ipv6 !== undefined) return validIPv6(ipv6);
  return validDNSName(host.endsWith(".") ? host.slice(0, -1) : host) || validIPv4(host);
}

function validTimeout(value) {
  return Number.isInteger(value) && value >= 1 && value <= 3600;
}

function originRequest(options, scheme) {
  if (!isObject(options) || Object.keys(options).some((field) => !originFields.includes(field)) ||
      (scheme !== "https" && tlsFields.some((field) => Object.hasOwn(options, field)))) {
    throw new Fault("Invalid");
  }
  if ((Object.hasOwn(options, "OriginServerName") && !validDNSName(options.OriginServerName)) ||
      (Object.hasOwn(options, "CAPool") && (typeof options.CAPool !== "string" || !caPoolPath.test(options.CAPool))) ||
      (Object.hasOwn(options, "NoTLSVerify") && typeof options.NoTLSVerify !== "boolean") ||
      (options.NoTLSVerify && options.CAPool) ||
      (Object.hasOwn(options, "HTTPHostHeader") && !validAuthority(options.HTTPHostHeader)) ||
      (Object.hasOwn(options, "HTTP2Origin") && typeof options.HTTP2Origin !== "boolean") ||
      (Object.hasOwn(options, "ConnectTimeout") && !validTimeout(options.ConnectTimeout)) ||
      (Object.hasOwn(options, "TLSTimeout") && !validTimeout(options.TLSTimeout))) {
    throw new Fault("Invalid");
  }
  const nativeOptions = {};
  for (const [from, to] of [
    ["OriginServerName", "originServerName"], ["NoTLSVerify", "noTLSVerify"], ["CAPool", "caPool"],
    ["HTTPHostHeader", "httpHostHeader"], ["HTTP2Origin", "http2Origin"],
    ["ConnectTimeout", "connectTimeout"], ["TLSTimeout", "tlsTimeout"],
  ]) {
    if (Object.hasOwn(options, from)) nativeOptions[to] = options[from];
  }
  return nativeOptions;
}

export function validIngressLiteral(literal, exact) {
  return literal.startsWith("/") && literal.length <= maxIngressPathLength && (literal === "/" ? exact :
    literal.slice(1).split("/").every((part) => part && !/[^a-zA-Z0-9._~-]/.test(part) && part !== "." && part !== ".."));
}

export function ingressPathLiteral(path) {
  if (typeof path !== "string" || !path.startsWith("^/") || !path.endsWith("$")) throw new Fault("Invalid");
  const exact = !path.endsWith(ingressPrefixSuffix);
  const suffix = exact ? "$" : ingressPrefixSuffix;
  const literal = path.slice(1, -suffix.length).replaceAll(String.raw`\.`, ".");
  if (!validIngressLiteral(literal, exact) ||
    path !== `^${literal.replaceAll(".", String.raw`\.`)}${suffix}`) throw new Fault("Invalid");
  return {literal, exact};
}

function ingressPathFollows({literal, exact}, previous) {
  if (literal.length !== previous.literal.length) return literal.length < previous.literal.length;
  if (literal !== previous.literal) return literal > previous.literal;
  return previous.exact && !exact;
}

export function configurationIngress(input, site, operation) {
  if (!isObject(input) || Object.keys(input).some((field) => field !== "Ingress") ||
      !Array.isArray(input.Ingress) || !input.Ingress.length) throw new Fault("Invalid");
  const rules = input.Ingress;
  const fields = operation === "Configurations.UpdateV3" ? v3Fields : operation === "Configurations.UpdateV2" ? v2Fields : legacyFields;
  const closed = new Set();
  let activeHostname;
  let previous;
  let pathCount = 0;
  return rules.map((rule, index) => {
    if (!isObject(rule) || Object.keys(rule).some((field) => !fields.includes(field)) || typeof rule.Service !== "string") {
      throw new Fault("Invalid");
    }
    const hasOptions = Object.hasOwn(rule, "OriginRequest");
    const hasPath = Object.hasOwn(rule, "Path");
    const hasAccess = Object.hasOwn(rule, "AccessAppID");
    const hasBypass = Object.hasOwn(rule, "AccessBypass");
    if (hasBypass && (!hasAccess || rule.AccessBypass !== true)) throw new Fault("Invalid");
    if (index === rules.length - 1) {
      if (activeHostname || (Object.hasOwn(rule, "Hostname") && rule.Hostname !== "") ||
          rule.Service !== "http_status:404" || hasOptions || hasPath || hasAccess) {
        throw new Fault("Invalid");
      }
      return {service: rule.Service};
    }
    const hostname = canonicalHostname(rule.Hostname);
    if (closed.has(hostname) || activeHostname && activeHostname !== hostname) throw new Fault("Invalid");
    if (!authorizesHostname(site, hostname)) throw new Fault("Forbidden");
    const result = {hostname, service: rule.Service};
    if (hasAccess) {
      if ((!hasPath && !pathCount) || !isID(rule.AccessAppID) ||
          ["http_status:404", "http_status:503"].includes(rule.Service)) throw new Fault("Invalid");
      result.AccessAppID = rule.AccessAppID;
      if (hasBypass) result.AccessBypass = true;
    }
    if (hasPath) {
      if (hostname.startsWith("*.") || pathCount === maxIngressPaths) throw new Fault("Invalid");
      const path = ingressPathLiteral(rule.Path);
      if (pathCount && !ingressPathFollows(path, previous)) throw new Fault("Invalid");
      activeHostname = hostname;
      previous = path;
      pathCount++;
      result.path = rule.Path;
    } else {
      const notFoundFallback = pathCount && rule.Service === "http_status:404" && !hasOptions;
      closed.add(hostname);
      activeHostname = undefined;
      pathCount = 0;
      if (notFoundFallback) return result;
    }
    if (rule.Service === "http_status:503" && !hasOptions) return result;
    const match = /^(https?):\/\//.exec(rule.Service);
    if (!match || !validAuthority(rule.Service.slice(match[0].length))) throw new Fault("Invalid");
    if (hasOptions) result.originRequest = originRequest(rule.OriginRequest, match[1]);
    return result;
  });
}
