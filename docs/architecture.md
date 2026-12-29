# Architecture

The operator runs in each Kubernetes cluster. It decides what each tunnel should serve. One coordinator per Cloudflare account authorizes sites, records ownership and sends changes to the Cloudflare API. The connectors keep serving the last published configuration if the operator or coordinator goes offline.

```mermaid
flowchart LR
    subgraph Management
        CR[Custom resources] --> Operator
        Operator --> Worker[Coordinator Worker]
        Worker --> DO[Account Durable Object]
        DO --> API[Cloudflare API]
    end
    subgraph Traffic
        Client --> Edge[Cloudflare edge]
        Edge -->|Tunnel| Connector[cloudflared]
        Connector --> Origin
    end
```

The [resource reference](README.md#resource-reference) lists the six Kubernetes kinds. The decision numbers below correspond to the invariants cited in source comments.

## Who can change what

- **Cluster.** The operator runs one `cloudflared` DaemonSet per Tunnel and maintains its per-tunnel token Secret. A token checksum change triggers a rollout. The connectors fetch the remotely managed ingress configuration from Cloudflare (D1).
- **Site.** Controllers use typed calls in [internal/cloudflare](../internal/cloudflare/) with a site credential (D13). The coordinator checks the site, resource UID and operation. Each site has its own hostname and group permissions. Only the Worker needs the Cloudflare management credential in production.
- **Account.** The SQLite Durable Object serializes management operations for the account. It records resource bindings, hostname claims, lease generations and replay state. Cloudflare API calls and local state changes can succeed independently. After a lost response, the coordinator compares recorded intent with live state before retrying. See [coordinator contract and limits](coordinator.md).

## How an Exposure becomes reachable

1. **Resolve the origin.** The Exposure controller accepts an explicit address, fills in defaults from a Service or resolves a [Gateway API source](gateway-api.md). A source reference also establishes a Kubernetes owner reference. Native Gateway modes resolve the destination at reconciliation time so changes to the listener or backend take effect.
2. **Apply the profile.** The controller looks up the cluster-scoped profile by name and merges its [defaults](exposure-profiles.md) into a copy of the resolved configuration. It resolves any CA ConfigMap in the Exposure's namespace. An explicit timeout wins per field. An inline health check or Access authentication block replaces the corresponding profile block. Both publication and failover comparison use the effective configuration.
3. **Publish ingress.** Changes to Exposures enqueue the Tunnel controller. It stages private CA bundles, waits for the connector rollout and publishes the full set of ingress rules. Both sites in a failover group maintain their own ingress.
4. **Publish Access and DNS.** The Exposure controller manages the Access applications and proxied CNAME for the hostname. Only the primary writes shared resources for a failover group. Access reconciliation checks for conflicting targets before changing applications. For a new managed record with Access, the [publication check](access.md#first-publication-and-recovery) keeps the CNAME pointed at a disconnected tunnel until verification passes.
5. **Report health.** When a check is configured, the health controller collects evidence from an authenticated sidecar in each ready connector pod. It updates status independently of publication. A controller can successfully publish a route while requests to the origin still fail. See [health conditions](health-checks.md#verify-and-troubleshoot).

## How paths share a hostname

A [routed Exposure](path-routing.md) owns the entire hostname. The Tunnel controller compiles its paths into a contiguous group of rules, ordered by specificity, followed by one hostname fallback. The Exposure controller derives Access applications from the same matches. A path can select a different backend, but the CNAME, failover generation and finalizer belong to the Exposure.

## Why a tunnel has one writer

A Cloudflare ingress update replaces the entire document. Only the Tunnel controller constructs that document (D11). Keep leader election enabled (D12). The Tunnel, Exposure, AccessPolicy and TunnelRoute controllers each reconcile one item at a time per manager (D19).

Specific hostnames precede broader wildcards. A final catch-all returns 404. For some origin errors the controller can reuse the last accepted rule for the same Exposure UID and hostname. If a Gateway attachment is revoked or a profile becomes invalid, the controller withdraws the affected rule. A named 503 rule prevents fallback to a broader wildcard. See [origin recovery](https-origins.md#recovery).

Before the remote write, the controller records `status.pendingIngressDocHash`. On success it commits `status.ingressDocHash` and the accepted route snapshots, then clears the pending hash. An interrupted write forces a replay even when the desired state returns to the last accepted hash.

## Ownership and deletion

Before a mutation, the coordinator checks its durable bindings and the [ownership evidence on the live resource](operations.md#ownership-and-drift). A matching name alone is insufficient. Existing tunnels and policies require an [explicit import](../coordinator/MIGRATION.md). The controller leaves foreign resources untouched and reports the conflict in status.

Tunnels, Exposures, policies and routes retain `cfzt.reid.ee/finalizer` until cleanup completes. Tunnels, policies and routes also add `cfzt.reid.ee/coordinator-cleanup` before remote reconciliation. This lets the coordinator recover a creation whose ID never reached status. An already deleted resource counts as clean. Uncertain ownership or incomplete cleanup keeps the finalizer in place.

A Tunnel waits for referencing Exposures and routes, and the coordinator checks for active private routes. A policy waits for referencing Exposures. See [safe deletion](operations.md#remove-resources-safely).

## Failover boundaries

Sites sharing a hostname use the same group ID as the ownership marker for DNS and Access (D26). The coordinator checks the ownership generation on shared writes. After expiry, the last owner can still clean up while its exact binding and generation match. Once another site takes over, the previous owner loses that authority.

[Promotion checks](promotion-evidence.md) can restrict acquisition. [Health-aware failover](health-aware-failover.md) adds sustained health checks, a priority election and configuration matching. [Planned switchover](switchover.md) also verifies the public endpoint. Transferring a lease does not terminate existing sessions or fence application writers.

## Compatibility

The API is `cfzt.reid.ee/v1alpha1` and has no conversion webhook. Preserve resource UIDs and status across migrations. Helm installs CRDs once. [Apply CRD updates explicitly](install.md#upgrade), including in GitOps deployments. Cover changes to ownership, finalizers or publication with [reconciliation tests](testing.md).
