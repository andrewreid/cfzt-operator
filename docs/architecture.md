# cfzt-operator architecture

Reconciliation semantics, package layout, binding decisions, and invariants. Read this before making changes to controller or cloudflare-client code.

## Design philosophy

The hard part of this operator is not making Cloudflare API calls. It is:

- deciding what the operator owns
- preventing accidental deletion of resources it did not create
- handling partial failure without rollback
- making repeated reconciles idempotent
- reporting useful status when things go wrong

Every decision below follows from these constraints.

## Resource controllers and origin health

`CloudflareTunnel`, `CloudflareExposure`, `CloudflareAccessPolicy`, and `CloudflareTunnelRoute` are reconciled by separate controllers. The key asymmetry: **only the Tunnel controller assembles the full tunnel-config document.** The coordinator executes its validated writes.

The Exposure controller validates origins and manages DNS and Access applications. The AccessPolicy controller manages reusable policies. The Tunnel controller combines current Exposures with the accepted snapshots in Tunnel status. Leader election (D12) and one concurrent reconcile (D19) serialize writes per cluster. The coordinator checks site and tunnel ownership before replacing the complete document.

The [publication contract](https-origins.md) describes rollout and retry ordering. A pending hash survives a lost response or status conflict. The controller clears it together with the accepted hash and per-route snapshots. A connector rollout must complete before a configuration can reference new CA paths.

The health controller has a separate work queue and no Cloudflare client. It queries the authenticated probe sidecar in each Ready connector pod and updates the Exposure status. Status-only changes do not enqueue the resource controllers. The health and publication controllers use versioned Kubernetes status updates to avoid overwriting each other's work.

The Exposure controller **must never** call the tunnel-configurations endpoint.

## Cross-controller watches (D20)

The Tunnel controller watches Exposure spec and lifecycle changes, and TunnelRoute changes that affect deletion. Both the Exposure and Tunnel controllers watch ConfigMaps via a namespaced CA reference index. The Tunnel controller also watches its immutable copies and DaemonSet.

Exposure controller watches `CloudflareTunnel` (maps to all Exposures referencing that Tunnel) so Tunnel status writes (route hashes) propagate back to Exposure `Ready` gating.

Exposure controller also watches `CloudflareAccessPolicy` (maps to Exposures using `access.applications[].policies[].policyRef.name`) so policy readiness and policy ID changes propagate into Access application binding. AccessPolicy controller watches `CloudflareExposure` (maps by those nested policy refs) so `status.referencedBy[]` and deletion blocking stay current.

TunnelRoute controller watches `CloudflareTunnel` (maps to routes by `spec.tunnelRef.name`) so route reconciliation follows Tunnel readiness and ID changes.

Exposure lookups are indexed by `spec.tunnelRef.name`, `spec.hostname`, `spec.access.applications[].policies[].policyRef.name`, and `spec.failover.group`; TunnelRoute lookups are indexed by `spec.tunnelRef.name`. Map functions, duplicate-host checks, and the failover group-conflict check should use those indexes rather than cluster-wide scans.

## Ownership model

| Resource type | Ownership record |
|---|---|
| Cloudflare Tunnel | Durable site and UID binding, plus `CloudflareTunnel.status.tunnelId` |
| Access application | `tags` field: `managed-by=cfzt-operator`, chunked `source-uid-<n>=...` values |
| Access policy | Durable site and UID binding, plus `CloudflareAccessPolicy.status.policyId` |
| DNS record | `comment` field: `managed-by=cfzt-operator source-uid=<exposure-uid>` |
| Tunnel route | Tunnel bound to the site, route ID and live ownership comment `managed-by=cfzt source-uid=<route-uid>` |
| Ingress rules | Tunnel status records the accepted rule hash, origin snapshot and CA digest for each Exposure identity |

**Mutation rule:** before updating or deleting an Access app, DNS record, or tunnel route, the operator verifies the resource's `source-uid` matches a current local CR. Mismatch → `Ready=False, Reason=ForeignResource` or route-specific `ForeignRoute`, no write.

