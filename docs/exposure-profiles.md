# Reuse Exposure settings

A `CloudflareExposureProfile` shares defaults and requirements with Exposures across namespaces in the same cluster. Use it for workloads with a common Access requirement, origin trust configuration, or health check. The operator reads profile settings at reconciliation time and applies changes to every consumer.

## Apply a profile

This profile gives the [Jellyfin Exposure](publish.md) and other private Exposures a five-second connection timeout and requires an Access application for the bare hostname.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposureProfile
metadata:
  name: private-media
spec:
  requireAccess: true
  origin:
    timeouts:
      connect: 5s
```

Save the profile as `private-media.yaml` and apply it.

```sh
kubectl apply --validate=strict -f private-media.yaml
kubectl wait cfep/private-media --for=condition=Ready --timeout=1m
```

Add `profileRef` under `spec` in `jellyfin.yaml` and reapply the Exposure. Use the same reference in private Exposures in any namespace. Each Exposure supplies its own hostname, origin and [Access application and policies](access.md).

```yaml
profileRef:
  name: private-media
```

## Set defaults and requirements

| Profile setting | Effect on an Exposure |
| --- | --- |
| `requireAccess: true` | Requires Access enabled, an application listing the bare hostname, and policy bindings. Named policies must be ready for their current generation. |
| `access.authentication` | Supplies a default for Exposures with Access enabled. An Exposure's `spec.access.authentication` replaces it as a whole. Applications and prefix overrides can select their own identity providers. [Choose identity providers](access.md#choose-identity-providers) |
| `origin.timeouts` | Supplies a default for `connect` or `tlsHandshake` where the Exposure omits that field. Both take whole seconds from 1 to 3600. The handshake timeout requires HTTPS. |
| `origin.tls` | Requires an HTTPS origin with certificate verification. Set `caBundleRef` to require a ConfigMap name and key in each consuming Exposure's namespace. An inline CA reference must match both. The default key is `ca.crt`. [HTTPS origins](https-origins.md) |
| `healthCheck` | Supplies the entire check when the Exposure omits it. A check on the Exposure replaces the entire profile check, including timings and thresholds. [Health checks](health-checks.md) |

For routed Exposures, the profile applies origin settings and check defaults to each path origin and to an explicit fallback origin. An inline check replaces the default for that origin. With `requireAccess: true`, the Exposure must bind hostname default policies and every route must stay protected. The profile rejects `public: true` on prefixes and `bypass: true` in hostname or prefix bindings. [Path routing](path-routing.md#control-access)

## Verify and change a profile

The profile's `Ready` condition covers the validity of its own configuration, including the shape of any CA reference. Each Exposure checks its CA bundle in its own namespace and resolves identity provider references in its tunnel's account. Read the results with `kubectl -n media describe cfe jellyfin`. Verify publication and the Access challenge on each hostname. Before applying an Access requirement to an already public hostname, follow the [Access recovery procedure](access.md#first-publication-and-recovery).

A missing, deleting or incompatible profile blocks publication and causes the operator to withdraw the affected ingress rule. DNS and Access resources can still exist. Withdrawal depends on a successful Cloudflare write, so check live routing during coordinator outages. Move consumers to a replacement profile before deleting the old one. For [failover](failover.md), wait for fresh probe observations after changing a profile and verify configuration matching on each site.

Limit who can edit cluster-scoped profiles and CA ConfigMaps in consumer namespaces. If all Exposures in a namespace must use a specific profile, enforce the reference with Kubernetes admission policy.
