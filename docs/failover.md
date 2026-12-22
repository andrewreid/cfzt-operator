# Failover

Publish one hostname from two clusters in the same Cloudflare account. Each site keeps its tunnel and connectors running. The coordinator gives one site a lease to manage the group's DNS CNAME and Access applications. The other site keeps its local ingress ready. Existing traffic can continue through Cloudflare Tunnel during a coordinator outage, while management changes and promotions wait. [Coordinator contract](coordinator.md)

## Choose a promotion policy

| Policy | When a site can take over |
| --- | --- |
| `Automatic` (default) | When the lease is absent or expires, subject to configured [promotion gates](promotion-evidence.md). Use it for a standby that can immediately serve. |
| `Manual` | With a new authorized [force token](#force-a-promotion), including for the first primary. Use it when an operator must recover the application first. |
| [`HealthAware`](health-aware-failover.md) | After lease expiry, with sustained origin and connector health and matching configuration. Supports [planned switchover](switchover.md). |

For stateful applications, plan replica promotion, consistency checks and writer fencing before moving traffic. Existing connections can survive a routing change. A recovered higher-priority site waits on standby while its peer holds a healthy lease.

## Configure both clusters

1. [Register a second site](../coordinator/README.md#configure-sites) on the same coordinator. Give the operators distinct site IDs, such as `home` and `backup`. In `SITES_JSON`, authorize both for `jellyfin.example.com` and group `media-dr`. See the [group settings](../coordinator/README.md#failover-group-access) for explicit lists and wildcard access.
2. Set up one tunnel per cluster with `spec.dns.manage: true` (the default). Use `homelab` at home and the backup tunnel's local resource name on the other cluster. [Create and verify the tunnel](install.md#create-and-verify-the-tunnel)
3. Match the hostname, group, lease duration, promotion policy and Access configuration. Use one Exposure per group per cluster. Membership is fixed at creation. To convert a standalone Exposure, schedule a cutover and let its deletion finish before creating the grouped Exposure. [Configure Access](access.md)

Add this block under `spec` in your Access-protected `jellyfin.yaml` manifest. Use the same policy UUID at both sites. [Jellyfin manifest](publish.md#create-the-exposure)

```yaml
failover:
  group: media-dr
  promotionPolicy: Automatic
  leaseSeconds: 60
```

Create `jellyfin-backup.yaml` with the backup site's tunnel reference and local origin. The commands use kubeconfig contexts named `home` and `backup`. Start at home and wait for publication before creating the backup Exposure.

```sh
kubectl --context home apply -f jellyfin.yaml
kubectl --context home -n media wait cfe/jellyfin --for=condition=Ready --timeout=5m
kubectl --context backup apply -f jellyfin-backup.yaml
kubectl --context home -n media get cfe jellyfin
kubectl --context backup -n media get cfe jellyfin -o json \
  | jq '.status | {failover, promotion, conditions}'
```

Expect `Primary` on home and `Standby` on backup, with `leaseOwner: home`. The lease defaults to 60 seconds and accepts 30–600 seconds. The primary normally renews halfway through the lease. After a transfer, verify the CNAME in Cloudflare and check an application response that identifies the new site. The role in status can lag, and a generic Access redirect gives no backend evidence.

If the Exposure reports `FailoverGroupConflict`, check for another Exposure with the same group in any namespace of that cluster. For `LeaseConflict`, check which group reserved the hostname and whether the site's Exposure and tunnel still match its lease binding.

## Force a promotion

Grant `"force": true` to the destination's site entry for the group. A waiting Manual group can keep its old routing. Look for `AwaitingPromotion` in status, the `AwaitingManualPromotion` Event or `cfzt_failover_promotion_pending=1`.

Once the application is ready and writers are fenced, trigger a transfer from the destination cluster with a new token.

```sh
kubectl --context backup -n media annotate cfe jellyfin \
  cfzt.reid.ee/force-promote="$(date +%s)" --overwrite
```

Force can bypass expiry, election and cooldown. Readiness gates, strict comparison and HealthAware health and maintenance checks still apply. Check for `ForcePromoted` and `status.failover.lastForcePromoteToken`, then verify public routing. A blocked token can take effect later when evidence improves. To stop retries, remove the annotation promptly. A request already in flight can still succeed.

```sh
kubectl --context backup -n media annotate cfe jellyfin cfzt.reid.ee/force-promote-
```

## Retire a group

The shared CNAME and Access applications carry the group ID as their ownership marker. When deleting an Exposure, the operator checks current ownership before removing these records. Deleting standbys and displaced primaries leaves the shared records for the owner. Deleting the owner can remove public routing, so use a planned drill or controlled failure to test failover.

To move the hostname to a standalone Exposure or another group, remove the standby Exposures first, then delete the last owner. Let the finalizers complete and verify that the group's managed DNS and Access resources are gone. A released or expired lease still reserves the hostname for its group.

Use a site with `"groupAdmin": true` and access to the group and suffix. Send `POST /v1/execute` to the coordinator over HTTPS with that site's bearer token and `Content-Type: application/json`. Replace `AccountID`, `SiteID`, hostname and group with your own values. The site ID must match the token. Here `UID` is an operation label.

```json
{
  "AccountID": "<account-id>",
  "SiteID": "home",
  "Op": "Groups.Unreserve",
  "Scope": {
    "Kind": "Exposure",
    "UID": "group-retirement",
    "Hostname": "jellyfin.example.com",
    "Group": "media-dr"
  },
  "Input": { "CheckDNS": true, "CheckAccess": true }
}
```

The coordinator checks that the lease was released or expired and verifies cleanup. Include DNS and Access checks for any resources created before migration. Omit a check only for an unused feature if the Worker API token lacks permission to read it. The Worker always checks resource families it recorded. Once unreserved, the hostname can serve a standalone Exposure or a group with a new ID.
