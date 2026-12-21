# Testing

Run the coordinator tests with Node 24 using `cd coordinator && npm test`. Use `npm ci` and `npm run build` in that directory to check the Worker bundle locally without publishing it. Run the operator tests from the repository root.

The operator uses three testing layers.

- fast unit tests for pure package behavior;
- controller/envtest tests for Kubernetes reconciliation semantics; and
- live smoke tests for the Cloudflare API, Helm chart, image, DNS, tunnel, Access, and cleanup paths.

Use `make test` as the default local gate after meaningful changes. It regenerates manifests and deepcopy code, formats, vets, installs envtest assets if needed, and runs the normal Go test set.

```sh
make test
```

CI also runs linting, generated-drift detection, Helm linting, and the isolated [connector HTTPS transport tests](#https-origin-verification). The connector is a separate Go module with the same toolchain requirement as the operator.

## Normal Tests

The normal test suite is everything that runs without special build tags:

```sh
go test ./...
```

The important package-level split is:

- `internal/cloudflare`: real-client mapping and fake-client behavior. Unit tests must not call the Cloudflare API.
- `internal/tunnelconfig`, `internal/naming`, `internal/ownership`, `internal/workload`, and `api/v1alpha1`: deterministic builders, names, ownership markers, workload rendering, and API helpers.
- `internal/controller`: controller and CRD validation tests backed by envtest.

Controller tests use Ginkgo and controller-runtime envtest. The suite in `internal/controller/suite_test.go` starts a local API server and etcd, installs CRDs from `config/crd/bases`, registers the cfzt API scheme, and exposes a controller-runtime client to the tests. Individual controller tests use `internal/cloudflare.NewFake()` for Cloudflare state, then create Kubernetes resources and assert both Kubernetes status and fake Cloudflare side effects.

Reconciliation semantics need envtest coverage. In particular, finalizers, deletion paths, ownership checks, hostname conflicts, foreign resources, tunnel blocking, route conflicts, drift correction, and condition transitions should be asserted through the controller tests rather than only through package-level unit tests.

After changing `api/v1alpha1`, regenerate and commit the generated files with the API change:

```sh
make manifests
make generate
make helm-sync-crds
make test
```

## E2E Tests

Kubebuilder scaffolded e2e tests live under `test/e2e` and are behind the `e2e` build tag. They are not part of the default test target. They build the manager image, load it into kind, install the CRDs, deploy the controller, and check that the manager and metrics endpoint come up.

```sh
make test-e2e
```

These tests are mostly deployment smoke coverage. They do not exercise real Cloudflare reconciliation.

## Exposure profiles

Run `make test` for profile admission, effective settings, status and reconciliation coverage. Use the [identity service example](exposure-profiles.md) with a disposable tunnel to exercise the installed chart.

1. Confirm the profile and Exposure report Ready. Check the connector's CA mount and the remote ingress timeouts.
2. Change a profile timeout. Check the remote ingress again and verify the Exposure spec still omits that field.
3. Change only the profile check interval. Confirm new probe evidence is required and the remote ingress is unchanged.
4. Delete the profile. Verify that its rule disappears while the Exposure remains. Restore the profile and wait for fresh checks before testing promotion.

## Gateway API

The normal controller suite runs with and without Gateway API CRDs. It uses small local schemas and writes Gateway controller status to exercise attachment checks, dependency watches and withdrawal. To repeat those scenarios against upstream standard CRDs, use an installed envtest toolchain and run the following from the repository root.

```sh
gateway_dir="$(go mod download -json sigs.k8s.io/gateway-api@v1.5.1 | jq -r .Dir)"
CFZT_GATEWAY_API_CRD_DIR="$gateway_dir/config/crd/standard" \
  go test ./internal/controller -count=1 -ginkgo.focus='Gateway API sources'
```

For a data plane check, install the target Gateway implementation and use the [TLSRoute example](gateway-api.md) with a real application. Confirm the selected Service, listener port, certificate name and HTTP Host in Cloudflare's remote ingress. Verify an application-specific response through the tunnel. Revoke the Route attachment and confirm withdrawal, then restore it and wait for fresh probes. Neither envtest nor a remote configuration readback exercises packets through the Gateway.

## Application health

Run `make test` for admission, controller status, connector selection, publication isolation and the sidecar lifecycle. To exercise the HTTP engine and the authenticated transport with the Go race detector, run `go test -race -count=1 ./internal/health`. The local transport test uses TCP 2001 and a non-loopback interface. The isolated network tests check certificate, SNI, HTTP Host and HTTP/2 behavior with temporary trust files. No Cloudflare account is required.

For deployment verification, use a dedicated test tunnel with at least two connectors and an origin that can return controlled responses.

1. Enable the [example check](../README.md#application-health-checks). Wait for the DaemonSet rollout. Confirm each connector has the probe and that only cloudflared has the tunnel token.
2. Confirm the accepted route hash matches the observed hash. Check the connector counts and wait for the success threshold. Repeat on a standby without promoting it.
3. Return a sustained HTTP 503 from the test endpoint. Confirm `OriginHealthy=False` and `Ready=False` at the failure threshold while `OriginReachable=True` and `PublicationReady=True`. Restore 200 and verify recovery.
4. Temporarily block manager access to one sidecar. Expect missing evidence and `OriginHealthy=Unknown`. Restore the path and let the success streak rebuild.
5. Check a sibling route and the managed DNS and Access resources throughout. Health transitions alone should leave the accepted tunnel configuration and traffic assignment unchanged. Remove the check and verify the last sidecar and owned probe Secret are retired.

## HTTPS origin verification

Run `make test` for admission, origin validation, route recovery, rollout gating, uncertain writes and failover sequencing. The Kubernetes tests use envtest with simulated connector pod status.

The isolated connector module runs cloudflared's remote JSON parser and HTTP transport against a local TLS server. It covers SNI, HTTP Host, protocol negotiation, timeout parsing, untrusted issuers, wrong names and CA rotation. It uses the pinned cloudflared source with independently maintained test dependencies. When updating the DaemonSet image, update the revision in `test/connector/go.mod` as well.

```sh
(cd test/connector && go test -mod=readonly -count=1 -v ./...)
```

To check the deployed coordinator, use the primary site and independent API credentials from [Required Cloudflare Setup](#required-cloudflare-setup). This opt-in test creates and deletes a disposable remote tunnel. It independently reads the Cloudflare configuration after the initial PUT and a change of CA path. It does not need kind or publish DNS.

```sh
CF_SMOKE_HTTPS_ORIGIN=1 go test -tags=live ./test/live -run '^TestCloudflareHTTPSOriginConfiguration$' -count=1 -v
```

For an end-to-end check on a cluster with connector egress, follow the [rotation procedure](https-origins.md#upgrade-and-rotation). Verify a fresh public request after each trust or certificate change and check a second hostname sharing the tunnel throughout the rollout.

## Live Cloudflare Smoke Tests

The `test/live` package uses the `live` build tag. These tests run against a real Cloudflare account, create DNS and Zero Trust resources, and depend on public DNS and Cloudflare propagation. The lifecycle tests install the chart into kind. See [Live Smoke Workflow](#live-smoke-workflow) for the automatic PR checks and [Local Execution](#local-execution) for running them from a checkout.

Alongside the [HTTPS origin check](#https-origin-verification), the suite covers these scenarios.

- `TestCloudflarePreflight` checks coordinator authentication, lists Cloudflare DNS records, Access policies, Access applications, tunnels and private routes, and creates and deletes a disposable Access policy. It runs independently of Kubernetes.
- `TestCloudflareLifecycle`: installs the operator Helm chart into Kubernetes, creates live cfzt resources, verifies public and Access-protected hostnames, checks idempotency after no-op updates and an operator restart, verifies foreign-resource safety, then deletes the resources and waits for Cloudflare cleanup.
- `TestFailoverLifecycle`: installs the chart, creates a failover Exposure, verifies lease/CNAME behavior through initial promotion, peer takeover, automatic re-promotion, Manual `AwaitingPromotion`, force-promotion, and cleanup.

### What Lifecycle Covers

`TestCloudflareLifecycle` performs this flow:

1. Load configuration from environment variables.
2. Create or reuse the operator and smoke namespaces.
3. Create the `cloudflare-credentials` Secret for the operator.
4. Install the Helm chart with `helm upgrade --install`.
5. Deploy an `agnhost netexec` echo Service in the smoke namespace.
6. Create a managed `CloudflareAccessPolicy` and verify the policy ID and observed rules hash.
7. Create a `CloudflareTunnel`, verify the tunnel ID and token Secret reference, and wait for the cloudflared DaemonSet.
8. Create a `CloudflareTunnelRoute` and verify the real Cloudflare route and ownership comment.
9. Create one public `CloudflareExposure` and one Access-enabled `CloudflareExposure` with a root app plus a path override.
10. Observe `Ready=False` with reason `AccessPending` and an empty `status.cloudflare.dnsRecordId`. Read the proxied CNAME through the Cloudflare API and verify it points to the disconnected tunnel.
11. After observing the disconnected CNAME, poll `/hostname` and `/admin/hostname` without credentials while the Access-enabled Exposure becomes ready. An unauthenticated HTTP 2xx fails the run immediately, including before `Ready=True`. After observing `Ready=True`, require a fresh pair of HTTP 302 responses to the Cloudflare Access login URL for the test hostname, with distinct, nonempty `kid` values. Connection errors and responses that fail to prove a login challenge can retry until the deadline. Verify that the same CNAME now points to the workload tunnel and its ID matches Kubernetes status.
12. Wait for the public Exposure to become ready, then call its hostname and require HTTP 200 from the echo workload.
13. Reapply no-op spec updates, restart the operator Deployment, and verify the Cloudflare object IDs, route hashes, Access application names/ordered domains/policy bindings, and Tunnel ingress document hash do not change. This includes round-tripping the root app and path app domains in Cloudflare's returned order.
14. Create a foreign DNS CNAME for a conflict hostname, create a conflicting Exposure, and verify the operator reports `HostnameConflict` or `ForeignResource` without changing the foreign record.
15. Create a foreign Cloudflare tunnel route, create a conflicting `CloudflareTunnelRoute`, and verify the operator reports `ForeignRoute` without changing the foreign route.
16. Create a DNS-only wildcard Exposure `*.wildcard-<run>.<zone>`, verify the proxied wildcard CNAME, and assert the operator wrote a wildcard tunnel ingress rule into the `CloudflareTunnel` status routes. The concrete subdomain `foo.wildcard-<run>.<zone>` is **not** probed over HTTPS — it is two labels deep and outside Universal SSL, so the edge has no certificate (see the edge-TLS note below); routing is validated via DNS + tunnel-ingress config instead.
17. Create a standalone wildcard self-hosted Access Exposure `*.access-wc-<run>.<zone>` (root + admin apps), verify the Access application IDs, domain hashes, and policy bindings, and verify the proxied wildcard CNAME. The covered concrete subdomain `foo.access-wc-<run>.<zone>` is **not** probed with an HTTPS Access challenge, for the same deep-wildcard edge-certificate reason.
18. Delete the Kubernetes resources, wait for finalizers, and verify managed DNS records, Access applications, Access policy, tunnel route, and tunnel are gone.

The `live smoke` workflow enables `CF_SMOKE_WILDCARD_ACCESS_OVERLAP=1`. Local runs can opt in to this case, which creates an Access-enabled concrete Exposure and then an Access-enabled wildcard Exposure covering it on the same tunnel. It verifies the operator's `HostnameConflict` guard. Cloudflare's wildcard-vs-concrete Access match precedence is undocumented.

With `CF_SMOKE_FEATURES=1`, the lifecycle also publishes a private-CA HTTPS backend using a Gateway listener and an Exposure profile. It verifies a public response from the backend, independent Cloudflare ingress readback, and real connector probes that fail when the CA is replaced and recover when trust is restored. It checks that a profile timeout update changes runtime ingress while the stored Exposure retains its authored settings. Revoking Gateway programming and deleting the profile each withdraw the rule. The fixture supplies Gateway status in kind. Use the [Gateway API data plane procedure](#gateway-api) to verify an installed Gateway controller or Route attachment.

Wildcard self-hosted Access has no Cloudflare plan or feature gate, so the standalone wildcard Access case runs by default. Cloudflare wildcards cover a single subdomain level only (not the apex or parent domains), and wildcarded subdomains cannot receive preemptive Access cookies.

Edge TLS for proxied wildcards: a proxied wildcard exposure is served over HTTPS only where an edge certificate covers the hostname. Cloudflare Universal SSL covers the apex and a single wildcard level (`*.example.com`, serving `foo.example.com`); a multi-label-deep wildcard (`*.sub.example.com`, serving `foo.sub.example.com`) has no Universal SSL certificate and its HTTPS handshake fails at the edge — a covering edge certificate requires Advanced Certificate Manager / Total TLS. The smoke's wildcard hosts are two labels deep, so the smoke validates deep-wildcard routing via DNS + tunnel-ingress config rather than an HTTPS reachability probe.

For Access challenges, the harness resolves through `1.1.1.1`, verifies TLS certificates, and leaves redirects unfollowed so the test can inspect the Access login URL. The test zone needs an edge certificate covering the concrete Access hostname.

### What Failover Covers

The failover smoke exercises both authenticated sites through the configured Worker. Verify ownership and the public CNAME independently. A successful promotion can precede DNS convergence. Use a dedicated test group and hostname, separate credentials and a disposable account. Neither this test nor its cleanup should manipulate old coordination records.

### Isolated promotion evidence

The envtest suite uses a Kubernetes API server, a test condition producer resource and a fake coordinator. The Worker tests use local SQLite. To check the real coordinator protocol, deploy a **disposable Worker** with a fresh group, a dedicated hostname and two force-authorized sites. Use the smoke account, zone, coordinator and peer variables below, pointing the coordinator URL and credentials at that Worker. Choose a group and hostname distinct from the standard failover smoke fixtures.

```sh
export CF_SMOKE_EVIDENCE=1
export CF_EVIDENCE_GROUP=isolated-evidence
export CF_EVIDENCE_HOSTNAME="isolated-evidence.$CF_TEST_ZONE"
go test -tags=live ./test/live -run '^TestFailoverEvidence$' -count=1 -v
```

The test creates two tunnels, exercises strict bootstrap and confirmation, checks rejected and successful transfers and verifies the absence of public CNAMEs and Access applications. It releases the group and deletes its tunnels. Delete the disposable Worker afterwards. Release retains protected group history, so use a fresh group for every run. The test needs no live Kubernetes cluster or connector.

### Health-aware election and CNAME transfer

Use the same disposable setup with another **fresh group and empty hostname**. Both site credentials must be authorized for that group and hostname. Enable the optional DNS path only in a dedicated test zone. It creates a proxied record targeting disposable tunnels.

```sh
export CF_EVIDENCE_GROUP=isolated-health-aware
export CF_EVIDENCE_HOSTNAME="isolated-health-aware.$CF_TEST_ZONE"
export CF_SMOKE_HEALTH_AWARE=1
export CF_SMOKE_HEALTH_DNS=1
go test -tags=live ./test/live -run '^TestHealthAwareFailover$' -count=1 -v
```

The test submits health decisions directly to a live Durable Object. It checks rejection of an unhealthy forced candidate, nonrenewal and write protection during drain, a real lease expiry, priority election and cooldown. With DNS enabled it checks the original target during drain, then the same record ID pointing to the elected tunnel. The cleanup path verifies record ownership, removes the test CNAME, releases the group and deletes the temporary tunnels. Verify cleanup before deleting the disposable Worker.

The controller suite separately exercises Kubernetes resources against a fake coordinator. Before unattended DR, repeat the scenarios with two independent operators, live connectors and an endpoint that identifies its serving site.

### Planned switchover

Use a fresh disposable two-site coordinator, group and empty hostname as above. Grant the source `"switchover": true` in addition to its bootstrap permission. This test always creates a real proxied CNAME and two disposable tunnels with no connected origins.

```sh
export CF_EVIDENCE_GROUP=isolated-switchover
export CF_EVIDENCE_HOSTNAME="isolated-switchover.$CF_TEST_ZONE"
export CF_SMOKE_SWITCHOVER=1
go test -tags=live ./test/live -run '^TestSwitchover$' -count=1 -v
```

The live test requires a failed source endpoint check, replay of the recorded failure, an unchanged owner and CNAME, and cleanup. For a successful public transfer, follow the [two-site drill](switchover.md) with connected origins. Verify the target's identity, check Access with authorized and unauthorized callers, repeat in reverse and retain the request statuses. Also test an incorrect destination header after handoff and expect uncertainty at the deadline without reversal.

### Required Cloudflare Setup

Local runs use an existing coordinator with authorized test sites. The live smoke and release workflows provision a disposable coordinator from the checkout. Copy `.env.live.example` to `.env.live` to run locally.

```sh
cp .env.live.example .env.live
```

Fill in these required values:

```sh
export CF_ACCOUNT_ID="..."
export CF_API_TOKEN="..."
export CF_TEST_ZONE="example.com"
export CF_COORDINATOR_URL="https://coordinator.example.com"
export CF_COORDINATOR_TOKEN="..."
export CF_COORDINATOR_SITE_ID="smoke-primary"
```

For the failover test, configure a peer and reserve a stable test group and hostname for this pair. Authorize both sites for the test suffix and group, including force promotion. Avoid overlapping runs.

```sh
export CF_COORDINATOR_PEER_TOKEN="..."
export CF_COORDINATOR_PEER_SITE_ID="smoke-peer"
export CF_SMOKE_FAILOVER_GROUP="cfzt-test-dr"
export CF_SMOKE_FAILOVER_HOSTNAME="cfzt-test-dr.example.com"
```

Set `CF_ZONE_ID` when the token can manage DNS records but cannot list zones:

```sh
export CF_ZONE_ID="..."
```

The operator receives only its coordinator credential. The independent live harness uses `CF_API_TOKEN` for inspection and controlled test fixtures. Grant the Worker management permissions for test tunnels, routes, Access apps and reusable policies, zone discovery and proxied CNAMEs. Enable policy administration for the test controller. Configure two site identities as described in the [coordinator guide](../coordinator/README.md).

Use a disposable test zone or a delegated subdomain. The harness creates hostnames like:

```text
public-<run-id>-<attempt>.<CF_TEST_ZONE>
access-<run-id>-<attempt>.<CF_TEST_ZONE>
conflict-<run-id>-<attempt>.<CF_TEST_ZONE>
<CF_SMOKE_FAILOVER_HOSTNAME>
*.wildcard-<run-id>-<attempt>.<CF_TEST_ZONE>
*.access-wc-<run-id>-<attempt>.<CF_TEST_ZONE>
*.overlap-wc-<run-id>-<attempt>.<CF_TEST_ZONE>   # only when CF_SMOKE_WILDCARD_ACCESS_OVERLAP=1
```

The wildcard cases require the test zone to permit wildcard DNS records and wildcard self-hosted Access applications (both available on all Cloudflare plans). Enable the env-gated wildcard+concrete Access overlap case with:

```sh
export CF_SMOKE_WILDCARD_ACCESS_OVERLAP="1"
```

The default private-route smoke CIDRs are:

```sh
export CF_SMOKE_ROUTE_CIDR="100.64.207.0/24"
export CF_SMOKE_ROUTE_CONFLICT_CIDR="100.64.208.0/24"
```

Override them in `.env.live` if those networks already exist in the Cloudflare account.

### Local Execution

The helper script is the preferred local entrypoint. It sources `.env.live`, can start Colima when configured to do so, creates or reuses a kind cluster, builds the operator image locally, loads it into kind, and runs the same Go live tests used by CI. When `CHART_REF` points at a local chart, the Go harness applies CRDs from that chart before `helm upgrade --install` so reused kind clusters do not keep stale Helm-managed CRDs.

Run preflight first:

```sh
bash hack/live-cloudflare-local.sh preflight
```

Run the full lifecycle smoke:

```sh
bash hack/live-cloudflare-local.sh lifecycle
```

Run the DR failover smoke after failover, coordinator, or promotion-policy changes:

```sh
bash hack/live-cloudflare-local.sh failover
```

Clean up the local kind cluster and Colima runtime when finished:

```sh
bash hack/live-cloudflare-local.sh down
```

Useful `.env.live` local overrides:

```sh
export OPERATOR_NAMESPACE="cfzt-system"
export SMOKE_NAMESPACE="cfzt-smoke"
export KIND_CLUSTER="cfzt-live-local"
export IMAGE_REPOSITORY="cfzt-operator"
export IMAGE_TAG="live-local"
export CHART_REF="charts/cfzt-operator"
export LOCAL_DOCKER_RUNTIME="auto"
export COLIMA_PROFILE="default"
export COLIMA_START_ARGS="--cpu 4 --memory 8"
```

### Direct Go Execution

Direct `go test` execution is useful in CI-like environments or when you already have the Kubernetes cluster, image, chart, and environment prepared.

Preflight:

```sh
set -a
source .env.live
set +a
go test -tags=live ./test/live -run '^TestCloudflarePreflight$' -count=1 -timeout=5m -v
```

Lifecycle:

```sh
set -a
source .env.live
set +a
go test -tags=live ./test/live -run '^TestCloudflareLifecycle$' -count=1 -timeout=15m -v
```

Failover:

```sh
set -a
source .env.live
set +a
go test -tags=live ./test/live -run '^TestFailoverLifecycle$' -count=1 -timeout=15m -v
```

For direct lifecycle runs, the current kubeconfig must point at the target cluster, `helm` must be installed, and the chart/image settings must be valid for that cluster. With the default local values, the image must already be loaded into kind because the chart is installed with `image.pullPolicy=Never`.

To run the feature fixture locally, install the [Gateway API v1.5.1 standard CRDs](https://github.com/kubernetes-sigs/gateway-api/releases/tag/v1.5.1) on the test cluster before invoking the lifecycle with `CF_SMOKE_FEATURES=1`. Allow up to 20 minutes for the lifecycle and cleanup.

### Live Smoke Workflow

The `live smoke` workflow starts automatically on pull requests from branches in the same repository when the author is an owner, member, or collaborator. Fork and Dependabot PRs skip the live job. You can also dispatch the workflow manually on a branch or tag in this repository. The workflow uses the `pull_request` event and a read-only GitHub token. It shares a concurrency group with the release live gate so the jobs can use the same test account without racing for private routes.

Configure these repository secrets and variables for a disposable Cloudflare account with an enabled `workers.dev` subdomain.

| Setting | Use |
| --- | --- |
| Secret `CF_ACCOUNT_ID` or `CLOUDFLARE_ACCOUNT_ID` | Test account ID. |
| Secret `CF_API_TOKEN` | Cloudflare management token for the Worker and live harness. Grant permissions for test tunnels, private routes, Access applications and reusable policies, plus Zone Read and DNS Edit for the test zone. |
| Secret `CLOUDFLARE_API_TOKEN` | Worker deployment and deletion token with Workers Scripts Edit for the test account. It must be able to read Worker settings and the account's `workers.dev` subdomain. When omitted, `CF_API_TOKEN` also needs these permissions. |
| Secret or variable `CF_TEST_ZONE` | Lowercase Cloudflare zone name used for all live hostnames. Enable an edge certificate for the generated public smoke names. |
| Secret or variable `CF_ZONE_ID` | Optional zone ID for direct API calls from the Go tests. The Worker still needs Zone Read. |
| Variables `CF_SMOKE_ROUTE_CIDR` and `CF_SMOKE_ROUTE_CONFLICT_CIDR` | Unused test networks. Defaults are `100.90.207.0/24` and `100.90.208.0/24`. |

The workflow builds and loads the operator image into a fresh kind cluster and installs the Gateway API v1.5.1 standard CRDs before the operator starts. It installs the locked coordinator dependencies with Node 24 and deploys the Worker from the same checkout. The Worker gets two freshly generated site credentials and four separate failover group and hostname pairs for the attempt. The primary lists all four generated group IDs explicitly. The peer uses `"groups": ["*"]` and lists the four fixture hostnames as its authorized suffixes.

The workflow runs `TestCloudflarePreflight`, `TestCloudflareLifecycle` with the wildcard Access overlap and feature cases enabled, and `TestFailoverLifecycle`. It also runs `TestCloudflareHTTPSOriginConfiguration` for remote HTTPS configuration readback, `TestFailoverEvidence` for strict registration and transfer, `TestHealthAwareFailover` with real proxied CNAME transfer, and `TestSwitchover` for a rejected source endpoint check. The isolated coordinator cases submit protocol operations directly. A successful planned transfer of public traffic still requires the [two-site switchover drill](switchover.md).

Go test cleanup runs before the workflow deletes the per-attempt Worker. The deletion step also runs after a setup or test failure. A runner loss may leave Cloudflare resources behind. Inspect resources with the failed run ID and attempt in their names, including any `cfzt-ci-<run-id>-<attempt>-<suffix>` Worker.

### Release Workflow

Dispatch `.github/workflows/release.yaml` from `main` with a version such as `0.2.3`. The workflow validates the version and runs the release gates in this order.

1. Run `make security`, `go vet`, `make lint` (including the custom golangci-lint plugins and cache clean), and the generated drift check. Set up Node 24 before `make test`, then run `helm lint`.
2. Package the candidate Helm chart with the requested version, build the local candidate image, and smoke test them in kind.
3. Install the locked coordinator dependencies with `npm ci`, deploy a disposable Worker from the checkout, and run `TestCloudflarePreflight`. Setup generates and masks the two site tokens and provisions a fresh failover group and hostname for the attempt.
4. Create a fresh kind cluster, load the candidate image, and run `TestCloudflareLifecycle` and `TestFailoverLifecycle` against the packaged chart and real Cloudflare. The Worker deletion step runs after the smoke tests and also runs if setup or a test fails.
5. After the gates pass, build and scan images on native `linux/amd64` and `linux/arm64` GitHub runners, then merge the pushed digests into the release image tags. Verify the image, push and verify the Helm chart, then create or reuse the `v<version>` Git tag and create the GitHub Release.

Release uses the same repository settings and disposable Cloudflare account as the [live smoke workflow](#live-smoke-workflow). Configure the account ID, management token, and test zone there, and enable the account's `workers.dev` subdomain. When using a separate `CLOUDFLARE_API_TOKEN` for Worker deployment and deletion, grant it the Worker permissions in the table above. Set `CF_ZONE_ID` if the management token cannot list zones. The optional private-route CIDRs default to `100.90.207.0/24` and `100.90.208.0/24`. The setup step supplies the coordinator URL, site IDs and tokens, and failover group and hostname to the tests.

The release lifecycle tests use these candidate settings.

```text
CHART_REF=./dist/cfzt-operator-<version>.tgz
IMAGE_REPOSITORY=cfzt-operator
IMAGE_TAG=release-candidate
```

### Development Snapshots

Use `.github/workflows/dev-artifacts.yaml` when Flux needs registry artifacts for cluster testing but the change is not ready for a semver release. The workflow publishes immutable development artifacts from GitHub Actions, building the image on native `linux/amd64` and `linux/arm64` runners and then merging the pushed digests into one manifest:

```text
image: ghcr.io/andrewreid/cfzt-operator:0.0.0-dev.sha-<short-sha>
chart: oci://ghcr.io/andrewreid/charts/cfzt-operator
chart version: 0.0.0-dev.sha-<short-sha>
appVersion: 0.0.0-dev.sha-<short-sha>
```

It runs automatically for pushes to `main`. It can also be run manually with `workflow_dispatch` for a selected branch or commit once the workflow exists on the default branch. For one-off branch publication before that, include `[publish-dev]` in the push commit message. The workflow refuses to overwrite an existing image or chart for the same commit-derived version.

Flux can pin a snapshot chart directly:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: HelmRepository
metadata:
  name: cfzt-operator-dev
  namespace: flux-system
spec:
  type: oci
  url: oci://ghcr.io/andrewreid/charts
  interval: 10m
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: cfzt-operator
  namespace: cfzt-system
spec:
  chart:
    spec:
      chart: cfzt-operator
      version: 0.0.0-dev.sha-<short-sha>
      sourceRef:
        kind: HelmRepository
        name: cfzt-operator-dev
        namespace: flux-system
  install:
    crds: Create
  upgrade:
    crds: CreateReplace
  values:
    image:
      tag: 0.0.0-dev.sha-<short-sha>
    coordinator:
      url: https://coordinator.example.com
    site:
      id: <cluster-site-id>
```

The snapshot channel has the same CRD caveats as normal releases: breaking `v1alpha1` changes may require CR migration, and `upgrade.crds: CreateReplace` must be used deliberately.

### Cleanup and Failure Notes

The lifecycle and failover tests register cleanup with `t.Cleanup`, so it runs after test failure as long as the process is still alive. Cleanup deletes the cfzt Kubernetes resources first so their finalizers can remove owned Cloudflare resources, then it removes intentionally created foreign or peer resources directly. The failover cleanup also checks that the public CNAME and Cloudflare tunnel are absent and ownership is released.

If a run is interrupted hard, inspect both Kubernetes and Cloudflare for leftover resources whose names include the run suffix. Local runs default the suffix from `GITHUB_RUN_ID`, `GITHUB_RUN_ATTEMPT`, or a `local-<unix timestamp>` fallback. GitHub Actions runs use the real run ID and attempt.

Common failure causes:

- missing or insufficient Cloudflare token scopes;
- missing `CF_ZONE_ID` when the token cannot list zones;
- private-route CIDR collision with existing Cloudflare routes;
- candidate image or chart not available to the test cluster;
- DNS or Access propagation taking longer than the harness timeout; and
- Cloudflare API throttling from repeated local or CI smoke attempts;
- operator finalizer failures that leave Kubernetes resources deleting.
