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

Managed policy decisions are `allow`, `deny`, `bypass`, and `non_identity` (Service Auth). Each item in `include`, `exclude`, or `require` sets exactly one selector. Use `email`, `emailDomain`, `ip`, `everyone: true`, `serviceToken`, or `geoCountryCode`. Allow and Deny also support the identity selectors below. Review the effective rules for each application, especially any Bypass policy.

## Choose identity providers

Application authentication and the policy selectors below are planned for v0.7.0. [Upgrade the Worker, CRDs and operator](install.md#upgrade) before applying these fields. Grant the Worker's Cloudflare API token **Account / Access: Identity Providers: Read** for both name and UUID lookups. Set up identity providers in Cloudflare Zero Trust before referencing them. The operator manages applications and policies that use those providers.

Set `spec.access.authentication` on an Access-enabled Exposure to choose which identity providers its applications offer. Use an exact, case-sensitive Cloudflare display `name` or a lowercase `uuid` in each reference. Use a UUID if providers share the display name. Supply 1–50 distinct providers and use `instantAuth: true` only with one provider to skip the provider chooser. The list can contain names and UUIDs for different providers.

An application can replace the Exposure default with `spec.access.applications[].authentication`. With routed Exposures, use [prefix Access overrides](path-routing.md#control-access). A [profile](exposure-profiles.md#set-defaults-and-requirements) can supply a default when the Exposure omits the field. Each override replaces the entire block, including `instantAuth`.

On an existing application with no effective authentication block, the operator preserves manually configured providers and redirect settings if it has never managed them for that application. Removing the last effective managed block resets the application to Cloudflare's provider defaults and turns off `instantAuth`. Existing policy bindings still govern access. Removing an override falls back to any applicable default.

### Require a particular provider or sign-in method

In an Allow or Deny policy, use `loginMethod` to match the identity provider a user signed in with. Use `authenticationMethod` to match an Authentication Methods Reference (AMR) value such as `mfa` when the provider reports that value and Cloudflare Access supports it for the integration. These selectors work in `include`, `exclude`, and `require`. Application authentication controls the offered providers. Policy selectors control which requests match the policy.

This policy allows email addresses in `example.com` only when they sign in through a Cloudflare identity provider named `Kanidm`. Substitute your email domain and the provider's exact Cloudflare display name.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareAccessPolicy
metadata:
  name: company-kanidm
spec:
  credentialsSecretRef:
    namespace: cfzt-system
    name: cloudflare-credentials
  decision: allow
  rules:
    include:
      - emailDomain: example.com
    require:
      - loginMethod:
          name: Kanidm
```

After the policy is Ready, use this `spec.access` block on a single-origin Exposure with `spec.hostname: app.example.com`. Replace the example hostname in both places.

```yaml
access:
  enabled: true
  authentication:
    allowedIdPs:
      - name: Kanidm
    instantAuth: true
  applications:
    - name: root
      domains:
        - app.example.com
      policies:
        - policyRef:
            name: company-kanidm
```

### Verify authentication changes

Use `kubectl apply --validate=strict` with the upgraded CRDs. Check `Ready` on both resources for the applied generation. An Exposure reporting `IdentityProvidersUnresolved` warrants checking the provider IDs or names and the Worker's read permission. `IdentityProviderResolutionFailed` on the policy points to its `loginMethod` reference or lookup access. `IdentitySelectorsPending` means Cloudflare could not confirm the expected identity rules. Check the Worker version and the policy's decision and selectors. On the Exposure, `status.cloudflare.accessApplications[].authenticationManaged` records which application IDs the operator has managed for authentication.

Check the live application's provider settings and policy bindings in Cloudflare. Use a fresh browser session to test the provider chooser or direct redirect and sign in with an allowed identity. Also test a sign-in that should fail the policy.

For [failover](failover.md#configure-both-clusters), configure the same effective authentication at every site. Configuration matching uses resolved provider IDs and `instantAuth`, so a name and UUID for the same provider compare equally. Match profile defaults and path overrides as well as the hostname policies.

## First publication and recovery

For a new Access-enabled hostname with managed DNS, the coordinator first creates a proxied CNAME pointing to the disconnected target `00000000-0000-0000-0000-000000000000.cfargotunnel.com`. During this stage the Exposure reports `Ready=False` with reason `AccessPending` and leaves `status.cloudflare.dnsRecordId` empty.

The coordinator reads back the owned Access applications, including any managed authentication settings, and waits at least 30 seconds after creating the placeholder or changing an application, whichever is later. For concrete domain or path targets with an Allow policy and no Bypass or Service Auth policy, the Worker also requires an unauthenticated HTTP `302` to the Access login URL for the expected application. Wildcards and applications with Bypass, Service Auth, or only Block policies use readback and the wait. These checks observe Cloudflare from the Worker. Enforcement can converge at different times elsewhere. [Protected DNS publication](coordinator.md#protected-dns-publication)

If `AccessPending` persists, leave the temporary CNAME in place. Check that it is proxied and that the owned Access applications cover the requested paths and have the expected policy bindings. For a browser login target, check that the zone is active, unpaused, and fully managed by Cloudflare, with no separate delegation for the hostname. Check the covering edge certificate, then make an HTTPS request without cookies or credentials and without following redirects. Expect HTTP `302` to `https://<team>.cloudflareaccess.com/cdn-cgi/access/login/<hostname>`. A `DNSWriteFailed` condition warrants checking the deployed Worker version and its DNS and Access permissions.

This DNS gate covers first publication through managed DNS. Protected [routed Exposures](path-routing.md#control-access) also block ingress while verifying changed Access bindings. For single-origin Exposures on already published hostnames or externally managed DNS, restrict origin reachability before adding or changing Access. Reconcile, confirm the expected application settings and policies in Cloudflare, and verify that each protected path returns its application's login challenge before restoring access to the origin. Repeat the unauthenticated checks after restoring the origin. Sign in and check the workload using an allowed identity.
