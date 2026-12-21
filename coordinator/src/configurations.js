import { Fault } from "./fault.js";
import { authorizesHostname, canonicalHostname, isObject } from "./validation.js";

const legacyFields = ["Hostname", "Service"];
const v2Fields = [...legacyFields, "OriginRequest"];
const tlsFields = ["OriginServerName", "CAPool", "NoTLSVerify", "HTTP2Origin", "TLSTimeout"];
const originFields = [...tlsFields, "HTTPHostHeader", "ConnectTimeout"];
const dnsLabel = /^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$(?![\s\S])/;
const caPoolPath = /^\/etc\/cfzt\/ca\/[a-f0-9]{64}\.pem$(?![\s\S])/;

function validDNSName(name) {
  return typeof name === "string" && name.length <= 253 && /[a-zA-Z]/.test(name) &&
    name.split(".").every((part) => dnsLabel.test(part));
}

function validIPv4(value) {
  const octets = value.split(".");
  return octets.length === 4 && octets.every((octet) => /^(?:0|[1-9][0-9]{0,2})$(?![\s\S])/.test(octet) && Number(octet) <= 255);
}

function validIPv6(value) {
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

export function configurationIngress(input, site, allowOriginRequest) {
  if (!isObject(input) || Object.keys(input).some((field) => field !== "Ingress") ||
      !Array.isArray(input.Ingress) || !input.Ingress.length) throw new Fault("Invalid");
  const rules = input.Ingress;
  const fields = allowOriginRequest ? v2Fields : legacyFields;
  const hostnames = new Set();
  return rules.map((rule, index) => {
    if (!isObject(rule) || Object.keys(rule).some((field) => !fields.includes(field)) || typeof rule.Service !== "string") {
      throw new Fault("Invalid");
    }
    const hasOptions = Object.hasOwn(rule, "OriginRequest");
    if (index === rules.length - 1) {
      if ((Object.hasOwn(rule, "Hostname") && rule.Hostname !== "") || rule.Service !== "http_status:404" || hasOptions) {
        throw new Fault("Invalid");
      }
      return {service: rule.Service};
    }
    const hostname = canonicalHostname(rule.Hostname);
    if (hostnames.has(hostname)) throw new Fault("Invalid");
    if (!authorizesHostname(site, hostname)) throw new Fault("Forbidden");
    hostnames.add(hostname);
    const result = {hostname, service: rule.Service};
    if (rule.Service === "http_status:503" && !hasOptions) return result;
    const match = /^(https?):\/\//.exec(rule.Service);
    if (!match || !validAuthority(rule.Service.slice(match[0].length))) throw new Fault("Invalid");
    if (hasOptions) result.originRequest = originRequest(rule.OriginRequest, match[1]);
    return result;
  });
}
