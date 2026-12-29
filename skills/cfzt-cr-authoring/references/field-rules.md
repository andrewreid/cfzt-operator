# CFZT field rules

Use these rules when authoring or reviewing manifests.

## CloudflareTunnel

Required fields

- Set the immutable Cloudflare tunnel name in `spec.tunnelName`.
- Set `spec.credentialsSecretRef.name` to the Secret holding the site's coordinator credentials.

Defaults and options

- `spec.credentialsSecretRef.keys.accountId` defaults to `accountId`.
- `spec.credentialsSecretRef.keys.coordinatorToken` defaults to `coordinatorToken`.
- `spec.dns.manage` defaults to `true`. Set `false` when you manage DNS separately. Confirm Access enforcement before making the tunnel reachable through externally managed DNS.
- `spec.cloudflared.namespace` defaults to `cfzt-system`. This is also where the credentials Secret is read and the token Secret and DaemonSet are managed.
- To override the pinned `spec.cloudflared.image`, use a version tag or digest.
- `spec.cloudflared.hostNetwork: true` is useful when `cloudflared` must reach LAN origins via node networking.
- `resources`, `nodeSelector`, `tolerations`, and `affinity` are supported for the `cloudflared` DaemonSet.

`CloudflareTunnel` is cluster-scoped.

## CloudflareExposure

Required fields

- Set `metadata.namespace` and `spec.tunnelRef.name`.
- Set `spec.hostname` unless Access is disabled and an eligible Gateway API source can derive a single hostname. Native Gateway API routing and path routes require a concrete hostname. Other origin types accept one leading wildcard label with at least two labels after it.
- Set `spec.origin.protocol`, `host`, and `port` for an explicit origin. A Service or native Gateway API source can supply the destination.

Native path routing (v0.6)

