# Reusable exposure profiles

A `CloudflareExposureProfile` shares settings among Exposures in one namespace. Use one for applications that share a trust policy or probe configuration. The operator reads it during reconciliation. Changing it updates all consumers without copying its values into their specs.

## Publish an identity service

This example assumes an existing `homelab` tunnel, a Service named `kanidm-frontend` on port 443 and a ConfigMap named `internal-roots` containing `ca.crt` in the `kanidm` namespace. The backend certificate must cover `id.example.com`. Omit `caBundleRef` to use the connector's default trust store.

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
      caBundleRef:
        name: internal-roots
    timeouts:
      connect: 10s
      tlsHandshake: 10s
  healthCheck:
    httpGet:
      path: /status
      expectedStatusCodes: [200]
    interval: 15s
    timeout: 5s
    failureThreshold: 3
    successThreshold: 3
---
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: kanidm
  namespace: kanidm
spec:
  profileRef:
    name: identity-provider
  hostname: id.example.com
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: v1
    kind: Service
    name: kanidm-frontend
  origin:
    protocol: https
    port: 443
    tls:
      serverName: id.example.com
    http:
      hostHeader: id.example.com
```

This publishes a **public** login endpoint. The profile verifies the connection to the origin. To restrict clients with Cloudflare Access, use the separate requirement below and configure the Exposure's Access applications.

## Which settings take precedence?

| Profile field | Effect on each Exposure |
| --- | --- |
| `origin.tls` | Requires an HTTPS origin with certificate verification. An empty TLS block also enforces verification. The profile cannot disable verification or convert an HTTP origin to HTTPS. |
| `origin.tls.caBundleRef` | Supplies a required ConfigMap name and key. A local reference must match both. The default key is `ca.crt`. Without a profile CA, an Exposure can choose its own trust bundle. |
| `origin.timeouts` | Supplies defaults for `connect` and `tlsHandshake` independently. An explicit local value wins for that field. Both use whole seconds from 1 to 3600. A TLS handshake timeout requires HTTPS. |
| `healthCheck` | Supplies the whole check if the Exposure omits it. Omitting `httpGet` in the profile checks `/` for HTTP 200. An inline check **replaces the whole block**, including timing and thresholds. Kubernetes materializes defaults on the inline check. |
| `requireAccess: true` | Requires Access on the Exposure and an application covering the bare public hostname with policy bindings. Path-only protection is insufficient. |

For example, setting just `spec.origin.timeouts.connect: 3s` on the Exposure shortens the connection timeout while retaining the profile's 10-second TLS handshake limit. An Exposure that supplies its own `healthCheck.httpGet.path` must also set any nonstandard timings it needs.

Origin protocol, address, port, SNI, HTTP options, [Gateway routing](gateway-api.md), Access bindings and failover membership remain local decisions. Profiles have no zone permissions. Configure caching, WAF and browser challenges with the owner of those Cloudflare rules. Use strict field validation on manifests to catch unsupported settings.

## Require Access for administrative applications

Use this profile with an HTTPS origin and a managed Access policy such as `admins`.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposureProfile
metadata:
  name: private-admin
  namespace: operations
spec:
  requireAccess: true
  origin:
    tls:
      verify: true
```

Include the following fields under the Exposure's `spec` in `operations`.

```yaml
profileRef:
  name: private-admin
hostname: admin.example.com
access:
  enabled: true
  applications:
    - name: admin
      domains: [admin.example.com]
      policies:
        - policyRef:
            name: admins
```

The operator validates declared domains and requires every named CloudflareAccessPolicy to be Ready for its current generation. Direct policy UUIDs are supplied by the Exposure owner. Review their actual allow, block and bypass rules. The profile itself makes no Cloudflare calls.

**Converting a public endpoint requires care.** Tunnel ingress, Access applications and DNS reconcile separately. An existing public DNS record or an externally managed CNAME can still reach the tunnel before an Access app is in place. Restrict the existing endpoint first, then verify the Access challenge with an unauthenticated request before reopening it. A profile's Ready condition alone cannot prove remote enforcement.

**Restrict profile writers.** Changing a shared profile or trusted CA affects every consumer. An Exposure writer who can remove or replace `profileRef` can opt out. Use Kubernetes admission policy to mandate a particular profile or prevent removal where required.

## Deployment and changes

Apply the updated operator CRDs explicitly before upgrading the Helm release. Helm skips existing CRDs on upgrade. Update the operator and RBAC on each site before using profiles. Wait until all older operator instances have stopped before attaching profiles. Older releases ignore profile requirements. Before rolling back, move all required settings into the individual Exposures. The coordinator protocol and Cloudflare credentials are unchanged.

```sh
kubectl apply --server-side -f charts/cfzt-operator/crds/
kubectl apply --validate=strict -f identity.yaml
kubectl -n kanidm get cloudflareexposureprofile identity-provider -o yaml
kubectl -n kanidm get cfe kanidm -o yaml
kubectl get cft homelab -o jsonpath='{.status.routes}'
```

The profile's `Ready` and `Progressing` conditions describe its own configuration and CA availability. Check each Exposure for compatibility with the profile and for publication and health results. The operator reads current inputs directly. It does not wait for a cached Ready condition to authorize a change.

A missing, deleting or conflicting profile blocks publication and promotion. The operator withdraws the affected ingress rule and guards against wildcard fallback. Unrelated valid rules remain available. DNS and Access resources can still exist while ingress is unavailable. A transient API read failure preserves confirmed ingress. Restoring the profile or correcting the conflict triggers another reconciliation.

Withdrawal requires a successful Cloudflare write. If the coordinator is unavailable or the operator cannot reconstruct a different rule on a legacy shared tunnel, the last confirmed document can remain live. Check [shared tunnel recovery](https-origins.md#recovery) and verify the actual remote rule before assuming traffic has stopped.

To retire a profile, move its consumers to a replacement first. Deleting the profile never deletes the Exposures. An Exposure can still finalize if its profile has disappeared.

## Health and disaster recovery

A profile can supply the check required by [HealthAware failover](health-aware-failover.md). Without an effective check, HealthAware cannot proceed. Profile changes invalidate previous probe evidence even when the Cloudflare ingress stays identical. Wait for fresh observations and the configured health window before scheduling a switchover.

The [cross-site comparison](promotion-evidence.md) uses effective security settings and the effective HealthAware check. Profile names, Kubernetes identities and local CA names do not need to match across sites. Coordinate edits that change the shared fingerprint and verify `ConfigurationMatch` and `FailoverEligible` on both sites.
