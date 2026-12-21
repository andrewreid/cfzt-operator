# CFZT Field Rules

Use these rules when authoring or reviewing manifests.

## CloudflareTunnel

Required:

- `spec.tunnelName`: Cloudflare-side tunnel name. Immutable.
- `spec.credentialsSecretRef.name`: Secret name holding coordinator credentials for this site.

Defaults and options:

- `spec.credentialsSecretRef.keys.accountId` defaults to `accountId`.
- `spec.credentialsSecretRef.keys.coordinatorToken` defaults to `coordinatorToken`.
- `spec.dns.manage` defaults to `true`. Set `false` to create no DNS records for Exposures on this tunnel.
- `spec.cloudflared.namespace` defaults to `cfzt-system`. This is also where the credentials Secret is read and the token Secret and DaemonSet are managed.
- `spec.cloudflared.image` may override the pinned default but must not end in `:latest`.
- `spec.cloudflared.hostNetwork: true` is useful when `cloudflared` must reach LAN origins via node networking.
- `resources`, `nodeSelector`, `tolerations`, and `affinity` are supported for the `cloudflared` DaemonSet.

Do not include a namespace on `CloudflareTunnel`.

## CloudflareExposure

Required:

- `metadata.namespace`: Exposures are namespaced.
- `spec.tunnelRef.name`: referenced `CloudflareTunnel`. Immutable.
- `spec.hostname`: required unless derived from `sourceRef.kind: HTTPRoute`.
- `spec.origin.protocol`, `host`, and `port`: required unless `sourceRef.kind: Service` can derive host and port.

Origin trust and HTTP options

- Explicitly set `spec.origin.protocol` to `https` for TLS, HTTP/2 or TLS handshake options. Use a bare IP or DNS name as the host.
- Prefer the default `tls.verify: true`. Set `tls.serverName` for a certificate naming a different DNS host. Set `http.hostHeader` independently for virtual hosting.
- Reference PEM CA certificates using `tls.caBundleRef.name` in the Exposure namespace. The selected key defaults to `ca.crt`. Do not supply a file path, private key, leaf certificate or CA reference with verification disabled.
- Use `http.http2: true` only for HTTPS. Use whole seconds from 1 to 3600 for `timeouts.connect` and `timeouts.tlsHandshake`.

Application health

- `spec.healthCheck.httpGet` checks the configured origin from each Ready connector. Set a safe absolute path without a hostname, query or fragment. `expectedStatusCodes` defaults to `[200]`. For wildcard exposures set a concrete `origin.http.hostHeader`.
- `interval` defaults to 15s and `timeout` to 5s. Use whole seconds and keep timeout at most the interval. Both thresholds default to three consecutive rounds.
- Checks affect readiness. Automatic and Manual elections remain independent of the results. Keep workloads requiring manual recovery on Manual.

Access:

- `spec.access.enabled` defaults to `false`.
- If `access.enabled: true`, set exactly one of:
  - `spec.access.policyRef.uuid`: existing Cloudflare Access policy UUID.
  - `spec.access.policyRef.name`: managed `CloudflareAccessPolicy.metadata.name`.
- Do not set both `uuid` and `name`. Do not omit both when Access is enabled.

Source refs:

- `sourceRef` is immutable.
- `sourceRef.kind: Service` requires `apiVersion: v1`; it can derive `origin.host` and `origin.port` only for a same-namespace Service with exactly one port. Keep `spec.hostname`; set at least `origin.protocol`.
- `sourceRef.kind: HTTPRoute` requires `apiVersion: gateway.networking.k8s.io/v1`; it can derive hostname from a single route hostname. Keep explicit `origin.protocol`, `origin.host`, and `origin.port`.
- Same-namespace sourceRefs get ownerReferences, so deleting the source can garbage-collect the Exposure and trigger Cloudflare cleanup.

Immutable fields:

- `spec.tunnelRef.name`
- `spec.sourceRef`
- `spec.hostname`, except when it was initially omitted and derived from an HTTPRoute sourceRef
- Failover membership, including whether `spec.failover` exists and its `group`

Failover:

