# Route one hostname to several backends

Use one `CloudflareExposure` when requests to a hostname need different origins. Each route selects a path and can override the Access policies for that part of the site. The Exposure owns one DNS record and one failover assignment.

This feature requires the v0.6 API. [Update the Worker first](install.md#upgrade), then apply the matching `CloudflareExposure` and `CloudflareTunnel` CRDs before upgrading the operator. Use a new hostname to test this example.

## Publish two Services

This example assumes a ready `homelab` tunnel with managed DNS. Replace the hostname and Service addresses. Create or choose three [reusable policies](access.md#bind-a-reusable-policy) in the same account. Here `deny-everyone` blocks unmatched requests, `family` allows family members and `administrators` allows admins.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: cloud
  namespace: applications
spec:
  hostname: cloud.example.com
  tunnelRef:
    name: homelab
  access:
    enabled: true
    policies:
      - policyRef:
          name: deny-everyone
  routes:
    - name: test
      match:
        pathPrefix: /test
      origin:
        protocol: http
        host: backend-service.applications.svc.cluster.local
        port: 8080
      access:
        policies:
          - policyRef:
              name: family
    - name: poop
      match:
        pathPrefix: /poop
      origin:
        protocol: http
        host: another-backend-service.applications.svc.cluster.local
        port: 4040
      access:
        policies:
          - policyRef:
              name: administrators
```

| Request | Access policy | Destination after authorization |
| --- | --- | --- |
| `/test`, `/test/`, `/test/item` | Family | `backend-service:8080` |
| `/poop`, `/poop/logs` | Administrators | `another-backend-service:4040` |
| `/`, `/testing`, any other path | Deny everyone | No origin. The tunnel fallback returns 404 if reached. |

The original path goes to the backend. Configure each application to serve its prefix, including redirects and asset links. A Gateway listener can [strip a prefix](gateway-api.md#strip-a-path-prefix) before forwarding to the backend.

## Choose matches and defaults

- Use one to eight uniquely named routes. The name `default` is reserved. Each route needs an explicit origin. [HTTPS settings and CA bundles](https-origins.md) apply independently.
- Set exactly one of `match.pathPrefix` or `match.exactPath`. Prefixes match whole path segments. The longest matching path wins regardless of list order. Each literal can appear only once.
- Write absolute paths up to 128 characters. Use letters, digits, dots, hyphens, underscores and tildes in each segment. Empty segments, dot segments, trailing slashes, query strings, percent escapes and regular expressions are invalid. Use `exactPath: /` for the root alone.
- Add `spec.origin` to serve unmatched paths. Omit it to return 404 at the tunnel. Native routes require a concrete hostname and cannot use `sourceRef`.
- Choose routed or single-origin mode at creation. Switching modes or changing `access.enabled` on a routed Exposure requires replacement. Plan an interruption if reusing the same hostname. [Remove the old Exposure](operations.md#remove-resources-safely) before applying the replacement.

## Control access

Set `spec.access.enabled: true` and use `spec.access.policies` for hostname defaults. Each application accepts one to three distinct reusable policies in list order. The operator derives the application domains from the matches. Use `spec.access.applications` for single-origin Exposures.

A prefix override creates an application for that prefix. Use `spec.routes[].access.policies` to replace the policy list. With v0.7.0, use `spec.routes[].access.authentication` to replace the [Exposure or profile authentication default](access.md#choose-identity-providers) for that application. An override with only `authentication` uses the closest enclosing policy list, or the hostname policies if no prefix overrides them. Under a public prefix, supply protected policies alongside the authentication block. A prefix with just a policy override uses the Exposure or profile default for authentication.

A route without an Access override uses the closest covering application's policies and authentication, or the hostname application if no prefix applies.

Cloudflare Access applies a [path policy](https://developers.cloudflare.com/cloudflare-one/access-controls/policies/app-paths/) to descendants too. An exact route therefore always inherits. For example, an exact route for `/test/report` can select a different backend while remaining under the family policy.

For unrestricted anonymous access to a prefix, set only `access: {public: true}` on that route. This uses the Worker's `PUBLIC_BYPASS_POLICY_ID`, a reusable policy the Worker verifies has the Bypass decision, Everyone as its sole Include selector, empty Exclude and Require groups, and approval disabled. [Worker settings](../coordinator/README.md#configure-access-for-path-routing)

Protected routes require `spec.dns.manage: true` on the tunnel. New DNS starts on the disconnected CNAME target. The operator installs a hostname-wide HTTP 503 ingress rule before publishing new or changed Access bindings. It restores the path rules after the Worker verifies the owned applications, policy bindings and managed CNAME. For browser login applications, the Worker also checks the Access challenge for each prefix and a descendant. The connector validates the Access JWT for applications with neither public access nor conditional Bypass. If deny-only or Service Auth applications provide no login redirect from which to learn the team name, configure `ACCESS_TEAM_NAME` on the Worker. [Publication checks](coordinator.md#protected-path-publication)

### Allow anonymous access from Australia

Before using `bypass: true`, deploy a Worker that supports conditional Bypass first, apply the matching `CloudflareExposure` and `CloudflareTunnel` CRDs, then upgrade the operator. Conditional Bypass needs no `PUBLIC_BYPASS_POLICY_ID` setting. [Upgrade procedure](install.md#upgrade)

To allow anonymous requests from Australian source IPs on `/test`, create this reusable policy in the tunnel's Cloudflare account. Use the [managed policy credentials and permissions](access.md#bind-a-reusable-policy) and wait for `cfap/australia-anonymous` to be Ready.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareAccessPolicy
metadata:
  name: australia-anonymous
spec:
  credentialsSecretRef:
    namespace: cfzt-system
    name: cloudflare-credentials
  decision: bypass
  rules:
    include:
      - geoCountryCode: AU
```

Replace only the `/test` route's `access` block in the example above with the following. Requests matching the `/test` prefix reach its origin anonymously when Cloudflare geolocates the source IP to Australia. Access denies requests from other countries by default.

```yaml
access:
  policies:
    - policyRef:
        name: australia-anonymous
      bypass: true
```

To also let family members from other countries sign in, use this list for the same prefix. The second policy must be an Allow policy for the intended identities.

```yaml
access:
  policies:
    - policyRef:
        name: australia-anonymous
      bypass: true
    - policyRef:
        name: family
```

The Worker verifies binding order and checks that each `bypass: true` entry points to a reusable policy with a conditional Bypass decision. Cloudflare evaluates Bypass and Service Auth in list order first, then Block and Allow in list order. For a managed Bypass policy use `geoCountryCode`, `ip`, or `everyone: true` in `include`, `exclude` and `require`. `include` must have at least one rule. An Everyone Include needs an Exclude rule or a restrictive Require rule. The Worker also accepts IP list, device posture, common name and certificate selectors on reusable policies referenced by UUID. Identity and service token selectors, approval, purpose justification and isolation are unsupported on the Bypass policy itself. [Cloudflare Access policy order and selectors](https://developers.cloudflare.com/cloudflare-one/access-controls/policies/)

Cloudflare Access enforces all policies for an opted-in application at the edge. Cloudflared skips JWT validation for the whole application, including requests admitted by its Allow policy. This applies to exact routes and descendants that inherit the application. A sibling with its own protected bindings still requires the JWT for its own application. Use an explicit prefix override to limit where Bypass is inherited. A profile with [`requireAccess: true`](exposure-profiles.md#set-defaults-and-requirements) disallows conditional Bypass and `public: true` on routed Exposures.

The operator rechecks active conditional Bypass during reconciliation. Dashboard or API edits can change edge enforcement before reconciliation detects the drift and blocks ingress. Use a dedicated managed policy where possible. For an externally managed policy referenced by UUID, coordinate edits with its owner and take the affected route out of service before broadening or replacing the policy. Verify the expected response from inside and outside Australia with no Access cookies, and verify the protected sibling's sign-in separately. [Publication checks](coordinator.md#protected-path-publication)

For failover, remove or replace the binding across sites before converting an unmarked policy on a shared application to conditional Bypass or changing a conditional policy to unrestricted Bypass. Wait for the primary to detach the policy from the shared Access applications. You can restore a previously verified conditional Bypass decision while its marked binding stays attached. If the `CloudflareAccessPolicy` reports `ConditionalBypassReference`, check the route bindings and the policies still attached to the applications in Cloudflare.

## Check health and configure failover

Set `routes[].healthCheck` on each origin you want to monitor. `spec.healthCheck` applies to the optional fallback `spec.origin`. The probe path is sent directly to that origin. A [profile](exposure-profiles.md#set-defaults-and-requirements) can supply a default check for each origin. An inline check replaces it as a unit and uses the standard [probe defaults](health-checks.md#enable-a-check) for omitted fields. Find each result in `status.routeHealth`, with `default` identifying the fallback origin.

[Failover](failover.md) moves the entire hostname. `HealthAware` and `failover.health` require an effective check for every participating path and for the fallback whenever `spec.origin` is set. Each path participates by default. Set `requiredForFailover: false` to exclude a path from failover health evaluation. At least one required check must remain. Keep route matches, Access bindings and effective health settings aligned across sites for [configuration matching](promotion-evidence.md#enforce-matching-configuration).

## Verify publication

Save the manifest as `cloud.yaml` and apply it. Substitute your hostname in the requests.

```sh
kubectl apply --validate=strict -f cloud.yaml
kubectl -n applications wait cfe/cloud --for=condition=Ready --timeout=5m
kubectl -n applications describe cfe cloud
kubectl get cft homelab -o yaml
curl -sS -D - -o /dev/null https://cloud.example.com/test
curl -sS -D - -o /dev/null https://cloud.example.com/poop
```

Check the Access challenge on each path. Sign in as a user who belongs to one group only. Confirm the permitted path returns the expected application, the other path denies access and `/testing` never reaches the test backend. Repeat for the other group and a descendant path.

- For `AccessPending`, inspect `status.cloudflare.accessApplications`, `status.cloudflare.routesAccessReady` and `status.routes[].accessBlocked` on the tunnel. Check the active, unpaused full zone, edge certificate, application domains and bindings, and Worker team and bypass settings. Leave any staged CNAME in place. `HostnameConflict` can indicate an Access app on the hostname owned elsewhere. [Access recovery](access.md#first-publication-and-recovery)
- For a single unavailable path, inspect the tunnel's `status.routes[].pathOrigins` and the Exposure's `status.routeHealth`. An invalid origin or unusable private CA can return 503 for that match while sibling paths keep serving. Check `fallbackReason` on the tunnel route for the fallback origin. [Origin trust](https-origins.md#recovery) · [Health troubleshooting](health-checks.md#verify-and-troubleshoot)