**Failover exception (D26):** for an Exposure with `spec.failover`, the shared Access application set and DNS CNAME carry the **failover-group ID** as their `source-uid` instead of the per-CR uid (`ownership.FromFailoverGroup`), so either cluster recognizes them as owned. `MatchesComment`/`MatchesTags` accept either a per-CR uid (non-failover) or a group ID (failover). See [DR failover](#dr-failover-d26).

**Hostname conflict:** a resource exists for a hostname and its `source-uid` does not match → `Ready=False, Reason=HostnameConflict`. Do not touch. Requeue after 30 seconds. Both Exposures claiming a hostname report a conflict. The planner can retain an existing accepted rule for the same claimant while allowing unrelated updates.

**Tunnel imports** require an exact coordinator binding. Patching local status alone is insufficient.

**Policy imports** require an authorized administration site and a durable ownership binding. A matching name alone cannot establish ownership.

## Reconcile idempotency

Every reconcile follows:

1. Observe Kubernetes desired state
2. Observe Cloudflare actual state
3. Compute desired Cloudflare state
4. Verify ownership before any mutation of persistent CF resources
5. Create missing resources
6. Update differing resources
7. Delete only inside finalizers, only for owned resources
8. Write status
9. Requeue only on retryable error or periodic resync

If you cannot prove a code path is idempotent, it is wrong.

## Finalizers

All owning CRDs use finalizer `cfzt.reid.ee/finalizer`. Tunnels, private routes and reusable policies also persist `cfzt.reid.ee/coordinator-cleanup` before calling the coordinator. During deletion the controller checks for remote creations under the same site and Kubernetes UID, even if no ID reached status. Uncertain outcomes block finalizer removal until resolved.

**Exposure finalizer:** on deletion, removes the DNS record and Access applications (for owned resources only), then enqueues the owning Tunnel so the ingress doc is rewritten without the deleted Exposure. For a failover Exposure it first proves *live* lease ownership and removes the shared CNAME / Access app set only when this site holds the lease, otherwise leaving the shared resources unchanged (see [DR failover](#dr-failover-d26)).

**Tunnel finalizer:** blocks deletion while any `CloudflareExposure` references this tunnel (`Reason=BlockedByExposures`) or any `CloudflareTunnelRoute` references it (`Reason=BlockedByRoutes`). Once all dependants are deleted, the finalizer removes the Cloudflare tunnel, token Secret, and DaemonSet.

**AccessPolicy finalizer:** blocks deletion while any `CloudflareExposure` references this policy by name (`Reason=BlockedByExposures`). Once unreferenced, it verifies the tracked policy ID still has the expected name, deletes it, and removes the finalizer. Metadata-only reads are used in the delete path so unsupported Cloudflare rule variants cannot wedge cleanup.

**TunnelRoute finalizer:** verifies the tracked route ID and compact ownership comment before deleting the Cloudflare private-network route. Missing owned routes are treated as already gone.

Deletion only touches resources the local CR demonstrably owns. Partial cleanup on a previous delete attempt is handled gracefully — missing owned resources are not errors.

## DR failover (D26)

The coordinator stores an owner, site-bound tunnel ID, expiry and increasing generation for each failover group. Deploy one coordinator per account. All participating sites use that same endpoint with distinct authenticated site IDs. The operator still enforces one Exposure per group per cluster and keeps the standby connector and ingress ready. Group members share a single hostname, a proxied CNAME and a set of Access applications bearing the group's ownership marker.

The [coordinator contract](coordinator.md) defines the operations. A site evaluates [promotion evidence](promotion-evidence.md) and calls DecideV2 for Automatic and Manual or DecideV3 for HealthAware before shared resource reconciliation. The primary confirms the proposed configuration after accepted ingress, Access and DNS reconcile. The coordinator uses its own time to renew a live owner at half the lease interval. Automatic permits acquisition when the group has no live owner and configured acquisition checks pass. Manual waits for an authorized, fresh `cfzt.reid.ee/force-promote` token, including on first deployment. Operators report the decision in status. The primary supplies its current generation on shared changes and the coordinator checks authority again before execution. A former owner has no permission to mutate shared resources.

[HealthAware](health-aware-failover.md) adds a locally evaluated health window and a coordinator deadline for shared writes. Sustained failure suspends publication and renewal through lease expiry. Missing health suspends publication while allowing renewal. A fresh eligible candidate must win a bounded priority election after expiry or present an authorized force token. Recovered sites cannot preempt a live owner automatically.

Deletion inspects current authority before cleanup. The current owner cleans owned DNS and Access before relinquishment. A standby leaves shared resources alone. Credential failure or uncertain ownership blocks destructive cleanup. On coordinator loss the operators retry. Existing connector pods and public routing continue independently. Cloudflare mutations and object storage cannot commit atomically, so inspect the actual resource after an uncertain outcome. Expiry and promotion do not terminate old connections or fence application writers.

The Durable Object replaces the former DNS TXT mechanism completely. Use the coordinated cutover in the README. Simultaneous legacy and new deployments can each elect an owner and must be avoided.

## Status conditions

All owning CRDs expose `Ready` and `Progressing`. [Health-enabled Exposures](health-checks.md) preserve the original result in `PublicationReady` and expose per-stage evidence and local readiness.

`Reason` values:

| Value | Meaning |
|---|---|
| `CredentialsMissing` | Secret not found or missing key |
| `TunnelCreating` | Waiting for Cloudflare tunnel to become available |
| `TokenFetchFailed` | Could not retrieve tunnel token |
| `WorkloadNotReady` | DaemonSet has no ready pods |
| `OriginInvalid` | Origin field validation failure |
| `HostnameConflict` | CF resource for hostname owned by different CR |
| `ForeignResource` | CF resource owned by unknown source |
| `ForeignTunnel` | Name-matching tunnel exists with no local ID record |
| `AccessAppPending` | Access app set not yet confirmed ready |
| `PolicyNotFound` | Access policy UUID not found in account |
| `PolicyNotReady` | Referenced `CloudflareAccessPolicy` is missing, deleting, stale, or not ready |
| `DNSWriteFailed` | DNS record creation or update failed |
| `BlockedByExposures` | Tunnel deletion blocked by referencing Exposures |
| `ForeignPolicy` | Name-matching Access policy exists with no local ID record, or tracked policy name does not match |
| `TunnelNotReady` | Referenced Tunnel is missing, deleting, or lacks a Cloudflare tunnel ID |
| `NetworkInvalid` | TunnelRoute CIDR cannot be parsed or canonicalized |
| `ForeignRoute` | Existing Cloudflare private-network route is not owned by this CR |
| `RouteWriteFailed` | Cloudflare private-network route create/update failed |
| `BlockedByRoutes` | Tunnel deletion blocked by referencing TunnelRoutes |
| `UnsupportedDrift` | Tracked Access policy uses a Cloudflare rule variant outside the supported structured subset |
| `Standby` | A peer holds ownership. This condition does not test the origin. |
| `AwaitingPromotion` | Manual failover policy has no live peer and is waiting for a new force-promote token |
| `FailoverUnavailable` | The coordinator could not confirm the role. The operator reports Unknown and withholds shared writes. |
| `LeaseConflict` | Coordinator rejected the ownership or hostname binding |
| `FailoverRequiresManagedDNS` | `spec.failover` set but the referenced tunnel has `dns.manage: false` |
| `FailoverRequiresDistinctSiteID` | `spec.failover` set but a valid site ID is missing |
| `FailoverGroupConflict` | Another Exposure in this cluster shares the `spec.failover.group` |
| `Reconciled` | All resources in desired state |

## Cloudflare client interface

Go controllers issue scoped calls via `internal/cloudflare`. The Worker authenticates each site and the Durable Object authorizes Cloudflare actions. See the [protocol](coordinator.md). Only the Worker receives management credentials. The independent live test harness uses an SDK client to check real resources.

## Package layout

```
api/v1alpha1/
  cloudflaretunnel_types.go        CRD types, cluster-scoped
  cloudflareexposure_types.go      CRD types, namespaced
  cloudflareaccesspolicy_types.go  CRD types, cluster-scoped
  groupversion_info.go
  zz_generated.deepcopy.go         generated — do not edit

internal/controller/
  cloudflaretunnel_controller.go   Tunnel reconcile loop
  cloudflareexposure_controller.go Exposure reconcile loop
  cloudflareaccesspolicy_controller.go  managed Access policy reconcile loop
  cloudflaretunnelroute_controller.go   tunnel private-network route reconcile loop
  accesspolicy_hash.go             canonical policy rule hash
  health_controller.go             schedules connector probes independently of publication
  health_status.go                 aggregates evidence and combines it with publication readiness
  exposure_failover.go             D26 role gate, coordinator decisions and deletion proof
  failover_metrics.go              cfzt_failover_* metrics (labelled with site_id)
  base.go                          shared reconciler dependencies and event recorder adapter
  conditions.go                    condition helpers
  httproute_discovery.go           startup CRD detection for HTTPRoute
  indexes.go                       Exposure field indexes (incl. spec.failover.group)
  mapper.go                        typed watch map helper

internal/tunnelconfig/
  builder.go                       builds ingress[] from Exposure list; hostname-sorted, 404 catch-all last

internal/cloudflare/
  client.go                        interface + rate limiter
  real.go                          independent SDK inspection for live tests
  fake.go                          in-memory fake for tests
  tunnels.go                       tunnel + token methods
  configurations.go                tunnel-config doc methods
  access_applications.go           Access app + policy binding
  access_tags.go                   Access app tag helper for Cloudflare's tag length limit
  access_policies.go               reusable Access policy methods
  dns.go                           DNS record CRUD
  zones.go                         zone list cache + longest-suffix resolution

coordinator/                       Worker and Durable Object
internal/naming/
  names.go                         token Secret, DaemonSet, Access app naming

internal/ownership/
  owner.go                         ownership facade for comments and Access tags
  comment.go                       DNS and TunnelRoute source-uid comments
  accesstag.go                     chunked Access app source-uid tags

internal/workload/
  daemonset.go                     cloudflared DaemonSet construction
  token_secret.go                  token Secret construction

cmd/
  main.go                          manager entrypoint, leader election, controller wiring

config/                            kustomize (kubebuilder-generated)
charts/cfzt-operator/              Helm chart (hand-written)
.github/workflows/
  ci.yaml                          lint + test + generated-drift gate
  live-smoke.yaml                  trusted PR and manual live Cloudflare smoke
  release.yaml                     manual release gate, image + chart publish

test/live/
  cloudflare_smoke_test.go         opt-in live Cloudflare lifecycle smoke
  failover_smoke_test.go           opt-in live DR failover lifecycle smoke
  harness.go                       live smoke Kubernetes and Cloudflare helpers
```

## Tunnel-config doc

The tunnel-config doc is the `cfd_tunnel/{id}/configurations` resource in the Cloudflare API. It contains an `ingress[]` array — one rule per published hostname, plus a final catch-all `http_status:404`.

The operator owns the entire doc. Pre-existing rules in the doc are overwritten on first reconcile. Individual rules are not tagged — the doc is derived entirely from Kubernetes state.

More specific hostnames precede less specific ones. At equal depth, concrete hosts precede wildcards. Hostname and resource identity break ties. The 404 catch-all is always last.

The Tunnel controller records `status.pendingIngressDocHash` before sending a replacement. A successful write commits `ingressDocHash` and the per-UID route snapshots and clears the pending marker. Reconciliation replays the current plan after an uncertain write, even when the desired hash has returned to the previous value. [HTTPS origins and shared publishing](https-origins.md) describes the recovery and trust rollout sequence.

## cloudflared DaemonSet

The operator manages one DaemonSet named `cloudflared-<tunnel-name>` in `spec.cloudflared.namespace`. Token rotation is signalled via a pod-template annotation `cfzt.reid.ee/token-checksum=<sha256(token)>` — changing the checksum triggers a rolling update. The DaemonSet is never deleted and recreated for token rotation.

`updateStrategy: RollingUpdate, maxUnavailable: 1`.

The first enabled health check adds an `origin-probe` container with its own mutual TLS server identity and read-only origin CA mounts. No application health result feeds the pod readiness or liveness probe. A deployment or startup failure of the sidecar itself can affect pod readiness.

When `hostNetwork: true`, `dnsPolicy` is set to `ClusterFirstWithHostNet`.

The cloudflared image is pinned to a specific version as a Go constant in `internal/workload/daemonset.go`. The `:latest` tag is rejected by CRD validation. Generated pods set `automountServiceAccountToken: false`, run with `seccompProfile: RuntimeDefault`, and expose cloudflared metrics on container port `2000`.

## Binding decisions

| # | Decision |
|---|---|
| D1 | Remotely-managed tunnel config only. cloudflared pods get no `config.yml`. |
| D2 | DNS managed by default. `spec.dns.manage: false` → operator creates zero DNS records. |
| D3 | Superseded by D24. Existing Access policy UUID binding remains supported. |
| D4 | Per-tunnel token stored in operator-managed Secret. No `cert.pem`. |
| D5 | CR-only interface. No annotation controller. |
| D6 | `CloudflareTunnel` is cluster-scoped. cloudflared workload is namespaced. |
| D7 | DaemonSet only. No Deployment option. |
| D8 | Baseline `Ready` and `Progressing` plus diagnostic conditions on health-enabled Exposures. |
| D9 | Tunnel ownership via local `status.tunnelId`, not a CF-side tag. Name collision without local ID → `ForeignTunnel`. Access applications, DNS records, and TunnelRoutes carry `source-uid` ownership markers; Access policies are tracked by `status.policyId`. Superseded by D26 for failover Exposures (group-ID `source-uid` on the shared Access application set + CNAME). |
| D10 | Origin may be explicit, or partially derived by `sourceRef`: Service can derive host/port; HTTPRoute can derive hostname. |
| D11 | Single writer for tunnel-config doc: Tunnel controller only. Exposure controller never calls the configurations endpoint. |
| D12 | Leader election required ON. |
| D13 | Go coordinator client behind the Cloudflare interface, managed API calls from the Worker. |
| D14 | Helm OCI chart + container image on GHCR. |
| D15 | API is `v1alpha1`. Breaking changes allowed. Preserve UIDs and status when [migrating from DNS leases](../README.md#migration-from-the-dns-lease-release). |
| D16 | External (non-Kubernetes) origins are first-class. |
| D17 | Helm chart under `charts/cfzt-operator/`. CRDs in `crds/` (install-only). Leader election is always enabled. |
| D18 | CI in GitHub Actions: lint, test, generated-drift gate on PR; release workflow gates and publishes the image + chart. |
| D19 | `MaxConcurrentReconciles=1` on all controllers. |
| D20 | Cross-controller watches: Tunnel and Exposure watch referenced CA ConfigMaps. Tunnel watches owned replicas, Exposure and TunnelRoute. Exposure watches Tunnel and AccessPolicy, AccessPolicy watches Exposure, and TunnelRoute watches Tunnel. |
| D21 | All owning CRDs use `cfzt.reid.ee/finalizer`. See [Finalizers](#finalizers) for recovery of pending creations. |
| D22 | Minimum Kubernetes 1.27 (stable CEL CRD validation). |
| D23 | Helm CRDs are install-only. ArgoCD/Flux users: document in NOTES.txt. |
| D24 | `CloudflareAccessPolicy` CRD is in scope. Exposures bind Access applications through nested `access.applications[].policies[].policyRef` entries when Access is enabled. |
| D25 | `CloudflareTunnelRoute` CRD is in scope. Tunnel private-network routes are reconciled independently and block Tunnel deletion while present. |
| D26 | Account-scoped coordinator with distinct failover groups and generation checks. |
| D27 | Path-scoped Access applications are in scope via `spec.access.applications[]`; status records the realized app set in `status.cloudflare.accessApplications[]`. Root and path applications are reconciled as an ordered set and conflicting canonical domains are rejected. |

## Testing requirements

- Reconciliation-semantics changes (ownership, finalizers, tunnel-config builder) require envtest coverage.
- Unit tests use `internal/cloudflare/fake.go`. Real SDK is not reached in unit tests.
- Finalizer and deletion paths must have explicit tests.
- Hostname conflict, ForeignResource, and BlockedByExposures must each have a dedicated test.
- Cover acquisition, expiry, Manual, authorization, replay, generation changes, outages and deletion after role loss.
- No skipping tests to fix later.

After any `api/v1alpha1` change, run `make manifests generate` and commit generated output with the API change.

```sh
make manifests generate
make helm-sync-crds
make lint
make test
go test ./...
go test -tags=live ./test/live -run '^$' -count=1
go test -tags=live ./test/live -run TestCloudflarePreflight -count=1
```

The regular CI workflow runs the isolated `test/connector` module after `make test`. Trusted same-repository pull requests and manual dispatch run the live Cloudflare suite with a disposable coordinator Worker and kind cluster. The release workflow invokes its live tests with the release-configured coordinator. Cloudflare smoke fixtures use typed clients for verification and cleanup.

For local macOS smoke runs, copy `.env.live.example` to `.env.live`, fill in real Cloudflare values, then run `hack/live-cloudflare-local.sh preflight`, `hack/live-cloudflare-local.sh lifecycle`, or `hack/live-cloudflare-local.sh failover`. The lifecycle and failover commands can start Colima, create or reuse a local `kind` cluster, build the operator image with Docker, load it into kind, and run the same Go live test package. `hack/live-cloudflare-local.sh down` deletes the kind cluster and stops Colima when the local runtime is Colima-backed.
