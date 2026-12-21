import { Fault } from "./fault.js";

const baseURL = "https://api.cloudflare.com/client/v4";
const burst = 8;
const refillMs = 250;
const limiters = new Map();
const methods = new Set(["GET", "POST", "PUT", "PATCH", "DELETE"]);
const wait = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

function upstreamURL(env, path) {
  if (typeof path !== "string" || !/^\/(accounts\/|zones(?:[/?]|$))/.test(path) ||
      /[\\#\x00-\x20]/.test(path.split("?")[0]) || /%2f|%5c/i.test(path.split("?")[0]) || path.includes("#")) {
    throw new Fault("Invalid");
  }
  const url = new URL(baseURL + path);
  // Require the original path after URL parsing so dot segments cannot move it.
  if (url.pathname !== "/client/v4" + path.split("?")[0] ||
      (path.startsWith("/accounts/") && !url.pathname.startsWith(`/client/v4/accounts/${env.ACCOUNT_ID}/`))) {
    throw new Fault("Invalid");
  }
  return url;
}

function limiterFor(account) {
  if (!limiters.has(account)) limiters.set(account, {tokens: burst, updated: Date.now(), blockedUntil: 0});
  return limiters.get(account);
}

async function take(limiter, deadline) {
  while (true) {
    const now = Date.now();
    limiter.tokens = Math.min(burst, limiter.tokens + Math.max(0, now - limiter.updated) / refillMs);
    limiter.updated = now;
    if (now < deadline && limiter.tokens >= 1 && now >= limiter.blockedUntil) {
      limiter.tokens--;
      return;
    }
    const delay = Math.max(0, (1 - limiter.tokens) * refillMs, limiter.blockedUntil - now);
    if (now + delay >= deadline) throw new Fault("RateLimited");
    await wait(Math.ceil(delay));
  }
}

function retryDelay(headers) {
  const value = headers.get("Retry-After");
  if (value === null) return 1000;
  const ms = /^\d+(\.\d+)?$/.test(value) ? Number(value) * 1000 : Date.parse(value) - Date.now();
  return Number.isFinite(ms) ? Math.max(250, ms) : 1000;
}

function errorCode(status, errors) {
  if (status === 429) return "RateLimited";
  if (status === 408 || status >= 500) return "Unavailable";
  if (status === 401 || status === 403) return "Forbidden";
  if (status === 404 || status === 410) return "NotFound";
  if (status === 409 || status === 412) return "Conflict";
  if (Array.isArray(errors)) {
    const codes = new Set(errors.map((entry) => entry?.code));
    if (codes.has(81053) || codes.has(81057) || codes.has(81058)) return "Conflict";
    if (codes.has(81044)) return "NotFound";
    if (codes.has(10000) || codes.has(9109)) return "Forbidden";
    if (codes.has(1015)) return "RateLimited";
  }
  return status >= 400 && status < 500 ? "Invalid" : "Unavailable";
}

function deadlineFor(env, duration) {
  return Math.min(Date.now() + duration, env.cfDeadline ?? Infinity);
}

async function request(env, url, method, body, deadline, publicationDeadline = Infinity) {
  if (typeof env.CF_API_TOKEN !== "string" || !env.CF_API_TOKEN) throw new Fault("Unavailable");
  const limiter = limiterFor(env.ACCOUNT_ID);
  const headers = {Authorization: `Bearer ${env.CF_API_TOKEN}`, Accept: "application/json"};
  const options = {method, headers, redirect: "error", cache: "no-store"};
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(body);
  }
  // Writes can succeed even when the response fails. Their callers reconcile
  // upstream state before the next write instead of replaying them here.
  const attempts = method === "GET" ? 2 : 1;
  for (let attempt = 0; attempt < attempts; attempt++) {
    if (Date.now() >= deadline) throw new Fault("Unavailable");
    if (Date.now() >= publicationDeadline) throw new Fault("Conflict");
    await take(limiter, Math.min(deadline, publicationDeadline));
    // Ownership requests are serialized, but attested health can expire while waiting for an upstream slot.
    if (Date.now() >= deadline) throw new Fault("Unavailable");
    if (Date.now() >= publicationDeadline) throw new Fault("Conflict");
    let code = "Unavailable";
    let routeCreateRejected = false;
    try {
      const remaining = Math.max(1, Math.min(6000, deadline - Date.now()));
      const response = await fetch(url, {...options, signal: AbortSignal.timeout(remaining)});
      if (response.status === 204) return {result: null};
      const envelope = await response.json().catch(() => null);
      if (response.ok && envelope?.success === true && Object.hasOwn(envelope, "result")) return envelope;
      code = errorCode(response.status, envelope?.errors);
      // Code 1099 on route creation is a validation rejection for an overlapping
      // network. Generic conflicts can follow a previous successful write.
      if (method === "POST" && url.pathname === `/client/v4/accounts/${env.ACCOUNT_ID}/teamnet/routes` &&
          response.status === 409 && envelope?.success === false && envelope.result == null &&
          Array.isArray(envelope.errors) && envelope.errors.length === 1 && envelope.errors[0]?.code === 1099) {
        routeCreateRejected = true;
      }
      if (code === "RateLimited") {
        limiter.blockedUntil = Math.max(limiter.blockedUntil, Date.now() + retryDelay(response.headers));
      }
    } catch {
      // Fetch and parser messages can contain upstream details.
    }
    if (attempt + 1 === attempts || (code !== "Unavailable" && code !== "RateLimited")) {
      const fault = new Fault(code);
      if (routeCreateRejected) fault.routeCreateRejected = true;
      throw fault;
    }
    const delay = Math.max(200, limiter.blockedUntil - Date.now());
    if (Date.now() + delay >= deadline) throw new Fault(code);
    await wait(delay);
  }
}

