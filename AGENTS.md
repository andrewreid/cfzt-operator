# cfzt-operator

This Go/Kubebuilder operator publishes workloads through Cloudflare Tunnel and Access. Prioritise safe, predictable reconciliation and keep the custom resource interface small.

## Where to look

- [spec.md](spec.md) defines the product scope and architecture decisions. Read the sections relevant to the task and verify current behaviour in code and tests. Surface conflicts with an existing decision before changing it.
- [docs/plan.md](docs/plan.md) records implementation progress. Use it when resuming planned work.
- [docs/testing.md](docs/testing.md) describes local envtest, deployment checks, and live Cloudflare smoke tests. The [Makefile](Makefile) and [CI workflows](.github/workflows/) define the commands.
- Start with `api/v1alpha1/` for the CRDs, `internal/controller/` for reconciliation, `internal/cloudflare/` for the SDK boundary and fake, and `charts/cfzt-operator/` for deployment.

## Change safely

- Keep changes scoped to the requested outcome. Prefer existing patterns and small, direct changes. For broad or risky work, identify the affected contracts and verification early. Use independent review where it can catch meaningful risks.
- Keep reconciliation idempotent through retries, drift, and partial failures. Establish ownership before changing or deleting Cloudflare resources. Leave foreign resources alone and make conflicts visible in status. Keep deletion behind finalizers and preserve dependency checks.
- The tunnel reconciler owns the full ingress document. Exposure changes enqueue the tunnel. Preserve leader election and the ownership rules for shared DNS and Access state during failover.
- Keep Cloudflare operations behind `internal/cloudflare`. Use the fake for local tests and cover changed reconciliation behaviour through envtest, particularly ownership, conflicts, and cleanup.
- Keep changes reviewable and submit them through a PR. The `main` branch is protected.

## Verify changes

- Use `make test` for code changes. It runs the unit and Kubernetes envtest suites without live Cloudflare credentials.
- For API changes, run `make manifests generate` and `make helm-sync-crds` and include the resulting generated files. Use `make pre-push` to run the full local PR gate.
- For changes that affect real Cloudflare behaviour, use the documented live smoke workflow with a dedicated test account and cluster when available. Report which checks ran and any limits on verification.
