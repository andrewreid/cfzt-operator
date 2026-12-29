# CFZT CRD contract

Use this as the stable authoring contract for `cfzt.reid.ee/v1alpha1` manifests.

## Resources

| Kind | Scope | Short name | Purpose |
|---|---|---|---|
| `CloudflareTunnel` | Cluster | `cft` | Reconciles one coordinator-owned Cloudflare Tunnel, stores its token, and runs `cloudflared`. |
| `CloudflareExposure` | Namespaced | `cfe` | Publishes one hostname through a tunnel, with optional proxied DNS and Cloudflare Access. |
| `CloudflareExposureProfile` | Cluster | `cfep` | Shares origin, health and Access settings with Exposures across namespaces. |
| `CloudflareAccessPolicy` | Cluster | `cfap` | Manages one reusable account-level Cloudflare Access policy. |
| `CloudflareTunnelRoute` | Cluster | `cftr` | Registers one private-network CIDR route on a tunnel. |
| `CloudflareFailoverRequest` | Namespaced | `cfr` | Requests a planned switchover from a HealthAware primary in the same namespace. |

Set `metadata.namespace` on namespaced kinds. Cluster-scoped resources omit it, including managed policies whose Secret reference includes a namespace.

## Ownership and conflicts

The coordinator verifies ownership before mutating Cloudflare resources.

| Resource | Ownership record | Foreign or conflict reason |
|---|---|---|
| Tunnel | Coordinator binding for the site and tunnel CR UID | `ForeignTunnel` |
| Exposure Access app | Access tags with `managed-by=cfzt-operator` and source UID chunks | `ForeignResource` or `HostnameConflict` |
| Exposure DNS CNAME | DNS record comment with `managed-by=cfzt-operator source-uid=<exposure-uid>` | `ForeignResource` or `HostnameConflict` |
| Access policy | Coordinator binding for the site and policy CR UID | `ForeignPolicy` |
| Tunnel route | Site-owned tunnel plus route comment `managed-by=cfzt source-uid=<route-uid>` | `ForeignRoute` |

The tunnel controller owns and writes the full ingress document. It tracks accepted routes in `CloudflareTunnel.status.routes`.

In v0.6, a routed Exposure owns the whole hostname and all its Access applications. Inspect the Tunnel entry's `pathOrigins` for individual route issues and `accessBlocked` for a staged publication. Inspect `CloudflareExposure.status.routeHealth` for per-origin checks.

For an Exposure with `spec.failover`, shared Access apps and the DNS CNAME carry the failover-group ID as their `source-uid`. The coordinator authorizes writes for the site holding the current group lease and matching ownership generation.

## Conditions

Start with `Ready` and its reason and message. `Progressing` describes pending reconciliation on tunnels, Exposures, profiles, policies and tunnel routes. A profile's `Ready` covers the validity of its own settings. Each Exposure reports CA bundle availability in its namespace. Read a failover request's `status.phase` and `Ready` to check the verified outcome.

Common waiting or conflict reasons include the following.

- `CredentialsMissing`
- `TunnelNotReady`
- `PolicyNotReady`
- `ProfileInvalid`
- `AccessPending`
- `IdentityProvidersUnresolved` for an Exposure whose provider references could not be resolved
- `IdentityProviderResolutionFailed` for a policy's `loginMethod` lookup failure
- `IdentitySelectorsPending` for policy identity rules Cloudflare could not confirm
- `HostnameConflict`
- `ForeignResource`
- `ForeignTunnel`
- `ForeignPolicy`
- `ForeignRoute`
- `BlockedByExposures`
- `BlockedByRoutes`
- `NetworkInvalid`

Health checks expose separate conditions for publication, connector readiness and origin health. An Exposure with failover can also report `ConfigurationMatch`, `ReadinessGatesReady` and `FailoverEligible`. Read conditions for the current generation. A `Ready` standby with reason `Standby` has warm local ingress and a peer lease owner.

`status.cloudflare.accessApplications[].authenticationManaged` tracks application IDs whose provider settings the operator has managed. Removing the last effective authentication block restores Cloudflare defaults for those applications. Existing manually configured restrictions persist on legacy applications without operator-managed authentication. [Choose identity providers](../../../docs/access.md#choose-identity-providers)

For failover, `AwaitingPromotion` indicates a Manual group awaiting a force token. `LeaseConflict` indicates a rejected scope or generation. `FailoverRequiresManagedDNS` indicates DNS management is disabled. `FailoverGroupConflict` indicates duplicate local group membership.

## Deletion

Managed resources use `cfzt.reid.ee/finalizer` for cleanup. A tunnel, route or policy also uses `cfzt.reid.ee/coordinator-cleanup` after starting coordinator reconciliation so it can clean up an interrupted creation.

| Delete | Behavior |
|---|---|
| `CloudflareExposure` | Removes owned Access applications, DNS CNAME and tunnel ingress rule. |
| `CloudflareExposureProfile` | Leaves consumers in place and blocks their publication until the reference is valid. |
| `CloudflareTunnelRoute` | Deletes the owned Cloudflare private-network route. |
| `CloudflareAccessPolicy` | Blocks with `BlockedByExposures` until no Exposure references it. |
| `CloudflareTunnel` | Blocks with `BlockedByExposures` or `BlockedByRoutes` until dependants are gone, then removes `cloudflared`, the token Secret and the tunnel. |
| `CloudflareFailoverRequest` | Requests cancellation of an in-progress operation. Verify the resulting public routing if the handoff has already started. |

The failover Exposure finalizer checks the current coordinator lease. The primary removes its group's shared CNAME and Access applications before releasing the lease. A standby removes its finalizer without changing shared state.

For cleanup plans, delete Exposures and TunnelRoutes before deleting their Tunnel. Delete Exposures before deleting an AccessPolicy they reference.

## Upgrade the CRDs

Deploy the matching coordinator first, then apply the CRDs before upgrading the operator. For path routing and conditional Bypass, use components with the relevant Exposure and Tunnel CRDs. For v0.7.0, replace any namespaced ExposureProfile CRD before applying the target chart's CRDs. Helm installs CRDs from `charts/cfzt-operator/crds/` and skips updates during `helm upgrade`. For migration from DNS leases, keep existing CRs, UIDs and status and follow the repository's coordinator migration procedure. [Upgrade procedure](../../../docs/install.md#upgrade)
