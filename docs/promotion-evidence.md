# Promotion evidence

A failover group can require fresh Kubernetes conditions and a matching public configuration before a site takes ownership. The operator reads local evidence and the coordinator compares it with the last confirmed primary configuration. A standby can qualify during a peer outage. Neither operator needs network access to the other cluster.

| Setting | Effect on acquiring an expired or vacant lease and on forced transfers |
| --- | --- |
| No readiness gates | No extra Kubernetes object reads. |
| One or more gates | Every gate must pass on the acquiring site. Missing or uncertain evidence blocks acquisition. |
| `configurationPolicy: Observe` (default) | Reports discrepancies. A known difference alone leaves the existing election behaviour in place for an unprotected group. |
| `configurationPolicy: RequireMatch` | Requires matching confirmed evidence, with an explicit first election described below. The coordinator preserves enforcement for the group. |
| `promotionPolicy: Manual` | Also requires a fresh, authorized promotion token. |
| [`promotionPolicy: HealthAware`](health-aware-failover.md) | Always enforces `RequireMatch` and requires sustained origin and connector health on acquisition. |

A site needs a resolved configuration to acquire via the new protocol. Gated and strict candidates also need accepted local ingress. A gate failure on the live primary allows renewal and leaves routing in place. [Application checks](health-checks.md) contribute to readiness and eligibility. Automatic and Manual still make their election decisions independently of probe results. Plan application writer fencing and database recovery separately.

## Trust a condition producer

Use a resource managed by a trusted controller. Restrict who can update its spec and status, change the Exposure, and use a site credential. A site operator attests to its local checks. The Worker cannot verify Kubernetes objects itself.

For example, configure these Helm values in the cluster containing the `kanidm` namespace. The example assumes a separately installed, namespaced `ReplicationHealth` CRD.

```yaml
readinessGates:
  allowedResources:
    - apiVersion: example.reid.ee/v1alpha1
      kind: ReplicationHealth
      resource: replicationhealths
      namespaces: [kanidm]
```

The default list is empty. Helm grants the operator ServiceAccount `get` on the named resource type in each listed namespace through Roles and RoleBindings. The grant covers every object of that type there. For another installation method, supply equivalent RBAC and repeat `--readiness-gate-resource=example.reid.ee/v1alpha1,ReplicationHealth,replicationhealths,kanidm` per allowed combination. Discovery must agree on the version, kind, plural resource and namespaced scope. The operator uses bounded, uncached reads in the Exposure's own namespace. It does not watch gate resources.

Add the following fields under the Exposure's `spec` on both sites.

```yaml
failover:
  group: kanidm
  promotionPolicy: Manual
  configurationPolicy: RequireMatch
  readinessGates:
    - apiVersion: example.reid.ee/v1alpha1
      kind: ReplicationHealth
      name: kanidm
      condition: ReplicationCurrent
      status: "True"
      maxAge: 5m
      maxDataAge: 1h
```

Configure up to eight conditions. The expected status defaults to `"True"` and can also be `"False"`. An unknown condition can never satisfy a gate. An example producer might publish this snapshot at 12:00 UTC.

```yaml
metadata:
  generation: 7
status:
  conditions:
    - type: ReplicationCurrent
      status: "True"
      observedGeneration: 7
      lastProbeTime: "2026-01-02T11:59:00Z"
      lastVerifiedTime: "2026-01-02T11:45:00Z"
```

* **Assessment age** uses the condition's `lastProbeTime` or `lastHeartbeatTime` (RFC 3339). If both exist they must agree. `maxAge` defaults to 5 minutes and accepts 1 second through 24 hours. A transition time alone cannot establish freshness.
* **Data age** optionally requires the condition's `lastVerifiedTime` within `maxDataAge` (1 second through 720 hours). In this example the local controller can continue assessing the replica during a WAN outage. If the last verified sync remains at 11:45 UTC, the gate blocks after 12:45 UTC even with fresh assessments. Choose the window against the application's recovery objectives. After expiry, verify a new sync before promoting.
* **Generation** must match the object's positive `metadata.generation` using condition or status `observedGeneration`. Both must agree when both are present. Missing or duplicate conditions, malformed or future timestamps, stale generations and read errors fail closed.

