# Health-aware failover

Choose `HealthAware` when a healthy standby can serve after sustained failure at the primary. The connectors probe their local origin. The coordinator evaluates each site's evidence before granting authority over public DNS and Access.

## Configure health and election

Add these fields under `spec` on both sites, keeping your local tunnel and Access settings. Verify that the origin serves the probe path. [Two-site Exposure](failover.md#configure-both-clusters)

```yaml
healthCheck:
  httpGet:
    path: /health
    expectedStatusCodes: [200]
  interval: 15s
  timeout: 5s
  failureThreshold: 3
  successThreshold: 3
failover:
  group: media-dr
  promotionPolicy: HealthAware
  leaseSeconds: 60
  priority: 100
  health:
    unhealthyFor: 60s
    healthyFor: 30s
  cooldown: 10m
```

Use priority 50 at backup. Priority defaults to 0 and ranges from 0 through 1000. The hold durations and cooldown shown are the defaults. They accept whole seconds from 1s through 24h. Failback policy is `Manual`.

HealthAware requires an effective health check and always enforces configuration matching, even with `configurationPolicy` omitted. Keep the effective probe settings, hold durations, cooldown and failback policy the same across sites. Priority and maintenance are local. Use readiness gates if a trusted controller can attest application readiness, including verified replica freshness where needed. [Health checks](health-checks.md) · [Promotion evidence](promotion-evidence.md)

For a routed Exposure, use [per-origin checks](path-routing.md#check-health-and-configure-failover) on the paths that participate in failover and on any explicit fallback origin. One lease controls every path on the hostname.

## Enable health-aware failover

Check that the [coordinator, CRDs and operators are up to date](install.md#upgrade) before enabling HealthAware. **Once activated, the group requires HealthAware for renewal and acquisition.** Reverting the manifest or downgrading the operator leaves that requirement in effect. See [group retirement](failover.md#retire-a-group) if you need to replace the group.

### Start a new group

Apply the example at both sites with the appropriate local priorities. Once ingress, health and gates qualify, [force a promotion](failover.md#force-a-promotion) on the intended first primary. Its first successful publication establishes the configuration baseline.

### Convert an existing group

1. Keep the current promotion policy. Add only the probe and `failover.health` to observe `HealthPromotionReady`. Automatic can still promote while the origin is unhealthy.
2. Verify current probe results, accepted ingress and passing gates at both sites. Change the live primary to HealthAware first, while it holds the lease. Add the HealthAware settings at the same time.
3. Wait for fresh health results and `ConfigurationMatch=True` before updating the standbys. A spec change resets probe evidence. Keep the primary running while settings differ and standby acquisition can be blocked.

## What happens during a failure

Probe thresholds apply before the healthy or unhealthy hold starts. A changed generation or route, or a gap in reports, can reset the window. Local probes run on their own schedule, and changes in health or acquisition inputs can trigger a decision before the next scheduled poll. A healthy standby schedules its next coordinator poll within 24 seconds and follows any earlier lease expiry or election deadline. The coordinator rechecks deadlines when it processes the request. Keep clocks in sync across the clusters and evidence producers.

| Evidence or event | Result |
| --- | --- |
| One replica fails and the Service keeps passing checks | The current primary stays in place. |
| The origin or its verified certificate fails, or all connectors lose readiness | Sustained unhealthy evidence puts the primary into drain. Renewal and shared writes stop. The last CNAME and Access applications stay in place during drain. |
| Missing, conflicting or stale reports | A confirmed primary can renew with shared writes suspended. A site without current evidence cannot acquire. |
| The primary operator stops reporting | On expiry, eligible sites can contend against the last confirmed baseline. |
| All sites are ineligible | The last public assignment stays in place until a site qualifies and publishes. |
| The coordinator or Cloudflare API becomes unavailable | Reconciliation retries. Check the lease and public routing independently. |

A recorded drain lasts for the current lease epoch even if the site recovers. After expiry, the first eligible contender opens a five-second election. Among candidates that check in during that window, highest priority wins, with the lowest site ID breaking ties. The winner must return with fresh evidence within another five seconds. A standby can miss the election if the lease is released ahead of its known expiry. Use a planned switchover before deleting the primary. The displaced site's cooldown starts at transfer and limits its next automatic takeover. [Planned switchover](switchover.md)

A new primary must confirm publication. While its cutover is pending, it still needs fresh health, passing gates, matching acquisition settings and maintenance off, even if DNS already points at the new tunnel. Unknown health, missing or mismatched settings, a failed gate or maintenance suspend shared writes and leave the lease's expiry in place. Passing evidence can resume publication before expiry. After expiry, eligible sites can contend using the last confirmed baseline. If the group has an unconfirmed configuration proposal, recover the original site, Exposure and tunnel with the proposed settings.

With a 15-second interval and three failed rounds, allow roughly 30–45 seconds plus probe time for detection, then the unhealthy hold, remaining lease, election and publication. Measure each stage in a disposable group before relying on the recovery time.

## Operate and troubleshoot

Use a switchover request for a planned move or failback. Set `spec.failover.maintenance: true` to block acquisition at that site, including force. A confirmed primary can continue to serve in maintenance. [Planned switchover](switchover.md)

Inspect `status.failover.healthDecision`, `leaseExpiresAt` and `cooldownUntil` alongside `HealthPromotionReady`, `ConfigurationMatch`, `ReadinessGatesReady`, `FailoverEligible`, `PublicationReady` and `Serving`. A draining primary can still show its old lease and DNS assignment. Verify the public response independently.

Track `cfzt_failover_draining`, `cfzt_failover_lease_expiry_timestamp_seconds`, `cfzt_failover_last_transition_timestamp_seconds` and `cfzt_failover_eligible`. With Prometheus Operator and scraping configured, enable `metrics.enabled` and `metrics.prometheusRule.enabled` and match the rule selector with `metrics.prometheusRule.labels`. The rules cover drain, expired leases, configuration mismatch and unknown role. Add a site label when scraping multiple clusters. [Metrics setup](operations.md#metrics)
