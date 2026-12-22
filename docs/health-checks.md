# Check application health from connectors

Health checks make fresh origin evidence part of Exposure readiness. Each Ready connector sends one GET per round, including on standby. A Service can select any of its replicas. Test public DNS, edge TLS and Access with a separate public request. [HealthAware failover](health-aware-failover.md) uses sustained health in elections and renewal. Automatic and Manual promotion are independent of probe results.

## Enable a check

Add this to the [Jellyfin Exposure](publish.md) and reapply it. Use `/health` if the origin returns HTTP 200 when ready, or choose another read-only path without credentials. The probe checks the status code and leaves redirects unfollowed.

```yaml
spec:
  healthCheck:
    httpGet:
      path: /health
      expectedStatusCodes: [200]
```

| Setting under `spec.healthCheck` | Default | Limit |
| --- | --- | --- |
| `httpGet.path` | `/` | Absolute path up to 2048 characters, without a host, query or fragment |
| `httpGet.expectedStatusCodes` | `[200]` | 1–32 distinct integers from 100 to 599 |
| `interval` | `15s` | 5–3600 whole seconds between round starts |
| `timeout` | `5s` | 1–30 whole seconds, at most the interval |
| `successThreshold` and `failureThreshold` | `3` each | 1–20 consecutive complete rounds |

Use `healthCheck: {httpGet: {}}` for all defaults. An inline check replaces an inherited [profile](exposure-profiles.md) check as a unit. Removing it restores any inherited check.

The probe uses the origin's connection settings and caps the request with the check timeout. HTTP Host defaults to the public hostname. For wildcard Exposures, set `origin.http.hostHeader` to a concrete hostname the application accepts. This also changes live requests. The probe trusts its system roots, bundled Cloudflare roots and any selected private CA.

## Roll out the probe

- Use current Exposure CRDs. Helm sets `--probe-image` to the manager image. For a standalone manager, set that flag explicitly.
- Allow the manager to connect to connector pod IPs on TCP 2001 using the operator's mutual TLS identity. With host networking, reserve the port on connector nodes and restrict it to the manager. No Service or Ingress is needed.
- The first check rolls out an `origin-probe` sidecar per connector. Ensure the namespace can pull the image and keep spare capacity during replacement. Removing the last check removes the sidecar and probe Secret.
- Restrict writes to Exposures, Secrets, CA ConfigMaps and connector resources. An Exposure author can trigger GETs to reachable services. Use egress policy to limit destinations. The probe rejects loopback, unspecified, link-local and multicast addresses. It uses a separate mutual TLS Secret and receives no Cloudflare credentials.

## Verify and troubleshoot

```sh
kubectl -n cfzt-system rollout status daemonset/cloudflared-homelab
kubectl -n media get cfe jellyfin -o json |
  jq '.status | {healthCheck, conditions}'
```

Use the tunnel's configured connector namespace. Compare `status.healthCheck.readyConnectors`, `respondingConnectors` and `healthyConnectors`. A round counts when every Ready connector agrees on pass or fail. Missing or mixed results clear the streaks and make health unknown. Verify recovery after the configured success threshold.

| Observation | What to check |
| --- | --- |
| `PublicationReady=False` or check waiting for ingress | Inspect Exposure and Tunnel conditions for the accepted route and check whether CA staging is still in progress. On standby, this condition also reflects the site's assignment. |
| `TunnelReady=False` or few connectors respond | Check pod readiness, sidecar image pulls, TCP 2001 reachability and port conflicts. Check Tunnel events for `ProbeImageMissing`, `ProbeSecretConflict` or `ProbeSecretUnavailable`. If a slow fleet repeatedly runs out of collection time, increase the interval or reduce the endpoint's response time. |
| `OriginResolved=False` or `OriginReachable=False` | Check DNS and egress from the connector pods, the chosen Service port and the application's endpoints. |
| `OriginTLSValid=False` | Check the chain, SNI, expiry and mounted CA. A handshake timeout leaves verification unknown and counts as a failed check. HTTP and origins that opt out of verification report this stage as skipped. |
| Origin reachable but `OriginHealthy=False` | Check the response code, path, Host header and application logs. A redirect counts only if you list its code. |

`Ready=True` requires publication, a ready tunnel and fresh health evidence for the accepted route. Check `observedGeneration`, `routeHash` and `lastProbeTime` in monitoring. Exposure and route changes invalidate evidence. Kubernetes retains status during an outage, but evidence expires after twice the interval plus the timeout.

Scrape `cfzt_origin_healthy`, `cfzt_origin_probe_duration_seconds`, `cfzt_origin_tls_expiry_timestamp_seconds`, `cfzt_origin_consecutive_failures` and `cfzt_failover_eligible` by `namespace` and `exposure`. Health and eligibility use 1 for true, 0 for false and −1 for unknown. TLS expiry is the earliest verified leaf expiry in Unix seconds. [Enable operator metrics](operations.md#metrics)
