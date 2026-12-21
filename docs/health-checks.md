# Application health checks

Enable a check on the Exposure whose origin you want to observe. The operator probes that route from each Ready connector at this site, including connectors on a standby. One request goes to the configured Service or origin per connector per round. A Service can continue to pass after a replica fails if it still routes to a healthy backend.

**Health affects Exposure readiness.** [HealthAware](health-aware-failover.md) also uses sustained health to control promotion and renewal. Automatic promotion still depends on the coordinator lease and can promote a site with an unhealthy origin. Use Manual for workloads that require a human decision before traffic moves.

## Configure

A [profile](exposure-profiles.md) can supply the entire check, including the GET path, timings and thresholds. An inline `spec.healthCheck` replaces it as a unit. Changes to a referenced profile invalidate prior observations even if the application address stays the same.

For example, add the following to a Kanidm Exposure with a [verified HTTPS origin](https-origins.md). Choose an endpoint that returns the expected status only when the application can serve users.

```yaml
spec:
  healthCheck:
    httpGet:
      path: /status
      expectedStatusCodes: [200]
    interval: 15s
    timeout: 5s
    failureThreshold: 3
    successThreshold: 3
```

| Setting | Default | Accepted values |
|---|---|---|
| `httpGet.path` | `/` | Absolute path up to 2048 characters. Omit the host, query and fragment. |
| `httpGet.expectedStatusCodes` | `[200]` | 1–32 distinct integers from 100 through 599 |
| `interval` | `15s` | 5–3600 whole seconds |
| `timeout` | `5s` | 1–30 whole seconds, at most the interval |
| `failureThreshold`, `successThreshold` | `3` each | 1–20 consecutive complete rounds |

The smallest opt-in is `healthCheck: {httpGet: {}}`. Omit `healthCheck` to keep publication-only readiness. The check sends a direct GET with no Access token, client cookies or redirect following. To accept a deliberate redirect, explicitly list its status code. The check never tests the redirect target.

The probe trusts its system roots, the public Cloudflare roots bundled with the pinned connector and the selected private CA bundle. Image-specific changes to the system trust store can affect one container independently. The origin controls the dial host, port, connection and handshake limits, verification, SNI, trust bundle and HTTP/2 preference. The check timeout caps the entire origin request. HTTP Host defaults to the public hostname. For a wildcard, supply a concrete `origin.http.hostHeader` that the application accepts. That setting also affects live requests. The probe cannot infer a representative hostname from a wildcard alone.

## Rollout and security

1. Apply the new Exposure CRD before upgrading the Helm release. Helm does not update existing CRDs automatically. The chart sets `--probe-image` to the manager image. When running the manager yourself, supply the same image reference.
2. Ensure the connector namespace can pull that image. Allow the manager to reach connector pod IPs on TCP 2001. No Service or Ingress is needed. With `hostNetwork: true`, reserve that port on each connector node and restrict inbound traffic to the manager.
3. Enable the check and watch the connector DaemonSet rollout. The first checked Exposure adds one `origin-probe` container per connector pod. Keep spare connector capacity. A single-pod tunnel can have a service interruption during replacement. An application failure does not restart the connector, but a missing image or sidecar startup failure can keep the pod unready.
4. Remove the last check on the tunnel to roll the sidecar out and retire its Secret. Removing one check leaves the other checks in place.

The manager authenticates to the sidecar with mutual TLS. A separate tunnel-owned Secret named `<tunnel-name>-origin-probe` holds the private CA's **public certificate** and two distinct leaf identities. The CA signing key is discarded. The probe mounts only the CA certificate and server key pair. The manager uses the client identity. These credentials are independent of the Cloudflare tunnel token and the origin trust bundle. Renewing the probe credentials rolls the connector pods.

Checks use a fresh connection. They resolve addresses in the connector pod, reject loopback, unspecified, link-local and multicast destinations, and dial an approved IP directly. Private addresses are supported. Restrict who can edit Exposures, connector workloads, Secrets and CA ConfigMaps. Apply connector egress policies for allowed networks. Anyone authorized to configure an origin can cause GET requests to reachable services. Use a safe, read-only path.

