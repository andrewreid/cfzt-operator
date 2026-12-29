# cfzt-operator guides

For your first deployment, [install the operator and create a tunnel](install.md), then [publish a Service behind Cloudflare Access](publish.md).

## Run a cluster

| Task | Guide |
| --- | --- |
| Register sites, issue credentials or allow new groups through GitOps | [Coordinator setup](../coordinator/README.md) |
| Update the Worker, CRDs and Helm release | [Upgrades](install.md#upgrade) |
| Move from DNS TXT leases and import existing resources | [Migration](../coordinator/MIGRATION.md) |
| Check status, investigate a failure, add private routes or remove resources | [Operations](operations.md) |

## Publish an application

| Task | Guide |
| --- | --- |
| Choose a Service or external origin and configure DNS | [Publish a hostname](publish.md) |
| Send paths on one hostname to different origins with separate Access policies | [Path routing](path-routing.md) |
| Bind Access policies and choose identity providers for hostnames and paths | [Cloudflare Access](access.md) |
| Reuse defaults and enforce Access or verified TLS | [Exposure profiles](exposure-profiles.md) |
| Set the origin certificate name, private CA or HTTP Host header | [HTTPS origins](https-origins.md) |
| Select a Gateway listener or connect directly to a route backend | [Gateway API](gateway-api.md) |
| Probe an origin from the connectors and interpret the results | [Health checks](health-checks.md) |

## Run a second site

Start with [active-passive failover](failover.md) to create a group and choose a promotion policy. For automatic promotion based on application health, [configure health-aware failover](health-aware-failover.md). Use [readiness gates and configuration checks](promotion-evidence.md) to control which sites can take traffic. For planned maintenance, [switch sites and verify the destination](switchover.md).

## Resource reference

All resources use `cfzt.reid.ee/v1alpha1`. Follow a resource link for its schema, or use `kubectl explain cloudflareexposure.spec` to inspect the version installed on your cluster.

| Kind | Short name | Scope | Purpose |
| --- | --- | --- | --- |
| [CloudflareTunnel](../charts/cfzt-operator/crds/cloudflaretunnel.yaml) | `cft` | Cluster | Run connectors and manage tunnel ingress. |
| [CloudflareExposure](../charts/cfzt-operator/crds/cloudflareexposure.yaml) | `cfe` | Namespace | Publish one hostname through a tunnel. |
| [CloudflareAccessPolicy](../charts/cfzt-operator/crds/cloudflareaccesspolicy.yaml) | `cfap` | Cluster | Manage a reusable account policy. |
| [CloudflareExposureProfile](../charts/cfzt-operator/crds/cloudflareexposureprofile.yaml) | `cfep` | Namespace | Share settings across Exposures. |
| [CloudflareTunnelRoute](../charts/cfzt-operator/crds/cloudflaretunnelroute.yaml) | `cftr` | Cluster | Route a private IP range through a tunnel. |
| [CloudflareFailoverRequest](../charts/cfzt-operator/crds/cloudflarefailoverrequest.yaml) | `cfr` | Namespace | Request a planned switchover. |

## Develop the operator

Read the [architecture](architecture.md) for controller responsibilities, the [coordinator contract](coordinator.md) for Cloudflare writes and failure handling, and the [testing guide](testing.md) for local checks, live tests and releases.
