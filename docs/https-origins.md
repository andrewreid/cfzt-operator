# Use HTTPS to an origin

Use HTTPS to authenticate the application and encrypt traffic from cloudflared. Cloudflare terminates public TLS separately. This example uses a `kanidm` Service in namespace `kanidm` with a single port, 443, and a certificate for `id.example.com`. Save the manifest as `kanidm-https.yaml`.

**This example publishes a public hostname without Access.** Configure [Access](access.md) before applying it for a restricted application. The [Gateway API example](gateway-api.md) is an alternative for the same hostname. Switching requires deleting and replacing the Exposure because the source is immutable. Wait for cleanup before applying the replacement and expect an interruption.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: kanidm
  namespace: kanidm
spec:
  hostname: id.example.com
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: v1
    kind: Service
    name: kanidm
  origin:
    protocol: https
    tls:
      serverName: id.example.com
      caBundleRef:
        name: internal-roots
```

| Field under `spec.origin` | How to use it |
| --- | --- |
| `host` and `port` | The Service source supplies its Kubernetes DNS name and its only port. To specify a destination, use a DNS name or bare IP address and a port from 1 to 65535. |
| `tls.serverName` | TLS SNI and certificate name. Defaults to the dial host, or the public hostname in [native Gateway API modes](gateway-api.md). |
| `tls.verify` | Defaults to `true`. Keep it enabled to authenticate the origin. Setting it to `false` also requires omitting the CA reference. |
| `http.hostHeader` | Overrides the HTTP Host sent to the application. An optional port is allowed. |
| `http.http2` | Defaults to off. Set `true` to request HTTP/2 over TLS. |
| `timeouts.connect` and `timeouts.tlsHandshake` | Whole-second durations from `1s` to `1h`. Omitted settings use cloudflared defaults. |

[Exposure profiles](exposure-profiles.md) can require verified HTTPS, specify a CA and supply timeout defaults.

## Trust a private CA

For a public CA, omit `caBundleRef`. For a private CA, create a ConfigMap in the Exposure namespace. The key, by default `ca.crt`, accepts up to 256 KiB of PEM CA certificates in `data` or `binaryData`. The pinned cloudflared image adds them to its existing trust roots and verifies the served chain and name at connection time.

```sh
kubectl -n kanidm create configmap internal-roots \
  --from-file=ca.crt=internal-roots.pem --dry-run=client -o yaml |
  kubectl apply -f -
kubectl apply --validate=strict -f kanidm-https.yaml
```

Restrict writes to Exposures, CA ConfigMaps and connector workloads. The operator mounts immutable copies of the selected bytes at `/etc/cfzt/ca/<sha256>.pem`.

## Upgrade and rotation

When upgrading for HTTPS support, deploy the matching [coordinator](coordinator.md) first, [apply the operator CRDs and upgrade the chart](install.md), then wait for existing routes to populate `status.routes`. Keep two or more connector pods for continuous service during rotation.

1. Update the source bundle to include both current and replacement CAs.
2. Wait for the DaemonSet rollout, the new `caHash` in the Exposure's Tunnel route and an empty `status.pendingIngressDocHash`. Compare `caHash` with the SHA-256 of the exact bundle bytes you applied.
3. Replace the server certificate and check an application-specific response through the public hostname. Use Access credentials for a protected hostname.
4. Remove the old CA from the bundle, repeat the rollout and verify traffic again. Keep the previous bundle and certificate available for rollback.

```sh
kubectl -n cfzt-system rollout status daemonset/cloudflared-homelab
kubectl get cft homelab -o json |
  jq '.status | {pendingIngressDocHash, route: (.routes[]? | select(.namespace == "kanidm" and .name == "kanidm"))}'
curl -fsS https://id.example.com/status
```

Use the tunnel's `spec.cloudflared.namespace` if it differs from `cfzt-system`. The accepted Tunnel status confirms the API write. The public request verifies the traffic path.

## Recovery

| Observation | Action |
| --- | --- |
| Exposure reports `OriginInvalid` | Check the origin fields, source and CA key. An accepted unprofiled origin can stay live for the same Exposure UID and hostname. Restore settings to update it or delete the Exposure to withdraw it. A confirmed invalid Gateway attachment is withdrawn. |
| Exposure reports `ProfileInvalid` | Restore the referenced profile or its CA, or fix the conflicting Exposure settings. An invalid profile withdraws its route after a successful ingress write. |
| Tunnel reports `WorkloadNotReady` | Inspect connector scheduling, readiness and projected ConfigMaps. To recover a missing accepted CA copy, restore its original source bytes. |
| `pendingIngressDocHash` persists | Check Tunnel conditions, coordinator version, site permissions and Cloudflare availability. Reconciliation retries the full document after an uncertain write. |
| Legacy route has an incomplete snapshot | Restore its original valid settings so the operator can record the route, or explicitly withdraw the Exposure. |

Hostname conflicts keep the accepted owner's route. A new invalid hostname returns 503 if a wildcard would otherwise match it. DNS and Access changes wait for matching accepted ingress on HTTPS and other advanced routes. After a withdrawal, confirm Tunnel status and the public response.
