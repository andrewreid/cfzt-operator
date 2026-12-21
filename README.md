![CodeRabbit Pull Request Reviews](https://img.shields.io/coderabbit/prs/github/andrewreid/cfzt-operator?utm_source=oss&utm_medium=github&utm_campaign=andrewreid%2Fcfzt-operator&labelColor=171717&color=FF570A&link=https%3A%2F%2Fcoderabbit.ai&label=CodeRabbit+Reviews)
# cfzt-operator

Kubernetes operator for managing Cloudflare Tunnel, public hostname exposure, Cloudflare Access, managed DNS, tunnel private-network routes, and optional active-passive multi-cluster DR failover from custom resources.

## What It Manages

| CRD | Scope | Short name | Purpose |
|---|---|---|---|
| `CloudflareTunnel` | Cluster | `cft` | Creates or adopts a remotely managed Cloudflare Tunnel, stores its token, deploys `cloudflared`, and writes the tunnel ingress config. |
| `CloudflareExposure` | Namespaced | `cfe` | Publishes one hostname through a tunnel, optionally creating a proxied DNS CNAME and one or more Access applications. |
| `CloudflareExposureProfile` | Namespaced | `cfep` | Shares origin and health defaults and enforces verified HTTPS or Access requirements. |
| `CloudflareFailoverRequest` | Namespaced | `cfr` | Requests and verifies a [planned HealthAware switchover](docs/switchover.md) from the current primary. |
| `CloudflareAccessPolicy` | Cluster | `cfap` | Manages one reusable account-level Access policy that Exposures can reference by name. |
| `CloudflareTunnelRoute` | Cluster | `cftr` | Registers one private-network CIDR route on a tunnel. |

Non-Kubernetes origins work too. If a host is reachable from the `cloudflared` pods, set it as an explicit `origin`.

## Requirements

- Kubernetes 1.27+
- Helm 3
- A [coordinator Worker](coordinator/README.md) with a SQLite Durable Object, even for single-site use
- A site credential for this operator and a management token held only by the Worker

The Worker needs the following Cloudflare token permissions.

| Permission | When |
|---|---|
| Account / Cloudflare Tunnel: Edit | Always; includes tunnel private-network routes |
| Account / Access: Apps and Policies: Edit | When using Access applications or managed Access policies |
| Zone / Zone: Read | When `dns.manage: true` so the operator can resolve hostnames to Cloudflare zone IDs |
| Zone / DNS: Edit | When managing public DNS |

## Install

When upgrading for HTTPS origin options, deploy the updated coordinator first, then apply the new CRDs and upgrade the chart including its ConfigMap permissions. An older coordinator cannot process the new configuration operation.

Deploy the updated coordinator before upgrading operators that publish managed DNS for Access-enabled Exposures. See [first publication and troubleshooting](coordinator/README.md#first-publication-with-access).

Deploy the [coordinator](coordinator/README.md) once per account. Authorize the site ID, hostname suffixes and failover groups for each cluster. Substitute the actual HTTPS endpoint and site ID below. For the change to centralised writes, see the [capacity and failure model](docs/coordinator.md#operating-limits). Existing installations should follow the [migration procedure](#migration-from-the-dns-lease-release) before starting a new operator.

```sh
helm install cfzt-operator oci://ghcr.io/andrewreid/charts/cfzt-operator \
  --namespace cfzt-system \
  --set coordinator.url=https://coordinator.example.com \
  --set site.id=home \
  --create-namespace \
  --version <version>
```

From a checkout:

```sh
helm install cfzt-operator charts/cfzt-operator \
  --namespace cfzt-system \
  --set coordinator.url=https://coordinator.example.com \
  --set site.id=home \
  --create-namespace
```

Create the credentials Secret in the `cloudflared` namespace, which defaults to `cfzt-system`:

```sh
kubectl -n cfzt-system create secret generic cloudflare-credentials \
  --from-literal=accountId='<cloudflare-account-id>' \
  --from-file=coordinatorToken=/secure/path/to/site-token
```

### Site identity (`site.id`)

Set a distinct site ID for each cluster. The Worker checks it against the site credential. Each operator needs outbound HTTPS connectivity to the coordinator. The per-tunnel token remains in the connector namespace.

### Migration from the DNS lease release

This is a breaking change. Never run both election mechanisms against the same resources. Changing controllers leaves the existing data path in place provided the tunnel, connectors and credentials remain intact.

1. Inventory each CR's UID, account, site, tunnel and policy IDs, the live CNAME target and Access applications. Back up manifests and pause automated changes. Remove any historic `cfzt.reid.ee/force-promote` annotations from Git and the live objects before starting a fresh coordinator. Preserve CRs and their UIDs.
2. Stop **all** old controller Deployments. Leave the connector DaemonSets and tunnel token Secrets running. Remove old management credentials from cluster access after provisioning the Worker with a separate token.
3. Follow the [resource import procedure](coordinator/MIGRATION.md). Review allowlists and the single designated owner for any shared policy. Install CRDs explicitly, update credential references and provision site tokens. Helm does not upgrade CRDs placed under `crds/`.
4. Start the site currently serving each group first. If primaries differ across groups, use Manual promotion throughout cutover. Confirm the intended owner before enabling Automatic. Check the actual CNAME, Access protections and public endpoint, then bring up standbys.
5. Retire the old TXT records manually only after verifying their ownership. This release never reads, updates or deletes them. Remove temporary imports. Rollback requires stopping all new writers and inspecting actual Cloudflare state before enabling the old controller.

## Quick Start

Create a tunnel and publish one hostname:

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareTunnel
metadata:
  name: homelab
spec:
  tunnelName: homelab-rke2
  credentialsSecretRef:
    name: cloudflare-credentials
  cloudflared:
    namespace: cfzt-system
---
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  hostname: jellyfin.example.com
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
          - jellyfin.example.com
        policies:
          - policyRef:
              uuid: 00000000-0000-4000-8000-000000000001
```

That reconciles the Cloudflare Tunnel, token Secret, `cloudflared` DaemonSet, tunnel ingress rule, proxied DNS CNAME, and Access applications.

Use a managed Access policy when you want a reusable policy CR instead of a raw Cloudflare policy UUID:

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareAccessPolicy
metadata:
  name: family-only
spec:
  credentialsSecretRef:
    namespace: cfzt-system
    name: cloudflare-credentials
  policyName: Family Only
  decision: allow
  rules:
    include:
      - emailDomain: example.com
  sessionDuration: 24h
---
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  hostname: jellyfin.example.com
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
          - jellyfin.example.com
        policies:
          - policyRef:
              name: family-only
      - name: admin
        domains:
          - jellyfin.example.com/admin
        policies:
          - policyRef:
              name: family-only
```

Root plus specific path overrides are the recommended pattern. A bare host and `host/*` describe the same coverage, so do not list them both.

`access.applications[].domains` is ordered. The first value becomes the Cloudflare Access application's primary domain, and the full list is written to Cloudflare as `self_hosted_domains` in the same order. Model path-specific behaviour as a root application for `host` plus more-specific path applications such as `host/admin`, `host/alerts-*`, or `host/v1/health`. Do not add a redundant `host/*` app beside the root app; the controller treats that as duplicate coverage and reports `Ready=False, Reason=HostnameConflict` without writing Cloudflare resources.

Register a private-network route on the same tunnel:

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareTunnelRoute
metadata:
  name: homelab-lan
spec:
  tunnelRef:
    name: homelab
  network: 192.168.20.0/24
  comment: homelab LAN
```

## CRD Notes

### CloudflareTunnel

Required fields are `spec.tunnelName` and `spec.credentialsSecretRef.name`. Secret keys default to `accountId` and `coordinatorToken`; override them with `spec.credentialsSecretRef.keys`.

Useful optional fields:

| Field | Purpose |
|---|---|
| `spec.dns.manage` | Defaults to `true`; set `false` to skip DNS records for all Exposures on this tunnel. |
| `spec.cloudflared.namespace` | Namespace for token Secret and `cloudflared` DaemonSet; defaults to `cfzt-system`. |
| `spec.cloudflared.image` | Override the pinned default `cloudflared` image; `:latest` is rejected. |
| `spec.cloudflared.resources`, `nodeSelector`, `tolerations`, `affinity` | Pod placement and resource controls. |

Status records `status.tunnelId`, `status.tokenSecretRef.name`, `status.dnsMode`, `status.routes[]`, `status.ingressDocHash`, and `status.conditions`.

A name collision without a matching durable binding blocks management. Follow [resource import](coordinator/MIGRATION.md) for existing tunnels. Patching Kubernetes status alone cannot authorize adoption.

### CloudflareExposureProfile

Use a [namespaced profile](docs/exposure-profiles.md) to share requirements across applications. This example requires a verified HTTPS origin, defaults the connect timeout to 10 seconds and checks `/status`.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposureProfile
metadata:
  name: identity-provider
  namespace: kanidm
spec:
  origin:
    tls:
      verify: true
    timeouts:
      connect: 10s
  healthCheck:
    httpGet:
      path: /status
    interval: 15s
    failureThreshold: 3
```

Add `spec.profileRef.name: identity-provider` to an HTTPS Exposure in `kanidm`. An inline health check replaces the entire profile check. Each explicit timeout overrides its corresponding default. A conflicting security setting blocks publication.

Apply the operator CRDs and upgrade the chart and RBAC on every site before using profiles. Removing a referenced profile withdraws its consumers' ingress rules. Migrate those consumers first.

### CloudflareExposure

`CloudflareExposure` is namespaced and publishes one hostname. `spec.origin` can point at an in-cluster Service DNS name, LAN hostname, or public host reachable from `cloudflared`.

Field notes:

| Field | Purpose |
|---|---|
| `spec.hostname` | Public hostname. A [Gateway API source](docs/gateway-api.md) may supply one unambiguous hostname when Access is disabled. Access always requires an explicit hostname. Native routing modes require a concrete name. Other origins support [wildcards](#wildcard-hostnames). |
| `spec.tunnelRef.name` | Referenced `CloudflareTunnel`. Immutable. |
| `spec.origin.protocol`, `host`, `port` | Use an explicit destination or derive it from a Service or [Gateway API source](docs/gateway-api.md). |
| `spec.profileRef.name` | Optional [CloudflareExposureProfile](docs/exposure-profiles.md) in this namespace. |
| `spec.origin.routingMode` | `Gateway` routes through the selected listener. `Backend` connects directly to a route backend. |
| `spec.sourceRef.sectionName` | Optional Gateway listener name when a routing mode is set. |
| `spec.origin.tls` | HTTPS server name, certificate verification and optional CA bundle. |
| `spec.origin.http` | Host header override and HTTP/2 to an HTTPS origin. |
| `spec.origin.timeouts` | TCP connect and TLS handshake limits, each in whole seconds from 1 to 3600. |
| `spec.healthCheck` | Optional origin GET, timing and thresholds. See [application health checks](#application-health-checks). |
| `spec.access.enabled` | Enables Cloudflare Access applications. |
| `spec.access.applications[]` | Defines the Access applications to create. |
| `spec.access.applications[].domains[]` | Ordered Access targets for that app; first entry is the primary Cloudflare app domain. |
| `spec.access.applications[].policies[].policyRef.uuid` or `name` | Exactly one is required for each policy binding. |
| `spec.failover.group` | Set at creation to join a failover group. Group membership is immutable (see [Disaster Recovery](#disaster-recovery-dr-failover)). |
| `spec.failover.leaseSeconds` | Lease TTL; default 60, min 30, max 600. The primary renews at half this interval. |
| `spec.failover.promotionPolicy` | `Automatic` (default) permits promotion after expiry. `Manual` requires a new force token. [`HealthAware`](docs/health-aware-failover.md) requires sustained health, an accepted route and a matching baseline. |
| `spec.failover.health` | Set `healthyFor` and `unhealthyFor` with a health check. Under Automatic or Manual this enables local observation only. |
| `spec.failover.priority`, `failback.policy`, `cooldown`, `maintenance` | HealthAware settings for site preference, manual failback, delayed return and maintenance exclusion. |
| `spec.failover.configurationPolicy` | `Observe` (default) reports differences. `RequireMatch` protects the group against incompatible takeovers. |
| `spec.failover.readinessGates[]` | Up to eight same-namespace conditions. All must pass for automatic and forced acquisition. |

Status records `status.cloudflare.accessApplications[]`, `status.cloudflare.dnsRecordId`, `status.cloudflare.publicHostnameRouteHash`, `status.conditions`, and — when `spec.failover` is set — `status.failover` (role, lease owner, expiry; see below).

#### Verified HTTPS origins

To connect to an internal Service using a certificate for `id.example.com`, set the dial address, the certificate name and the HTTP authority independently. The following fragment belongs under `CloudflareExposure.spec`.

```yaml
hostname: id.example.com
origin:
  protocol: https
  host: kanidm-frontend.kanidm.svc.cluster.local
  port: 443
  tls:
    serverName: id.example.com
    verify: true
    caBundleRef:
      name: identity-ca
      key: ca.crt
  http:
    hostHeader: id.example.com
    http2: true
  timeouts:
    connect: 10s
    tlsHandshake: 10s
```

HTTPS verifies the certificate and hostname by default. Without `serverName`, cloudflared verifies the origin host. Set `hostHeader` when the HTTP application expects a different authority. HTTP/2 requires HTTPS. Omit `caBundleRef` for a certificate trusted by cloudflared already. Setting `verify: false` disables authentication of the origin and cannot be combined with a CA reference.

For a private CA, create the ConfigMap in the Exposure's namespace. Use only PEM-encoded CA certificates. Keep the CA private key outside Kubernetes.

```sh
kubectl -n kanidm create configmap identity-ca --from-file=ca.crt=./ca.crt
```

The operator distributes the selected key to the tunnel's connectors. For safe rotation, first publish a bundle containing both roots, wait for reconciliation, replace the origin certificate, verify traffic, then remove the old root. See [origin trust and publication](docs/https-origins.md) for rollout and recovery.

#### Application health checks

Add this optional block to `CloudflareExposure.spec` to check the origin from each Ready connector, including on a warm standby.

```yaml
healthCheck:
  httpGet:
    path: /status
    expectedStatusCodes: [200]
  interval: 15s
  timeout: 5s
  failureThreshold: 3
  successThreshold: 3
```

Use a lightweight, unauthenticated endpoint that reflects application readiness. A check goes directly to the configured origin using the same TLS name, CA bundle and HTTP settings. It never follows a redirect. The first check on a tunnel adds an authenticated sidecar and rolls the connector DaemonSet. Allow the operator to reach connector pod IPs on TCP 2001.

With checks enabled, `Ready` requires healthy origin evidence as well as successful publication. `PublicationReady` keeps the original reconciliation result visible. Under Automatic and Manual, checks affect readiness independently of routing. With [HealthAware](docs/health-aware-failover.md), sustained failure stops lease renewal and allows an eligible peer to take over after expiry. See [application health](docs/health-checks.md) for rollout, thresholds, conditions and metrics.

#### Wildcard hostnames

`spec.hostname` accepts a single-leading-label wildcard, e.g. `*.example.com`:

```yaml
spec:
  hostname: "*.apps.example.com"
  tunnelRef:
    name: homelab
  origin:
    protocol: http
    host: ingress.apps.svc.cluster.local
    port: 80
```

Rules:

- The wildcard may only be the **leftmost** label and matches exactly **one** subdomain level — `*.example.com` covers `foo.example.com` but **not** `foo.bar.example.com` or the apex `example.com`. This mirrors Cloudflare's documented wildcard DNS behaviour.
- At least two non-wildcard labels must remain: `*.example.com` is valid; `*.com`, `*`, `*example.com`, and `foo.*.example.com` are rejected by CRD validation.
- The operator manages one proxied wildcard DNS CNAME and one tunnel ingress rule for the wildcard, exactly as for a concrete hostname.
- **Concrete overrides are supported** for DNS + tunnel ingress: you can run `foo.example.com` and `*.example.com` on the same tunnel. The operator emits tunnel ingress rules **most-specific-first**, so the concrete host is matched before the covering wildcard (cloudflared ingress is first-match, top-down).
- **Wildcard Cloudflare Access is supported standalone.** A wildcard `spec.hostname` with `access.enabled: true` protects the covered subdomains with one self-hosted Access application set, the same as a concrete host.
- **Access overlap is intentionally rejected.** If an Access-enabled wildcard Exposure and an Access-enabled concrete Exposure it covers target the **same tunnel**, the operator fails closed: `Ready=False, Reason=HostnameConflict`, with no DNS/Access mutation. Cloudflare's match precedence between an overlapping wildcard and concrete Access app is undocumented, so the operator refuses to guess until precedence is proven. DNS-only / public wildcard + concrete overrides are unaffected.

Cloudflare wildcard limitations to be aware of: wildcards cover a **single** subdomain level only (not the apex and not parent domains), and wildcarded subdomains cannot receive preemptive Access cookies.

**Edge TLS for proxied wildcards.** A proxied wildcard exposure is only served over HTTPS at the Cloudflare edge where an edge certificate covers the requested hostname. Cloudflare Universal SSL covers the apex and a **single** wildcard level (`*.example.com`, serving `foo.example.com`). A **multi-label-deep** wildcard (`*.sub.example.com`, serving `foo.sub.example.com`) has no matching Universal SSL certificate, so HTTPS to those hosts fails the TLS handshake (`handshake failure`) at the edge — issuing a covering edge certificate requires Advanced Certificate Manager / Total TLS. The operator's DNS and tunnel ingress are unaffected; this is purely an edge-certificate coverage limit. The live smoke therefore validates deep-wildcard exposures via DNS (proxied wildcard CNAME) plus the operator's tunnel-ingress config rather than an HTTPS reachability probe.

#### sourceRef

`sourceRef` can derive fields from same-namespace Kubernetes resources and adds an owner reference so deleting the source garbage-collects the Exposure.

For a `Service`, `hostname` is still required, but `origin.host` and `origin.port` can be derived when the Service has exactly one port:

```yaml
spec:
  hostname: jellyfin.example.com
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: v1
    kind: Service
    name: jellyfin
  origin:
    protocol: http
```

For an `HTTPRoute` without `routingMode`, the operator can derive `hostname` from a single `spec.hostnames` entry. This compatibility mode keeps the explicit destination and skips attachment checks.

```yaml
spec:
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
    name: jellyfin
  origin:
    protocol: http
    host: jellyfin.media.svc.cluster.local
    port: 8096
```

### Gateway listeners and route backends

For an accepted TLSRoute, this fragment sends HTTPS through the Gateway listener named `identity`. Cloudflared opens a new TLS connection to the Gateway Service. A single public hostname can supply the SNI and HTTP Host header.

```yaml
spec:
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: TLSRoute
    name: kanidm
    sectionName: identity
  origin:
    routingMode: Gateway
    protocol: https
```

Use `routingMode: Backend` to reach a Service directly, bypassing Gateway processing. Read the [Gateway API guide](docs/gateway-api.md) for status requirements, hostname selection, explicit overrides and failure handling. The operator discovers optional v1 CRDs at startup. Apply the updated operator CRDs and RBAC, then restart the operator after adding Gateway API resources to cluster discovery.

### CloudflareAccessPolicy

`CloudflareAccessPolicy` is cluster-scoped. `spec.policyName` is an optional immutable base name; when omitted the base defaults to `metadata.name`. The Cloudflare-side policy name is always `<base>-cfzt`. `spec.decision` supports `allow`, `deny`, `bypass`, and `non_identity`.

Supported rule item types are `email`, `emailDomain`, `ip`, `everyone: true`, `serviceToken`, and `geoCountryCode`; each item must set exactly one type. Rules are grouped under `include`, `exclude`, and `require`; at least one rule item is required across those groups.

Status records `status.policyId`, `status.observedRulesHash`, `status.referencedBy[]`, `status.referencedByCount`, and `status.conditions`.

Name-colliding Cloudflare policies are not auto-adopted. The operator reports `Reason=ForeignPolicy` and leaves them untouched.

### CloudflareTunnelRoute

`CloudflareTunnelRoute` is cluster-scoped. `spec.network` is a single IPv4 or IPv6 CIDR. The controller canonicalizes it with `net/netip`; invalid CIDRs report `Reason=NetworkInvalid`.

When `spec.virtualNetworkId` is empty, the operator omits Cloudflare's `virtual_network_id` field and lets Cloudflare use the account default VNet. Clearing a previously set `virtualNetworkId` is rejected; delete and recreate the route to return to the default VNet. `spec.comment` is optional user text appended after the compact ownership tag.

Status records `status.routeId`, `status.virtualNetworkId`, and `status.conditions`.

Pre-existing Cloudflare routes with the same CIDR/VNet and no matching ownership comment are not auto-adopted. The operator reports `Reason=ForeignRoute`.

## Ownership, Deletion, and Drift

The operator refuses to mutate Cloudflare resources it cannot prove it owns:

| Resource | Ownership record | Foreign condition |
|---|---|---|
| Tunnel | Durable binding plus `CloudflareTunnel.status.tunnelId` | `ForeignTunnel` |
| Exposure Access apps | Access tags with `managed-by=cfzt-operator` and chunked `source-uid-<n>=...` values | `ForeignResource` or `HostnameConflict` |
| Exposure DNS CNAME | DNS record comment with `managed-by=cfzt-operator source-uid=<exposure-uid>` | `ForeignResource` or `HostnameConflict` |
| Access policy | Durable binding plus `CloudflareAccessPolicy.status.policyId` | `ForeignPolicy` |
| Tunnel route | `CloudflareTunnelRoute.status.routeId` plus comment `managed-by=cfzt source-uid=<route-uid>` | `ForeignRoute` |

The Tunnel controller publishes one complete ingress document. The controller can retain a previously accepted rule for the same Exposure UID and hostname when an origin becomes invalid. A revoked Gateway attachment or an invalid profile withdraws the rule. Other valid routes can change independently. A new invalid origin gets no upstream. If a broader wildcard covers its hostname, an explicit 503 rule prevents fallback. Deleting the Exposure withdraws its rule. The [publication contract](docs/https-origins.md) describes exceptions and recovery.

For a failover Exposure (`spec.failover`) the shared Access app set and DNS CNAME carry the **failover-group ID** as their `source-uid` instead of the per-CR uid, so either cluster's operator recognizes them as owned. A promoted standby re-lists the group-owned Access applications remotely and discovers the live shared set from Cloudflare rather than trusting stale local status. Deletion of a failover Exposure proves **current** lease ownership before tearing down the shared CNAME / Access set: a standby — or a former primary whose peer has taken over — leaves the shared resources for the live owner.

Profiles own no Cloudflare resources. Other resource types use finalizers for cleanup.

| Delete | What happens |
|---|---|
| `CloudflareExposureProfile` | Leaves referencing Exposures in place and blocks their publication until the reference is valid again. |
| `CloudflareExposure` | Removes owned Access applications, DNS CNAME, and tunnel ingress rule. |
| `CloudflareTunnelRoute` | Deletes the owned Cloudflare private-network route. |
| `CloudflareAccessPolicy` | Blocks with `BlockedByExposures` until no Exposure references it. |
| `CloudflareTunnel` | Blocks with `BlockedByExposures` or `BlockedByRoutes` until dependants are gone, then removes `cloudflared`, token Secret, and the Cloudflare Tunnel. |

## Disaster Recovery (DR failover)

Active-passive DR lets the **same** `CloudflareExposure`, applied to two (or more) clusters, cooperate over one public hostname. One cluster at a time may hold the **Primary** role; the others stay **Standby** (warm — their tunnel and `cloudflared` keep running). With the default `promotionPolicy: Automatic`, a standby promotes after the primary lease expires. With `promotionPolicy: Manual`, expiry only raises `AwaitingPromotion`; a human or runbook must force-promote with a new token. When the former primary returns, it stands down. DR is opt-in per Exposure via `spec.failover`, and changes nothing for Exposures without it.

### How it works

Each site keeps an independent tunnel and connectors. The [coordinator](docs/coordinator.md) records the current owner and an increasing generation in durable storage. It checks the site's identity and generation before acting on shared DNS or Access. The operator reads actual Cloudflare resources via that same boundary.

Coordinator downtime suspends management and promotions. Published traffic flows independently. A successful ownership decision can precede a completed routing change. Check actual DNS and endpoint health before taking the old site offline.

### Prerequisites

- Distinct authorized site IDs using the same coordinator, account, group and hostname.
- The referenced `CloudflareTunnel` must have `dns.manage: true` (the default). Otherwise `Ready=False, Reason=FailoverRequiresManagedDNS`.
- The same `spec.failover.group` must **not** be reused by another Exposure in the same cluster (`Reason=FailoverGroupConflict`). Across clusters, sharing the group is exactly how the two sides find each other.

### Example

Apply the same Exposure to both clusters. Only `tunnelRef` differs (each cluster has its own tunnel); `hostname` and `failover.group` match.

```yaml
# Identical in both clusters except tunnelRef.name.
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  hostname: jellyfin.example.com
  tunnelRef:
    name: homelab            # cluster A: "homelab"; cluster B: its own tunnel
  origin:
    protocol: http
    host: jellyfin.media.svc.cluster.local
    port: 8096
  failover:
    group: jellyfin-dr       # same in both clusters
    leaseSeconds: 60         # optional; default 60
    promotionPolicy: Automatic # Automatic (default), Manual or HealthAware
```

When healthy and converged, one cluster reports `status.failover.role: Primary`; the other reports `Standby` with `leaseOwner` set to the primary's site id. A Manual standby with no live primary reports `Ready=False, Reason=AwaitingPromotion` until force-promoted.

```sh
kubectl get cfe -A          # the ROLE column shows Primary / Standby
```

Use Exposure status for the last observed owner and expiry. The role column can lag a change in the coordinator.

### Health-aware geographic failover

Choose `HealthAware` to let an eligible standby take over after confirmed loss of an application, certificate validity or the ready connector fleet. A healthy primary keeps its role, even if a higher-priority site recovers. Start by observing `HealthPromotionReady` under your existing policy.

The [configuration and recovery guide](docs/health-aware-failover.md) covers the two-site example, strict bootstrap, thresholds and election timing. For a planned move or failback, create a [CloudflareFailoverRequest](docs/switchover.md) on the current primary. Enable the coordinator's `switchover` permission and configure the public site identity endpoint before the first drill. Wait for verified success before taking a site offline.

### Protecting a takeover

Follow the [promotion evidence guide](docs/promotion-evidence.md) for Worker-first upgrades, bootstrap, RBAC, replication freshness and troubleshooting. Check `status.promotion` and the `ReadinessGatesReady`, `ConfigurationMatch` and `FailoverEligible` conditions on each site. A strict group's first election needs an authorized bootstrap. Its coordinator keeps enforcing the confirmed configuration through lease expiry and release.

### Operating

- **Observe role:** `kubectl get cfe` (the `Role` print column) or `kubectl get cfe jellyfin -n media -o jsonpath='{.status.failover}'`.
- **Force promotion (emergency):** on a site authorized for emergency promotion, annotate the standby with a *new* token value. The coordinator can transfer ownership before expiry. The controller records the token in `status.failover.lastForcePromoteToken`, and emits `ForcePromoted`. The annotation stays on the object. A blocked request can retry until the checks pass. Remove the annotation to stop further attempts. Use a new token for each transfer.

  ```sh
  kubectl annotate cfe jellyfin -n media cfzt.reid.ee/force-promote="$(date +%s)" --overwrite
  ```

  Force-promote bypasses the expiry guard. Configured readiness gates and strict configuration checks still apply. A HealthAware destination must also have sustained health and be out of maintenance. Under `promotionPolicy: Manual`, it is also the only way to elect the first Primary from an absent lease or to promote after an expired peer lease. The split-brain risk during the bypass is the operator's responsibility.
- **Manual policy:** use this for stateful services where app recovery must happen before traffic moves (for example, promote a database replica and scale the app up first). While Manual is awaiting promotion, existing routing may still serve the previous site; alert on `Ready=False, Reason=AwaitingPromotion`, the `AwaitingManualPromotion` Event, or `cfzt_failover_promotion_pending=1`.
- **Returning primary:** a recovered former primary that finds the lease held by a peer self-demotes (`DemotedToStandby`) and performs no writes for the shared hostname. It never auto-steals the lease back.

### Conditions, events, metrics

- Reasons: `Standby`, `AwaitingPromotion`, `LeaseConflict`, `FailoverRequiresManagedDNS`, `FailoverRequiresDistinctSiteID`, `FailoverGroupConflict`.
- Events: `PromotedToPrimary`, `DemotedToStandby`, `LeaseAcquired`, `LeaseRenewed`, `LeaseConflict`, `ForcePromoted`, `AwaitingManualPromotion`.
- Metrics (when enabled): `cfzt_failover_role` (0=Unknown, 1=Standby, 2=Primary), `cfzt_failover_lease_renew_total`, `cfzt_failover_promotion_total`, and `cfzt_failover_promotion_pending` — all labelled with `namespace`, `name`, `group`, and `site_id`.

### Limits

- Active-passive only — exactly one Primary per group. No active-active.
- Single Cloudflare account, single zone per hostname. No cross-zone or cross-account failover.
- A recovered primary stays Standby until it legitimately re-acquires an expired lease (no automatic fail-back).
- A role change cannot fence application writers or terminate existing connections. Plan database recovery separately.

## Operations

Apply the new CRDs explicitly before upgrading the chart. Preserve CR UIDs and follow the [migration procedure](#migration-from-the-dns-lease-release).

Metrics are disabled by default. Enable the controller-runtime metrics endpoint with:

```yaml
metrics:
  enabled: true
```

Common Events include `CreatedTunnel`, `CreatedAccessApp`, `CreatedAccessPolicy`, `UpdatedAccessPolicy`, `CreatedRoute`, `DeletedRoute`, `TokenRotated`, `HostnameConflict`, `ForeignTunnel`, `ForeignRoute`, `BlockedByExposures`, and `BlockedByRoutes`. DR failover adds `PromotedToPrimary`, `DemotedToStandby`, `LeaseAcquired`, `LeaseRenewed`, `LeaseConflict`, `ForcePromoted`, and `AwaitingManualPromotion` (see [Disaster Recovery](#disaster-recovery-dr-failover)).

## Not Supported

- Annotation-driven UX
- Ingress `sourceRef`
- WARP client-side routing, split-tunnel client config, private DNS, or packet-level validation
- Cloudflare Gateway policy management
- Active-active multi-cluster, automatic fail-back, cross-zone/cross-account failover (active-passive DR within one account is supported — see [Disaster Recovery](#disaster-recovery-dr-failover))
- Conversion webhooks

## Development

```sh
make manifests generate
make helm-sync-crds
make pre-push
make lint
make test
make security
make security-image IMG=cfzt-operator:live-local
make security-connector
go test ./...
go test -tags=live ./test/live -run '^TestCloudflarePreflight$' -count=1
make helm-lint
helm template cfzt-operator charts/cfzt-operator --namespace cfzt-system --set coordinator.url=https://coordinator.example.com --set site.id=home
```

Regenerate manifests, deepcopy, and Helm CRDs after any `api/v1alpha1` change, and commit generated output with the API change. CI fails on generated drift.

`make pre-push` runs the local PR gate (`lint`, generation, Helm CRD sync, generated drift check, tests, Helm lint, and security checks). Live Cloudflare smoke tests, including the DR failover lifecycle, are documented in [docs/testing.md](docs/testing.md). Reconciliation design details are in [docs/architecture.md](docs/architecture.md).

Security checks require Trivy 0.75.0 on `PATH` (or `TRIVY=/path/to/trivy`). `make security` installs the pinned `govulncheck` and checks Go module versions, source paths, and dependency advisories. `make security-image IMG=<image>` checks the built operator image, including its OS packages. Findings fail these checks; reports are saved under `bin/security/`. CI runs source checks and scans both image architectures; release and development publication scan each image digest before publishing tags and charts. Weekly scans catch advisories published after a release. Dependabot opens weekly Go, Actions, and Docker base updates.

For remote image indexes, set `SECURITY_IMAGE_PLATFORM=linux/amd64` or `linux/arm64` when running `make security-image`; native CI gates select their matrix platform explicitly.

`make security-connector` reports advisories in the default upstream `cloudflared` image's Linux AMD64 variant separately. The `2026.10.0` release improves the unsupported `2025.1.0` default but predates the 8 October 2026 Go security fixes. Weekly workflow summaries and artifacts retain these upstream findings for review without blocking operator release gates. Update the connector pin after testing a patched upstream release. An operator upgrade rolls connectors using the default image; an explicit `spec.cloudflared.image` override remains in effect.

## License

Apache-2.0.
