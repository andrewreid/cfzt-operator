# Operations

## Configure a tunnel

| Field | Effect |
| --- | --- |
| `spec.tunnelName` | Sets the immutable base name for the remote tunnel. The operator adds a suffix derived from the resource UID. |
| `spec.credentialsSecretRef.name` | Selects the site credentials Secret in the connector namespace, such as `cloudflare-credentials`. Override its key names with `spec.credentialsSecretRef.keys`. |
| `spec.cloudflared.namespace` | Defaults to `cfzt-system`. Create the namespace and credentials Secret before applying the tunnel. It holds the DaemonSet and generated token Secret. |
| `spec.cloudflared.image` | Overrides the pinned connector image. The CRD rejects `:latest` tags. An operator upgrade rolls DaemonSets that use a changed default image. |
| `spec.cloudflared.resources`, `nodeSelector`, `tolerations`, `affinity` | Set resources and placement for the connector DaemonSet. |
| `spec.cloudflared.hostNetwork` | Uses the node network and `ClusterFirstWithHostNet` DNS. If you enable [health checks](health-checks.md), reserve TCP 2001 on every selected node. |
| `spec.dns.manage` | Defaults to `true`. Set it to `false` to manage DNS outside cfzt. The operator can remove its owned CNAMEs when changing to external mode. Failover requires managed DNS. |

Plan downtime before moving a connector to another namespace. Stage the credentials in the destination and inventory the old DaemonSet, token Secret and generated probe or CA resources. After changing the namespace, remove the old DaemonSet if it blocks CA rollout. Verify the new connector and remove any obsolete resources after checking their owner UIDs.

