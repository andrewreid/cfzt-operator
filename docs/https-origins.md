# HTTPS origins and shared tunnel updates

Use the [Exposure example](../README.md#verified-https-origins) for a private Service. The settings control the connection **from cloudflared to the origin**. A namespaced [exposure profile](exposure-profiles.md) can require verified HTTPS, set the trusted CA and supply timeout defaults. Cloudflare terminates the public TLS session separately.

## Choosing names and trust

| Field under `spec.origin` | Purpose |
|---|---|
| `protocol`, `host`, `port` | Set `https` explicitly. Supply a DNS name or bare IP address and a port, or derive the missing host and port from a same-namespace Service or a [Gateway API source](gateway-api.md). |
| `tls.serverName` | Names the certificate to verify and sets TLS SNI. Defaults to the public hostname in native Gateway API modes and the dial host otherwise. Gateway mode requires the public hostname. |
| `tls.verify` | Defaults to true. Setting false permits an unauthenticated origin and excludes a CA reference. |
| `tls.caBundleRef` | Selects a ConfigMap by `name` in the Exposure namespace. The optional `key` defaults to `ca.crt`. |
| `http.hostHeader` | Overrides the HTTP authority sent to the application. An optional port is allowed. |
| `http.http2` | Requests HTTP/2 over TLS. |
| `timeouts.connect`, `timeouts.tlsHandshake` | Whole seconds from 1 through 3600, expressed as durations such as `10s`. Omitted limits use cloudflared defaults. The handshake limit requires HTTPS. |

Use PEM CA certificates in `data` or `binaryData` up to 256 KiB per selected key. The operator rejects private keys, leaf certificates, malformed PEM and empty bundles. It checks CA basic constraints. The connector verifies the served chain and name when it connects. The pinned connector adds the supplied CAs to its existing roots, so a custom bundle does **not** pin the issuer.

Only grant trusted users write access to Exposure objects and their CA ConfigMaps. The operator watches ConfigMaps across namespaces and can create and delete connector copies. Only the selected PEM bytes go into the tunnel's immutable copies. The coordinator receives a file path. Protect the connector namespace against modification by workload owners.

## Upgrade and rotation

1. Deploy the new [coordinator](../coordinator/README.md) first. Apply the new Exposure and Tunnel CRDs explicitly, including on Helm upgrades. Upgrade the chart and operator with the matching RBAC.
2. Let existing tunnels reconcile so accepted routes have snapshots in `status.routes`. Check connector capacity before changing trust. A one-pod DaemonSet can interrupt service during rotation.
3. Publish a bundle containing both the current and replacement CA. The operator mounts immutable copies read-only at `/etc/cfzt/ca/<sha256>.pem`. It keeps the old paths while it rolls out the new ones.
4. Wait for the new digest in the route's `caHash`, an empty `status.pendingIngressDocHash` and a completed DaemonSet rollout. The controller checks the observed generation, updated and available counts, and the projections on the actual Ready pods before publishing a CA path.
5. Change the server certificate. Verify a fresh request through the public hostname. Remove the old CA from the source bundle and repeat the rollout and traffic check. The operator removes old projections after the write is confirmed and deletes obsolete owned copies once pods release them.

The tunnel's accepted hash records a successful Cloudflare API write. It cannot establish that every connector has fetched the document or that the application responds. Use an independent request to verify service during changes. Keep the previous bundle available for rollback.

## Recovery

| Observation | Behavior and response |
|---|---|
| `OriginInvalid` on an Exposure | Check the Service or HTTPRoute, target fields and CA key. A previously accepted rule remains eligible for reuse only for the same namespace, name, UID and public hostname. Correct the source to resume updates. For an unprofiled origin, delete the Exposure to withdraw its rule. A missing CA can leave the accepted rule serving. |
| `ProfileInvalid` on an Exposure | Check the referenced profile, access requirements and CA. A missing or invalid CA on a profiled Exposure withdraws its rule. Restore the CA and check the rollout. |
| Duplicate hostname or invalid new origin | The accepted owner keeps its rule. Without an accepted rule the origin is omitted. A named 503 rule blocks traffic that would otherwise fall through to a broader wildcard. Resolve the conflict before relying on the new hostname. |
| `WorkloadNotReady` during CA staging | Check scheduling, pod readiness and the projected ConfigMaps. A connector in the old namespace can block migration. Restore a missing accepted CA copy from the original source bytes. |
| Pending ingress hash | The write is unconfirmed. The operator retries the complete desired document even after restart or a return to the previous desired hash. Check coordinator version, site permissions and Cloudflare availability. |
| Missing or inconsistent accepted snapshot | The operator stops before replacing a document it cannot reconstruct safely. For a legacy hash-only route, restore the original valid settings so it can be recorded, or explicitly withdraw the Exposure. |

The controller isolates deterministic invalid origins. Transient Kubernetes read errors, a failed connector rollout, an unauthorized hostname or a rejected Cloudflare write can delay updates to the entire tunnel. The last confirmed ingress document remains the recovery point. The operator does not periodically read the remote document to detect dashboard edits.

For HTTPS, advanced HTTP options and changes to established routes, public DNS and Access changes wait for an accepted matching rule. An unconfirmed write also blocks new failover acquisition. A valid active primary can renew its existing lease during a rollout. An invalid origin can prevent renewal. Both native Gateway API modes and all profiled Exposures require an accepted matching rule even for initial HTTP. A missing or conflicting profile withdraws the affected rule. A rejected or invalid Gateway API attachment withdraws its rule to avoid forwarding traffic through a revoked listener or backend. See [Gateway API failure handling](gateway-api.md#failure-handling).
