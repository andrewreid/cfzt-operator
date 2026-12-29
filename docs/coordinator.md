# Coordinator contract v1

The Worker authenticates sites for one Cloudflare account and routes all operations to the account's SQLite Durable Object. The object serializes authorization, lease decisions and upstream management calls. It persists bindings, hostname claims, failover state and replay records. Connector traffic runs independently. [Deployment and site configuration](../coordinator/README.md)

## Protocol

Send HTTPS `POST /v1/execute` with a site bearer token and `application/json`. The body limit is 1 MiB. The envelope uses Go field names, including abbreviations.

```json
{"AccountID":"acct","SiteID":"home","Op":"Tunnels.Get","Scope":{"Kind":"Tunnel","UID":"k8s-uid"},"ID":"tunnel-id"}
```

- The authenticated account and site must match `AccountID` and `SiteID`. Every operation requires `Scope.Kind` and `Scope.UID`. The allowed kinds are `Tunnel`, `TunnelRoute`, `AccessPolicy` and `Exposure`. Exposure calls carry `Scope.Hostname` and include the site-bound `Scope.TunnelID` as needed. Failover calls also carry `Scope.Group` and use an integer `Scope.Generation` for lease-authorized writes and release.
- The operation allowlist fixes the dispatch and scope kind. Operation-specific fields include `ID`, `Input`, `Name`, `ZoneID`, `Type` and `Hostname`. The Worker constructs upstream requests and restricts resource reads and writes to authorized scope.
- HTTP 200 returns `{"Result":...}`, with `null` for a void result. Errors return a non-2xx status and `{"Code":"Conflict"}` or another typed code defined by the Worker. Responses use `Cache-Control: no-store`. The Go client rejects redirects. Treat connector token responses as secrets. [Go operation types](../internal/cloudflare/coordinator.go) · [Allowed operations](../coordinator/src/core.js) · [Error codes](../coordinator/src/fault.js)

## Ownership and recovery

Cloudflare mutations and Durable Object writes can fail independently. Reconcile a lost response against recorded intent and live state. `Tunnels.CleanupPending`, `TunnelRoutes.CleanupPending` and `AccessPolicies.CleanupPending` use the original site and resource scope without an ID. They recover creations when status lacks an ID. The operator retains the finalizer when the coordinator cannot prove the outcome. For a persistent `PolicyCleanupPending`, check access and ask the coordinator administrator to investigate the site, resource UID and any staged `cfzt-pending-` policy. [Import and incomplete operations](../coordinator/MIGRATION.md)

