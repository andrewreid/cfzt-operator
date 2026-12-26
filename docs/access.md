# Protect a hostname with Cloudflare Access

For one origin, set `spec.access.enabled: true`, set `spec.hostname` explicitly, and declare the applications and policy bindings in `spec.access.applications`. The [first publication example](publish.md) uses one application to cover the whole hostname.

For multiple origins on one hostname, use `spec.access.policies` and `spec.routes[].access.policies` for prefix overrides. The operator derives the Access applications from your routes. Conditional Bypass uses an explicit `bypass: true` binding on a routed application. [Path routing](path-routing.md#control-access) · [Conditional Bypass example](path-routing.md#allow-anonymous-access-from-australia)

## Protect individual paths

Keep an application for the bare hostname and add applications for paths that need different policies. All applications for a hostname belong to the same Exposure and share its DNS record and tunnel ingress rule. This example gives `/admin` its own Allow policy. Replace the UUID with an existing policy for administrators. The `family-only` policy is defined below.

```yaml
access:
  enabled: true
  applications:
    - name: root
      domains:
        - jellyfin.example.com
      policies:
        - policyRef:
            name: family-only
    - name: admin
      domains:
        - jellyfin.example.com/admin
      policies:
        - policyRef:
            uuid: 00000000-0000-4000-8000-000000000001
```

Each application takes up to three domain targets and up to three policy bindings. The first domain is the primary domain in Cloudflare. Use the Exposure hostname or a path under it, such as `jellyfin.example.com/alerts-*`. Leave out the URL scheme, port, query and fragment. Use at most one `*` per path segment. A bare hostname and `hostname/*` describe the same coverage. Choose one to avoid `HostnameConflict`. Test each path where the policy differs.

## Bind a reusable policy

Use `policyRef.uuid` to attach an existing reusable policy in the same Cloudflare account. Manage its rules in Cloudflare. The operator's Worker token needs **Account / Access: Apps and Policies: Edit** to manage the applications.

Use `policyRef.name` to reference a cluster-scoped `CloudflareAccessPolicy` and manage the policy in Kubernetes. Grant the site's Worker configuration `"policyAdmin": true` for account-level policy management. This permission is account-wide. The Secret reference includes its namespace. [Coordinator configuration](../coordinator/README.md)

Save this as `family-only.yaml` and replace the example email with the identity you want to allow.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareAccessPolicy
metadata:
  name: family-only
spec:
  credentialsSecretRef:
    namespace: cfzt-system
    name: cloudflare-credentials
  decision: allow
  rules:
    include:
      - email: viewer@example.com
```

```sh
kubectl apply --validate=strict -f family-only.yaml
kubectl wait cfap/family-only --for=condition=Ready --timeout=5m
```

Use one reference type per binding. With a named reference the operator waits for a policy ID and `Ready=True` for the policy's current generation. Cloudflare shows the example policy as `family-only-cfzt`. A name collision with an unmanaged policy reports `ForeignPolicy`. Remove named references before deleting the policy. A policy still referenced by an Exposure reports `BlockedByExposures` when you try to delete it.

Managed policy decisions are `allow`, `deny`, `bypass`, and `non_identity` (Service Auth). An item in `include`, `exclude`, or `require` sets one selector from `email`, `emailDomain`, `ip`, `everyone: true`, `serviceToken`, and `geoCountryCode`. Review the effective rules for each application, especially any Bypass policy.

## First publication and recovery

For a new Access-enabled hostname with managed DNS, the coordinator first creates a proxied CNAME pointing to the disconnected target `00000000-0000-0000-0000-000000000000.cfargotunnel.com`. During this stage the Exposure reports `Ready=False` with reason `AccessPending` and leaves `status.cloudflare.dnsRecordId` empty.

The coordinator reads back the owned Access applications and waits at least 30 seconds after creating the placeholder or changing an application, whichever is later. For concrete domain or path targets with an Allow policy and no Bypass or Service Auth policy, the Worker also requires an unauthenticated HTTP `302` to the Access login URL for the expected application. Wildcards and applications with Bypass, Service Auth, or only Block policies use readback and the wait. These checks observe Cloudflare from the Worker. Enforcement can converge at different times elsewhere. [Protected DNS publication](coordinator.md#protected-dns-publication)

If `AccessPending` persists, leave the temporary CNAME in place. Check that it is proxied and that the owned Access applications cover the requested paths and have the expected policy bindings. For a browser login target, check that the zone is active, unpaused, and fully managed by Cloudflare, with no separate delegation for the hostname. Check the covering edge certificate, then make an HTTPS request without cookies or credentials and without following redirects. Expect HTTP `302` to `https://<team>.cloudflareaccess.com/cdn-cgi/access/login/<hostname>`. A `DNSWriteFailed` condition warrants checking the deployed Worker version and its DNS and Access permissions.

This DNS gate covers first publication through managed DNS. Protected [routed Exposures](path-routing.md#control-access) also block ingress while verifying changed Access bindings. For single-origin Exposures on already published hostnames or externally managed DNS, restrict origin reachability before adding or changing Access. Reconcile and verify the expected challenges from an unauthenticated client before restoring access to the origin. Sign in and check the workload using an allowed identity.
