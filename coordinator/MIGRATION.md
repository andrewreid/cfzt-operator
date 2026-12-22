# Migrate from direct Cloudflare writes

Use this procedure for installations that predate the coordinator, including sites that elected failover owners through DNS TXT leases. Keep the existing Cloudflare tunnels, connector DaemonSets, and tunnel token Secrets running during the cutover.

## Stop legacy writers

1. Pause automated changes. Back up manifests and preserve the CRs, their UIDs, and status. Record the Cloudflare account, site IDs, tunnel, route, and policy IDs, live CNAME targets, Access applications, and the site serving each failover group.
2. Stop every legacy operator Deployment for the account before starting any upgraded operator. Clear historical `cfzt.reid.ee/force-promote` annotations from Git and live Exposures.
3. [Deploy the coordinator](README.md#deploy-the-worker) at the target release. Give each cluster its own site token. List every existing failover group explicitly for its participating sites before any operator starts. This reserves the group ID against reuse as a standalone Exposure UID. Check that members agree on hostname, promotion policy, and lease duration. Designate one owner site with `policyAdmin` for each managed reusable policy.

## Grant imports

For each existing tunnel, use the Cloudflare ID in `.status.tunnelId`, the owning CR's `.metadata.uid`, the owning site ID, and the exact live Cloudflare name, including any legacy name. Verify that the tunnel is remotely managed. If the status ID is missing, verify the live ID and restore it on the existing CR after configuring the import. The coordinator requires an import grant even when the Kubernetes status contains the right ID.

For each managed reusable policy, use its `.status.policyId`, the owning CR's `.metadata.uid`, the designated admin site ID, and the exact live name ending in `-cfzt`. Other sites can reference the existing policy UUID in their Exposures.

Write a JSON array per resource type, with one entry per verified resource. Substitute its actual values in the entry below.

```json
[
  { "id": "cloudflare-resource-id", "site": "home", "uid": "owning-kubernetes-uid", "name": "exact-live-name" }
]
```

From the target checkout's `coordinator/` directory, use the relevant command for each file you prepared. Keep the files in a private directory and set `CFZT_IMPORT_DIR` to that directory.

```sh
npm exec wrangler -- secret put TUNNEL_MIGRATIONS_JSON < "${CFZT_IMPORT_DIR:?}/tunnel-imports.json"
npm exec wrangler -- secret put POLICY_MIGRATIONS_JSON < "${CFZT_IMPORT_DIR:?}/policy-imports.json"
```

The first authorized lookup verifies live identity and records ownership. A tunnel can then acquire its current managed name while keeping the same ID. Private-network routes use their imported tunnel and existing `managed-by=cfzt source-uid=<route CR UID>` comment marker. Preserve route UIDs and status IDs.

## Start and verify each site

1. [Apply the target CRDs](../docs/install.md#upgrade) and create a new [site credentials Secret](../docs/install.md#install-the-chart-and-site-credentials) under an unused name. Update the credential references on existing tunnels and managed policies. Remove the old Cloudflare management credentials from cluster access.

   Before running the first Helm upgrade, add `site.id` and `coordinator.url` to each site's existing values file. Legacy releases have no values to carry forward for these two required settings. For example, use the following values for `home`, substituting your Worker URL. Pass the updated file with `-f` on upgrade.

   ```yaml
   site:
     id: home
   coordinator:
     url: https://cfzt-coordinator.example.workers.dev
   ```

2. If the same site serves all groups, upgrade that site first. If primaries differ across groups, set `promotionPolicy: Manual` for those groups **at every site before starting any upgraded operator**. Otherwise the first operator can claim an unassigned group. Grant `force` to the intended owners and use [a new promotion token](../docs/failover.md#force-a-promotion) for each Manual group.

   For the example release on the `home` cluster, check your Kubernetes context and run the upgrade with the complete updated values file.

   ```sh
   helm upgrade cfzt-operator oci://ghcr.io/andrewreid/charts/cfzt-operator \
     --namespace cfzt-system --version 0.5.2 -f home-values.yaml --wait --timeout 5m
   ```

3. Verify the intended owner, live CNAME target, Access enforcement, and public endpoint before starting peers or reenabling automatic promotion. The coordinator reuses shared resources with matching ownership markers. Keep DNS and Access features and permissions in place until their existing managed resources reconcile. Preserve the recorded ownership status for later cleanup, or independently verify that the resources are absent before removing their configuration.
4. Confirm tunnels, private routes, and policies have reconciled, then remove the temporary grants with `npm exec wrangler -- secret delete TUNNEL_MIGRATIONS_JSON` and `npm exec wrangler -- secret delete POLICY_MIGRATIONS_JSON` as applicable. The bindings remain in durable storage. Enable wildcard groups only after the coordinator has recorded existing groups. Retire the old TXT records separately after verifying their ownership.

## Roll back

Stop every upgraded operator. Inspect live DNS, Access, tunnels and the coordinator's last owner for each group. Reconcile the legacy TXT leases with the intended routing and restore the legacy management credentials and Secret references before restarting legacy operators. Keep the connectors running throughout.
