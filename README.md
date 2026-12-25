# cfzt-operator

Publish Kubernetes Services through Cloudflare Tunnel. Keep the hostname, origin, DNS record and Cloudflare Access rules in Git alongside the workload.

[Install the operator](docs/install.md) · [Publish a Service](docs/publish.md) · [All guides](docs/README.md) · [Releases](https://github.com/andrewreid/cfzt-operator/releases)

## How it works

A cluster administrator creates a `CloudflareTunnel`. The operator starts `cloudflared` connectors in the cluster. One tunnel can carry traffic for many applications.

An application owner creates a `CloudflareExposure` in the workload's namespace. For example, the [first Service guide](docs/publish.md) connects `jellyfin.example.com` to the `jellyfin` Service on port `8096` and requires a Cloudflare Access login. The connectors can also reach [Gateway listeners](docs/gateway-api.md) and [HTTPS origins](docs/https-origins.md) outside Kubernetes.

A [coordinator Worker](coordinator/README.md) holds the Cloudflare management token and applies changes on behalf of authorized clusters. Requests to your application go from Cloudflare through the tunnel to the origin. The Worker stays out of that traffic path.

## Get started

You need Kubernetes 1.27 or later, Helm 3 and a Cloudflare account with Workers and Durable Objects. Even a single cluster uses the coordinator.

1. [Install the coordinator and operator](docs/install.md). Deploy one Worker per account, register a site for each cluster and verify the first tunnel.
2. [Publish a Service](docs/publish.md). Check the DNS target, test the login challenge and sign in to reach the application. **Access is off by default.** The example explicitly enables it.

Already running an older release? Follow the [upgrade steps](docs/install.md#upgrade). If your clusters still coordinate through DNS TXT records, start with the [migration guide](coordinator/MIGRATION.md).

## Next steps

- [Route paths to different backends](docs/path-routing.md), [protect individual paths](docs/access.md) or [share security settings](docs/exposure-profiles.md).
- [Check origin health](docs/health-checks.md) and [troubleshoot a hostname](docs/operations.md).
- [Set up active-passive failover](docs/failover.md) or [switch sites for maintenance](docs/switchover.md).

For contributors, see the [architecture](docs/architecture.md) and [testing guide](docs/testing.md).

[Apache License 2.0](LICENSE)