A missing probe image or an unavailable probe Secret leaves checks without evidence. Inspect Tunnel events for `ProbeImageMissing`, `ProbeSecretConflict`, `ProbeSecretUnavailable` or `ProbeSecretCleanupPending`. The operator retries setup or cleanup independently of publishing sibling routes. An actual image pull failure or a port conflict requires fixing the connector environment.

## Timing and load

The scheduler runs at most four Exposure reconciliations concurrently. A round queries up to eight connectors at once and allows time for up to four batches, bounded by the evidence freshness window. Each sidecar accepts up to eight active checks. A slow fleet can exhaust the time budget and leave the round incomplete. Increase the interval or reduce the cost of the endpoint if the responding count consistently falls short. The interval is a target between starts. Rounds for one Exposure never overlap.

The operator rechecks missing prerequisites after five seconds. It validates the route, CA digest and connector identities again after collection. A route change can trigger an earlier first sample once accepted. An operator restart preserves the interval for a continuously accepted route.

## Read the results

```sh
kubectl -n kanidm get cloudflareexposure kanidm -o json |
  jq '.status | {healthCheck, conditions: [.conditions[] | {type, status, reason, message}]}'
```

| Condition | Interpretation |
|---|---|
| `PublicationReady` | Result of normal reconciliation, including the site's role, route and applicable Access and DNS requirements |
| `TunnelReady` | Local connector availability |
| `OriginResolved` | The dial host resolved or was already an IP |
| `OriginReachable` | TCP connection to the origin succeeded |
| `OriginTLSValid` | Certificate and hostname verification succeeded. A handshake timeout leaves this condition `Unknown` and counts as an origin health failure. HTTP and explicit verification opt-out report `Unknown` with a skipped reason. |
| `OriginHealthy` | The application met the consecutive-round threshold |
| `DNSReady` | The local publisher confirmed its managed DNS record. External DNS and standby ownership remain unconfirmed. |
| `Serving` | Local evidence supports the assigned route and a healthy origin. Use an independent public request to verify end-to-end service. |
| `HealthPromotionReady` | Local sustained health recommendation for HealthAware or observation via `spec.failover.health` |
| `FailoverEligible` | Standby evidence combines local health with [readiness gates and configuration comparison](promotion-evidence.md). Verify application writer fencing separately. |
| `Ready` and `Progressing` | Overall readiness and outstanding work. Readiness requires publication, a ready tunnel and healthy evidence on the current accepted route. |

Compare `status.healthCheck.readyConnectors`, `respondingConnectors` and `healthyConnectors`. All Ready connectors must agree for a round to count. A missing report or conflicting results make health unknown and clear the streaks. For example, if two connectors return 200 and 503 respectively, investigate the difference before assuming the site is down. A unanimous series of failures changes a previously healthy state only at the failure threshold. Recovery uses the separate success threshold.

Check `lastProbeTime`, `observedGeneration` and `routeHash` before consuming status outside the operator. A new generation, changed route or a gap exceeding twice the interval plus the timeout invalidates earlier evidence. For [native Gateway API sources](gateway-api.md), `routeHash` also accounts for changes to the selected Kubernetes resources. A backend change on an HTTPRoute can therefore reset health without changing the Cloudflare ingress document. During an operator outage Kubernetes retains its last status indefinitely. Treat expired results as unknown. A private CA rotation can temporarily suspend checks until the new route and trust files agree.

## Metrics

Enable the [operator metrics endpoint](../README.md#operations) to collect `cfzt_origin_healthy`, `cfzt_origin_probe_duration_seconds`, `cfzt_origin_tls_expiry_timestamp_seconds`, `cfzt_origin_consecutive_failures` and `cfzt_failover_eligible`. The labels are `namespace` and `exposure`. The health and eligibility gauges use 1 for true, 0 for false and −1 for unknown. Certificate expiry is the earliest verified leaf expiry observed in the round, in Unix seconds. Use a distinct external site label when combining metrics from several clusters. Keep an alert for missing or stale telemetry separate from an alert for confirmed origin failure.