Ensure the producer's schema preserves these fields. Many standard Kubernetes conditions provide only `lastTransitionTime`. A dedicated controller may be needed to attest freshness and verified synchronization. Never advance a verified timestamp on a failed check.

## Compare and enforce

[Profiles](exposure-profiles.md) contribute the effective TLS requirements and, for HealthAware, the effective check. Different sites can use different profile names. The profile UID and generation identify local evidence only. A profile update requires fresh evidence even if no ingress write is needed.

The versioned SHA-256 fingerprint covers hostname, Access mode, application primary domains and grouped path coverage, ordered resolved policy UUIDs, origin protocol, TLS verification and use of custom trust, group, lease duration, promotion and comparison policies, and gate semantics including age limits. The site, tunnel, local origin address, SNI, CA names and contents, gate object names, application display names and probe timing may differ. HealthAware additionally compares the effective probe configuration, hold durations, cooldown and failback policy. Matching policy IDs do not establish that the remote policy contents or the Cloudflare configuration are free of drift.

1. Deploy the [updated coordinator](../coordinator/README.md) first. Apply the updated Exposure CRD explicitly on Helm upgrades. Upgrade every participating operator before relying on the new controls. Legacy clients cannot provide the evidence. The new operator requires the new decision API.
2. For an existing group, start with `Observe`. Check both sites, correct differences and confirm the intended primary has a live lease. Set `RequireMatch` on that primary first. Wait for `ConfigurationMatch=True`, then update the standbys. Expect a temporary mismatch while settings differ. If the previous owner has expired, restore matching ownership under the existing policy before migrating.
3. For a fresh group using `RequireMatch`, provision the intended primary first. With no confirmed baseline, authorize one site for force promotion and apply a new token there, even with `Automatic`. Check the route, gates and ownership first. A blocked request can retry as soon as evidence recovers. Remove the annotation to prevent further retries. A request already in flight may still succeed.

```sh
kubectl -n kanidm annotate cfe kanidm cfzt.reid.ee/force-promote="$(date +%s)" --overwrite
kubectl -n kanidm get cfe kanidm -o json | jq '.status | {failover, promotion, conditions}'
```

Tunnel ingress is reconciled independently at each site. The comparison uses the last confirmed publication. A change to a local HTTPS rule can reach a tunnel before the primary proposes its new fingerprint. For security-sensitive migrations, arrange a maintenance window. In HealthAware groups put all standbys into maintenance. In other groups pause automatic acquisition with a coordinated Manual policy. Let the primary confirm its new baseline, then verify all standbys before re-enabling automatic transfers. Avoid forced transfers during the change.

A successful primary publication confirms the proposed digest. A proposed change remains pending until publication succeeds, even if the owner reverts its settings. During a pending strict change, restore the last owner with the same proposal to finish publication. A different site cannot take over an uncertain publication. The coordinator keeps the confirmed baseline and strict policy through expiry and release. A force token cannot override gates or a conflicting protected configuration. Returning to `Observe` or installing an older operator cannot disable protection. Retiring and administratively unreserving a cleaned-up group is a separate operation. See the [coordinator contract](coordinator.md).

## Diagnose a standby

Check `ReadinessGatesReady`, `ConfigurationMatch` and `FailoverEligible`. The latter combines standby role, tunnel and ingress readiness, gate and comparison evidence and any configured origin check. A mismatch reports `ConfigurationMismatch` even in observation mode. Use the lease decision to determine who owns routing. Check `status.promotion` for the evaluated generation and time, local digest, comparison reason, and gate results indexed from zero in spec order. Gate results contain reasons and timestamps without copying source messages. Evidence is sampled at reconciliation and can lag a producer update. The coordinator checks the earliest gate expiry again at decision time.

The coordinator treats a reported gate expiry more than 24 hours and 30 seconds ahead of its own clock as stale. The bound uses the maximum assessment age and allows 30 seconds of forward clock skew. Stale gates block acquisition and prevent an unconfirmed HealthAware owner from publishing. Keep site and producer clocks synchronized, since clock skew can still affect evidence freshness.

The gauges `cfzt_failover_configuration_match` and `cfzt_failover_eligible` use `namespace` and `exposure` labels. Values are 1 for true, 0 for false and −1 for unknown. Add a site label when scraping multiple clusters.