Exclude managed hostnames from ExternalDNS. If you manage DNS externally, [verify Access](access.md#first-publication-and-recovery) before pointing a protected hostname at a live tunnel.

The chart's manager role has cluster-wide access to Secrets and DaemonSets. Treat writes to cfzt resources as privileged. An Exposure author can direct traffic to origins reachable by a shared connector. A tunnel author controls the connector image, namespace and credential reference. Restrict cfzt write access to trusted identities and control who can create workloads or read Secrets in the connector namespace. Apply admission restrictions on hostnames, origin destinations, tunnel and policy references before delegating Exposure writes to untrusted users. [Manager ClusterRole](../charts/cfzt-operator/templates/clusterrole.yaml)

## Register a private route

Save the example as `homelab-lan.yaml` and run `kubectl apply -f homelab-lan.yaml`. Choose a network the `homelab` connectors can reach. Routes are cluster-scoped and accept one IPv4 or IPv6 CIDR.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareTunnelRoute
metadata:
  name: homelab-lan
spec:
  tunnelRef:
    name: homelab
  network: 192.168.50.0/24
  comment: Homelab LAN
```

Omit `spec.virtualNetworkId` to use the account's default virtual network. Set it to a VNet UUID to select another one. The tunnel reference is immutable. Delete and recreate the route to clear an explicit VNet. `kubectl describe cftr homelab-lan` shows the route ID, observed VNet and readiness. `ForeignRoute` signals a conflicting route for that CIDR and VNet.

Ready confirms Cloudflare registration. Configure WARP, split tunnels, private DNS and Gateway policies separately, then test from an enrolled client.

## Diagnose a publication

```sh
kubectl get cft,cftr,cfap,cfep
kubectl get cfe,cfr -A
kubectl describe cft homelab
kubectl -n media describe cfe jellyfin
kubectl -n cfzt-system describe daemonset cloudflared-homelab
kubectl -n cfzt-system logs -l cfzt.reid.ee/tunnel=homelab -c cloudflared --prefix --tail=100
kubectl -n cfzt-system logs -l app.kubernetes.io/instance=cfzt-operator -c manager --prefix --tail=100
```

Start with the reason and message on `Ready`. Compare the condition's `observedGeneration` with `metadata.generation` to see whether it reflects the latest change.

| Symptom | First check |
| --- | --- |
| `CredentialsMissing` | Check the Secret name, namespace and keys. |
| Coordinator error | Verify HTTPS connectivity to the Worker, the site ID and credential, and the site's [permissions](../coordinator/README.md#configure-sites). |
| `WorkloadNotReady` | Check pod scheduling, image pulls, connector logs and outbound connectivity. |
| Missing or stale route | Inspect `status.routes` with `kubectl get cft homelab -o yaml`. Check the source, Gateway attachment, profile and [CA rollout](https-origins.md#recovery). A `pendingIngressDocHash` or `IngressWritePending` means a write still needs confirmation. |
| `AccessPending` | Check the [first publication procedure](access.md#first-publication-and-recovery). The coordinator can temporarily point the CNAME at a disconnected tunnel. |
| Wrong site or unexpected response | Inspect `kubectl -n media get cfe jellyfin -o yaml` for remote IDs, [health](health-checks.md) and [failover](failover.md) status. Compare the active tunnel ID with the actual CNAME target in Cloudflare. Proxied DNS lookups can show edge addresses. Verify the Access challenge and application response separately. |

Watch Events in `kubectl describe` or `kubectl get events -A --sort-by=.lastTimestamp`. `UpdatedTunnelConfig`, `TokenRotated`, `CreatedAccessApp`, `CreatedRoute` and `DeletedRoute` pinpoint recent changes. `HostnameConflict`, `ForeignRoute`, `BlockedByExposures` and `BlockedByRoutes` identify conflicts and deletion dependencies.

## Ownership and drift

| Cloudflare resource | Ownership evidence |
| --- | --- |
| Tunnel or reusable Access policy | Coordinator binding to the site and CR UID. Kubernetes status tracks the remote ID. |
| Access application | `managed-by=cfzt-operator` and chunked `source-uid-<n>=…` tags. |
| DNS CNAME | `managed-by=cfzt-operator source-uid=…` in the comment. |
| Private route | A tunnel bound to the site and a `managed-by=cfzt source-uid=…` comment. Kubernetes status tracks the route ID. |

Access applications and CNAMEs use the Exposure UID, or the group ID for failover. Reconciliation repairs supported drift on owned resources and leaves foreign resources alone. Resolve collisions at the source. Use the [import procedure](../coordinator/MIGRATION.md) for supported handovers and preserve existing CR UIDs.

The operator rechecks stable Exposure DNS, Access and managed identity providers about every 15 minutes, including Exposures with inline authentication settings. It rechecks public paths and conditional Bypass every 30 seconds. Exposures bound to Gateway API resources or a profile still recheck Kubernetes inputs every minute. Changes to relevant inputs and incomplete publication can trigger earlier Cloudflare requests.

The Tunnel controller rechecks the remote tunnel and connector token about every 15 minutes. It can reuse the last confirmed token from the owned Kubernetes Secret between checks. A missing or changed token, changed credentials, or an ingress update can trigger an earlier refresh. The reuse state is local to the running operator and rebuilds after a restart.

Failover uses its own decision deadlines. The primary normally renews halfway through the lease. Pending cutovers and expiring evidence can require earlier checks. The coordinator decides ownership and checks every shared write against the lease generation. [Configure both clusters](failover.md#configure-both-clusters)

The tunnel controller writes the full ingress document. Make changes in Kubernetes. Manual Cloudflare edits can persist through a no-op reconcile and disappear on the next write. Compare live ingress with the accepted routes in tunnel status. A previously accepted rule can survive certain origin errors. A revoked Gateway attachment or invalid profile withdraws the rule. [Recovery rules](https-origins.md#recovery)

## Remove resources safely

1. Keep the operator, coordinator, CRDs and credentials available. Delete referencing Exposures and private routes and wait for their finalizers. Exposure deletion withdraws ingress and cleans up owned DNS and Access. The recorded failover owner can clean up shared DNS and Access after lease expiry while its site, Exposure UID, tunnel and generation still match. [Retire a group](failover.md#retire-a-group)
2. Delete an unused policy after removing its Exposure references. Migrate users before deleting a profile. A missing profile withdraws its consumers' routes and leaves their Exposure objects in place.
3. Delete the tunnel after its dependants clear. The operator waits for the connector workload to stop, deletes the remote tunnel and removes the token Secret. Verify remote cleanup before uninstalling the chart or removing the namespace.

If deletion stalls, inspect conditions, logs and coordinator ownership. Restore credentials or fix the named dependency. Preserve finalizers while cleanup is pending. An interrupted create can leave a remote resource without a recorded status ID. [Ownership and recovery](coordinator.md#ownership-and-recovery)

## Metrics

Set `metrics.enabled: true` in Helm to enable the manager's HTTPS `/metrics` endpoint on port 8443. For secure scraping, grant the manager ServiceAccount `create` on `tokenreviews` and `subjectaccessreviews`. Grant the scraper `get` on `/metrics` and configure its target. `metrics.prometheusRule.enabled` requires Prometheus Operator and a working scrape. [Authentication RBAC](../config/rbac/metrics_auth_role.yaml) · [Reader RBAC](../config/rbac/metrics_reader_role.yaml)

Track reconciliation errors alongside `cfzt_origin_healthy`, `cfzt_failover_role` and `cfzt_failover_lease_renew_total`. For connector metrics, scrape the cloudflared pods on port 2000. [Health checks](health-checks.md#verify-and-troubleshoot) · [Health-aware failover](health-aware-failover.md)

### Coordinator request budget

| Metric | Measures |
| --- | --- |
| `cfzt_coordinator_requests_total` | Operator HTTP request attempts to the coordinator, including errors. |
| `cfzt_coordinator_request_duration_seconds` | Time to send a request and read and decode its response. |
| `cfzt_coordinator_errors_total` | Transport, response decoding and coordinator errors. The `result` label distinguishes expected results such as `not_found` and `access_pending` from `unavailable` and `rate_limited`. |
| `cfzt_coordinator_cache_hits_total`, `cfzt_coordinator_cache_misses_total` | Reconciliation decisions to reuse confirmed state or perform remote work. A miss may require several requests. |

The labels identify the operation, resource `kind`, configured `site_id` and, for request metrics, the `result`. Use `sum by (site_id, operation) (rate(cfzt_coordinator_requests_total[1h]))` to find the sites and operations sending the most requests. A decoded successful response can still fail reconciliation checks. Use controller errors and resource conditions to investigate those failures.

`sum(increase(cfzt_coordinator_requests_total[24h]))` estimates attempts over a rolling 24 hours. `sum(rate(cfzt_coordinator_requests_total[1h])) * 86400` projects daily attempts from the last hour. Both apply counter math before summing so process restarts are handled per series. Prometheus needs two samples from a series to estimate its rate. The first attempt in a new series can be missed, which matters most for rare operations and short-lived processes.

These estimates track operator attempts. Transport failures or rejected requests may never reach the Durable Object, and other callers can use the same account's quota. Compare the estimates with Cloudflare usage and leave headroom for other workloads. The example budget is 100,000 per day, the Workers Free allowance for Durable Object requests. [Cloudflare Durable Objects pricing](https://developers.cloudflare.com/durable-objects/platform/pricing/)

For a shared coordinator, collect metrics from every site in one Prometheus query backend. Scrape each operator process once or enable deduplication in the backend for HA scrapers. If the backend covers several coordinators, attach a label such as `cfzt_coordinator` to each site's metrics and use the same value for every site sharing the coordinator. Evaluate the budget rules once per coordinator against that shared dataset. A Prometheus instance scraping only its local cluster sees only that cluster's contribution.

Enable the optional alerts on the release whose rules are evaluated against the shared data. The projected usage alert fires above 80% of the configured budget for 30 minutes. The rolling usage alert fires above the configured budget. Omit `metricLabels` when the backend contains just one coordinator's metrics.

```yaml
metrics:
  enabled: true
  prometheusRule:
    enabled: true
    coordinatorBudget:
      enabled: true
      dailyRequests: 100000
      metricLabels:
        cfzt_coordinator: production
```

Import the Grafana dashboard and choose the shared Prometheus data source. Set the daily budget to match your alerts. The coordinator filter defaults to `.*` and can select a specific `cfzt_coordinator` label value. [Coordinator request budget dashboard](monitoring/coordinator-budget.dashboard.json)