export async function api(env, path, method = "GET", body) {
  if (!methods.has(method)) throw new Fault("Invalid");
  const publicationDeadline = method === "GET" ? undefined : env.cfPublicationDeadline;
  const envelope = await request(env, upstreamURL(env, path), method, body, deadlineFor(env, 6000), publicationDeadline);
  return envelope.result;
}

export async function list(env, path) {
  const url = upstreamURL(env, path);
  const deadline = deadlineFor(env, 12000);
  const items = [];
  const requested = new Set();
  // Bound a broken paginator and reject an incomplete listing rather than
  // returning a partial ownership or uniqueness check.
  for (let attempt = 0; attempt < 100; attempt++) {
    if (requested.has(url.search)) throw new Fault("Unavailable");
    requested.add(url.search);
    const envelope = await request(env, url, "GET", undefined, deadline);
    const batch = Array.isArray(envelope.result) ? envelope.result : envelope.result?.items;
    if (!Array.isArray(batch)) throw new Fault("Unavailable");
    items.push(...batch);
    const info = envelope.result_info;
    if (!info) return items;
    if (info.cursors || typeof info.cursor === "string") {
      const cursor = info.cursors?.after ?? info.cursor;
      if (!cursor) return items;
      if (typeof cursor !== "string") throw new Fault("Unavailable");
      url.searchParams.set("cursor", cursor);
      continue;
    }
    const page = Number(url.searchParams.get("page") ?? 1);
    if (Number.isInteger(info.page) && info.page > 0 && info.page !== page) throw new Fault("Unavailable");
    if (Number.isInteger(info.total_pages) && info.total_pages >= 0) {
      if (page >= info.total_pages) return items;
      if (batch.length === 0) throw new Fault("Unavailable");
    } else if (Number.isInteger(info.total_count) && info.total_count >= 0) {
      if (items.length >= info.total_count) return items;
      if (batch.length === 0) throw new Fault("Unavailable");
    } else {
      if (batch.length === 0 || (info.per_page > 0 && batch.length < info.per_page)) return items;
      if (!info.page && !info.per_page) return items;
    }
    url.searchParams.set("page", String(page + 1));
  }
  throw new Fault("Unavailable");
}