- Use one Exposure per hostname. Choose `spec.routes` at creation. Omit `sourceRef`. Supply one to eight routes with unique names (`default` is reserved), explicit `origin` and one of `match.pathPrefix` or `match.exactPath`. The optional `spec.origin` handles unmatched requests. Without it the tunnel returns 404.
- Select unique absolute paths up to 128 characters. Segments allow ASCII letters, digits, dots, underscores, tildes and hyphens. Reject empty segments and dot segments. Use `exactPath: /` for the root. The longest matching literal wins. A prefix covers itself and descendants. Prefixes remain on the forwarded request.
- For Access, require managed DNS, `spec.access.enabled: true` and one to three distinct, ordered bindings in `spec.access.policies`. Omit `applications`. A prefix override can set `spec.routes[].access.policies`, `spec.routes[].access.authentication`, or both. With just authentication, the new application inherits the nearest enclosing policies or the hostname policies. Supply explicit protected policies under a public prefix. With just policies, the new application uses the Exposure or profile authentication default. A route without an override inherits its covering application. Exact matches always inherit.
- With components that support conditional Bypass, mark a reusable conditional Bypass policy with `bypass: true` alongside `policyRef` in a routed policy list. Cloudflare enforces the whole application's policies at the edge. Cloudflared skips JWT checks for that application even when it also has an Allow policy. Check other applications and all inherited routes. `access.public: true` on a prefix instead uses the Worker's configured Bypass Everyone policy for unrestricted access. A public override must omit authentication and policies. Both Bypass options are incompatible with `requireAccess: true`. [Conditional Bypass example](../../../docs/path-routing.md#allow-anonymous-access-from-australia) · [Worker settings](../../../coordinator/README.md#configure-access-for-path-routing)
- Set `healthCheck` on the route whose origin serves the check. A top-level check needs a fallback origin. `HealthAware` and `failover.health` require effective checks on each participating path and any explicit fallback. `requiredForFailover` defaults to true on routes. At least one required check must remain. Failover moves the whole hostname.

Origin trust and HTTP options

- Explicitly set `spec.origin.protocol` to `https` for TLS, HTTP/2 or TLS handshake options. Use a bare IP or DNS name as the host.
- Prefer the default `tls.verify: true`. Set `tls.serverName` for a certificate naming a different DNS host. Set `http.hostHeader` independently for virtual hosting.
- With verification enabled, use `tls.caBundleRef.name` to select a ConfigMap containing PEM CA certificates in the Exposure namespace. The selected key defaults to `ca.crt`.
- Use `http.http2: true` only for HTTPS. Use whole seconds from 1 to 3600 for `timeouts.connect` and `timeouts.tlsHandshake`.

Application health

- `spec.healthCheck.httpGet` checks the configured origin from each Ready connector. Set a safe absolute path without a hostname, query or fragment. `expectedStatusCodes` defaults to `[200]`. For wildcard exposures set a concrete `origin.http.hostHeader`.
- `interval` defaults to 15s and `timeout` to 5s. Use whole seconds and keep timeout at most the interval. Both thresholds default to three consecutive rounds.
- Checks affect readiness. Automatic and Manual elections remain independent of the results. Keep workloads requiring manual recovery on Manual.

Access and sources

- `spec.access.enabled` defaults to `false`.
- For single-origin Access, declare an explicit hostname and one to three `spec.access.applications` entries keyed by `name`. Each has one to three ordered `domains` under the Exposure hostname and one to three ordered `policies`. The first domain is the primary domain. A bare hostname and `hostname/*` count as duplicate coverage.
- Each `policies[]` entry uses `policyRef.uuid` for an existing Cloudflare policy or `policyRef.name` for a managed `CloudflareAccessPolicy`. Use exactly one of these fields per binding.
- With v0.7.0 authentication, set `spec.access.authentication` for the hostname's Access applications and `spec.access.applications[].authentication` for single-origin overrides. Replace the entire block at each override. List 1–50 distinct `allowedIdPs` with exactly one case-sensitive display `name` or canonical lowercase `uuid` per item. Use `instantAuth: true` with exactly one provider. Avoid referencing the same provider by both name and UUID. Match the resolved provider IDs and `instantAuth` across failover sites. [Choose identity providers](../../../docs/access.md#choose-identity-providers)
- Use same-namespace sources. A `Service` source with `apiVersion: v1` defaults the protocol to HTTP and the host to the Service DNS name. It fills in `origin.port` for a single-port Service. Use the Service port for an explicit setting.
- A `Gateway`, `HTTPRoute`, or `TLSRoute` source uses `apiVersion: gateway.networking.k8s.io/v1`. Install the applicable Gateway API CRDs before starting the operator. Use `origin.routingMode: Gateway` to select a listener, including for supported `HTTPRoute` rewrite filters. An `HTTPRoute` or `TLSRoute` can use `Backend` to resolve a Service backend directly. This bypasses Gateway routing, filters and authorization. [Gateway prefix rewrite](../../../docs/gateway-api.md#strip-a-path-prefix)
- Native modes require `origin.protocol`. Use HTTPS for TLSRoute. Use `sourceRef.sectionName` to disambiguate the listener. For `Backend`, an explicit destination requires both `origin.host` and `origin.port`. For `Gateway`, any explicit port must match the listener. With mode omitted, an HTTPRoute source can derive the hostname but needs a fully explicit origin and skips attachment checks.
- The operator sets an owner reference on the Exposure, so deleting the source can trigger Exposure cleanup.

Immutable fields

- `spec.tunnelRef.name`
- `spec.sourceRef`
- The choice of routed or single-origin mode, and `spec.access.enabled` on a routed Exposure
- `spec.hostname`, except when it is first derived from an eligible Gateway API source
- Failover membership, including whether `spec.failover` exists and its `group`

Failover

- `spec.failover` opts the Exposure into active-passive multi-cluster DR. Omit it for normal single-cluster Exposures.
- Set `spec.failover.group` to the cross-cluster identity of one logical Exposure. Use the same RFC 1123 label of 3–63 characters in every participating cluster.
- `spec.failover.leaseSeconds` sets the coordinator lease duration. The primary renews after half the interval. The default is 60 seconds, with a range of 30 to 600.
- `spec.failover.promotionPolicy` defaults to `Automatic`. Choose `Manual` to require an explicit promotion even for the first primary.
- `HealthAware` requires an effective health check, inline or from a profile, and always enforces matching configuration. Under Manual or Automatic, use `failover.health` and a health check to observe sustained health without automatic health-based decisions. `healthyFor` and `unhealthyFor` default to 30s and 60s. Only HealthAware supports `priority` (0–1000), `failback.policy: Manual`, `cooldown` (10m by default) and `maintenance` (blocks acquisition). All hold and cooldown fields accept 1s through 24h in whole seconds.
- `spec.failover.configurationPolicy` defaults to `Observe`. Choose `RequireMatch` only with a compatible coordinator and a planned bootstrap or live primary migration. Check `status.promotion`. A protected group stays protected through lease expiry and release.
- `spec.failover.readinessGates` supports up to eight allowlisted same-namespace conditions. Supply `apiVersion`, `kind`, `name`, `condition` and optionally `status` ("True" or "False"), `maxAge` (default 5m), and `maxDataAge`. Require a trusted source with an explicit probe or heartbeat timestamp and, for data age, `lastVerifiedTime`. Every gate must pass even for force promotion.
- Check `status.failover` for the role (`Primary`, `Standby` or `Unknown`), site, lease owner, expiry and last accepted force token.
- The referenced tunnel needs `dns.manage: true` and the group must be unique within the cluster. Register each cluster's Helm `site.id` with the same coordinator and give it access to the group and hostname.
- To promote a site, set `cfzt.reid.ee/force-promote` to a fresh token such as a timestamp. The coordinator must authorize the site to force-promote and accepts each token once per site and group.

## CloudflareExposureProfile

- Omit `metadata.namespace` on the profile and set `spec.profileRef.name` on each Exposure, in any namespace.
- Configure at least one of `origin`, `healthCheck`, `access.authentication`, or `requireAccess: true`.
- `origin.tls` requires verified HTTPS. A profile CA reference fixes the ConfigMap name and key in each consuming Exposure's namespace. `origin.timeouts` supplies per-field defaults, and inline values take precedence.
- A profile supplies the whole `healthCheck` when an origin omits it. An inline check replaces the profile check for that origin.
- `access.authentication` supplies the complete authentication default when an Access-enabled Exposure omits it. An explicit Exposure default replaces the profile block.
- `requireAccess: true` requires a bare-host application and policy bindings. For a routed Exposure, `spec.access.policies` supplies these bindings and every route must stay protected. Named policies must be Ready for their current generation.

## CloudflareAccessPolicy

Required fields

- `spec.credentialsSecretRef.name`
- `spec.credentialsSecretRef.namespace`
- Set `spec.decision` to `allow`, `deny`, `bypass`, or `non_identity`.
- Set at least one item across `spec.rules.include`, `exclude` or `require`.

Defaults and options

- `spec.credentialsSecretRef.keys.accountId` defaults to `accountId`.
- `spec.credentialsSecretRef.keys.coordinatorToken` defaults to `coordinatorToken`. Give the corresponding site `policyAdmin` in the coordinator to manage Access policies.
- `spec.policyName` is optional and immutable. If omitted, the base name defaults to `metadata.name`.
- Cloudflare-side policy name is always `<base>-cfzt`.
- `spec.sessionDuration` uses values like `30m`, `24h`, `7d`, or `1mo`.
- `spec.purposeJustification.required` defaults to `false`. The `prompt` is optional.

Rule groups

- `include` matches when any item matches.
- `exclude` requires that none of its items match.
- `require` requires all items to match.

Set exactly one of these selectors in each rule item.

- `email`
- `emailDomain`
- `ip`
- `everyone: true`
- `serviceToken`
- `geoCountryCode`
- `loginMethod` matches an existing identity provider by exact display `name` or canonical lowercase `uuid`.
- `authenticationMethod` matches an AMR value supplied by a provider that supports it in Cloudflare Access. Use 1–128 characters, with an ASCII letter or digit first, followed by letters, digits, `.`, `_`, `:`, or `-`.

Use `loginMethod` and `authenticationMethod` only with `allow` or `deny`. Both name and UUID references require **Access: Identity Providers: Read** on the Worker's Cloudflare token. [Identity selectors example](../../../docs/access.md#require-a-particular-provider-or-sign-in-method)

`CloudflareAccessPolicy` is cluster-scoped. Set the credentials namespace in `spec.credentialsSecretRef`.

For a managed policy used as conditional Bypass, set `decision: bypass`, use `geoCountryCode`, `ip` or `everyone: true`, and include at least one rule. An Everyone Include needs an Exclude rule or a restrictive Require rule. Keep purpose justification disabled. [Conditional Bypass selectors and limits](../../../docs/path-routing.md#allow-anonymous-access-from-australia)

## CloudflareTunnelRoute

Required fields

- Set the immutable `spec.tunnelRef.name` to the referenced `CloudflareTunnel`.
- Set `spec.network` to one IPv4 or IPv6 CIDR.

Defaults and options

- Omit `spec.virtualNetworkId` to let Cloudflare use the account default VNet. The operator omits Cloudflare's `virtual_network_id` in this case.
- Set `spec.virtualNetworkId` only when intentionally targeting a specific Cloudflare VNet UUID.
- Once a non-empty VNet is set, clearing it is invalid. Delete and recreate the route to return to the account default VNet.
- `spec.comment` is optional user text appended after the ownership tag and is limited to 34 characters.

`CloudflareTunnelRoute` is cluster-scoped.

## CloudflareFailoverRequest

- Create the request on the currently serving HealthAware primary, in the namespace of `spec.exposureRef.name`. The Exposure needs a concrete hostname and managed DNS.
- Set `spec.operation: Switchover` and `spec.targetSite` to a distinct, eligible site. The source site needs coordinator `switchover` permission and public site identity verification configured.
- `spec.timeout` defaults to `5m`. Use a whole-second duration from `30s` to `1h`. The request spec is immutable. Check `status.phase` for `Succeeded` before taking the source offline.
