const statuses = new Map([
  ["Invalid", 400],
  ["Forbidden", 403],
  ["NotFound", 404],
  ["Conflict", 409],
  ["AccessPending", 409],
  ["UnsupportedAccessRule", 422],
  ["RateLimited", 429],
  ["Unavailable", 503],
]);

export class Fault extends Error {
  constructor(code) {
    super(code);
    this.code = code;
  }
}

function json(body, status) {
  return Response.json(body, {
    status,
    headers: { "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff" },
  });
}

export function success(result) {
  return json({ Result: result ?? null }, 200);
}

export function failure(error) {
  const status = error instanceof Fault ? statuses.get(error.code) : undefined;
  return status ? json({ Code: error.code }, status) : json({ Code: "Unavailable" }, 503);
}
