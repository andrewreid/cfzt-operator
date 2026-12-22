# Promotion evidence

Use readiness gates to require fresh conditions from a local controller. Use `configurationPolicy: RequireMatch` to require the last confirmed public configuration at takeover. The coordinator trusts the acquiring site's report and checks its deadline. A standby can qualify while its peer is offline.

`Observe` is the default comparison policy. It reports differences and allows an unprotected group to promote through a mismatch. HealthAware always requires a match. Gates and strict comparison require accepted local ingress for acquisition, including forced transfers. A failing gate on a confirmed primary allows renewal and leaves routing in place. Application probes affect reported readiness and standby eligibility. Under Automatic and Manual, lease transfers are independent of probe results. [Health-aware failover](health-aware-failover.md)

## Require fresh conditions

Install a trusted producer in each cluster, such as a replication controller publishing `ReplicationCurrent` on a namespaced `ReplicationHealth` object. Restrict who can write the object, edit the Exposure and use the site credential.

Allow the operator to read that resource type in the Exposure's namespace. Add these Helm values on both clusters, using the producer's actual API group, kind and plural resource name.

```yaml
readinessGates:
  allowedResources:
    - apiVersion: example.reid.ee/v1alpha1
      kind: ReplicationHealth
      resource: replicationhealths
      namespaces: [media]
```

The list defaults to empty. Helm grants `get` on all objects of that resource type in the named namespace. For other installations supply equivalent RBAC and repeat `--readiness-gate-resource=example.reid.ee/v1alpha1,ReplicationHealth,replicationhealths,media` per allowed combination. The operator checks API discovery and reads the gate's object in the Exposure's own namespace during reconciliation.

Add the gate to `spec.failover` at both sites, retaining the group and promotion policy.

```yaml
readinessGates:
  - apiVersion: example.reid.ee/v1alpha1
    kind: ReplicationHealth
    name: jellyfin
    condition: ReplicationCurrent
    status: "True"
    maxAge: 5m
    maxDataAge: 1h
```

All configured gates must pass, up to eight. The producer's schema must preserve these fields.

| Evidence | Requirement |
| --- | --- |
| Condition | Exactly one matching `status.conditions` entry. Expected status defaults to `"True"` and can be `"False"`. |
| Generation | The condition or status `observedGeneration` must equal the object's positive `metadata.generation`. If both are present, they must agree. |
| Assessment age | RFC 3339 `lastProbeTime` or `lastHeartbeatTime` on the condition. If both are present, they must agree. `maxAge` defaults to 5m and accepts 1s–24h. |
| Data age | Setting `maxDataAge` (1s–720h) also requires a recent condition `lastVerifiedTime`. A replica with a verified sync at 11:45 UTC stops qualifying at 12:45 UTC with `maxDataAge: 1h`, even if its assessment keeps updating. |

A transition timestamp alone provides no assessment evidence. Missing, uncertain, malformed or future evidence blocks acquisition. Advance `lastVerifiedTime` only after verifying new data.

## Enforce matching configuration

The coordinator compares a fingerprint of the hostname, the Access mode and covered domains, the ordered resolved Access policy UUIDs, the origin protocol and TLS verification and custom trust settings, the group and lease parameters, and the gate contract. HealthAware adds the effective probe settings, hold durations, cooldown and failback policy. Site and tunnel IDs, local origins, SNI, CA contents, display names and gate object names can differ. A match confirms the settings included in the comparison. Check the actual policies and public routing during changes.

1. Upgrade the coordinator first, apply the current Exposure CRD explicitly on Helm upgrades, then upgrade all operators. [Upgrade procedure](install.md#upgrade)
2. For an existing group, start in Observe. Correct differences, confirm the primary has a live lease, and enable RequireMatch there first. Wait for `ConfigurationMatch=True`, then update the standbys. For a fresh strict group, use an authorized force token on the intended first primary to establish the baseline, even with Automatic. [Force a promotion](failover.md#force-a-promotion)
3. For later changes, let the current primary publish and confirm before allowing a standby to take over. Tunnel ingress can change before the new fingerprint is confirmed. Use a maintenance window for security-sensitive changes. Exclude HealthAware standbys with maintenance, or coordinate Manual policy across other groups to pause automatic acquisition. Keep the primary running and avoid force while updating the settings.

A strict proposal remains pending until publication succeeds, including when the live owner reverts its settings. If the lease expires during a pending configuration change, restore the last owner with the same proposed settings to finish publication. The coordinator keeps strict enforcement through expiry and release. To replace a protected group, clean up its public resources and unreserve its hostname. [Retire a group](failover.md#retire-a-group)

## Diagnose a standby

Check `ReadinessGatesReady`, `ConfigurationMatch` and `FailoverEligible`. The eligibility condition also accounts for standby role, tunnel and ingress readiness and any configured origin check. Inspect `status.promotion` for the evaluated generation and time, the local fingerprint, the comparison result and the gate results in spec order. The coordinator checks the earliest gate expiry at decision time. Keep producer and site clocks synchronized. The `cfzt_failover_configuration_match` and `cfzt_failover_eligible` gauges use 1 for true, 0 for false and −1 for unknown.
