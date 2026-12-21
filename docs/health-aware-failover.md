# Health-aware geographic failover

Use `promotionPolicy: HealthAware` when a healthy standby may take over after sustained failure of the current site. Each cluster probes its own origin. The account coordinator owns the lease, election and shared DNS and Access operations. Application traffic continues through Cloudflare Tunnel even if the coordinator becomes unavailable.

**Plan database promotion and writer fencing separately.** The operator cannot stop a writer, prove replica consistency or terminate existing connections. For a stateful origin, configure [readiness gates](promotion-evidence.md) from a trusted application controller. If takeover needs a human recovery step, keep `Manual`.

## Configure both sites

This fragment belongs under `CloudflareExposure.spec`. Use a separate tunnel and a distinct, authenticated site ID for each cluster.

```yaml
healthCheck:
  httpGet:
    path: /status
    expectedStatusCodes: [200]
  interval: 15s
  timeout: 5s
  failureThreshold: 3
  successThreshold: 3
failover:
  group: kanidm
  promotionPolicy: HealthAware
  configurationPolicy: RequireMatch
  leaseSeconds: 120
  priority: 100
  health:
    unhealthyFor: 60s
    healthyFor: 30s
  failback:
    policy: Manual
  cooldown: 10m
  maintenance: false
```

Use priority 50 for the OCI standby. A larger number wins among eligible contenders. Priority ranges from 0 through 1000 and defaults to 0. The hold durations and cooldown in the example are the defaults. Each accepts whole seconds from 1s through 24h. The lease defaults to 60s and supports 30–600s.

HealthAware requires an effective `healthCheck`, supplied inline or by a [profile](exposure-profiles.md), and always enforces configuration matching, including when `configurationPolicy` is omitted. In addition to the [shared security settings](promotion-evidence.md), both sites must agree on the effective probe path, expected status codes, interval, timeout, thresholds, hold durations, failback policy and cooldown. Priority and maintenance are site-specific. A site can use a different local gate object name when it provides the same condition contract.

## Observe before enabling

1. Deploy the [coordinator](../coordinator/README.md) first, explicitly update the Exposure CRD and upgrade all participating operators. Helm skips existing CRDs in its `crds` directory during upgrades.
2. Keep the existing `Automatic` or `Manual` policy and add `spec.healthCheck` and `spec.failover.health` on each site. Leave out priority, failback, cooldown and maintenance. This exposes the local health recommendation under `HealthPromotionReady`. The existing policy still controls traffic. Automatic can still promote an unhealthy origin during observation.
3. Check that both sites have current successful probes, accepted ingress, matching settings and passing gates. Exercise failures on a disposable group first. Record detection, hold, remaining lease time, election and routing convergence separately.
4. To migrate a live group, update the current primary first while it holds a valid lease. A spec change resets probe evidence. Wait for fresh healthy evidence and confirmation of the new configuration before updating standbys. There can be no eligible standby while versions or policies differ. Keep the existing owner running throughout this window.
5. For a fresh group, give the intended first site force permission, wait for healthy evidence and passing gates, then bootstrap with a new force token. Confirm the group baseline before expecting a standby to take over.

```sh
kubectl -n kanidm get cfe kanidm -o json | jq '.status | {failover, promotion, healthCheck, conditions}'
kubectl -n kanidm annotate cfe kanidm cfzt.reid.ee/force-promote="$(date +%s)" --overwrite
```

