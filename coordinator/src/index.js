import { authorize } from "./auth.js";
import { dispatch } from "./core.js";
import { failure, Fault, success } from "./fault.js";
import { isObject } from "./validation.js";

const maxRequestBytes = 1024 * 1024;
const maxQueue = 64;
const reservedLeaseSlots = 8;
const maxLeaseBurst = 4;
const requestBudgetMs = 25_000;
const leaseOperations = new Set(["Failover.Decide", "Failover.DecideV2", "Failover.DecideV3", "Failover.Confirm", "Failover.Inspect", "Failover.Renew"]);

async function requestJSON(request) {
  const mediaType = request.headers.get("Content-Type")?.split(";", 1)[0].toLowerCase().trim();
  if (mediaType !== "application/json" || !request.body) throw new Fault("Invalid");
  if (Number(request.headers.get("Content-Length")) > maxRequestBytes) throw new Fault("Invalid");

  const stream = request.body.getReader();
  const decoder = new TextDecoder("utf-8", { fatal: true });
  let size = 0;
  let body = "";
  try {
    for (;;) {
      const { done, value } = await stream.read();
      if (done) break;
      size += value.byteLength;
      if (size > maxRequestBytes) throw new Fault("Invalid");
      body += decoder.decode(value, { stream: true });
    }
    return JSON.parse(body + decoder.decode());
  } catch {
    await stream.cancel().catch(() => {});
    throw new Fault("Invalid");
  } finally {
    stream.releaseLock();
  }
}

export default {
  async fetch(request, env) {
    try {
      const url = new URL(request.url);
      if (url.pathname !== "/v1/execute") throw new Fault("NotFound");
      if (url.protocol !== "https:" || url.search || request.method !== "POST") throw new Fault("Invalid");
      const site = await authorize(env, request.headers.get("Authorization"));
      const req = await requestJSON(request);
      if (!isObject(req)) throw new Fault("Invalid");
      if (req.AccountID !== env.ACCOUNT_ID || req.SiteID !== site.id) throw new Fault("Forbidden");
      const id = env.COORDINATOR.idFromName(env.ACCOUNT_ID);
      return await env.COORDINATOR.get(id).fetch("https://coordinator.internal/v1/execute", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ req, site }),
        redirect: "error",
      });
    } catch (error) {
      return failure(error);
    }
  },
};

export class AccountCoordinator {
  #running = false;
  #leaseWaiters = [];
  #otherWaiters = [];
  #leaseBurst = 0;

  constructor(ctx, env) {
    this.storage = ctx.storage;
    this.env = env;
  }

  async #acquire(lease) {
    if (!this.#running) {
      this.#running = true;
      this.#leaseBurst = lease ? 1 : 0;
      return;
    }
    const limit = lease ? maxQueue : maxQueue - reservedLeaseSlots;
    if (this.#leaseWaiters.length + this.#otherWaiters.length >= limit) throw new Fault("RateLimited");
    const waiters = lease ? this.#leaseWaiters : this.#otherWaiters;
    await new Promise((resolve) => waiters.push(resolve));
  }

  #release() {
    if (this.#leaseWaiters.length && (this.#leaseBurst < maxLeaseBurst || !this.#otherWaiters.length)) {
      this.#leaseBurst++;
      this.#leaseWaiters.shift()();
    } else if (this.#otherWaiters.length) {
      this.#leaseBurst = 0;
      this.#otherWaiters.shift()();
    } else {
      this.#running = false;
    }
  }

  async fetch(request) {
    // The private binding receives the allowlist entry selected by authentication.
    const startedAt = Date.now();
    const deadline = startedAt + requestBudgetMs;
    try {
      const { req, site } = await request.json();
      // Storage input gates permit interleaving during remote I/O. Each request
      // holds this slot until its durable state and upstream work have completed.
      await this.#acquire(leaseOperations.has(req.Op));
      try {
        if (Date.now() >= deadline) throw new Fault("Unavailable");
        return success(await dispatch(this.storage, { ...this.env, cfDeadline: deadline, cfRequestStartedAt: startedAt }, req, site));
      } finally {
        this.#release();
      }
    } catch (error) {
      return failure(error);
    }
  }
}
