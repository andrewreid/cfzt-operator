# Install cfzt-operator

This walkthrough sets up the first cluster in a Cloudflare account. For an existing installation, see [Upgrade](#upgrade). If another cluster already uses the account's Worker, [register a new site](../coordinator/README.md#configure-sites) there and skip Worker deployment.

## Before you begin

- Check `kubectl config current-context`. Use Kubernetes 1.27 or later and an identity that can install CRDs and cluster RBAC.
- Install Helm 3, Git, Bash and Node.js 24 with npm.
- Allow outbound HTTPS from the operator to the Worker. The `cloudflared` pods need connectivity to Cloudflare Tunnel and your workloads.
- Choose a zone you control. Replace `example.com` throughout these guides. The examples use site `home` and namespace `cfzt-system`.

## Deploy the coordinator

Clone the release source and enter its repository root. Keep the same shell for the Worker and Kubernetes steps.

```sh
git clone --branch v0.5.2 https://github.com/andrewreid/cfzt-operator.git
cd cfzt-operator
```

Open [Deploy the Worker](../coordinator/README.md#deploy-the-worker) and run its commands from the cloned repository. Return here when you have set `CLOUDFLARE_ACCOUNT_ID` and `COORDINATOR_URL` and saved the site token to `$CFZT_SETUP_DIR/home.token`.

## Install the chart and site credentials

Create `cloudflare-credentials` in the namespace where the tunnel's connectors will run. Its `accountId` and `coordinatorToken` keys give this operator access as `home`.

```sh
kubectl create namespace cfzt-system --dry-run=client -o yaml | kubectl apply -f -
kubectl -n cfzt-system create secret generic cloudflare-credentials \
  --from-literal="accountId=${CLOUDFLARE_ACCOUNT_ID:?}" \
  --from-file="coordinatorToken=${CFZT_SETUP_DIR:?}/home.token"
```

After creating the Secret, keep any token backup in your secret store and remove the temporary file with `rm -- "$CFZT_SETUP_DIR/home.token"`. Keep a secure copy of the site configuration for future edits.

Helm installs the CRDs on first install. The chart version `0.5.2` runs operator image `v0.5.2`.

```sh
helm install cfzt-operator oci://ghcr.io/andrewreid/charts/cfzt-operator \
  --version 0.5.2 --namespace cfzt-system \
  --set-string site.id=home --set-string "coordinator.url=${COORDINATOR_URL:?}" \
  --wait --timeout 5m
```

## Create and verify the tunnel

Apply the cluster-scoped `CloudflareTunnel`. The `cloudflared.namespace` setting locates the credentials Secret and the connector namespace.

```sh
kubectl apply -f - <<'YAML'
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareTunnel
metadata:
  name: homelab
spec:
  tunnelName: homelab
  credentialsSecretRef:
    name: cloudflare-credentials
  cloudflared:
    namespace: cfzt-system
YAML

kubectl wait --for=condition=Ready cloudflaretunnel/homelab --timeout=5m
kubectl get cloudflaretunnel homelab
kubectl -n cfzt-system rollout status daemonset/cloudflared-homelab --timeout=5m
```

Check for `Ready=True`, a populated tunnel ID, and ready connectors. If reconciliation stalls, inspect the tunnel conditions and operator logs.

```sh
kubectl describe cloudflaretunnel homelab
kubectl -n cfzt-system logs -l app.kubernetes.io/instance=cfzt-operator --tail=100
```

Next, [publish a hostname](publish.md) through `homelab`.

## Upgrade

If your operators still use DNS TXT leases or direct Cloudflare credentials, follow the [migration procedure](../coordinator/MIGRATION.md) before starting upgraded operators.

1. Check out the source tag that matches the target chart. [Update the account's Worker](../coordinator/README.md#upgrade-the-worker) before updating any operators. Preserve its Durable Object state, Worker secrets, and site identities.
2. Apply the CRDs from the target chart on every cluster. Helm skips CRD upgrades. If upgrading to v0.7.0 with the namespaced profile CRD installed, follow the [Exposure profile migration](#migrate-exposure-profiles-for-v070) for this step. Upgrade the chart and its RBAC with the same version, retaining your release name, namespace, and configured site ID and coordinator URL. These commands upgrade the example release to `0.5.2`.

   ```sh
   helm show crds oci://ghcr.io/andrewreid/charts/cfzt-operator --version 0.5.2 \
     | kubectl apply --server-side -f -
   helm upgrade cfzt-operator oci://ghcr.io/andrewreid/charts/cfzt-operator \
     --version 0.5.2 --namespace cfzt-system --wait --timeout 5m
   ```

3. Verify tunnel and connector readiness on each cluster. For existing Exposures, verify `Ready`, the managed DNS target, and the expected public response and Access enforcement.

For the [identity provider settings planned for v0.7.0](access.md#choose-identity-providers), grant the matching Worker's runtime token **Account / Access: Identity Providers: Read** before using either provider names or UUIDs.

Keep explicit group lists during the upgrade. To switch to wildcard groups or downgrade a Worker that uses them, follow [Failover group access](../coordinator/README.md#failover-group-access).

### Migrate Exposure profiles for v0.7.0

v0.7.0 makes `CloudflareExposureProfile` cluster-scoped. Kubernetes treats CRD scope as immutable. On each cluster with the old `Namespaced` CRD, replace it even if it has no profiles. Check the installed scope with `kubectl get crd cloudflareexposureprofiles.cfzt.reid.ee -o jsonpath='{.spec.scope}'`.

1. Save the desired profile manifests and remove `metadata.namespace` from each. Use `kubectl get cloudflareexposureprofiles.cfzt.reid.ee -A` to inventory existing profiles. Give distinct profiles unique cluster-wide names and review every Exposure's `spec.profileRef.name`. A formerly unresolved name can now match a profile from another namespace. Keep CA ConfigMaps in the namespaces of their consuming Exposures.
2. After updating the Worker, pause the operator and any GitOps sync of the affected resources if profiles are in use. Run `kubectl delete crd cloudflareexposureprofiles.cfzt.reid.ee`. This deletes every existing profile on the cluster. A running operator can withdraw routes while their profiles are missing.
3. Apply all CRDs from the v0.7.0 chart, apply the prepared profiles and updated Exposure references, then upgrade the operator chart. Resume reconciliation with the updated manifests and verify that consuming Exposures are `Ready` and their hostnames respond as expected.