A blocked token can take effect when evidence improves. Remove an unwanted annotation promptly to prevent further attempts. An already submitted request may still succeed. A successful migration locks the group to the health-aware protocol. Reverting the manifest to an older policy or downgrading the controller cannot turn off that protection. Retire reservations only after coordinated cleanup using the [administrator procedure](../coordinator/README.md#retire-or-move-a-reservation).

## Failure and recovery

The [connector probes](health-checks.md) apply the success and failure thresholds first. The operator then requires continued evidence over the appropriate hold. A new Exposure generation, changed route or a gap in observations invalidates the old window. Keep clocks synchronized across the sites. The coordinator checks expiry again when deciding, including time spent in its request queue. It treats health evidence as unknown when its deadline is more than two hours and one minute ahead of coordinator time. This limit includes the maximum probe interval and timeout contribution to freshness plus 30 seconds of clock tolerance.

| Situation | Decision |
| --- | --- |
| A replica fails and the Service continues to pass | Keep the primary. |
| The origin fails, its verified certificate expires or the connector fleet has no ready pods | After sustained failure, the primary stops renewing and stops shared publication. Retain the existing CNAME and Access applications while the lease runs out. |
| Reports disagree, a probe cannot be authenticated or evidence is stale | Block acquisition. A confirmed incumbent can continue renewing during uncertainty, with publication suspended. Investigate missing evidence promptly. |
| The primary operator disappears | A compatible healthy site can contend after lease expiry using the confirmed baseline. |
| All candidates fail health or readiness checks | Leave routing in place. No transfer occurs until an eligible site succeeds. |
| The coordinator or Cloudflare API fails | Retry reconciliation and check actual routing. A successful lease transfer can precede DNS convergence. |
| The old primary recovers | Keep the new healthy owner. A higher priority alone never preempts a live lease. |

Once the coordinator records a drain, a late recovery cannot restart renewal in that epoch. Drain preserves the last routing assignment. Explicit deletion still runs the normal ownership-checked finalizer and can remove public records. **Do not delete the primary Exposure to simulate a failure.**

If the controller stops after taking ownership and before confirming publication, the coordinator keeps the cutover pending. The new owner must still have passing gates, a matching acquisition fingerprint, fresh health and no maintenance exclusion on retry, even when the DNS record already points to the intended tunnel. If gates fail, configuration evidence is missing or mismatched, health is unknown or maintenance is enabled, the coordinator suspends publication and keeps the lease's current expiry. A retry with passing evidence can resume publication before expiry. After expiry, eligible sites can contend using the last confirmed baseline. If the group has yet to confirm its first baseline, recovery requires the original site, Exposure and tunnel binding with its proposed configuration.

After expiry the first eligible request opens a five-second election. Contenders must register and the winner must return with current evidence. Higher priority wins, with ascending site ID as the tie-breaker. If the winner disappears, the coordinator bounds the wait for that candidate. A displaced site waits out its cooldown before a new automatic takeover. The cooldown starts at transfer. It does not delay the initial transfer to a healthy standby.

With the example's 15-second interval and three failed rounds, detection typically takes about 30–45 seconds plus probe time. Add at least 60 seconds of sustained failure, the remaining lease, election and publication time. Probe scheduling, API delays and a standby still establishing health can extend recovery. Measure your own endpoint's recovery time.

## Maintenance, failback and diagnosis

Set `spec.failover.maintenance: true` to exclude that site from acquisition, including forced acquisition. A confirmed primary keeps its lease in maintenance. For a planned transfer or failback, create a [CloudflareFailoverRequest](switchover.md) on the current primary. It verifies both the CNAME and a site-specific response. Reserve a fresh authorized force token at the destination for bootstrap and emergencies. Force can bypass expiry, election and cooldown. It cannot bypass maintenance, health, readiness gates or conflicting protected settings. Verify the new CNAME and an application response specific to the new site before stopping the old site. A generic login redirect cannot identify the backend.

Inspect `status.failover.healthDecision`, `leaseExpiresAt` and `cooldownUntil` together with `HealthPromotionReady`, `ConfigurationMatch`, `ReadinessGatesReady`, `FailoverEligible`, `PublicationReady` and `Serving`. A primary can be draining or waiting for evidence while its old lease and DNS assignment remain visible. The lease describes publishing authority. Verify the public endpoint independently.

Collect `cfzt_failover_draining`, `cfzt_failover_lease_expiry_timestamp_seconds`, `cfzt_failover_last_transition_timestamp_seconds`, `cfzt_failover_eligible` and `cfzt_failover_configuration_match` using the [operator metrics endpoint](../README.md#operations). Set a site label at scrape time. Alert separately on lost telemetry, a stale or missing lease, a sustained drain and an incompatible standby. A standby's last role change and a DNS cutover can occur at different times.

## Optional alerts

With the Prometheus Operator installed and scraping configured, enable the chart's PrometheusRule.

```yaml
metrics:
  enabled: true
  prometheusRule:
    enabled: true
    labels: {}
```

Set labels to match the Prometheus rule selector. The rules flag a draining primary immediately and a HealthAware lease observed expired for two minutes. Two further alerts cover all failover policies, a configuration mismatch lasting five minutes and an unconfirmed role lasting two minutes. Check coordinator availability, credentials and resource conflicts when ownership is unknown. Add separate alerts for scrape failures and public endpoint availability. The chart does not provision a Prometheus server or configure notification delivery.
