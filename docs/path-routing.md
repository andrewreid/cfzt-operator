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

The original path goes to the backend. Configure each application to serve its prefix, including redirects and asset links. For rewrites, filters or weighted backends, use a [Gateway listener](gateway-api.md) instead.

## Choose matches and defaults

- Use one to eight uniquely named routes. The name `default` is reserved. Each route needs an explicit origin. [HTTPS settings and CA bundles](https-origins.md) apply independently.
- Set exactly one of `match.pathPrefix` or `match.exactPath`. Prefixes match whole path segments. The longest matching path wins regardless of list order. Each literal can appear only once.
- Write absolute paths up to 128 characters. Use letters, digits, dots, hyphens, underscores and tildes in each segment. Empty segments, dot segments, trailing slashes, query strings, percent escapes and regular expressions are invalid. Use `exactPath: /` for the root alone.
- Add `spec.origin` to serve unmatched paths. Omit it to return 404 at the tunnel. Native routes require a concrete hostname and cannot use `sourceRef`.
- Choose routed or single-origin mode at creation. Switching modes or changing `access.enabled` on a routed Exposure requires replacement. Plan an interruption if reusing the same hostname. [Remove the old Exposure](operations.md#remove-resources-safely) before applying the replacement.

## Control access

Set `spec.access.enabled: true` and use `spec.access.policies` for hostname defaults. A prefix with its own policy list replaces the inherited bindings. A route without an override inherits the closest enclosing prefix's policy, then the hostname default. Each list takes one to three named policies or UUIDs. The operator derives the application domains from the matches. Keep `access.applications` for single-origin Exposures.

Cloudflare Access applies a [path policy](https://developers.cloudflare.com/cloudflare-one/access-controls/policies/app-paths/) to descendants too. An exact route therefore always inherits. For example, an exact route for `/test/report` can select a different backend while remaining under the family policy.

To intentionally expose a prefix anonymously, use `access: {public: true}` on that route in place of its policy list. The Worker requires an explicitly configured `PUBLIC_BYPASS_POLICY_ID` and checks that the policy is Bypass with Everyone as its sole Include rule, no Exclude or Require rules and no approval requirement. Bypass in ordinary policy bindings blocks verification. A [profile](exposure-profiles.md#set-defaults-and-requirements) with `spec.requireAccess: true` rejects `public: true`. [Worker settings](../coordinator/README.md#configure-access-for-path-routing)

Protected routes require `spec.dns.manage: true` on the tunnel. New DNS starts on the disconnected CNAME target. The operator installs a hostname-wide HTTP 503 ingress rule before publishing new or changed Access bindings. It restores the path rules after the Worker verifies the owned applications, policy bindings and managed CNAME. For browser login applications, the Worker also checks the Access challenge for each prefix and a descendant. The connector validates the Access JWT for the effective application before forwarding a protected request. If deny-only or Service Auth applications provide no login redirect from which to learn the team name, configure `ACCESS_TEAM_NAME` on the Worker. [Publication checks](coordinator.md#protected-path-publication)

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
