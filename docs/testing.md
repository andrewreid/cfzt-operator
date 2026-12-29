# Testing and releases

## Local checks

Use the Go version in [go.mod](../go.mod) and run operator commands from the repository root. `make test` regenerates manifests and deepcopy code, formats and vets Go, and runs unit and Kubernetes envtest suites. Envtest starts a local API server and etcd with the generated CRDs. Controller tests use the fake Cloudflare client. Exercise reconciliation changes there, especially ownership, finalizers, conflicts and recovery after failed writes.

```sh
make test
```

After changing `api/v1alpha1`, run `make manifests generate` and `make helm-sync-crds`. Include the generated files in the API change. Use `make pre-push` for the local PR gate. It runs the security checks, lint, generated drift check, tests and Helm lint. The `ci` workflow also runs the isolated connector tests. For chart deployment coverage, use the kind checks in the release workflow. [CI](../.github/workflows/ci.yaml) · [Release workflow](../.github/workflows/release.yaml)

Run the Worker and Durable Object tests with Node.js 24. The build command bundles the Worker in Wrangler dry-run mode.

```sh
(cd coordinator && npm ci && npm test && npm run build)
```

### Coordinator request budget

The budget regression test counts coordinator operations from the Exposure and Tunnel reconcilers using fake clocks and clients. It covers standalone publication, profile-managed identity providers and healthy two-site failover. It measures three 30-minute windows, counts startup once and projects the remaining day using the higher rate from the two steady windows.

```sh
go test ./internal/controller -run '^TestCoordinatorDailyRequestBudget$' -count=1 -v
```

