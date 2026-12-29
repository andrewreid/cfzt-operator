import { list } from "./api.js";
import { Fault } from "./fault.js";
import { isObject } from "./validation.js";

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$(?![\s\S])/i;

export function isProviderID(value) {
  return typeof value === "string" && uuid.test(value);
}

function isProviderName(value) {
  return typeof value === "string" && value.length > 0 && value.length <= 506 && [...value].length <= 253 &&
    value.trim() === value && !/[\x00-\x1f\x7f]/.test(value);
}

export async function resolveIdentityProviders(env, input) {
  if (!isObject(input) || Object.keys(input).length !== 1 || !Array.isArray(input.Refs) ||
      !input.Refs.length || input.Refs.length > 450) throw new Fault("Invalid");
  for (const ref of input.Refs) {
    if (!isObject(ref) || Object.keys(ref).length !== 1 ||
        !(isProviderID(ref.UUID) || isProviderName(ref.Name))) throw new Fault("Invalid");
  }

  const providers = await list(env, `/accounts/${env.ACCOUNT_ID}/access/identity_providers`);
  return input.Refs.map((ref) => {
    const matches = ref.UUID ? providers.filter((provider) => isProviderID(provider?.id) &&
      provider.id.toLowerCase() === ref.UUID.toLowerCase()) : providers.filter((provider) => provider?.name === ref.Name);
    if (!matches.length) throw new Fault("NotFound");
    if (matches.length !== 1) throw new Fault("Conflict");
    if (!isProviderID(matches[0].id)) throw new Fault("Unavailable");
    return matches[0].id.toLowerCase();
  });
}
