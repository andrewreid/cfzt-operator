# CFZT recipes

Replace example names, namespaces, hostnames, and IDs before use.

## Tunnel

Create the `cloudflare-credentials` Secret in `cfzt-system` with `accountId` and a `coordinatorToken` for the operator's registered site.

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
```

## Public Exposure without Access

```yaml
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
    enabled: false
```

## Exposure with an existing Access policy UUID

```yaml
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
        domains: [jellyfin.example.com]
        policies:
          - policyRef:
              uuid: 00000000-0000-4000-8000-000000000001
```

## Managed Access policy and Exposure

Grant the site coordinator `policyAdmin` permission before applying the policy.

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
        domains: [jellyfin.example.com]
        policies:
          - policyRef:
              name: family-only
```

## Route paths to two Services

Use these fields under `spec` on a new Exposure with the v0.6 API and a tunnel with managed DNS. Bind existing reusable policies by name as shown or use `policyRef.uuid`. The hostname policy covers unmatched paths, `/test` uses `family-only`, and `/poop` uses `administrators`. Without a fallback origin, unmatched paths cannot reach a backend. [Full manifest and verification](../../../docs/path-routing.md)

```yaml
hostname: cloud.example.com
tunnelRef:
  name: homelab
access:
  enabled: true
  policies:
    - policyRef: {name: deny-everyone}
routes:
  - name: test
    match: {pathPrefix: /test}
    origin: {protocol: http, host: backend-service.applications.svc.cluster.local, port: 8080}
    access:
      policies:
        - policyRef: {name: family-only}
  - name: poop
    match: {pathPrefix: /poop}
    origin: {protocol: http, host: another-backend-service.applications.svc.cluster.local, port: 4040}
    access:
      policies:
        - policyRef: {name: administrators}
```

For health checks, add `healthCheck` under each route or supply the default through `profileRef`. Read results in `status.routeHealth`. [Routed health and failover](../../../docs/path-routing.md#check-health-and-configure-failover)

## Use an existing identity provider

With the v0.7.0 identity provider fields, extend the managed Access example above for an existing Cloudflare provider named `Kanidm`. Under the policy's `spec.rules`, keep the domain check and require that the user signed in through that provider. Replace `example.com` with your allowed email domain.

```yaml
rules:
  include:
    - emailDomain: example.com
  require:
    - loginMethod:
        name: Kanidm
```

Under the Exposure's `spec.access`, add the following default to offer Kanidm and redirect users to it directly. To share the block, put it under `spec.access` on a `CloudflareExposureProfile` and reference the profile from each Exposure.

```yaml
authentication:
  allowedIdPs:
    - name: Kanidm
  instantAuth: true
```

For a single Access application, place `authentication` on an `applications` entry. For a routed prefix, put it under that route's `access` and include protected policies if the parent is public. Use `uuid` in place of `name` if more than one provider has the same name. [Choose identity providers](../../../docs/access.md#choose-identity-providers)

## Exposure with a Service source

Use this when a same-namespace Service has exactly one port. The Exposure still needs `hostname`. The Service supplies its host and port, and the protocol defaults to HTTP.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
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
  access:
    enabled: false
```

## Exposure through a Gateway listener

Use a same-namespace HTTPRoute that has an accepted attachment to the HTTP listener `web` for `jellyfin.example.com`. Install the served Gateway API v1 CRDs before starting the operator. If the listener Service cannot be inferred, set a trusted `origin.host` reachable from the connectors.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  hostname: jellyfin.example.com
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
    name: jellyfin
    sectionName: web
  origin:
    routingMode: Gateway
    protocol: http
  access:
    enabled: false
```

## External LAN origin using hostNetwork

Use `hostNetwork: true` when cloudflared pods need node networking to reach a LAN target.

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
    hostNetwork: true
---
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: homeassistant
  namespace: home
spec:
  hostname: ha.example.com
  tunnelRef:
    name: homelab
  origin:
    protocol: http
    host: 192.168.20.10
    port: 8123
  access:
    enabled: true
    applications:
      - name: root
        domains: [ha.example.com]
        policies:
          - policyRef:
              name: family-only
```

## Tunnel with externally managed DNS

Set `dns.manage: false` to manage DNS separately. The operator still manages ingress and configured Access apps. Confirm protection before making the route reachable through external DNS.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareTunnel
metadata:
  name: homelab-external-dns
spec:
  tunnelName: homelab-external-dns
  credentialsSecretRef:
    name: cloudflare-credentials
  dns:
    manage: false
  cloudflared:
    namespace: cfzt-system
```

## Private CIDR route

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

## Private CIDR route with an explicit VNet

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareTunnelRoute
metadata:
  name: homelab-lan-vnet
spec:
  tunnelRef:
    name: homelab
  network: 192.168.20.0/24
  virtualNetworkId: 00000000-0000-4000-8000-000000000002
  comment: homelab LAN
```

## Failover Exposure across two clusters

Apply the same hostname and `spec.failover.group` in both clusters. Set `tunnelRef.name` to each site's own `CloudflareTunnel` with `dns.manage: true`. Set Helm `coordinator.url` to the same Worker and register a distinct `site.id` per cluster. Configure coordinator access to the group and hostname for both sites.

```yaml
# Cluster A. In cluster B, this manifest is identical except tunnelRef.name
# points at cluster B's own CloudflareTunnel.
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  hostname: jellyfin.example.com
  tunnelRef:
    name: homelab-a            # cluster B: homelab-b
  origin:
    protocol: http
    host: jellyfin.media.svc.cluster.local
    port: 8096
  failover:
    group: jellyfin-dr         # same in every cluster
    leaseSeconds: 60
  access:
    enabled: true
    applications:
      - name: root
        domains: [jellyfin.example.com]
        policies:
          - policyRef:
              uuid: 00000000-0000-4000-8000-000000000001
```

For a standby authorized to force-promote, use a fresh annotation token for each promotion.

```sh
kubectl annotate cfe jellyfin -n media \
  cfzt.reid.ee/force-promote="$(date +%s)" --overwrite
```

## Profile with Access and origin requirements

For HTTPS Exposures in `media`, set `spec.profileRef.name: private-media`, provide an HTTPS origin, and bind an Access application covering the bare hostname.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposureProfile
metadata:
  name: private-media
  namespace: media
spec:
  origin:
    tls:
      verify: true
  requireAccess: true
```

## Planned switchover

Create this on the currently serving HealthAware primary after configuring the coordinator's switchover permission and public site identity verification. The target needs current promotion evidence.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareFailoverRequest
metadata:
  name: jellyfin-to-backup
  namespace: media
spec:
  exposureRef:
    name: jellyfin
  operation: Switchover
  targetSite: backup
  timeout: 5m
```
