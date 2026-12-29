---
name: cfzt-cr-authoring
description: Create, review, or validate cfzt.reid.ee/v1alpha1 Kubernetes manifests for tunnels, Exposures, Exposure profiles, Access applications, identity providers and reusable policies, Service and Gateway API sources, external origins, private CIDR routes, failover and planned switchovers.
---

# Author CFZT manifests

Use this skill to produce accurate `cfzt.reid.ee/v1alpha1` manifests for the CFZT operator.

## Workflow

1. Choose the CRs for the requested outcome.
   - For a hostname, use one `CloudflareExposure` and create a `CloudflareTunnel` if needed. Use `spec.routes` for several backends on one hostname with the v0.6 API. Configure Access for protected hostnames.
   - For a reusable policy managed by Kubernetes, use `CloudflareAccessPolicy` and bind its name in each Exposure's Access application. Use `CloudflareExposureProfile` for shared origin, health or Access requirements.
   - For a private network, use `CloudflareTunnelRoute` on an existing tunnel.
   - For multi-cluster failover, use matching Exposures with the same group and hostname and one site-owned tunnel per cluster. Configure one coordinator URL and a distinct site ID per cluster. Use `CloudflareFailoverRequest` on the current primary for a planned switchover.
2. When the repository is available, verify field shape and defaults against `api/v1alpha1/*_types.go` and the Helm CRDs for the target release. Use the publishing, path routing, Access, Gateway API and failover guides in `docs/` for current examples.
3. Use plain Kubernetes YAML and commands. Set `metadata.namespace` on `CloudflareExposure`, `CloudflareExposureProfile`, and `CloudflareFailoverRequest`. The remaining CFZT kinds are cluster-scoped.

## References

Load the relevant reference.

- [CRD contract](references/crd-contract.md) covers scope, ownership, conditions, deletion and upgrades.
- [Field rules](references/field-rules.md) covers required fields, defaults, validation and immutability.
- [Recipes](references/recipes.md) provides example manifests.

## Authoring checks

Check the manifests before returning them.

- Confirm `apiVersion: cfzt.reid.ee/v1alpha1` on every CFZT CR.
- Confirm Access-enabled Exposures have an explicit hostname. Single-origin Exposures use `spec.access.applications`. Routed Exposures use `spec.access.policies` and optional prefix overrides. Set exactly one of `policyRef.uuid` or `policyRef.name` per binding.
- For multiple path backends, check that the Worker, operator and Exposure and Tunnel CRDs support `spec.routes`. Use unique literal matches, explicit origins and managed DNS for protected routes. Check inherited Access and any profile requirements. Use a Gateway listener for rewrites.
- For conditional Bypass, check that the Worker, operator, Exposure and Tunnel CRDs support it and mark each intended reusable Bypass binding with `bypass: true`. Keep the policy on the narrowest intended prefix. Cloudflared skips JWT validation for the entire application. Reserve `public: true` and the Worker's `PUBLIC_BYPASS_POLICY_ID` for unrestricted prefixes. [Conditional Bypass example](../../docs/path-routing.md#allow-anonymous-access-from-australia)
- For v0.7.0 application authentication and Login Methods or Authentication Method policy rules, check support in the Worker, operator, and Exposure, ExposureProfile and AccessPolicy CRDs. Confirm that each provider already exists in the account and the Worker can read identity providers for either name or UUID references. Use Access authentication to choose the offered providers, `loginMethod` to match the provider used to sign in, and `authenticationMethod` to match a supported AMR value. [Choose identity providers](../../docs/access.md#choose-identity-providers)
- Confirm Service sources include `hostname` and set `origin.port` for a multiport Service. The protocol defaults to HTTP for Service sources.
- Confirm Gateway API sources use served v1 kinds and the requested routing mode. Use `Gateway` to preserve listener routing and security controls. `Backend` sends traffic directly to the backend. An HTTPRoute source with mode omitted requires an explicit origin and skips attachment checks.
- Confirm the configured origin is reachable from the connectors. Set `spec.cloudflared.hostNetwork: true` on the tunnel if the connectors need node networking.
- Confirm route examples use one CIDR in `spec.network` and omit `virtualNetworkId` unless a non-default Cloudflare VNet UUID is intentionally required.
- Confirm referenced credential Secrets supply `accountId` and `coordinatorToken`, or map the matching keys in `spec.credentialsSecretRef.keys`.
- Confirm failover Exposures set `spec.failover.group` (RFC 1123 label, 3–63 chars), reference a tunnel with `dns.manage: true` (the default), and use a unique group within the cluster. Match the hostname and group across sites. For routed Exposures using HealthAware or `failover.health`, confirm effective checks on all participating origins. Emit the `cfzt.reid.ee/force-promote` annotation only with a fresh token value for a requested promotion.