Account-wide hostname reservations apply to standalone Exposures and failover groups. Explicitly configured group IDs reserve matching standalone UIDs. Wildcard group access reserves an ID when the coordinator first records the group. That protection survives later permission changes and unreservation. An existing exact standalone claim at a different hostname can continue unless the ID is explicitly configured. An already retired standalone scope can replay `Inspect` or `Release` even after a wildcard group reserves its UID. [Group access](../coordinator/README.md#failover-group-access)

## Remote ingress documents

All configuration writes require the bound Tunnel scope and a complete ordered `Input.Ingress` with authorized hostnames and a final unnamed `http_status:404` rule. `Configurations.Update` accepts plain ingress. `Configurations.UpdateV2` adds `OriginRequest` settings and validates HTTP and TLS compatibility. CA paths use `/etc/cfzt/ca/<64 lowercase hex digits>.pem`. Timeouts use integer seconds.

`Configurations.UpdateV3` adds `Path` and `AccessAppID`. A routed hostname occupies a contiguous block of up to eight compiled exact or prefix path rules in specificity order, then one hostname fallback. A named `http_status:503` keeps blocked requests from reaching a broader wildcard. An `AccessAppID` requires a verification record for its tunnel, hostname and path. The Worker uses that record to set the JWT team and audience in `originRequest.access`, or to omit JWT enforcement when `AccessBypass` is set and a conditional Bypass record covers the rule. Separate protected descendant applications keep their own JWT requirement. Deploy a compatible Worker before upgrading operators that send V3. [Path routing](path-routing.md) · [Configuration validation](../coordinator/src/configurations.js) · [JWT configuration](../coordinator/src/route-access.js)

## Protected DNS publication

`DNSRecords.CreateProtected` and `DNSRecords.UpdateProtected` take `Input.AccessAppIDs` with the complete desired Access app set. The Worker checks the scoped hostname, live app ownership and policy bindings. A new proxied CNAME initially points to `00000000-0000-0000-0000-000000000000.cfargotunnel.com`. The Worker returns HTTP 409 with `AccessPending` until it can change that same owned record to the workload tunnel. It checks both DNS list and detail reads and waits at least 30 seconds after the placeholder's `created_on` and every app's `updated_at`. Normal owned DNS cleanup can remove the placeholder.

For managed authentication, `DNSRecords.CreateAuthenticated` and `DNSRecords.UpdateAuthenticated` also check the expected provider IDs and direct redirect settings against live applications. The Worker resolves references with the read-only `IdentityProviders.Resolve` operation in Exposure or AccessPolicy scope. [Choose identity providers](access.md#choose-identity-providers)

Concrete targets with an Allow policy and neither Bypass nor Service Auth require an anonymous HTTPS GET. For these probes the Worker requires an active, unpaused full zone and checks delegations. It follows no redirects and expects HTTP 302 to the Cloudflare Access login URL for the hostname with the relevant app audience in `kid`. Verification has a six-second budget. A bare-host app usually uses `/`. When a separate app covers that exact path, the bare-host check uses a random path on the same hostname. Wildcard hosts or paths and apps without a browser login challenge rely on owned readback and the settle period. A failed required probe keeps DNS staged. This DNS gate covers first publication through managed DNS and observes enforcement from the Worker. [Worker publication checks](../coordinator/src/public.js)

## Protected path publication

Routed Exposures with Access use the staged CNAME for first publication and hostname-wide 503 ingress until verification. On binding or route match changes the operator confirms blocked ingress before changing the applications. The published CNAME can stay in place while ingress is blocked.

`AccessApplications.Verify` accepts `Input.Applications`, the complete desired set of application IDs, domains and ordered bindings. It checks the owned CNAME points to the scoped tunnel in an active, unpaused full zone, verifies the live applications and their propagation floor, and probes browser login targets at each prefix and a descendant. For `Public: true`, it verifies the configured Bypass Everyone policy. For `BypassPolicyUUIDs`, it reads every reusable policy on the application and verifies that the marked policies have supported conditional Bypass rules and the other bindings have a different decision. These applications use policy and application readback and the settle period for verification. The Worker records their verified path coverage for the tunnel. For protected applications it records the audience and Access team. Verification for a failover publication is subject to the current group generation. [Worker Access settings](../coordinator/README.md#configure-access-for-path-routing)

`AccessApplications.VerifyAuthentication` adds expected provider IDs and direct redirect settings for the applications the operator manages. With `Input.RecheckBypass: true`, the Worker compares current application bindings, decisions and conditional Bypass rules with the verified record during reconciliation. A detected conflict returns the hostname to blocked ingress for verification. Changes made directly in Cloudflare can affect edge enforcement between rechecks. [Conditional Bypass](path-routing.md#allow-anonymous-access-from-australia)

## Lease and promotion operations

`Failover.Decide` takes `Policy`, `LeaseSeconds` and `ForceToken`. Lease duration defaults to 60 seconds and accepts 30 through 600 seconds. Automatic can acquire after expiry or when there is no owner. Manual requires an authorized, fresh force token for acquisition. Tokens are deduplicated per group and site. The result reports `Owner`, `TunnelID`, `Generation`, `RenewedAt` and `ExpiresAt` in Unix seconds, `Action`, `RetryAfterSeconds`, `DNSClaimed` and `AccessClaimed`. The coordinator's clock controls expiry and half-lease renewal.

`Failover.Inspect` returns `Hold` to the exact last owner, even after expiry, for cleanup under that generation. The coordinator checks authority again on writes. A cleanup scope uses `Scope.Cleanup=true` for deletion. `Failover.Release` verifies recorded public resources and any additional `CheckDNS` and `CheckAccess` hints, then preserves the generation and records release. Group release keeps the hostname reserved. `Groups.Unreserve` requires group administration and verifies public cleanup before retiring the reservation. [Retire a group](failover.md#retire-a-group)

`Failover.DecideV2` adds `ConfigurationFingerprint`, `RequireMatch`, `BlockAcquisition` and the optional `EvidenceExpiresAtMillis`. A fingerprint is empty while unresolved or uses `v1:` with 64 lowercase hex digits. An elapsed deadline or a denied local gate blocks acquisition and leaves any force token available for retry. Renewal by a live owner can continue. Responses report the comparison without exposing peer digests or gate details.

The Durable Object tracks both proposed and confirmed fingerprints. Replacing an existing proposal increments the generation. After successful ingress, Access and DNS publication, the operator checks its inputs and sends `Failover.Confirm` with `Input.ConfigurationFingerprint` and the current generation. Confirmation requires the exact live binding and is replay-safe. A reverted proposal still requires confirmation after a partial publication. Protected group changes carry `Scope.ConfigurationFingerprint`. Strict matching survives expiry and release, and legacy Decide cannot acquire a protected group. [Promotion evidence](promotion-evidence.md)

## Health-aware decisions

`Failover.DecideV3` requires `Policy=HealthAware`, `RequireMatch=true`, and adds `HealthState`, `HealthExpiresAtMillis`, `Priority`, `CooldownSeconds` and `Maintenance`. It reports `HealthDecision`, applicable `CooldownUntil` in Unix seconds and `CutoverPending`. The coordinator trusts the authenticated operator's assessment, checks freshness after queueing, and rejects earlier decision versions for activated HealthAware groups.

Unknown health suspends publication. A confirmed owner can renew during this suspension. Sustained unhealthy evidence drains the incumbent through expiry without renewal. Every acquisition requires confirmation, even with a matching fingerprint. Gate deadlines and maintenance continue to constrain eligibility while cutover is pending. Shared writes are subject to the current generation, fingerprint and publication deadline.

After expiry a five-second election collects eligible candidates. Highest priority wins, with the lowest ASCII site ID breaking ties. The winner must return with fresh evidence and the same binding and fingerprint within five seconds after collection closes. A displaced site enters cooldown. Authorized force bypasses waiting, election and cooldown, while preserving health, readiness, accepted ingress and matching checks. [Health-aware failover](health-aware-failover.md)

## Planned transfer

`Failover.Switchover` uses the original primary's Exposure scope, including the exact hostname, group, tunnel, generation and confirmed fingerprint. The source needs the `switchover` capability and both sites need group and hostname access. Input has `Action` (`Start`, `Poll` or `Cancel`), the Kubernetes UID as `RequestID`, `TargetSite` and `DeadlineMillis` up to one hour ahead. A durable receipt binds the request to those parameters. Terminal retries return its result, and Cancel can record a tombstone before Start. The result includes `Phase` and `Reason`, and adds `TargetTunnelID` and `TargetGeneration` on transfer.

Start verifies that the source holds the live confirmed HealthAware lease and serves the public endpoint. A fresh eligible DecideV3 from the named site transfers the lease and records its UID, tunnel and generation in the same storage write. Poll waits for that exact destination to confirm, then checks its owned proxied CNAME in an authoritative full zone and a fresh HTTPS response from its site-identity endpoint. The proof uses a five-second budget including DNS reads and permits Access credentials only for the exact hostname. Expiry, cancellation or a superseded destination can leave the transfer uncertain. Verification failure and cancellation do not reverse ownership. [Public endpoint contract](switchover.md#public-endpoint-contract)

## Operating limits

The account object holds one operation at a time, including outbound I/O. It accepts 64 waiting requests, with eight spaces reserved for Decide, Confirm and Inspect. When both queues have work, at most four priority requests run consecutively. Outbound work uses a 25-second budget from entry to the object, including queue time. A slow request can delay other groups. Allow lease headroom for measured reconcile time and retries.

Each management call uses a Worker request and an object request. Six applications across two sites deciding every 30 seconds produce 34,560 decisions per day, before DNS, Access, connector, policy and retry traffic. Account for upstream subrequests and storage as well. [Workers limits](https://developers.cloudflare.com/workers/platform/limits/) · [Durable Object pricing](https://developers.cloudflare.com/durable-objects/platform/pricing/)

On coordinator loss, operators retry management while accepted routing can continue. Preserve the Durable Object across upgrades to retain ownership and replay history. For recovery, freeze writers, inspect live resources and restore or import ownership before resuming. Keep a single writer authority for the account throughout recovery. The site credential represents a trusted operator. Use scoped sites and Kubernetes permissions, admission and network policy to control who can publish which destinations. [Upgrade the Worker](../coordinator/README.md#upgrade-the-worker) · [Import ownership](../coordinator/MIGRATION.md)