For the full simulated day, set `CFZT_COORDINATOR_BUDGET_FULL_DAY=1` and add `-timeout=30m`. The test logs per-operation counts. [Monitor live request rates](operations.md#coordinator-request-budget)

### Gateway API

The default controller suite uses local Gateway API fixtures. To run the same cases against the upstream standard CRDs after `make test` has installed envtest binaries, use `jq` and the repository's `setup-envtest`.

```sh
cfzt_gateway_dir="$(go mod download -json sigs.k8s.io/gateway-api@v1.5.1 | jq -r .Dir)"
KUBEBUILDER_ASSETS="$(bin/setup-envtest use -i --bin-dir "$PWD/bin" -p path)" \
  CFZT_GATEWAY_API_CRD_DIR="$cfzt_gateway_dir/config/crd/standard" \
  go test ./internal/controller -count=1 -ginkgo.focus='Gateway API sources'
```

For a packet-level test with an installed Gateway controller and an application, follow the Gateway examples and verify a public response before and after revoking the attachment. [Gateway API](gateway-api.md)

### HTTPS origin verification

The isolated connector module tests cloudflared's remote configuration parser and HTTPS transport against a local server. When updating the default connector image, update the pinned source revision in this module too.

```sh
(cd test/connector && go test -mod=readonly -count=1 ./...)
go test -race -count=1 ./internal/health
```

The health transport tests need a non-loopback interface and TCP 2001. For deployment verification, send a fresh public request during CA and certificate rotation and check a sibling hostname on the same tunnel. [Upgrade and rotation](https-origins.md#upgrade-and-rotation)

### Native path routing

The default envtest suite covers CRD admission, ingress ordering, Access staging and per-path health. The isolated connector command above exercises exact and prefix matching and JWT enforcement with the pinned cloudflared version. The live lifecycle's `HostnamePathRouting` case uses real HTTP and private-CA HTTPS origins. It checks public responses and route health, verifies Access challenges, audiences and ingress after changing and removing prefixes, and exercises Australia-only Bypass and mixed Bypass and Allow policies. Enable the case with `CF_SMOKE_FEATURES=1` as described below. [Path routing](path-routing.md)

## Live Cloudflare tests

Live tests create real DNS and Zero Trust resources. Use a dedicated account, test zone and disposable cluster. Reserve unused private-route CIDRs and make sure the zone's edge certificate covers the generated public hostnames. The wildcard fixtures check DNS and ingress configuration. Their nested names require additional certificate coverage for an HTTPS probe.

Copy `.env.live.example` to the ignored `.env.live` and fill in the following values. [Example configuration](../.env.live.example)

| Setting | Value |
| --- | --- |
| `CF_ACCOUNT_ID`, `CF_TEST_ZONE`, `CF_API_TOKEN` | Test account, DNS suffix and independent API token used by the harness for inspection and fixture changes. Grant access to tunnels and routes, Access apps and policies, and DNS for the test zone. |
| `CF_ZONE_ID` | Required when the harness token cannot list zones. |
| `CF_COORDINATOR_URL`, `CF_COORDINATOR_TOKEN`, `CF_COORDINATOR_SITE_ID` | Test Worker endpoint and authorized site credentials. Enable policy administration for this site. The Worker holds the management token and needs tunnel, Access, zone discovery and DNS permissions. |
| `CF_COORDINATOR_PEER_SITE_ID`, `CF_COORDINATOR_PEER_TOKEN`, `CF_SMOKE_FAILOVER_GROUP`, `CF_SMOKE_FAILOVER_HOSTNAME` | For the failover lifecycle, reserve a test-only group and empty hostname. Authorize both sites for the group and hostname, with force promotion. |
| `CF_SMOKE_ROUTE_CIDR`, `CF_SMOKE_ROUTE_CONFLICT_CIDR` | Use unused networks. The local defaults are `100.64.207.0/24` and `100.64.208.0/24`. |

Preflight uses Go and Cloudflare credentials to check access and create and remove a test policy. For lifecycle and failover, install Docker, kind, kubectl and Helm. The helper selects the named kind context, loads a locally built image and installs the chart. It prefers Colima when installed. Set `LOCAL_DOCKER_RUNTIME=docker` to keep the current Docker context. Avoid concurrent runs that share hostnames or routes. [Coordinator setup](../coordinator/README.md)

```sh
hack/live-cloudflare-local.sh preflight
hack/live-cloudflare-local.sh lifecycle
hack/live-cloudflare-local.sh failover
```

Set `CF_SMOKE_WILDCARD_ACCESS_OVERLAP=1` to test Access conflicts. To enable `CF_SMOKE_FEATURES=1`, use the helper's `up` command and install the Gateway API v1.5.1 standard CRDs before running `lifecycle`. The feature cases cover Gateway sources, profiles and [native path routing](#native-path-routing).

The feature lifecycle also runs `AccessIdentityProviders`. It checks an MFA rule round-trip and verifies that an unknown provider prevents Access application and DNS publication. With **Access: Identity Providers: Read** on both the harness and Worker tokens, it discovers an existing uniquely named provider, preferring OIDC, then Google Workspace, then One-Time PIN. If no eligible provider is available or the harness token lacks read access, the case logs that positive provider coverage was unavailable. With a provider, it checks a Login Methods rule, profile inheritance, an application override by UUID, and reset to account defaults. It checks unauthenticated browser challenges after publication. During the reset, the test stops its dedicated origin and waits 30 seconds after reading back the updated settings. It then checks both challenges before restoring the origin and again once the origin is healthy. [Verify sign-in with your provider](access.md#verify-authentication-changes)

Load the test settings in Bash. This check verifies an HTTPS configuration write by reading it back from Cloudflare without Kubernetes.

```sh
set -a
source .env.live
set +a
CF_SMOKE_HTTPS_ORIGIN=1 go test -tags=live ./test/live \
  -run '^TestCloudflareHTTPSOriginConfiguration$' -count=1 -timeout=5m -v
```

The coordinator smokes use the same `go test -tags=live ./test/live` invocation with the test name in `-run` and `-timeout=15m`. Use a disposable Worker, two authorized sites and a fresh `CF_EVIDENCE_GROUP` and empty `CF_EVIDENCE_HOSTNAME` for each run.

| Test | Opt-in and setup |
| --- | --- |
| `TestFailoverEvidence` | Set `CF_SMOKE_EVIDENCE=1`. |
| `TestHealthAwareFailover` | Set `CF_SMOKE_HEALTH_AWARE=1`. Add `CF_SMOKE_HEALTH_DNS=1` to test a real proxied CNAME transfer. |
| `TestSwitchover` | Set `CF_SMOKE_SWITCHOVER=1` and grant the source `switchover` permission. This case checks a rejected source endpoint. Verify a completed transfer with the connected two-site drill. [Planned switchover](switchover.md) |

The tests attempt cleanup after failures. After interruption, inspect Kubernetes and Cloudflare for resources matching the run ID and attempt. Verify deletion of test DNS, Access and tunnels and release of the test group before removing the Worker and running `hack/live-cloudflare-local.sh delete-cluster`. `down` also stops Colima when the helper uses it. [Cleanup](operations.md#remove-resources-safely)

For the disposable lifecycle fixture, the harness can clear stale registrations by connector client ID after the cloudflared DaemonSet and Pods have been absent for 60 seconds. The operator finalizes the tunnel deletion.

### Live smoke workflow

The `live smoke` workflow runs on eligible same-repository PRs from owners, members and collaborators. Fork and Dependabot PRs skip the live job. Maintainers can also dispatch it from a branch or tag. The job deploys a disposable Worker from the checkout, generates site credentials and groups, runs the smoke suite in kind and deletes the Worker. It serializes with the release live gate.

Configure `CF_ACCOUNT_ID` (or `CLOUDFLARE_ACCOUNT_ID`), `CF_API_TOKEN` and `CF_TEST_ZONE` for a test account with `workers.dev` enabled. Supply `CLOUDFLARE_API_TOKEN` with Workers Scripts Edit and Workers settings and subdomain read access. If omitted, `CF_API_TOKEN` also needs those permissions. Set `CF_ZONE_ID` and the route CIDR overrides if needed. [Live smoke workflow](../.github/workflows/live-smoke.yaml)

## Releases

Dispatch `release` from `main` with a version such as `0.2.3`. It checks generated files, code, security and Helm, tests the packaged candidate in kind, and runs live preflight, lifecycle and failover. It then builds and scans AMD64 and ARM64 images, publishes the image index and Helm chart, and creates the GitHub release. [Release workflow](../.github/workflows/release.yaml)

Use `dev-artifacts` for commit-pinned images and charts tagged `0.0.0-dev.sha-<short-sha>`. It publishes on pushes to `main`, manual dispatch, and branch pushes whose head commit message contains `[publish-dev]`. [Development artifacts workflow](../.github/workflows/dev-artifacts.yaml)

## Advisory reports

Use Trivy 0.75.0 on `PATH` or set `TRIVY` to its path. Reports go to `bin/security/` by default.

```sh
make security
make security-image IMG=cfzt-operator:live-local
make security-connector
```

`make security` checks Go modules, reachable source and dependencies. `make security-image` checks OS and library advisories on the operator image. To select a platform from a remote image index, set `SECURITY_IMAGE_PLATFORM=linux/amd64` or `linux/arm64`. Operator findings fail the checks. The connector report shows advisories for the pinned upstream cloudflared image on Linux AMD64. Its findings are advisory and appear in the weekly security workflow's summaries and artifacts. [Security workflow](../.github/workflows/security.yaml)