- `spec.failover` opts the Exposure into active-passive multi-cluster DR. Omit it for normal single-cluster Exposures.
- `spec.failover.group`: required when the block is present. RFC 1123 label, 3–63 chars. The cross-cluster identity of one logical exposure; apply the same group in every participating cluster. Do not derive it from the hostname.
- `spec.failover.leaseSeconds` sets the coordinator lease duration. The primary renews after half the interval. The default is 60 seconds, with a range of 30 to 600.
- `spec.failover.promotionPolicy` defaults to `Automatic`. Choose `Manual` to require an explicit promotion even for the first primary.
- `HealthAware` requires `spec.healthCheck` and always enforces matching configuration. For observation only, add `failover.health` under Manual or Automatic with the same probe. `healthyFor` and `unhealthyFor` default to 30s and 60s. Only HealthAware supports `priority` (0–1000), `failback.policy: Manual`, `cooldown` (10m by default) and `maintenance` (blocks acquisition). All hold and cooldown fields accept 1s through 24h in whole seconds.
- `spec.failover.configurationPolicy` defaults to `Observe`. Choose `RequireMatch` only with a compatible coordinator and a planned bootstrap or live primary migration. Check `status.promotion`. A protected group stays protected through lease expiry and release.
- `spec.failover.readinessGates` supports up to eight allowlisted same-namespace conditions. Supply `apiVersion`, `kind`, `name`, `condition` and optionally `status` ("True" or "False"), `maxAge` (default 5m), and `maxDataAge`. Require a trusted source with an explicit probe or heartbeat timestamp and, for data age, `lastVerifiedTime`. Every gate must pass even for force promotion.
- Status: `status.failover` reports `role` (`Primary`/`Standby`/`Unknown`), `siteId`, `leaseOwner`, `leaseExpiresAt`, and `lastForcePromoteToken`. The `Role` print column shows the role.
- The referenced tunnel needs `dns.manage: true` and the group must be unique within the cluster. Register each cluster's Helm `site.id` with the same coordinator and give it access to the group and hostname.
- To promote a site, set `cfzt.reid.ee/force-promote` to a fresh token such as a timestamp. The coordinator must authorize the site to force-promote and accepts each token once per site and group.

## CloudflareAccessPolicy

Required:

- `spec.credentialsSecretRef.name`
- `spec.credentialsSecretRef.namespace`
- `spec.decision`: one of `allow`, `deny`, `bypass`, `non_identity`.
- `spec.rules`: at least one item across `include`, `exclude`, or `require`.

Defaults and options:

- `spec.credentialsSecretRef.keys.accountId` defaults to `accountId`.
- `spec.credentialsSecretRef.keys.coordinatorToken` defaults to `coordinatorToken`. Give the corresponding site `policyAdmin` in the coordinator to manage Access policies.
- `spec.policyName` is optional and immutable. If omitted, the base name defaults to `metadata.name`.
- Cloudflare-side policy name is always `<base>-cfzt`.
- `spec.sessionDuration` uses values like `30m`, `24h`, `7d`, or `1mo`.
- `spec.purposeJustification.required` defaults to `false`; `prompt` is optional.

Rule groups:

- `include`: any-of match.
- `exclude`: none-of match.
- `require`: all-of match.

Each rule item must set exactly one discriminator:

- `email`
- `emailDomain`
- `ip`
- `everyone: true`
- `serviceToken`
- `geoCountryCode`

Do not include a namespace on `CloudflareAccessPolicy`; only its credentials reference carries a namespace.

## CloudflareTunnelRoute

Required:

- `spec.tunnelRef.name`: referenced `CloudflareTunnel`. Immutable.
- `spec.network`: exactly one IPv4 or IPv6 CIDR.

Defaults and options:

- Omit `spec.virtualNetworkId` to let Cloudflare use the account default VNet. The operator omits Cloudflare's `virtual_network_id` in this case.
- Set `spec.virtualNetworkId` only when intentionally targeting a specific Cloudflare VNet UUID.
- Once a non-empty VNet is set, clearing it is invalid. Delete and recreate the route to return to the account default VNet.
- `spec.comment` is optional user text appended after the ownership tag and is limited to 34 characters.

Do not include a namespace on `CloudflareTunnelRoute`.
