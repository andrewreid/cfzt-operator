# CFZT CRD Contract

Use this as the stable authoring contract for `cfzt.reid.ee/v1alpha1` manifests.

## Resources

| Kind | Scope | Short name | Purpose |
|---|---|---|---|
| `CloudflareTunnel` | Cluster | `cft` | Reconciles one coordinator-owned Cloudflare Tunnel, stores its token, and runs `cloudflared`. |
| `CloudflareExposure` | Namespaced | `cfe` | Publishes one hostname through a tunnel, with optional proxied DNS and Cloudflare Access. |
| `CloudflareAccessPolicy` | Cluster | `cfap` | Manages one reusable account-level Cloudflare Access policy. |
| `CloudflareTunnelRoute` | Cluster | `cftr` | Registers one private-network CIDR route on a tunnel. |

Only `CloudflareExposure` gets `metadata.namespace`. Cluster-scoped CFZT CRs must not include a namespace.

## Ownership And Conflicts

The coordinator verifies ownership before mutating Cloudflare resources.

| Resource | Ownership record | Foreign or conflict reason |
|---|---|---|
| Tunnel | Coordinator binding for the site and tunnel CR UID | `ForeignTunnel` |
| Exposure Access app | Access tags with `managed-by=cfzt-operator` and source UID chunks | `ForeignResource` or `HostnameConflict` |
| Exposure DNS CNAME | DNS record comment with `managed-by=cfzt-operator source-uid=<exposure-uid>` | `ForeignResource` or `HostnameConflict` |
| Access policy | Coordinator binding for the site and policy CR UID | `ForeignPolicy` |
| Tunnel route | Site-owned tunnel plus route comment `managed-by=cfzt source-uid=<route-uid>` | `ForeignRoute` |

Ingress rules inside the tunnel config are not individually tagged. The tunnel controller rewrites the full tunnel config from current Kubernetes state.

For an Exposure with `spec.failover`, shared Access apps and the DNS CNAME carry the failover-group ID as their `source-uid`. The coordinator authorizes writes for the site holding the current group lease and matching ownership generation.

## Conditions

Every CFZT CR uses only `Ready` and `Progressing` conditions. Detailed state appears in `Reason` and `Message`.

Common waiting or conflict reasons include:

- `CredentialsMissing`
- `TunnelNotReady`
- `PolicyNotReady`
- `HostnameConflict`
- `ForeignResource`
- `ForeignTunnel`
- `ForeignPolicy`
- `ForeignRoute`
- `BlockedByExposures`
- `BlockedByRoutes`
- `NetworkInvalid`

Failover Exposures (`spec.failover`) add:

- `Standby` — another site holds the active lease.
- `AwaitingPromotion` — manual promotion is required to acquire a lease.
- `LeaseConflict` — the coordinator rejected the group scope or ownership generation.
- `FailoverRequiresManagedDNS` — referenced tunnel has `dns.manage: false`.
- `FailoverGroupConflict` — another Exposure in this cluster shares the group.

## Deletion

Deletion runs through `cfzt.reid.ee/finalizer`. A tunnel, route, or policy that
has started coordinator reconciliation also carries `cfzt.reid.ee/coordinator-cleanup`
so the coordinator can clean up a creation whose ID never reached Kubernetes status.

| Delete | Behavior |
|---|---|
| `CloudflareExposure` | Removes owned Access app, DNS CNAME, and tunnel ingress rule. |
| `CloudflareTunnelRoute` | Deletes the owned Cloudflare private-network route. |
| `CloudflareAccessPolicy` | Blocks with `BlockedByExposures` until no Exposure references it. |
| `CloudflareTunnel` | Blocks with `BlockedByExposures` or `BlockedByRoutes` until dependants are gone, then removes `cloudflared`, token Secret, and Cloudflare Tunnel. |

The failover Exposure finalizer checks the current coordinator lease. The primary removes its group's shared CNAME and Access applications before releasing the lease. A standby removes its finalizer without changing shared state.

For cleanup plans, delete Exposures and TunnelRoutes before deleting their Tunnel. Delete Exposures before deleting an AccessPolicy they reference.

## Upgrade Caveat

The API is `v1alpha1` and has no conversion webhook. When migrating from DNS leases, retain existing CRs, UIDs and status. Follow the repository migration procedure for stopping old controllers, importing ownership and starting sites in order. Apply the CRDs explicitly. Helm installs CRDs from `charts/cfzt-operator/crds/` and skips updates during `helm upgrade`.
