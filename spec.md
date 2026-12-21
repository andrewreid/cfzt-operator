# cfzt-operator architecture specification

## Purpose

`cfzt-operator` is a Kubernetes operator for publishing workloads through Cloudflare Zero Trust, Cloudflare Tunnel, and Cloudflare Access.

The primary goal is to let a cluster user expose a workload by creating a single small custom resource alongside their workload, in the broad spirit of `external-dns` but using a CR rather than annotations as the user-facing surface. Non-Kubernetes workloads (devices on the cluster's reachable network — e.g. Home Assistant on the LAN) are also exposable via the same CR by giving an explicit external origin; this lets users keep their entire tunnel configuration in Kubernetes / GitOps.

The operator manages the Cloudflare-side lifecycle needed to make exposure work:

- Cloudflare Tunnel lifecycle (create, delete; no auto-adoption — see D9).
- `cloudflared` connector workload lifecycle inside Kubernetes.
- Tunnel public hostname / published application route configuration via the remotely-managed tunnel-config endpoint.
- Public DNS CNAME records pointing the hostname at the tunnel.
- Cloudflare Access application creation and update.
- Cloudflare Access policy binding (existing policies by UUID in MVP Slices 1–2; managed `CloudflareAccessPolicy` CRs in Slice 4).
- Status reporting back into Kubernetes.
- Safe cleanup of Cloudflare resources owned by the operator.

The MVP is deliberately small. It does not attempt to manage every Cloudflare Zero Trust feature.

## Important design warning

The hard part of this operator is not making Cloudflare API calls.

The hard part is safe reconciliation:

- deciding what the operator owns
- preventing accidental deletion
- handling partial failure
- handling manual drift in the Cloudflare dashboard
- reporting useful status
- making repeated reconciles idempotent
- keeping the user surface small without losing explicit state

Prioritise correctness and clarity over broad feature coverage. Every later decision in this document should be read through this lens.

## Decisions

These are resolved. Treat them as binding constraints, not options.

| # | Decision |
|---|----------|
| D1 | Tunnel configuration is **remotely-managed only**. Operator writes ingress rules via the `cfd_tunnel/{id}/configurations` endpoint. Cloudflared pods are never given a `config.yml`. |
| D2 | Operator **manages public DNS CNAMEs** by default. `CloudflareTunnel.spec.dns.manage: false` opts out completely — when off the operator creates **no** external DNS records and emits **no** external-dns annotations. |
| D3 | **Superseded by D24.** Previously: `CloudflareAccessPolicy` CRD out of MVP; `CloudflareExposure.spec.access.policyRef.uuid` references existing Cloudflare Access policy by UUID. UUID-only binding remains supported alongside managed policies post-Slice 4. |
| D4 | Cloudflared uses a **per-tunnel token**, retrieved by the operator and stored in an operator-managed Kubernetes Secret. No `cert.pem`. |
| D28 | One coordinator per Cloudflare account, including single-site deployments. The operator validates and assembles desired state. Only the coordinator executes remote operations. Resource bindings in durable storage are required in addition to local status. This supersedes older local-only recovery and credential rules throughout the original implementation slices. |
| D5 | The user interface is **CR-only**. `CloudflareExposure` is the workload-facing CR. There is no annotation controller in MVP. An annotation→Exposure convenience layer may be added post-MVP without changing the core. |
| D6 | `CloudflareTunnel` is **cluster-scoped**. The cloudflared workload it manages is namespaced (default namespace `cfzt-system`, override via `spec.cloudflared.namespace`). |
| D7 | Cloudflared is deployed as a **DaemonSet only** in MVP. Image is pinned in operator code to a specific version, overridable via `spec.cloudflared.image`. |
| D8 | Every CRD retains `Ready` and `Progressing`. Failover Exposures report `ReadinessGatesReady`, `ConfigurationMatch`, `FailoverEligible` and `status.promotion` independently of the optional probe. An Exposure with an inline or inherited health check also reports publication, tunnel, DNS, origin, serving and local failover evidence. Its overall readiness requires successful publication and a healthy origin. Health evidence is observational for Automatic and Manual failover. `HealthPromotionReady` reports sustained evidence for observation and HealthAware elections. See [application health](docs/health-checks.md). |
| D9 | **Superseded by D26.** Previously: **Multi-cluster is out of scope.** No cluster-name flag. Accidental-collision safety is provided per-resource as follows: **Access applications and DNS records** are tagged with the source CR's UID (`managed-by=cfzt-operator source-uid=<uid>`) — operator refuses to mutate any tagged resource whose UID does not match a current local CR. **Cloudflare Tunnels** are named `<spec.tunnelName>-cfzt-<hash8(metadata.uid)>` and tracked by tunnel ID in `CloudflareTunnel.status.tunnelId`. If `status.tunnelId` is missing, the operator may recover a tunnel with the exact generated name; legacy unsuffixed name matches still produce `Reason=ForeignTunnel` and require manual status repair or cleanup. The SDK (`cloudflare-go/v4` v4.6.0) does not surface a tunnel `comment` field, so tunnel ownership relies on the generated name plus local ID record rather than a CF-side tag. **Ingress rules inside the tunnel-config doc are NOT individually tagged** — see D11. |
| D10 | Explicit external origins and Service defaults remain supported. [Native Gateway API](docs/gateway-api.md) adds opt-in `origin.routingMode` for Gateway listeners or direct route backends. Check current status on every resolution. Persist only the derived immutable hostname and source owner for these modes. Resolve destinations at runtime so dependency changes cannot become permanent overrides. Preserve legacy HTTPRoute hostname-only defaulting without a routing mode. |
| D11 | The Tunnel controller is the single writer for each complete ingress document. It derives rules from the current Exposures and verified last-applied snapshots in Tunnel status, and submits them via the coordinator. It never adopts rules from Cloudflare. See [publication and recovery](docs/https-origins.md). |
| D12 | **Leader election is required ON.** Together with D11 this guarantees one writer per tunnel-config doc per cluster. |
| D13 | Controllers use `internal/cloudflare` for typed coordinator calls. The Worker alone holds management credentials. The direct SDK supports independent live-test inspection. |
| D14 | Distribution: **Helm chart published as an OCI artifact to GHCR** (D17 for chart shape). Container image also on GHCR. Module path: `github.com/andrewreid/cfzt-operator`. |
| D15 | API version is `v1alpha1`. Breaking changes are permitted without a conversion webhook. Use the [coordinated migration](README.md#migration-from-the-dns-lease-release) for the move from DNS leases. Preserve existing CRs, UIDs and status for ownership imports. |
| D16 | **External (non-Kubernetes) origins are first-class.** A `CloudflareExposure` with no `sourceRef` and an explicit `origin` pointing at a LAN host, public IP, or any address reachable from the cloudflared pods is fully supported. Use case: keeping a Home Assistant / NAS / appliance tunnel in GitOps without making the device a Kubernetes Service. |
| D17 | **Helm chart shape**: hand-written under `charts/cfzt-operator/`. CRDs live in `charts/cfzt-operator/crds/` for Helm 3 native handling (install-only; upgrades do not modify CRDs — matches D15 delete-recreate policy). Templates cover Deployment, ServiceAccount, ClusterRole, ClusterRoleBinding, RBAC for leases. `values.yaml` exposes image repo/tag/pullPolicy, replicas, resources, and logLevel. The chart always passes `--leader-elect=true`; D12 is not user-toggleable in shipped installs. CRDs are NOT installed by `helmify`-style generation — written by hand. |
| D18 | **CI in scope.** GitHub Actions workflows: `ci.yaml` (lint + unit + envtest on PR), `live-smoke.yaml` (manual live Cloudflare smoke), `release.yaml` (manual versioned release → build + push image to GHCR + push Helm OCI chart to GHCR). |
| D19 | **Per-controller `MaxConcurrentReconciles=1`** for all MVP controllers. Tunnel controller remains the single writer per process for the tunnel-config doc. |
| D20 | Tunnel watches Exposure and TunnelRoute. Exposure watches Tunnel and AccessPolicy. AccessPolicy watches Exposure. TunnelRoute watches Tunnel. Exposure and Tunnel both track optional Gateway API dependencies and Services. Profile changes enqueue Exposure, Tunnel and health reconcilers. All three track CA references through profiles. |
| D21 | All owning CRDs use `cfzt.reid.ee/finalizer`. Tunnels, routes and policies add `cfzt.reid.ee/coordinator-cleanup` before remote operations so deletion checks for pending creations even when status has no ID. |
| D22 | **Minimum Kubernetes version: 1.27.** Required for stable CEL validation (`x-kubernetes-validations`) used by CRD schema (see `## CRD validation`). |
| D23 | **GitOps caveat for Helm CRDs**: D17 places CRDs in `charts/cfzt-operator/crds/` (Helm 3 native install-only behaviour). ArgoCD users who render the chart and apply manifests via Application sync will see CRDs *not* upgraded on chart upgrade — matches D15 delete-and-recreate policy. Flux users should set `install.crds: Create` and `upgrade.crds: CreateReplace` with care, again matching D15. Document this in chart `NOTES.txt`. |
| D24 | **`CloudflareAccessPolicy` CRD is in scope, ships in Slice 4.** Cluster-scoped CRD modelling reusable account-level Cloudflare Access policies with a structured rule subset (decisions: allow/deny/bypass/non_identity; rule types: email, email_domain, ip, everyone, service_token, geo; rule groups: include/exclude/require). Initial Slice 4 binding used `CloudflareExposure.spec.access.policyRef.name`; D27 removes that top-level shorthand and keeps the same `{uuid, name}` reference shape under `CloudflareExposure.spec.access.applications[].policies[].policyRef`. Name-colliding pre-existing CF policies are NOT auto-adopted (mirrors D9): `Reason=ForeignPolicy`. Deletion of a Policy CR is blocked while ≥1 `CloudflareExposure` references it (`Reason=BlockedByExposures`). Policy ownership is recorded via `status.policyId`; the CF-side policy carries `managed-by=cfzt-operator` and `source-uid=<CloudflareAccessPolicy.uid>` in its tags/decoration field (verify via Cloudflare MCP at implementation time — fall back to ID-only tracking like tunnels if no taggable field exists). |
| D25 | **`CloudflareTunnelRoute` CRD is in scope, ships in Slice 5.** Cluster-scoped CRD modelling a single Cloudflare Tunnel private-network route (CIDR → tunnel binding). One CR → one CF route. `spec.tunnelRef.name` references a `CloudflareTunnel`; `spec.network` is a single IPv4 or IPv6 CIDR; `spec.virtualNetworkId` is optional. When unset, the operator omits `virtual_network_id` from Cloudflare route create/update/list calls and lets Cloudflare apply the account default VNet; it does not manage or resolve VNets in Slice 5. `spec.comment` is optional human text, capped to fit beside the compact operator ownership tag in Cloudflare's 100-character route comment. Ownership is recorded via `status.routeId`; the CF-side route `comment` MUST carry `managed-by=cfzt source-uid=<CloudflareTunnelRoute.uid>`. Pre-existing CF routes with the same target CIDR/VNet and no matching source-uid are NOT auto-adopted: `Reason=ForeignRoute`. Tunnel deletion is blocked while ≥1 `CloudflareTunnelRoute` references the tunnel: `Reason=BlockedByRoutes`. WARP / Cloudflare One Client Split Tunnels, Gateway network policies, private DNS, and packet-level validation remain deferred — this CRD only registers the route on the tunnel side. |
| D26 | Active-passive DR uses per-group state in an account-scoped SQLite Durable Object. Site-bound requests carry generations for shared changes. [Promotion evidence](docs/promotion-evidence.md) can constrain acquisition through namespaced Kubernetes conditions and a confirmed group fingerprint. [HealthAware](docs/health-aware-failover.md) adds mandatory matching, expiring evidence, drain and a bounded priority election. A namespaced, immutable `CloudflareFailoverRequest` on the current primary authorizes one bounded, voluntary HealthAware switchover. The coordinator requires explicit source permission, a confirmed source, fresh eligible target participation, matching settings, managed CNAME readback and site-specific HTTPS proof. Only an exact confirmed destination can succeed. Interrupted transfers never trigger automatic reversal. See [planned operations](docs/switchover.md) and [contract](docs/coordinator.md). All installations use the coordinator for Cloudflare management operations. |
| D27 | **Path-scoped Access applications are in scope as an explicit per-Exposure app list (Slice 7).** `CloudflareExposure.spec.access.applications[]` is the only Access-enabled Exposure binding shape. The former top-level `spec.access.policyRef` shorthand is removed in `v1alpha1`; if retained in the schema for migration UX, it is rejected with `access.policyRef was removed in v1alpha1; use access.applications[]`. Each application entry owns one Cloudflare Access self-hosted application, one or more `self_hosted_domains` values equal to `spec.hostname` or a path under it, and an ordered list of policy refs. `access.enabled: true` requires non-empty `applications[]` and an explicit `spec.hostname`; Gateway API-derived hostnames are not accepted for Access-enabled Exposures in D27. The Exposure still owns exactly one tunnel ingress route and one DNS CNAME for `spec.hostname`; path scoping is an Access-app concern, not a tunnel-config concern. One hostname belongs to one `CloudflareExposure`; path-partitioning one hostname across multiple Exposures is out of scope. Cloudflare documents path specificity, path wildcards, and unsupported URL components. A live spike on 2026-06-02 confirmed Cloudflare accepts path primary domains (`host/v1/health`) and middle wildcards (`host/foo*/bar`), rejects multiple apps with the same bare primary `domain`, and that `List(domain=host, exact=true)` sees only the bare-host app while broad `List(domain=host)` sees bare and path apps. Therefore D27 discovery MUST NOT use `Exact=true`; it lists broadly (or list-all when needed) and client-side filters by canonical `domain` / `self_hosted_domains` under `spec.hostname`. |
| D29 | [Exposure profiles](docs/exposure-profiles.md) are optional namespaced inputs. They own no remote state. Apply defaults after source resolution on an in-memory copy. Local timeouts win per field and an inline health check replaces the whole profile check. A profile can require verified HTTPS, a specific CA or an Access application covering the hostname. Withdraw conflicting or revoked routes. Use profile identity and generation to invalidate local evidence. Compare effective settings across sites. |

## Design philosophy

The operator is lightweight, explicit, and easy to reason about.

`CloudflareExposure` is the workload interface. Each exposure is one small CR per workload. CRD spec fields are a stable contract.

The translation pipeline is:

```text
CloudflareExposure
  -> Cloudflare published route (added to tunnel-config doc)
  -> Cloudflare Access application(s)
  -> Cloudflare Access policy binding(s)
  -> Cloudflare DNS CNAME (when D2 manage=true)
```

`CloudflareTunnel` owns the tunnel and its connector. `CloudflareExposure` owns one hostname's worth of intent. Reconciled by separate controllers but the tunnel reconciler depends on the set of Exposures referencing it (D11, D20).

## MVP scope

Supported:

- Kubebuilder project scaffold under module `github.com/andrewreid/cfzt-operator`.
- One operator Deployment with leader election (D12).
- API group: `cfzt.reid.ee`.
- Cluster-scoped `CloudflareTunnel` CRD.
- Namespaced `CloudflareExposure` CRD.
- Creation of Cloudflare Tunnels with generated Cloudflare names. Recovery is limited to exact generated-name matches — see D9 (`status.tunnelId` plus `<spec.tunnelName>-cfzt-<hash8(uid)>`; legacy name-collision without a local ID record → `Reason=ForeignTunnel`).
- Per-tunnel token retrieval and storage in a Kubernetes Secret.
- Managed cloudflared DaemonSet per `CloudflareTunnel`.
- Creation and update of Cloudflare published hostname routes via tunnel-config (D1, D11).
- Creation and update of Cloudflare DNS CNAMEs (D2, when enabled).
- Creation and update of Cloudflare Access applications.
- Binding of pre-existing Access policies to Access applications by UUID (D3 / D24 — MVP Slices 1–2).
- Managed `CloudflareAccessPolicy` CRD with structured rule subset (D24 — Slice 4).
- Cluster-scoped `CloudflareTunnelRoute` CRD: private network CIDR-to-tunnel routes (D25 — Slice 5).
- Active-passive multi-cluster DR via per-Exposure `spec.failover` + coordinator lease (D26 — Slice 6).
- Path-scoped Cloudflare Access applications under one `CloudflareExposure` hostname (D27 — Slice 7).
- External (non-K8s) origins (D16).
- `Ready` and `Progressing` conditions on all CRDs (D8).
- Finalizers for owned Cloudflare resources.
- Helm OCI chart (D17) + CI/release pipeline (D18).

Deferred:

- Annotation-driven UX (D5, post-MVP convenience layer).
- Ingress source support.
- WARP routing.
- Device posture management.
- Gateway policy management.
- Full Cloudflare Gateway management.
- Multi-account support.
- Multi-cluster active-active / federation (D26 covers active-passive DR only).
- Operator Lifecycle Manager packaging.
- Cross-cluster federation.
- Validating webhooks (CRD validation rules only in MVP — see `## CRD validation`).
- Conversion webhooks (D15).
- Kubernetes versions <1.27 (D22).

## Cloudflare dashboard workflow being modelled

The operator models the manual Cloudflare Zero Trust dashboard workflow for a self-hosted application:

1. Create a published application route on a tunnel.
   - Name, e.g. `Jellyfin`.
   - Public hostname, e.g. `jellyfin.reid.ee`.
   - Private origin URL, e.g. `http://jellyfin.media.svc.cluster.local:8096`.
   - Attached to a Cloudflare Tunnel.

2. Create one or more Cloudflare Access applications protecting that hostname or specific paths under it.
   - Application name, e.g. `Jellyfin`.
   - Bound to `jellyfin.reid.ee` or a path target such as `jellyfin.reid.ee/public-*`.
   - Attached to one or more ordered policies, e.g. `family-only`.

The operator treats these as separate Cloudflare resources reconciled from one `CloudflareExposure`.

## Primary user experience

A user creates one `CloudflareTunnel` per tunnel and one `CloudflareExposure` per workload.

### Minimal `CloudflareExposure` (in-cluster Service origin)

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  hostname: jellyfin.reid.ee
  tunnelRef:
    name: homelab
  origin:
    protocol: http
    host: jellyfin.media.svc.cluster.local
    port: 8096
  access:
    enabled: true
    applications:
      - name: root
        domains:
          - jellyfin.reid.ee
        policies:
          - policyRef:
              uuid: 0123abcd-4567-89ef-0123-456789abcdef
```

### External origin (D16) — Home Assistant on the LAN

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: home-assistant
  namespace: home
spec:
  hostname: ha.reid.ee
  tunnelRef:
    name: homelab
  origin:
    protocol: http
    host: homeassistant.lan        # any address reachable from cloudflared pods
    port: 8123
  access:
    enabled: true
    applications:
      - name: root
        domains:
          - ha.reid.ee
        policies:
          - policyRef:
              uuid: 0123abcd-4567-89ef-0123-456789abcdef
```

Requirement: cloudflared pods must have a network path to the origin. With default cluster networking, in-cluster Service DNS works out of the box. For LAN targets, cluster nodes must route to the LAN (most home clusters do) or cloudflared must run with `hostNetwork: true` — settable via `spec.cloudflared.hostNetwork`.

### With optional `sourceRef` (Slice 3)

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  hostname: jellyfin.reid.ee
  tunnelRef:
    name: homelab
  sourceRef:                       # optional
    apiVersion: v1
    kind: Service
    name: jellyfin
  origin:
    protocol: http
    host: jellyfin.media.svc.cluster.local
    port: 8096
  access:
    enabled: true
    applications:
      - name: root
        domains:
          - jellyfin.reid.ee
        policies:
          - policyRef:
              uuid: 0123abcd-4567-89ef-0123-456789abcdef
```

When `sourceRef` is set and resolves to a same-namespace resource, the controller adds an `ownerReference` from the `CloudflareExposure` to the source resource. Deleting the source garbage-collects the Exposure, which fires the Exposure finalizer and cleans Cloudflare state.

For Service and Gateway API source resolution, see D10. Explicit origins without a source continue to work.

### With DR failover (Slice 6, D26)

The same `CloudflareExposure` manifest is applied — via GitOps — to **two** clusters that both run cfzt-operator (each with its own `--site-id`) against the same Cloudflare account. `spec.failover.group` ties the two copies together as one logical exposure; whichever cluster holds the coordinator lease serves the hostname.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  hostname: jellyfin.reid.ee
  tunnelRef:
    name: homelab                  # a per-cluster CloudflareTunnel (dns.manage: true required)
  origin:
    protocol: http
    host: jellyfin.media.svc.cluster.local
    port: 8096
  access:
    enabled: true
    applications:
      - name: root
        domains:
          - jellyfin.reid.ee
        policies:
          - policyRef:
              uuid: 0123abcd-4567-89ef-0123-456789abcdef
  failover:
    group: jellyfin-dr             # identical on both clusters
    leaseSeconds: 60               # optional
    promotionPolicy: Automatic     # optional; Automatic (default) | Manual | HealthAware
```

On the cluster holding the lease, `status.failover.role` is `Primary`; on the other it is `Standby` with `leaseOwner` naming the primary's site ID. See `## DR failover`.

## CRD model

### CloudflareTunnel (cluster-scoped)

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareTunnel
metadata:
  name: homelab
spec:
  credentialsSecretRef:
    name: cloudflare-credentials
    keys:
      accountId: accountId           # default "accountId"
      coordinatorToken: coordinatorToken             # default "coordinatorToken"
  tunnelName: homelab-rke2           # human base name; CF name becomes homelab-rke2-cfzt-<hash8(uid)>
  dns:
    manage: true                     # D2 default
  cloudflared:
    namespace: cfzt-system           # default cfzt-system
    # Omit image to use the operator's tested default; set it only to override.
    hostNetwork: false               # set true to reach LAN origins (D16)
    resources: {}
    nodeSelector: {}
    tolerations: []
    affinity: {}
status:
  tunnelId: ""
  tokenSecretRef:
    name: ""
  dnsMode: ""                        # "managed" or "external"
  routes:                            # written by Tunnel controller per D11/D20
    - exposureUid: 4f8b1c2e-...      # CloudflareExposure metadata.uid
      namespace: media
      name: jellyfin
      hostname: jellyfin.reid.ee
      hash: sha256:abcdef...         # sha256 of the canonical rule JSON
      lastWrittenAt: 2026-05-19T10:00:00Z
  conditions: []
```

Kubebuilder markers (non-exhaustive):

- `+kubebuilder:resource:scope=Cluster,shortName=cft`
- `+kubebuilder:subresource:status`
- `+kubebuilder:printcolumn:name=Tunnel,type=string,JSONPath=.spec.tunnelName`
- `+kubebuilder:printcolumn:name=TunnelID,type=string,JSONPath=.status.tunnelId`
- `+kubebuilder:printcolumn:name=Ready,type=string,JSONPath=.status.conditions[?(@.type=="Ready")].status`
- `+kubebuilder:printcolumn:name=Age,type=date,JSONPath=.metadata.creationTimestamp`

`CloudflareTunnel` controller responsibilities:

1. Resolve coordinator credentials from the referenced Secret.
2. Reconcile tunnel identity (see D9 + `## Ownership and deletion semantics`): desired Cloudflare name is `<spec.tunnelName>-cfzt-<hash8(metadata.uid)>`. If `status.tunnelId` is set, `Get(id)` and verify the name is desired, or rename legacy `spec.tunnelName` to the desired generated name. If unset, recover exactly one bound generated-name tunnel by writing its ID to status; a legacy unsuffixed match remains `Ready=False, Reason=ForeignTunnel`; otherwise create the generated-name tunnel.
3. Store the Cloudflare tunnel ID in `status.tunnelId`.
4. Retrieve the tunnel token (D4) through the coordinator and create/update the token Secret. Record its name in `status.tokenSecretRef`.
5. Create or update the cloudflared DaemonSet (D7) in `spec.cloudflared.namespace`. Stamp a token-checksum annotation on the pod template so token rotations roll the workload.
6. Validate each referencing Exposure, plan the complete document and stage immutable CA copies. Wait for the connector rollout before publishing new CA paths. Persist the pending hash before any PUT.
7. Record the accepted document hash and per-Exposure snapshots in Tunnel `status.routes[]` in the same status update that clears the pending hash. Retire obsolete CA copies once their mounts are gone.
8. Set `Ready=True` once tunnel exists, token Secret exists, DaemonSet has at least one ready pod, and the latest ingress write succeeded.

### CloudflareExposure (namespaced)

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  displayName: Jellyfin              # optional, defaults to metadata.name
  hostname: jellyfin.reid.ee
  tunnelRef:
    name: homelab
  sourceRef:                         # optional; Slice 3 derives origin
    apiVersion: v1
    kind: Service
    name: jellyfin
  origin:
    protocol: http
    host: jellyfin.media.svc.cluster.local
    port: 8096
  access:
    enabled: true
    applications:
      - name: root
        domains:
          - jellyfin.reid.ee
        policies:
          - policyRef:
              uuid: 0123abcd-4567-89ef-0123-456789abcdef    # OR name: family-only
  failover:                          # optional; Slice 6 (D26). Cross-cluster active-passive DR.
    group: jellyfin-dr               # required when failover present; logical-exposure identity
    leaseSeconds: 60                 # optional; default 60, min 30, max 600
    promotionPolicy: Automatic       # optional; Automatic (default) | Manual | HealthAware
    configurationPolicy: Observe     # optional, Observe (default) or RequireMatch
    readinessGates: []               # optional, up to eight local condition checks
status:
  cloudflare:
    accessApplications: []           # Slice 7 (D27); Access app IDs, keyed by name
    publicHostnameRouteHash: ""      # SHA of the rule the tunnel reconciler placed
    dnsRecordId: ""                  # only when D2 manage=true
  failover:                          # populated only when spec.failover is set (Slice 6, D26)
    role: Standby                    # Primary | Standby | Unknown
    siteId: homelab-dr               # this process's --site-id
    leaseOwner: homelab-primary      # site-id currently holding the lease
    leaseExpiresAt: 2026-06-02T10:00:00Z
    leaseRenewedAt: 2026-06-02T09:59:30Z
    lastRoleTransitionAt: 2026-06-02T09:30:00Z
    observedPrimaryTunnelId: ""      # tunnel ID recorded in the lease record
    lastForcePromoteToken: ""        # last honored cfzt.reid.ee/force-promote token (replay guard)
  conditions: []
```

For path-scoped Access rules, add more application entries under the same Exposure:

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: ntfy
  namespace: ntfy
spec:
  displayName: ntfy
  hostname: ntfy.reid.ee
  tunnelRef:
    name: oci-dr-tunnel
  origin:
    protocol: http
    host: ntfy.ntfy.svc.cluster.local
    port: 80
  access:
    enabled: true
    applications:
      - name: root
        domains:
          - ntfy.reid.ee
        policies:
          - policyRef:
              name: ntfy-auth-required
      - name: public-endpoints
        domains:
          - ntfy.reid.ee/alerts-*
          - ntfy.reid.ee/v1/health
        policies:
          - policyRef:
              name: public-australia-only
```

Do not add a redundant `ntfy.reid.ee/*` application beside `ntfy.reid.ee` unless the D27 verification spike proves the root application does not cover a required path. Cloudflare documents that more-specific path applications take precedence over the root application, while policy order within one application is separate from path specificity across applications.

Kubebuilder markers:

- `+kubebuilder:resource:scope=Namespaced,shortName=cfe`
- `+kubebuilder:subresource:status`
- `+kubebuilder:printcolumn:name=Hostname,type=string,JSONPath=.spec.hostname`
- `+kubebuilder:printcolumn:name=Tunnel,type=string,JSONPath=.spec.tunnelRef.name`
- `+kubebuilder:printcolumn:name=Access,type=boolean,JSONPath=.spec.access.enabled`
- `+kubebuilder:printcolumn:name=Role,type=string,JSONPath=.status.failover.role` (Slice 6, D26; empty for non-failover Exposures)
- `+kubebuilder:printcolumn:name=Ready,type=string,JSONPath=.status.conditions[?(@.type=="Ready")].status`
- `+kubebuilder:printcolumn:name=Age,type=date,JSONPath=.metadata.creationTimestamp`

`CloudflareExposure` controller responsibilities:

1. Resolve the referenced `CloudflareTunnel` and read its credentials.
2. Validate origin and hostname.
3. Ensure the desired Access application set exists when `access.enabled: true`:
   - `spec.access.applications[]` builds one application per list entry. A single root app is represented as a one-item list.
   - Names are derived from `<displayName | metadata.name>-<applications[].name>-cfzt`. Ownership is tag-based, not name-based, so names are for dashboard clarity and diagnostics; if implementation discovers a Cloudflare app-name limit, prefer a clear validation error over hidden renaming unless the API requires otherwise.
   - The Cloudflare app's primary `domain` is the first canonical domain in the entry; `self_hosted_domains` contains the full canonical ordered `domains[]` list. This avoids the verified Cloudflare rejection of multiple apps sharing one bare primary domain and keeps broad hostname listing able to discover path apps.
   - For every policy binding, `policyRef.uuid` is used verbatim; `policyRef.name` resolves the named `CloudflareAccessPolicy`. Missing, deleting, not-Ready, or stale-generation Policy CRs surface `Reason=PolicyNotFound` / `Reason=PolicyNotReady` and requeue.
   - Bind policies in the listed order using Cloudflare application policy precedence. Cloudflare still evaluates action classes in its documented order (Bypass and Service Auth before Block/Allow), so list order cannot force Allow ahead of Bypass/Service Auth.
   - Before any create/update/delete, list the relevant remote Access apps without `Exact=true`, canonicalize every remote and desired target, and validate every desired target for foreign ownership. If any target conflicts, surface `HostnameConflict` before mutating so a partially-created app set is not left behind.
   - Delete owned Access applications that are no longer desired by discovering owned live apps under `spec.hostname`, not only by trusting status-tracked IDs. For failover Primary cleanup, also discover group-owned apps under `spec.hostname` because a newly-promoted site may not have the former Primary's `status.cloudflare.accessApplications[]` entries. Never delete or mutate foreign-tagged apps.
4. Ensure the proxied DNS CNAME exists for `spec.hostname` → `<tunnelId>.cfargotunnel.com` when the tunnel has `dns.manage: true`. With Access enabled, the first managed CNAME points to a disconnected tunnel target until the coordinator completes the [Access publication checks](docs/coordinator.md#protected-dns-publication). While waiting, report `Ready=False` with reason `AccessPending` and leave the DNS record ID unset.
5. The Tunnel controller watches the Exposure independently and publishes the shared ingress document (D11).
6. Read back the route placement from the tunnel's `status.routes[]` and record `publicHostnameRouteHash` in this Exposure's status.
7. Set `Ready=True` once Access (if enabled), DNS (if managed), and the published route are all in their desired state. For failover Exposures, this applies to the Primary path; a Standby reports `Ready=True, Reason=Standby` when the live lease names another site and this site's own tunnel/connector is warm enough to take over, without requiring local Access app status entries.
8. On deletion, run a finalizer (`cfzt.reid.ee/finalizer`) that removes DNS record + every owned Access app, then enqueues the tunnel for ingress-doc update.

`access.enabled: false` skips Access application creation and removes owned live Access apps under the hostname if Access is disabled after previously being enabled; the hostname is reachable without auth.

For HTTPS, advanced origin options or an existing route change, require the desired route hash in Tunnel status before steps 3 and 4. A pending ingress write blocks new promotions and public mutations. A valid primary waiting for publication may renew a live lease without acquiring a new one. A warm standby requires its accepted route.

For failover, obtain a live role decision before performing shared Access and DNS operations. See [DR failover](#dr-failover).

### CloudflareAccessPolicy (cluster-scoped)

Ships in Slice 4 (D24). Models a reusable account-level Cloudflare Access policy. One CR → one CF policy, referenced by N `CloudflareExposure` CRs via `spec.access.applications[].policies[].policyRef.name` after D27.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareAccessPolicy
metadata:
  name: family-only
spec:
  credentialsSecretRef:
    name: cloudflare-credentials
    namespace: cfzt-system          # required; cluster-scoped CR has no implicit namespace
    keys:
      accountId: accountId          # default "accountId"
      coordinatorToken: coordinatorToken            # default "coordinatorToken"
  policyName: family-only           # base name; Cloudflare name becomes "family-only-cfzt"
  decision: allow                   # allow | deny | bypass | non_identity
  rules:
    include:                        # any-of match
      - emailDomain: reid.ee
      - email: alice@example.com
    exclude: []                     # none-of match
    require: []                     # all-of match
  sessionDuration: 24h              # optional
  purposeJustification:
    required: false
    prompt: ""                      # optional
status:
  policyId: ""                      # CF policy UUID once created
  observedRulesHash: ""             # sha256 of canonical rules JSON, for drift detection
  referencedBy:                     # populated from cross-watch on Exposures
    - namespace: media
      name: jellyfin
      uid: 4f8b1c2e-...
  referencedByCount: 0              # convenience int for kubectl printcolumn
  conditions: []
```

Rule item shape — discriminated union, exactly one field set per item:

```go
type AccessRule struct {
    Email          string `json:"email,omitempty"`           // exact email
    EmailDomain    string `json:"emailDomain,omitempty"`     // domain (no @)
    IP             string `json:"ip,omitempty"`              // IP or CIDR
    Everyone       bool   `json:"everyone,omitempty"`        // true => match all
    ServiceToken   string `json:"serviceToken,omitempty"`    // service token id (UUID)
    GeoCountryCode string `json:"geoCountryCode,omitempty"`  // ISO 3166-1 alpha-2
}
```

Kubebuilder markers:

- `+kubebuilder:resource:scope=Cluster,shortName=cfap`
- `+kubebuilder:subresource:status`
- `+kubebuilder:printcolumn:name=Decision,type=string,JSONPath=.spec.decision`
- `+kubebuilder:printcolumn:name=PolicyID,type=string,JSONPath=.status.policyId`
- `+kubebuilder:printcolumn:name=RefBy,type=integer,JSONPath=.status.referencedByCount`
- `+kubebuilder:printcolumn:name=Ready,type=string,JSONPath=.status.conditions[?(@.type=="Ready")].status`
- `+kubebuilder:printcolumn:name=Age,type=date,JSONPath=.metadata.creationTimestamp`

`CloudflareAccessPolicy` controller responsibilities:

1. Resolve coordinator credentials from the referenced Secret (same shape as Tunnel; namespace stored on the field).
2. Reconcile policy identity by ID-record: if `status.policyId` is set, `Get(id)` and verify name matches desired Cloudflare name (`<spec.policyName | metadata.name>-cfzt`); if unset, zero same-name hits → create, one same-name exact rule-shape match → recover into status, any mismatch → `Ready=False, Reason=ForeignPolicy`, no mutation.
3. Compare desired rules JSON against `status.observedRulesHash`; on mismatch, `Update` the CF policy and rewrite the hash.
4. List `CloudflareExposure` CRs referencing this Policy CR by `spec.access.applications[].policies[].policyRef.name`; populate `status.referencedBy[]` and `status.referencedByCount`.
5. Enqueue each referencing Exposure when `status.policyId` first becomes set or `observedRulesHash` changes (cross-watch — see additions to `## Tunnel configuration concurrency`).
6. Finalizer `cfzt.reid.ee/finalizer`: blocks deletion while `len(status.referencedBy) > 0` → `Ready=False, Reason=BlockedByExposures`. Once unblocked: delete CF policy only when `status.policyId` resolves and the Cloudflare policy name still matches the desired name; remove finalizer.
7. Set `Ready=True` once `status.policyId` is set and `observedRulesHash` matches desired rules.

### CloudflareTunnelRoute (cluster-scoped)

Ships in Slice 5 (D25). Models a single Cloudflare Tunnel private-network route — a CIDR (IPv4 or IPv6) bound to a tunnel so WARP clients (or peer tunnels) can reach IPs inside the CIDR. One CR → one CF route. WARP / Cloudflare One Client Split Tunnels, Gateway network policies, private DNS, and packet-level validation are out of scope; this CRD only registers the route on the tunnel side.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareTunnelRoute
metadata:
  name: homelab-lan-v4
spec:
  tunnelRef:
    name: homelab
  network: 172.16.0.0/24            # IPv4 or IPv6 CIDR
  virtualNetworkId: ""              # optional; omitted from CF calls when unset
  comment: "homelab LAN via WARP"   # optional human label, max 34 chars
status:
  routeId: ""                       # CF route UUID once created
  virtualNetworkId: ""              # CF value returned by the route API, if any
  conditions: []
```

Kubebuilder markers:

- `+kubebuilder:resource:scope=Cluster,shortName=cftr`
- `+kubebuilder:subresource:status`
- `+kubebuilder:printcolumn:name=Network,type=string,JSONPath=.spec.network`
- `+kubebuilder:printcolumn:name=Tunnel,type=string,JSONPath=.spec.tunnelRef.name`
- `+kubebuilder:printcolumn:name=RouteID,type=string,JSONPath=.status.routeId`
- `+kubebuilder:printcolumn:name=Ready,type=string,JSONPath=.status.conditions[?(@.type=="Ready")].status`
- `+kubebuilder:printcolumn:name=Age,type=date,JSONPath=.metadata.creationTimestamp`

`CloudflareTunnelRoute` controller responsibilities:

1. Resolve the referenced `CloudflareTunnel`; read credentials via the same path as the Exposure controller (Tunnel's `credentialsSecretRef` in its `cloudflared.namespace`). If the tunnel does not exist, is deleting, or has no `status.tunnelId`, surface `Reason=TunnelNotReady` and requeue. Do not require `CloudflareTunnel Ready=True`; private route registration only needs the CF tunnel ID and credentials.
2. Canonicalise `spec.network` with `net/netip.ParsePrefix` and `Prefix.Masked().String()` for both IPv4 and IPv6. Invalid CIDR → `Ready=False, Reason=NetworkInvalid` with no Cloudflare call.
3. Reconcile route identity by ID-record (mirrors D9 tunnel pattern): if `status.routeId` is set, `Get(id)` and verify canonical network, tunnel ID, and VNet match spec. If unset, `List` active routes with `tun_types=cfd_tunnel`, optional `tunnel_id`, and optional `virtual_network_id` only when `spec.virtualNetworkId` is set; exact-filter in code by canonical CIDR and VNet. Zero hits → create with compact ownership comment `managed-by=cfzt source-uid=<uid>` plus optional ` | <spec.comment>`; one or more hits → check the `comment` for matching source-uid (mutation allowed) or refuse with `Reason=ForeignRoute` (no mutation). When `spec.virtualNetworkId` is unset, the operator omits `virtual_network_id` from List/New/Edit and fails closed on exact-CIDR foreign matches because it deliberately does not resolve the account default VNet in Slice 5.
4. Compare desired network / VNet / comment against the live route; on drift, preflight the target CIDR/VNet for foreign active routes before calling `Edit`. Network and non-empty VNet changes are allowed via update (no delete-recreate), but clearing VNet after it was set is rejected by CRD validation. A different existing route at the target CIDR/VNet → `Ready=False, Reason=ForeignRoute`.
5. Set `status.routeId` and `status.virtualNetworkId` on success.
6. Finalizer `cfzt.reid.ee/finalizer`: on deletion, `Get(routeId)`, verify the compact comment source-uid matches, then `Delete` the route; remove finalizer. Foreign-tagged or missing-tag route → leave alone, remove finalizer (the route is not ours to delete).
7. Set `Ready=True` once the route is created and matches desired state.

## CRD validation

CRD fields are validated by `+kubebuilder:validation:*` markers and `x-kubernetes-validations` CEL rules. No validating webhook in MVP.

`CloudflareExposure`:

- `spec.hostname`: required unless derived from a Gateway API source with Access disabled. Native modes need a concrete hostname. The hostname must be an RFC 1123 subdomain (`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$`).
- `spec.tunnelRef.name`: required, minLength 1.
- `spec.profileRef.name` optionally selects a CloudflareExposureProfile in the same namespace. See D29.
- `spec.origin` is required unless a Service source provides defaults.
- `spec.origin.protocol`: enum `http|https`.
- `spec.origin.host` is a DNS name or IP address after source resolution.
- `spec.origin.routingMode` selects `Gateway` or `Backend`. See D10 for validation, including `spec.sourceRef.sectionName` and protocol requirements.
- `spec.origin.port`: int, 1–65535.
- `spec.access.enabled`: bool, default `false`.
- `spec.access.policyRef`: removed in D27. If retained temporarily in the schema for migration messaging, any presence is rejected with `access.policyRef was removed in v1alpha1; use access.applications[]`.
- `spec.access.applications`: map list keyed by `name` (Slice 7, D27). Required and non-empty when `access.enabled: true`; `spec.hostname` is also required when Access is enabled.
- `spec.access.applications[].name`: required RFC 1123 label; used only for deterministic K8s/status identity and generated Access app name suffix.
- `spec.access.applications[].domains`: non-empty ordered list. The first canonical entry is the Cloudflare Access application's primary `domain`; the full list is written as `self_hosted_domains` in the same order. CEL only enforces that each value equals `spec.hostname` or starts with `spec.hostname + "/"`; controller-side validation rejects schemes, ports, query strings, fragments, domains outside the Exposure hostname, and duplicate canonical coverage. `<hostname>` and `<hostname>/*` canonicalize to the same coverage for duplicate detection.
- `spec.access.applications[].domains[]` path/glob grammar (frozen by the D27 verification spike): path targets start with `/`; `?`, `#`, and explicit port syntax are rejected; at most one `*` is allowed between each pair of `/` separators, matching Cloudflare's documented Access path wildcard limit. If live validation tightens this grammar, the CRD/controller validation follows the live result.
- `spec.access.applications[].policies`: non-empty ordered list. Each entry carries `policyRef.uuid` or `policyRef.name`; nested `policyRef.uuid` uses the UUID v4 pattern and nested `policyRef.name` uses the `CloudflareAccessPolicy.metadata.name` RFC 1123 subdomain pattern.
- CEL on every nested `policies[]` item: exactly one of `{uuid, name}` must be set.

- Controller-side validation rejects duplicate canonical `applications[].domains[]` coverage and all multi-entry conflicts before any Cloudflare mutation, because CEL cannot compare all cross-entry canonical path variants cleanly.

- `spec.failover.group` (Slice 6, D26): required when `spec.failover` is present; RFC 1123 label pattern (`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`); minLength 3, maxLength 63.
- `spec.failover.leaseSeconds` (Slice 6, D26): optional int, default 60, minimum 30, maximum 600.
- `spec.failover.promotionPolicy` (Slice 6, D26): optional enum `Automatic|Manual|HealthAware`, default `Automatic`. `Manual` suppresses every automatic lease acquire (expiry and day-1 absent alike); promotion then requires the `cfzt.reid.ee/force-promote` token. HealthAware requires an inline or inherited `healthCheck` and enforces matching regardless of the configuration policy default.
- `spec.failover.health` requires an inline or inherited `healthCheck`. Under Automatic or Manual it enables local observation only. `healthyFor` and `unhealthyFor` default to 30s and 60s. HealthAware also supports per-site `priority` (0–1000), `maintenance` (default false), `failback.policy` (Manual only) and `cooldown` (default 10m). Hold durations and cooldown accept whole seconds from 1s through 24h.
- `spec.failover.configurationPolicy` defaults to `Observe`. Selecting `RequireMatch` on a primary makes enforcement persistent for the group. New strict groups need authorized bootstrap. A protected takeover requires matching confirmed evidence even with a force token.
- `spec.failover.readinessGates` requires all listed conditions on acquisition. Each gate specifies `apiVersion`, `kind`, `name` and `condition`. The expected `status` defaults to `"True"` and may be `"False"`. The assessment age limit `maxAge` defaults to 5m (1s through 24h). Optional `maxDataAge` limits the age of verified data (1s through 720h). Administrators grant get-only access for specific resources and namespaces.
- The requirement that `spec.failover` needs the referenced `CloudflareTunnel` to have `dns.manage: true` is **not** expressible in CEL (cross-resource read) and is enforced in the controller: a failover Exposure on an unmanaged-DNS tunnel goes `Ready=False, Reason=FailoverRequiresManagedDNS` and does not write a lease.

`CloudflareTunnel`:

- `spec.tunnelName`: required, minLength 1, maxLength 106. Effective Cloudflare tunnel name is `<spec.tunnelName>-cfzt-<hash8(metadata.uid)>`, capped to the existing 120-character budget.
- `spec.credentialsSecretRef.name`: required.
- `spec.credentialsSecretRef.keys.accountId`: optional, default `accountId`, maxLength 253.
- `spec.credentialsSecretRef.keys.coordinatorToken`: optional, default `coordinatorToken`, maxLength 253.
- Credentials Secret namespace is always `spec.cloudflared.namespace` (default `cfzt-system`); the API intentionally stores that namespace once.
- `spec.dns.manage`: bool, default `true`.
- `spec.cloudflared.image`: image-reference pattern allows an optional registry port, not allowed to end `:latest`.

`CloudflareAccessPolicy` (Slice 4, D24):

- `spec.credentialsSecretRef.name`: required.
- `spec.credentialsSecretRef.namespace`: required, RFC 1123 subdomain (cluster-scoped CR — namespace is stored on the field, not inherited).
- `spec.credentialsSecretRef.keys.accountId`: optional, default `accountId`, maxLength 253.
- `spec.credentialsSecretRef.keys.coordinatorToken`: optional, default `coordinatorToken`, maxLength 253.
- `spec.policyName`: optional base name; Cloudflare policy name is always `<spec.policyName | metadata.name>-cfzt`; allowed charset matches CF Access policy name rules; maxLength 120.
- `spec.decision`: required, enum `allow|deny|bypass|non_identity`.
- `spec.rules.include`, `spec.rules.exclude`, `spec.rules.require`: optional lists of rule items (default `[]`).
- Each rule item is a discriminated union with **exactly one** of `email`, `emailDomain`, `ip`, `everyone`, `serviceToken`, `geoCountryCode` set. CEL: `[has(self.email), has(self.emailDomain), has(self.ip), has(self.everyone), has(self.serviceToken), has(self.geoCountryCode)].filter(b, b).size() == 1`.
- Spec-level CEL: `size(self.rules.include) + size(self.rules.exclude) + size(self.rules.require) >= 1` — empty policies forbidden.
- `spec.sessionDuration`: optional, pattern `^[0-9]+(s|m|h|d|w|mo|y)$`.
- `spec.purposeJustification.required`: bool, default `false`.
- `spec.purposeJustification.prompt`: optional, maxLength 1000.

`CloudflareTunnelRoute` (Slice 5, D25):

- `spec.tunnelRef.name`: required, minLength 1, maxLength 253.
- `spec.network`: required. CEL validates one of:
  - IPv4 CIDR pattern `^([0-9]{1,3}\.){3}[0-9]{1,3}/([0-9]|[1-2][0-9]|3[0-2])$`
  - IPv6 CIDR pattern (compressed form accepted) `^([0-9a-fA-F:]+)/([0-9]|[1-9][0-9]|1[0-1][0-9]|12[0-8])$`
- Controller validation MUST parse the CIDR with `net/netip.ParsePrefix` for both IPv4 and IPv6, reject non-canonical-invalid addresses missed by regex (for example IPv4 octets >255), and compare routes using the masked canonical CIDR string.
- `spec.virtualNetworkId`: optional, general UUID pattern when set. Explicit empty string is accepted as unset. When unset, the operator omits `virtual_network_id` from Cloudflare route requests. Clearing a previously set value is rejected; delete and recreate the route to return to the account default VNet.
- `spec.comment`: optional, maxLength 34. Cloudflare route comments are max 100 chars; the compact ownership prefix `managed-by=cfzt source-uid=<36-char uid>` plus ` | ` leaves 34 chars for user text.
- Immutability CEL: `spec.tunnelRef.name` is immutable post-creation (routes do not migrate between tunnels via spec edit; delete + recreate). `spec.network` and non-empty `spec.virtualNetworkId` changes are mutable; the controller preflights target CIDR/VNet conflicts before `Edit`. Clearing `spec.virtualNetworkId` after it has been set is rejected because Slice 5 deliberately omits `virtual_network_id` when unset and does not send an API null to move a route back to the account default VNet.

## Tunnel configuration concurrency

D1 forces all ingress rules for a tunnel into a single configuration doc. D11 makes the `CloudflareTunnel` controller the sole writer. D12 makes the operator process the sole writer cluster-wide. D19 makes the Tunnel controller `MaxConcurrentReconciles=1`.

Flow:

```text
CloudflareExposure controller
  validates Exposure, ensures Access + DNS, writes its own status,
  enqueues the referenced CloudflareTunnel for reconcile.

CloudflareTunnel controller
  lists all CloudflareExposures with spec.tunnelRef.name == this tunnel's name,
  plans validated rules and same-identity fallback snapshots in specificity order,
  stages immutable trust bundles and checks the connector rollout,
  records the pending document hash before submitting a changed document,
  records accepted rules and hashes together after success,
  retires superseded CA projections and their owned ConfigMaps.
```

The Exposure controller MUST NOT call the tunnel-configurations endpoint. The Tunnel controller MUST NOT directly modify Exposure CRs (writes its own status only; Exposure reconciles re-read via D20 watch).

Cross-controller watches (D20):

- Tunnel controller `.Watches(&CloudflareExposure{}, EnqueueRequestsFromMapFunc(exposureToTunnel))`.
- Exposure controller `.Watches(&CloudflareTunnel{}, EnqueueRequestsFromMapFunc(tunnelToExposures))`.

**Slice 4 additions (D24)**:

- Policy controller `.Watches(&CloudflareExposure{}, EnqueueRequestsFromMapFunc(exposureToPolicy))` — refresh `status.referencedBy[]` when Exposures change nested `applications[].policies[].policyRef.name` references.
- Exposure controller `.Watches(&CloudflareAccessPolicy{}, EnqueueRequestsFromMapFunc(policyToExposures))` — propagate `status.policyId` becoming set into nested application policy bindings.
- Policy controller `MaxConcurrentReconciles=1` (single writer per CF policy; raise post-Slice 4 if needed). Extends D19.

## DR failover

The coordinator stores an owner, site-bound tunnel ID, expiry and increasing generation for each failover group. Deploy one coordinator per account. All participating sites use that same endpoint with distinct authenticated site IDs. The operator still enforces one Exposure per group per cluster and keeps the standby connector and ingress ready. Group members share a single hostname, a proxied CNAME and a set of Access applications bearing the group's ownership marker.

The [coordinator contract](docs/coordinator.md) defines the operations. A site checks local evidence and calls DecideV2 for Automatic or Manual and DecideV3 for HealthAware before shared resource reconciliation. Confirmation follows successful ingress, Access and DNS publication. Replacing a proposal advances the generation to reject delayed requests. The coordinator uses its own time to renew a live owner at half the lease interval. Automatic permits acquisition when the group has no live owner and all required evidence passes. Manual waits for an authorized, fresh `cfzt.reid.ee/force-promote` token, including on first deployment. Operators report the decision in status. The primary supplies its current generation on shared changes and the coordinator checks authority again before execution. A former owner has no permission to mutate shared resources.

Deletion inspects current authority before cleanup. The current owner cleans owned DNS and Access before relinquishment. A standby leaves shared resources alone. Credential failure or uncertain ownership blocks destructive cleanup. On coordinator loss the operators retry. Existing connector pods and public routing continue independently. Cloudflare mutations and object storage cannot commit atomically, so inspect the actual resource after an uncertain outcome. Expiry and promotion do not terminate old connections or fence application writers.

The Durable Object replaces the former DNS TXT mechanism completely. Use the coordinated cutover in the README. Simultaneous legacy and new deployments can each elect an owner and must be avoided.


## Ownership and deletion semantics

The operator is conservative. It only mutates Cloudflare resources whose ownership it can prove — **except for ingress rules inside the tunnel-config doc**, which are computed-from-K8s every reconcile and never adopted (D11).

**Ownership rules** (see D9 for rationale on tunnels):

- **Tunnels** require a durable site and UID binding matching the remote tunnel ID. A generated name and `status.tunnelId` support lookup. Import existing resources explicitly before managing them.
- **Access applications**: `tags` field carries `managed-by=cfzt-operator` and chunked `source-uid-<n>=...` values for `CloudflareExposure.uid` or failover group ID (D26). D27 app-list names are derived from `<displayName-or-metadata.name>-<applications[].name>-cfzt`; exact truncation/hash behavior is frozen by the D27 verification spike and documented with the confirmed Cloudflare app-name length limit.
- **DNS records**: `comment` field carries `managed-by=cfzt-operator source-uid=<CloudflareExposure.uid>`.
- **Ingress rules: not tagged.** The entire doc is overwritten each reconcile from K8s desired state.
- **Access policies** require a durable binding, matching remote name and ID and an authorized administration site. Resolve all local references before deletion.
- **Tunnel routes** (Slice 5, D25) require a tunnel bound to the authenticated site and a live route comment containing `managed-by=cfzt source-uid=<CloudflareTunnelRoute.uid>`. Use the status route ID for lookup. A foreign active route at the same CIDR and virtual network blocks adoption.

**Mutation rule.** Before update or delete of an Access app, DNS record, or TunnelRoute, the operator MUST verify the resource's `source-uid` matches a current local CR of the expected kind or the authorized failover group for shared DNS and Access. Group mutations also require the current ownership generation. Mismatch or missing tag → `Ready=False, Reason=ForeignResource` or route-specific `ForeignRoute`, no destructive action. Tunnels and Access policies follow the ID-based rules above instead.

**Hostname / Access target conflict rule.** If a DNS record already exists for the hostname, or an Access app already exists for any desired `self_hosted_domains` target, and its `source-uid` does not match the reconciling Exposure → `Ready=False, Reason=HostnameConflict`. Do not touch the conflicting resource. Requeue after 30 seconds. For Access apps, the controller performs one remote list pass, canonicalizes all desired and relevant remote targets, validates the full desired set for foreign ownership, and only then mutates. Exact listing/filtering strategy is frozen by the D27 verification spike; default to list-all/list-broad and client-side filtering rather than `List(domain, Exact=true)` if that exact filter cannot see path apps. `<host>` and `<host>/*` are the same canonical target, while `<host>/alerts-*` and `<host>/v1/health` are separate targets. (For an ingress conflict the planner retains only the matching, previously accepted rule and allows unrelated changes to proceed, surfacing on both as `HostnameConflict`.)

**Tunnel deletion rule.** A `CloudflareTunnel` with ≥1 referencing `CloudflareExposure` cannot complete deletion. The tunnel finalizer holds, sets `Ready=False, Reason=BlockedByExposures`. A `CloudflareTunnel` with ≥1 referencing `CloudflareTunnelRoute` (Slice 5, D25) is similarly blocked with `Ready=False, Reason=BlockedByRoutes`. Both blocks must clear before deletion completes.

**Migration.** Inventory pre-existing IDs and exact site, UID and name bindings before starting any controller. See [cutover](README.md#migration-from-the-dns-lease-release).

If an old statusful CR has `spec.tunnelName` longer than 106 characters, the generated name would exceed the 120-character budget. The controller must not rename or create in that case; it reports `Ready=False, Reason=TunnelNameInvalid`. Because `spec.tunnelName` is immutable, replace the `CloudflareTunnel` with a shorter base name and repoint dependants.

**Policy deletion rule** (Slice 4, D24; updated by D27). A `CloudflareAccessPolicy` with ≥1 referencing `CloudflareExposure` (via `spec.access.applications[].policies[].policyRef.name`) cannot complete deletion. The policy finalizer holds, sets `Ready=False, Reason=BlockedByExposures`. Mirrors the tunnel-deletion rule.

**Exposure source GC.** When `spec.sourceRef` is set and resolves in the same namespace, the Exposure controller adds an `ownerReference` from itself to the source resource. K8s GC cascades source deletion into Exposure deletion → finalizer fires.

**Drift policy.** Operator-tagged resource mutated outside the operator → reconcile rewrites to desired state. Untagged or foreign-tagged resource for the same hostname → operator leaves it alone, surfaces conflict.

## Status and conditions

Every CRD exposes these baseline conditions.

- `Ready` — desired state fully realised. `Status: True/False/Unknown`. `Reason` and `Message` carry detail.
- `Progressing` — at least one reconcile step is in flight or backing off.

A health-enabled Exposure preserves the local publication result as `PublicationReady`. While waiting on first Access publication, `PublicationReady`, `DNSReady` and `Serving` report `False` with reason `AccessPending`. The separate health reconciler maintains `status.healthCheck`, diagnostic conditions and overall readiness. Only successful publication, a ready tunnel and fresh healthy evidence for the current route can make the Exposure Ready. Health observations cannot trigger any remote mutation or change a role. See [application health](docs/health-checks.md) for the aggregation contract.

`status.cloudflare.*` carries CF resource IDs and route hashes. Slice 7 (D27) uses `status.cloudflare.accessApplications[]` as the sole Access app status shape: a map list keyed by `name`, with each entry carrying the Access app ID plus canonical domain and policy hashes. For non-failover Exposures and failover Primaries, Ready gating requires every desired app to have a matching status entry and live owned Cloudflare app. For a failover Standby **with a live peer** (`Reason=Standby`), Ready means the site has a valid Standby role and warm local tunnel state; it must not require local Access app status entries for the shared app set that only the Primary writes. A `Manual`-policy Standby that is *declining to promote* (`Reason=AwaitingPromotion`) is the exception: it reports `Ready=False` because there is no confirmed active owner. Existing routing may continue until an operator forces promotion. There is no scalar `accessApplicationId` after D27. `CloudflareTunnel.status.ingressDocHash` records the last desired tunnel-config document hash so no-op reconciles can skip redundant writes. IDs are authoritative for ownership in the operator's local view, but failover Primary cleanup must also discover live group-owned apps under the hostname because status is per-cluster while the Access app set is shared. CF-side `source-uid` tags are the defence-in-depth check before mutation.

`Reason` values (non-exhaustive):

- `CredentialsMissing`
- `TunnelCreating`, `TunnelNameInvalid`, `TokenFetchFailed`, `WorkloadNotReady`
- `OriginInvalid`, `ProfileInvalid`, `ProfileValidationPending`, `NetworkInvalid`, `HostnameConflict`, `ForeignResource`, `ForeignTunnel`, `ForeignPolicy`, `ForeignRoute`
- `AccessAppPending`, `AccessPending`, `PolicyNotFound`, `PolicyNotReady`, `DNSWriteFailed`, `RouteWriteFailed`
- `TunnelNotReady`
- `BlockedByExposures`, `BlockedByRoutes`
- `Standby`, `AwaitingPromotion`, `LeaseConflict`, `FailoverUnavailable`, `FailoverRequiresManagedDNS`, `FailoverRequiresDistinctSiteID`, `FailoverGroupConflict` (Slice 6, D26)
- `UnsupportedDrift`, `Reconciled`

## Credentials

Coordinator site credentials live in a single Kubernetes Secret per `CloudflareTunnel`, referenced by `spec.credentialsSecretRef`. Two keys (defaults `accountId` and `coordinatorToken`, override via `keys`).

Secret MUST live in the same namespace as the cloudflared workload (default `cfzt-system`). Enforced by API shape: `credentialsSecretRef` names only the Secret, and the namespace is always `spec.cloudflared.namespace`.

For tunnels with health checks, the operator manages a separate per-tunnel mutual TLS identity. The probe container receives the server certificate, its key and the probe CA certificate. Only the manager uses the client identity. No Cloudflare credential is mounted in the probe container.

The Worker holds the management token. Grant these scopes as needed.

- `Account:Cloudflare Tunnel:Edit`
- `Access: Apps and Policies:Edit`
- `Zone:Zone:Read` on every zone covered by managed hostnames — **only** when any referenced `CloudflareTunnel` has `dns.manage: true`.
- `Zone:DNS:Edit` on every zone covered by managed hostnames — **only** when any referenced `CloudflareTunnel` has `dns.manage: true`.

DR failover requires managed DNS for public CNAME routing.

## RBAC (operator ServiceAccount)

| API group | Resource | Verbs | Scope |
|---|---|---|---|
| `cfzt.reid.ee` | `cloudflaretunnels`, `cloudflareexposures` | `get,list,watch,create,update,patch,delete` | cluster |
| `cfzt.reid.ee` | `cloudflaretunnels/status`, `cloudflareexposures/status` | `get,update,patch` | cluster |
| `cfzt.reid.ee` | `cloudflaretunnels/finalizers`, `cloudflareexposures/finalizers` | `update` | cluster |
| `cfzt.reid.ee` | `cloudflareexposureprofiles` | `get,list,watch` | cluster |
| `cfzt.reid.ee` | `cloudflareexposureprofiles/status` | `get,update,patch` | cluster |
| `cfzt.reid.ee` | `cloudflareaccesspolicies` | `get,list,watch,create,update,patch,delete` | cluster (Slice 4) |
| `cfzt.reid.ee` | `cloudflareaccesspolicies/status` | `get,update,patch` | cluster (Slice 4) |
| `cfzt.reid.ee` | `cloudflareaccesspolicies/finalizers` | `update` | cluster (Slice 4) |
| `cfzt.reid.ee` | `cloudflaretunnelroutes` | `get,list,watch,create,update,patch,delete` | cluster (Slice 5) |
| `cfzt.reid.ee` | `cloudflaretunnelroutes/status` | `get,update,patch` | cluster (Slice 5) |
| `cfzt.reid.ee` | `cloudflaretunnelroutes/finalizers` | `update` | cluster (Slice 5) |
| `""` | `secrets` | `get,list,watch` | cluster (read credentials Secrets + own token Secrets) |
| `""` | `secrets` | `create,update,patch,delete` | cluster — **operator contract**: writes tunnel token Secrets named `<CloudflareTunnel.metadata.name>-token` and owned probe credentials named `<CloudflareTunnel.metadata.name>-origin-probe` in `cloudflared.namespace`. (K8s RBAC cannot pattern-match `resourceNames` so contract is enforced in code, not RBAC.) |
| `apps` | `daemonsets` | `get,list,watch,create,update,patch,delete` | cluster — operator contract: only writes DaemonSets named `cloudflared-<CloudflareTunnel.metadata.name>` in `cloudflared.namespace`. |
| `""` | `configmaps` | `get,list,watch,create,delete` | Watch source bundles and manage immutable replicas owned by the Tunnel in its connector namespace. |
| `""` | `services` | `get,list,watch` | cluster (Slice 3) |
| `gateway.networking.k8s.io` | `gateways`, `gatewayclasses`, `httproutes`, `tlsroutes` | `get,list,watch` | cluster, watches conditional on served v1 CRDs |
| `""` | `namespaces` | `get` | cluster, for `allowedRoutes` namespace selectors |
| `coordination.k8s.io` | `leases` | `get,list,watch,create,update,patch,delete` | namespaced (leader election in operator namespace) |
| `""` | `events` | `create,patch` | cluster |
| `apiextensions.k8s.io` | `customresourcedefinitions` | `get,list,watch` | cluster (Gateway API v1 discovery at startup) |

Failover requires no additional Kubernetes privileges.

## DNS management

When `CloudflareTunnel.spec.dns.manage: true` (default), operator creates a proxied CNAME for `spec.hostname` → `<tunnelId>.cfargotunnel.com` for each Exposure. Records tagged per ownership rules.

**Zone resolution.** The coordinator lists authorized zones, then matches the longest zone-name suffix of `spec.hostname`. Tokens used with managed DNS need zone read access for those zones. No PSL parsing.

**External-dns coexistence.** Operator never emits external-dns annotations. With `dns.manage: true`, users running external-dns on the same zone with overlapping hostnames must scope external-dns to other zones or filter records out. With `dns.manage: false`, operator creates no records and external-dns (or any other tool) is free to manage them. `CloudflareTunnel.status.dnsMode` reports `"managed"` or `"external"`.

## Origin resolution

The dial target is built after Service defaulting. Use a bare IPv6 address in the API. The builder adds brackets for the URI.

```text
<protocol>://<host>:<port>
```

Origin host may be in-cluster (`<service>.<namespace>.svc.cluster.local`), LAN (D16), or public IP — anything reachable from cloudflared pods.

For HTTPS, certificate verification defaults to enabled. `origin.tls.serverName` configures SNI and certificate identity. The optional `origin.tls.caBundleRef` selects an additional PEM trust bundle from the Exposure namespace. Only a content-addressed local file path is sent to Cloudflare. `origin.http.hostHeader` controls the HTTP authority independently, and `origin.http.http2` requires TLS. Both timeouts accept whole seconds from 1 to 3600. See the [origin contract](docs/https-origins.md) for validation, rotation and recovery.

When `spec.sourceRef` is set, preserve these options while filling omitted values.

- For `Service` sources, missing `origin.host` defaults to `<service>.<namespace>.svc.cluster.local`. Missing `origin.port` defaults to the source Service's single port (error if zero or multiple ports).
- Without a routing mode, `HTTPRoute` supplies a single missing hostname and requires a fully explicit origin. With a routing mode, follow the [Gateway API resolution contract](docs/gateway-api.md). Gateway and TLSRoute require a mode.

## Reconcile idempotency

Every reconcile must be safe to run repeatedly. Pattern:

1. Observe Kubernetes desired state.
2. Observe Cloudflare actual state.
3. Compute desired Cloudflare state.
4. Verify ownership tags before any mutation of persistent CF resources (not applicable to tunnel-config doc per D11).
5. Create missing resources.
6. Update differing resources.
7. Delete only inside finalizers for owned resources.
8. Write status.
9. Requeue only when necessary (after retryable error, or periodic resync for drift detection).

The Cloudflare client wrapper enforces a per-token rate limit (single shared token bucket) and exponential backoff on `429` and `5xx`.

## Cloudflare integration

The Worker implements the Cloudflare API boundary described by [coordinator v1](docs/coordinator.md). Keep Go controller calls typed and test them against the same representations as the Worker.

## Distribution

- Container image: `ghcr.io/andrewreid/cfzt-operator:<version>`. Versioned by git tag (`v0.1.0`, ...).
- Helm chart: published as OCI artifact `oci://ghcr.io/andrewreid/charts/cfzt-operator` (D14, D17).
- Image and chart versions move together.

### Helm chart layout (D17)

```
charts/cfzt-operator/
  Chart.yaml
  values.yaml
  crds/
    cloudflaretunnel.yaml          # copied from config/crd by `make manifests` + script
    cloudflareexposure.yaml
    cloudflareaccesspolicy.yaml
  templates/
    deployment.yaml
    serviceaccount.yaml
    clusterrole.yaml
    clusterrolebinding.yaml
    role-leader-election.yaml      # namespaced lease access
    rolebinding-leader-election.yaml
    NOTES.txt
```

`values.yaml` exposes:

```yaml
image:
  repository: ghcr.io/andrewreid/cfzt-operator
  tag: ""                          # defaults to .Chart.AppVersion
  pullPolicy: IfNotPresent
replicaCount: 2
resources: {}
nodeSelector: {}
tolerations: []
affinity: {}
logLevel: info
namespace: cfzt-system             # operator namespace
```

CRDs in `crds/` are install-only per Helm 3 native behaviour. Apply CRD updates explicitly during the D15 migration.

## CI / CD (D18)

GitHub Actions workflows live in `.github/workflows/`:

- `ci.yaml` — on `push` and `pull_request`:
  - `go vet ./...`
  - `make lint` (builds the custom golangci-lint binary with module plugins, clears its cache, then runs it)
  - `make manifests generate` and `make helm-sync-crds`, then `git diff --exit-code` (fail if generated drift)
  - `make test` (unit + envtest via `setup-envtest`)
  - `go test -mod=readonly -count=1 ./...` in `test/connector`
  - `make helm-lint`
  - `make security` (Go module/source checks and dependency advisories)
- `security.yaml` — scan both operator image architectures on PR/push and weekly; repeat source checks weekly and report upstream connector advisories separately. Connector findings remain visible without blocking the clean operator gates.
- `live-smoke.yaml` — live Cloudflare smoke on trusted same-repository pull requests and manual dispatch. It uses a fresh kind cluster, the local chart and image, and a disposable coordinator Worker.
- `release.yaml` — manually triggered with a semver input:
  - Run lint, generated-drift, unit/envtest, Helm lint, dependency/image security checks, chart smoke, and live Cloudflare smoke before publishing.
  - Build multi-arch image, push to `ghcr.io/andrewreid/cfzt-operator:<tag>` and `:latest` (latest only on non-prerelease releases).
  - Package chart, set `version` and `appVersion` from the requested version, push to `oci://ghcr.io/andrewreid/charts/cfzt-operator`.
  - Create the git tag and GitHub Release only after all gates pass.

The release workflow uses `GITHUB_TOKEN` with `packages: write`; CI and live-smoke workflows are read-only.

## Observability

- **Metrics** (Prometheus via controller-runtime registry):
  - `cfzt_reconcile_total{controller, result}`
  - `cfzt_reconcile_duration_seconds{controller}`
  - `cfzt_cloudflare_api_total{endpoint, status}`
  - `cfzt_cloudflare_api_duration_seconds{endpoint}`
  - `cfzt_resource_ready{kind, namespace}` (gauge; intentionally no `name` label — avoid cardinality blow-up)
  - `cfzt_failover_lease_expiry_timestamp_seconds{namespace, exposure}` and `cfzt_failover_last_transition_timestamp_seconds{namespace, exposure}` report lease expiry and local role change times. `cfzt_failover_draining{namespace, exposure}` reports a draining HealthAware primary.
  - `cfzt_failover_configuration_match{namespace, exposure}` and `cfzt_failover_eligible{namespace, exposure}` report 1 for true, 0 for false and −1 for unknown.
  - `cfzt_failover_role{namespace, name, group, site_id}` (gauge; `0`=Unknown, `1`=Standby, `2`=Primary — the role is the **value**, not a label; Slice 6, D26)
  - `cfzt_failover_lease_renew_total{namespace, name, group, site_id}` (counter; successful lease renewals by this site; Slice 6, D26)
  - `cfzt_failover_promotion_total{namespace, name, group, site_id}` (counter; promotions to Primary by this site; Slice 6, D26)
  - `cfzt_failover_promotion_pending{namespace, name, group, site_id}` (gauge 0/1; `1` while a `promotionPolicy: Manual` Standby is declining to auto-promote and awaiting a deliberate force-promote; Slice 6, D26)
- **Logs** (logr/zap, structured). Every line carries `controller`; where relevant also `namespace`, `name`, `tunnelId`, `hostname`, and for failover Exposures `siteId`, `failoverGroup`, `role`. Log level from `--zap-log-level` (default `info`).
- **Events**: emit Kubernetes Events for state transitions and Cloudflare mutations: `CreatedTunnel`, `UpdatedTunnelConfig`, `DeletedTunnel`, `CreatedAccessApp`, `UpdatedAccessApp`, `DeletedAccessApp`, `CreatedDNSRecord`, `UpdatedDNSRecord`, `DeletedDNSRecord`, `CreatedAccessPolicy`, `UpdatedAccessPolicy`, `DeletedAccessPolicy`, `HostnameConflict`, `TokenRotated`, `BlockedByExposures`, `CreatedRoute`, `UpdatedRoute`, `DeletedRoute`, `ForeignRoute`, `BlockedByRoutes`, `PromotedToPrimary`, `DemotedToStandby`, `LeaseAcquired`, `LeaseRenewed`, `LeaseLost`, `LeaseConflict`, `ForcePromoted`, `AwaitingManualPromotion` (the last nine: Slice 6, D26).

## Suggested package layout

```text
api/v1alpha1/
  cloudflaretunnel_types.go
  cloudflareexposure_types.go
  cloudflareaccesspolicy_types.go  # Slice 4 (D24)
  cloudflaretunnelroute_types.go   # Slice 5 (D25)
  groupversion_info.go
  zz_generated_deepcopy.go         # generated

internal/controller/
  cloudflaretunnel_controller.go
  cloudflareexposure_controller.go
  cloudflareaccesspolicy_controller.go  # Slice 4 (D24)
  cloudflaretunnelroute_controller.go   # Slice 5 (D25)
  accesspolicy_hash.go
  base.go
  conditions.go
  httproute_discovery.go
  indexes.go
  mapper.go

internal/tunnelconfig/
  builder.go            # builds desired ingress[] from list of Exposures

internal/cloudflare/
  client.go             # typed Cloudflare operations
  real.go               # live inspection SDK implementation
  fake.go               # in-memory fake for tests
  tunnels.go
  configurations.go
  access_applications.go
  access_tags.go        # Access app tag helper for Cloudflare's tag length limit
  access_policies.go    # Slice 4 (D24) — reusable account-level policies
                        # (distinct from access_applications.go which binds existing policy UUIDs to apps)
  routes.go             # Slice 5 (D25) — tunnel private-network routes
  dns.go
  zones.go              # zone cache + longest-suffix resolution

internal/origin/
  service.go            # Slice 3
  httproute.go          # Slice 3

internal/naming/
  names.go              # token Secret + DaemonSet + Access app naming

internal/ownership/
  owner.go              # ownership facade for comments and Access tags
  comment.go            # DNS and TunnelRoute source-uid comments
  accesstag.go          # chunked Access app source-uid tags

internal/workload/
  daemonset.go          # cloudflared DaemonSet construction
  token_secret.go

coordinator/            # Worker and Durable Object

cmd/
  main.go               # kubebuilder-generated manager entrypoint; --site-id flag (Slice 6, D26)

config/                  # kustomize, generated by kubebuilder
  default/
  rbac/
  crd/

charts/
  cfzt-operator/        # D17

.github/workflows/
  ci.yaml
  live-smoke.yaml
  release.yaml

test/live/
  cloudflare_smoke_test.go
  harness.go

docs/
  plan.md               # implementation plan (per-slice, lives in repo)
```

## Naming conventions

- `CloudflareExposure` `metadata.name`: user-chosen. Defaults to source name when `sourceRef` set; no automatic mangling.
- Access app name: `<spec.displayName | metadata.name>-<spec.access.applications[].name>-cfzt` after D27. The app entry name is required even for the root application so status, ownership diagnostics, and Cloudflare dashboard labels stay deterministic.
- Token Secret name: `<CloudflareTunnel.metadata.name>-token`. Key: `token`.
- DaemonSet name: `cloudflared-<CloudflareTunnel.metadata.name>`.
- DNS record `comment`: `managed-by=cfzt-operator source-uid=<exposure-uid>`.
- Access app `tags`: `managed-by=cfzt-operator`, chunked `source-uid-<n>=...` values.
- Tunnel Cloudflare name: `<spec.tunnelName>-cfzt-<hash8(metadata.uid)>`; ownership is tracked via a coordinator binding and `CloudflareTunnel.status.tunnelId` (no CF-side comment/tag — see D9).
- Access policy name in Cloudflare (Slice 4, D24): `<spec.policyName | metadata.name>-cfzt`; the suffix is always appended.
- Access policy ownership (Slice 4): tracked via `CloudflareAccessPolicy.status.policyId`; the controller verifies the tracked Cloudflare policy name before mutation or deletion.
- `CloudflareTunnelRoute` `metadata.name`: user-chosen. No CF-side name (routes are identified by CIDR + VNet + ID).
- Route `comment` in Cloudflare (Slice 5, D25): `managed-by=cfzt source-uid=<route-cr-uid>` plus optional user `spec.comment` text after a ` | ` separator. User comment is capped at 34 chars so the full CF comment fits Cloudflare's 100-char route limit.
- Tunnel route ownership: tracked via `CloudflareTunnelRoute.status.routeId`; CF-side `comment` source-uid is the required defence-in-depth mutation guard.
- Finalizer string: `cfzt.reid.ee/finalizer` on all CRDs (D21, plus `CloudflareAccessPolicy` in Slice 4).
- Tunnel ingress rule ordering: sorted by hostname (lexicographic). Catch-all `service: http_status:404` always last.

## Cloudflared pod spec

Reference shape (verify against the Cloudflare Kubernetes exemplar at implementation time — they may have updated probe paths / args):

```yaml
spec:
  hostNetwork: <from CloudflareTunnel.spec.cloudflared.hostNetwork>
  dnsPolicy: ClusterFirstWithHostNet   # when hostNetwork: true; otherwise ClusterFirst
  containers:
    - name: cloudflared
      image: <pinned default or spec override>
      args:
        - tunnel
        - --no-autoupdate
        - --metrics
        - 0.0.0.0:2000
        - run
      env:
        - name: TUNNEL_TOKEN
          valueFrom:
            secretKeyRef:
              name: <token-secret>
              key: token
      ports:
        - name: metrics
          containerPort: 2000
      livenessProbe:
        httpGet: { path: /ready, port: 2000 }
        initialDelaySeconds: 10
        periodSeconds: 10
      readinessProbe:
        httpGet: { path: /ready, port: 2000 }
        periodSeconds: 5
      resources: <from spec>
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        readOnlyRootFilesystem: true
        allowPrivilegeEscalation: false
        capabilities: { drop: ["ALL"] }
  template:
    metadata:
      annotations:
        cfzt.reid.ee/token-checksum: <sha256 of token>
```

DaemonSet `updateStrategy: RollingUpdate` with `maxUnavailable: 1`.

## Implementation slices

The implementer ships in slices. Each slice has a measurable definition of done.

### Slice 1 — Tunnel and connector

**Outcome**: `CloudflareTunnel` CR creates the tunnel, stores token, runs cloudflared DaemonSet. Pre-existing name-colliding tunnels are NOT auto-adopted (D9).

**Steps**:

1. Kubebuilder scaffold (module `github.com/andrewreid/cfzt-operator`, group `cfzt.reid.ee/v1alpha1`).
2. `CloudflareTunnel` types + CRD generation + Helm chart skeleton.
3. `internal/cloudflare` interface + real + fake implementations (tunnels, token).
4. Tunnel controller: credential resolution, generated-name + ID-based ownership reconciliation (see `## Ownership and deletion semantics`), token fetch, Secret upsert, DaemonSet upsert.
5. Token-rotation handling via pod-template checksum annotation.
6. Finalizer (no-op while no Exposures exist).
7. envtest coverage.

**Definition of done**:

- `kubectl apply` of a `CloudflareTunnel` against an empty Cloudflare account creates the tunnel, populates `status.tunnelId`, creates Secret `<name>-token`, creates DaemonSet `cloudflared-<name>`.
- `Ready=True` once DaemonSet has ≥1 ready pod.
- Reapply is a no-op.
- A bound generated-name tunnel is recovered into `status.tunnelId`; a pre-existing legacy `spec.tunnelName` tunnel with no local status remains `Ready=False, Reason=ForeignTunnel`.
- envtest tests pass: `TestTunnelCreate`, `TestTunnelGeneratedNameOrphanRecovery`, `TestTunnelStatusfulLegacyRenamed`, `TestTunnelForeignTunnelRefuses`, `TestTunnelTokenRotation`, `TestTunnelFinalizerNoop`, `TestTunnelConditionsTransition`.
- `ci.yaml` green.
- `helm install` against a fresh cluster works.

### Slice 2 — Exposure: routes, DNS, Access

**Outcome**: `CloudflareExposure` CR drives ingress doc, DNS CNAME, Access app, policy binding. End-to-end traffic with auth.

**Steps**:

1. `CloudflareExposure` types + CRD.
2. `internal/tunnelconfig/` builder + reconciler. Tunnel controller now lists referencing Exposures and writes ingress doc.
3. Exposure controller: validation, Access app + policy binding, DNS CNAME, enqueue tunnel, read tunnel status for route hash.
4. D20 cross-controller watches.
5. Ownership tagging on every persistent CF write; ownership verification before every mutation.
6. Hostname-conflict detection (builder + Access + DNS).
7. Finalizer: remove DNS, remove Access app, enqueue tunnel for ingress-doc update.
8. Tunnel finalizer now blocks on referencing Exposures.
9. envtest coverage.

**Definition of done**:

- `kubectl apply` of a `CloudflareExposure` results in: ingress rule in tunnel-config doc, proxied DNS CNAME, Access app with policy bound; `Ready=True`.
- External-origin example (D16) works against a host reachable from cloudflared pods.
- `kubectl delete` of the Exposure removes all three CF resources and the ingress rule.
- `kubectl delete` of the Tunnel while Exposures exist is blocked with `Reason=BlockedByExposures`.
- envtest tests pass: `TestExposureCreate`, `TestExposureDNSManagedOff`, `TestExposureAccessDisabled`, `TestExposureHostnameConflict`, `TestExposureForeignResource`, `TestExposureFinalizer`, `TestTunnelBlockedByExposures`, `TestTunnelConfigBuilderDeterministic`.
- Manual verification: `curl https://<hostname>` returns Access challenge; after auth, reaches origin.

### Slice 3 — sourceRef derivation

**Outcome**: `sourceRef` referencing Service or HTTPRoute derives missing origin/hostname fields and wires ownerReference.

**Steps**:

1. Service-source origin defaulting (`internal/origin/service.go`).
2. HTTPRoute-source hostname defaulting (`internal/origin/httproute.go`); origin remains explicit.
3. ownerReference wiring (same-namespace only).
4. HTTPRoute controller enabled only when `gateway.networking.k8s.io` CRD discovered at startup.
5. CRD validation relaxed: `origin` no longer required when `sourceRef.kind == Service` with a single-port Service.

**Definition of done**:

- Exposure with `sourceRef: Service` and no origin fields reconciles using derived `<svc>.<ns>.svc.cluster.local:<port>`.
- Deleting the Service garbage-collects the Exposure (verified by `kubectl delete service` → Exposure disappears within GC interval, CF state cleaned).
- HTTPRoute controller absent → operator boots clean with a log line "HTTPRoute CRD not found, controller disabled".
- envtest tests pass: `TestSourceRefServiceSinglePort`, `TestSourceRefServiceMultiPortRejected`, `TestSourceRefDeletionCascades`, `TestHTTPRouteHostnameDerivation`, `TestHTTPRouteCRDAbsentBootsClean`.

### Slice 4 — Managed Access policies

**Outcome**: `CloudflareAccessPolicy` CR creates and maintains a reusable account-level Cloudflare Access policy. Slice 4 originally added `CloudflareExposure.spec.access.policyRef.name` as an alternative to `uuid`; D27 later removes the top-level shorthand and moves the same ref shape under `spec.access.applications[].policies[].policyRef`.

**Steps**:

1. `CloudflareAccessPolicy` types + CRD generation + CEL validation (structured rule subset, discriminated-union rule items).
2. `internal/cloudflare/access_policies.go` interface + real + fake implementations (List, Get, Create, Update, Delete). Verify exact SDK paths via Cloudflare MCP.
3. Policy controller: credential resolution, ID-based ownership reconciliation (mirrors D9 tunnel pattern; `Reason=ForeignPolicy` on collision), rule-hash drift detection, finalizer with `BlockedByExposures`.
4. Cross-watch wiring: Policy ↔ Exposure (see additions to `## Tunnel configuration concurrency`).
5. Exposure controller: resolve top-level `policyRef.name` → `status.policyId`, bind via `Applications.Policies.Update`. `Reason=PolicyNotReady` when target Policy CR is not yet `Ready=True`. D27 replaces this controller path with nested app policy bindings.
6. CRD validation update on Exposure: exactly-one-of {uuid, name} when access enabled.
7. envtest coverage.

**Definition of done**:

- `kubectl apply` of a `CloudflareAccessPolicy` creates a CF Access policy, populates `status.policyId`, sets `Ready=True`.
- A pre-existing CF policy with name collision and no local ID record → `Ready=False, Reason=ForeignPolicy`, no mutation of the foreign policy.
- An Exposure with Slice 4 top-level `policyRef.name` binds the policy ID once the Policy CR becomes ready. D27 implementation removes this accepted shape and requires nested application bindings.
- `kubectl delete` of a Policy CR with referencing Exposures is blocked (`Reason=BlockedByExposures`); succeeds once references are removed.
- Editing `spec.rules` on a Policy CR rewrites the CF policy and propagates a reconcile to all referencing Exposures.
- envtest tests pass: `TestAccessPolicyCreate`, `TestAccessPolicyForeignRefuses`, `TestAccessPolicyRulesDrift`, `TestAccessPolicyFinalizerBlockedByExposures`, `TestAccessPolicyFinalizerUnblocks`, `TestExposurePolicyRefName`, `TestExposurePolicyRefNamePolicyNotReady`, `TestExposurePolicyRefOneOfValidation`.
- Manual: dashboard shows the policy was created; `kubectl edit cfap` rolls the rules in CF within one reconcile.

### Slice 5 — Tunnel private network routes

**Outcome**: `CloudflareTunnelRoute` CR creates and maintains a Cloudflare Tunnel private-network route (CIDR → tunnel binding). Tunnel deletion is blocked while routes reference the tunnel.

**Steps**:

1. `CloudflareTunnelRoute` types + CRD generation + CEL validation (coarse IPv4 / IPv6 CIDR shape, controller-side `net/netip.ParsePrefix` validation for both families, general UUID VNet with explicit empty as unset, compact comment length, immutable tunnelRef, reject clearing VNet after set).
2. `internal/cloudflare/routes.go` interface + real + fake implementations (List, New, Get, Edit, Delete). Verify exact SDK paths via Cloudflare MCP; use route-ID endpoints and route `comment`, not deprecated CIDR-path endpoints.
3. Route controller: credential resolution via Tunnel CR, tunnel-ID gate (`Reason=TunnelNotReady` until referenced Tunnel has `status.tunnelId`), ID-record reconcile (mirrors D9 + D24), compact comment-tag ownership, preflighted drift correction (`Edit`), finalizer cleanup with comment source-uid verification.
4. Cross-watch: Route controller `.Watches(&CloudflareTunnel{}, …)` to retry when the referenced tunnel gets `status.tunnelId` or is deleted. Tunnel controller `.Watches(&CloudflareTunnelRoute{}, …)` to recompute its `BlockedByRoutes` finalizer state.
5. Tunnel finalizer extension: block on referencing Routes with `Reason=BlockedByRoutes`, parallel to existing `BlockedByExposures`.
6. RBAC markers + Helm CRD sync + ClusterRole rows.
7. Live Cloudflare smoke coverage: extend `test/live/cloudflare_smoke_test.go` (`TestCloudflareLifecycle`) with a route create / idempotent reconcile / foreign-route conflict / cleanup phase. Packet routing through the route is NOT validated (no WARP client in kind); CF-side lifecycle is sufficient.
8. envtest coverage.

**Definition of done**:

- `kubectl apply` of a `CloudflareTunnelRoute` against a tunnel with `status.tunnelId` creates the CF route, populates `status.routeId`, sets `Ready=True`.
- `kubectl delete cloudflaretunnelroute <name>` removes the CF route and finalizer.
- A pre-existing CF route with the same target CIDR/VNet and no local ID record or with a mismatching `source-uid` comment causes `Ready=False, Reason=ForeignRoute` with no mutation of the foreign route.
- `kubectl delete cloudflaretunnel <name>` while a `CloudflareTunnelRoute` references it is blocked with `Reason=BlockedByRoutes`.
- Drift: editing `spec.network`, non-empty `spec.virtualNetworkId`, or `spec.comment` preflights target CIDR/VNet conflicts, then rewrites the CF route within one reconcile when no foreign route blocks the change. Clearing a previously set `spec.virtualNetworkId` is rejected; delete + recreate to return to the account default VNet.
- envtest tests pass: `TestCloudflareTunnelRouteCRDValidation`, `TestRouteCreate`, `TestRouteCreateIPv6`, `TestRouteForeignRefuses`, `TestRouteDriftCorrection`, `TestRouteFinalizerDeletes`, `TestRouteFinalizerLeavesForeign`, `TestRouteTunnelNotReady`, `TestTunnelBlockedByRoutes`, `TestRouteConditionsTransition`.
- Live smoke (`hack/live-cloudflare-local.sh lifecycle`) creates, re-reconciles, refuses a foreign-CIDR collision, and cleans up the `CloudflareTunnelRoute` against real Cloudflare.
- `ci.yaml` green; `helm lint` clean; manual: dashboard Networks → Routes shows the route with compact `managed-by=cfzt` source-uid in the comment.

### Slice 6 — DR failover

See [DR failover](#dr-failover) and the [coordination contract](docs/coordinator.md) for the revised implementation. Exercise acquisition, renewal, expiry, Manual, authorization, replay, generation changes, outage and finalizer safety.

### Slice 7a — Access application API foundation

**Outcome**: D27's migration boundary is implemented without multi-app fan-out yet: `spec.access.applications[]` becomes the only Access-enabled API shape, the removed top-level `spec.access.policyRef` is rejected with a clear migration error, and a one-item `applications[]` list reconciles the same root Access app behaviour Slice 2/4 had before. DNS and tunnel ingress remain one-hostname-per-Exposure.

**Steps**:

1. Preserve the D27 verification spike as executable live-smoke coverage or a documented test fixture before coding the reconcile change. Confirm: path primary domains are accepted; middle wildcards are accepted; multiple apps sharing the same bare primary domain are rejected; `List(domain=<host>, Exact=true)` misses path apps while broad listing sees them.
2. `CloudflareExposure` API: add `AccessApplicationTarget`, `AccessApplicationPolicyBinding`, and `ExposureAccessApplicationStatus` types. Remove top-level `spec.access.policyRef` from the accepted API; if the field remains in Go temporarily for CRD migration messaging, CEL rejects any presence with `access.policyRef was removed in v1alpha1; use access.applications[]`.
3. CRD validation: `access.enabled: true` requires explicit `spec.hostname` and non-empty `spec.access.applications[]`; list is map-keyed by `name`; `name` is RFC 1123 label; every app has non-empty `domains[]` and non-empty ordered `policies[]`; each nested policy ref has exactly one of `{uuid, name}`.
4. Access target canonicalization helper: canonicalize domain targets, treat `<hostname>` and `<hostname>/*` as duplicate coverage, reject schemes/ports/query/fragment/foreign hostnames, enforce the D27 path/glob grammar, and compute deterministic domain/policy hashes for status + no-op comparison.
5. `internal/cloudflare` Access app surface: change write input from single `Domain` / `PolicyUUID` to `Domains []string` / ordered `PolicyUUIDs []string`; map real SDK requests to primary `domain`, `self_hosted_domains`, and policy link `precedence`; keep fake behavior and read-side policy/domain comparison deterministic.
6. Exposure controller: build desired app targets only from `applications[]`; initially allow a single entry and reconcile it to the existing root-app behaviour. Resolve nested managed policy refs before any write; update readiness to use `status.cloudflare.accessApplications[]` only. Remove `status.cloudflare.accessApplicationId` from current status use.
7. Cross-controller wiring: AccessPolicy controller reference discovery includes nested `applications[].policies[].policyRef.name`; Exposure watches on AccessPolicy changes enqueue Exposures that reference nested policy names; AccessPolicy deletion is blocked while any nested Exposure ref exists.

**Definition of done**:

- Top-level `spec.access.policyRef` manifests are rejected by CRD validation with the D27 migration message.
- A one-entry `spec.access.applications[]` root application creates one Access app for `spec.hostname`, with expected `self_hosted_domains`, ordered policy links, ownership tags, and `status.cloudflare.accessApplications[]` entry.
- Nested `policyRef.name` reports `PolicyNotFound` / `PolicyNotReady` until the target `CloudflareAccessPolicy` is ready, then binds the resolved policy ID.
- `status.cloudflare.accessApplicationId` is no longer required for readiness or drift detection.
- envtest tests pass: `TestExposureAccessApplicationsCRDValidation`, `TestExposureAccessApplicationsSingleRootCreate`, `TestExposureAccessApplicationsPolicyRefNameNotReady`, `TestExposureAccessApplicationsResolveNestedPolicyRefs`, `TestExposurePolicyRefRemovedValidation`, `TestAccessPolicyReferencedByNestedExposure`.
- Unit tests pass: `TestAccessTargetCanonicalization`, `TestFakeAccessApplicationMultipleDomainsAndPolicies`, `TestRealAccessApplicationMapsSelfHostedDomainsAndPrecedence`.
- Live spike fixture/script leaves zero temporary Access apps or policies behind.

### Slice 7b — Multi-app path-scoped Access sets

**Outcome**: one `CloudflareExposure` owns a full set of Cloudflare Access self-hosted applications for one hostname, including path-specific applications with different ordered policy bindings. The reconciler handles create/update/delete for the desired set atomically enough to avoid mutating anything when a foreign exact-target conflict exists. See D27.

**Steps**:

1. Exposure controller: allow multiple `applications[]` entries; resolve every nested policy ref for every app before writes; build one desired object per app entry with primary `domain` equal to the first canonical `domains[]` value and `self_hosted_domains` equal to the full canonical set.
2. Remote discovery: list Access apps broadly by hostname or list-all when needed, then client-side filter by canonical `domain` and `self_hosted_domains` under `spec.hostname`. Do not use `Exact=true` for D27 discovery because the live spike proved it misses path apps.
3. Validate-all-before-mutate: canonicalize every desired and relevant remote target; reject any foreign exact target before creating, updating, or deleting any app in the set. `<host>` and `<host>/*` conflict; unrelated path targets such as `<host>/alerts-*` and `<host>/v1/health` do not.
4. Drift and deletion: update only owned apps whose domain/policy hashes differ; remove owned apps that are no longer desired; `access.enabled: false` and finalizer cleanup discover and delete owned live apps under `spec.hostname` while preserving foreign-tagged apps. Failover Primary cleanup uses the same live discovery because status is per-cluster while the app set is shared.
5. Failover integration: Primary validates and writes the full app set using failover-group `source-uid`; Standby writes no Access apps. Promotion performs the same validate-all-before-mutate pass before changing the shared set, and Standby readiness does not depend on local Access app status entries.
6. Docs/examples: add a path-scoped `ntfy` example. Recommend one root app plus more-specific path apps; do not recommend a redundant root wildcard beside the root hostname unless a future live smoke proves it is required.
7. Live Cloudflare smoke: root authenticated app plus bypass path app for one hostname; assert the specific path bypasses while root/other paths follow the root policy. Temporary Access apps and policies are acceptable, but cleanup must assert none remain.

**Definition of done**:

- An Exposure with `access.applications[]` creates root + path Access apps for one hostname, with each app carrying the expected `domain`, `self_hosted_domains`, ordered policy links, ownership tags, and status entry.
- Updating policy order or app domains rewrites only the affected owned Access app; reapply is a no-op.
- Removing an `applications[]` entry deletes owned live apps no longer desired; disabling Access deletes all owned live Access apps under the hostname.
- A foreign Access app on an exact canonical desired target causes `Ready=False, Reason=HostnameConflict` and no mutation anywhere in the app set.
- Finalizer deletes all owned Access apps and leaves foreign-tagged apps untouched.
- envtest tests pass: `TestExposureAccessApplicationsCreateRootAndPaths`, `TestExposureAccessApplicationsPolicyOrderDrift`, `TestExposureAccessApplicationRemovedDeletesOnlyOwnedApp`, `TestExposureAccessApplicationsForeignTargetConflict`, `TestExposureAccessApplicationsForeignConflictNoPartialMutation`, `TestExposureFinalizerDeletesAllAccessApps`, `TestFailoverAccessApplicationsPrimaryWritesFullSet`.
- Live smoke path-scope scenario green; `ci.yaml` green; `helm lint` clean.

### Post-MVP

Annotation→Exposure convenience controller, Ingress source, additional Access rule types (groups, IdP claims, certificate, mTLS, posture), WARP client-side routing for private networks.

## Non-goals for early implementation

The early implementation does not:

- Build a web UI.
- Replace `external-dns` broadly.
- Manage arbitrary Cloudflare DNS records (only proxied CNAMEs for managed hostnames).
- Manage arbitrary Zero Trust settings.
- Support every Access policy rule type. Slice 4 covers a structured subset (email, email_domain, ip, everyone, service_token, geo) across include/exclude/require groups. Other rule types (groups, IdP claims, certificate, mTLS, posture, country lists with negation, etc.) remain deferred.
- Implement multi-tenant semantics, or multi-cluster beyond active-passive DR (D26 — active-active and federation remain out).
- Depend on Helm operators, Ansible operators, or Crossplane.
- Ship a validating or conversion webhook in MVP.
