# Import existing Cloudflare resources

Follow the operator [migration procedure](../README.md#migration-from-the-dns-lease-release) for the cutover. Keep the existing Kubernetes objects so their UIDs and status IDs are available. Stop the old operators before allowing the coordinator and upgraded operators to manage these resources.

## Tunnels

For each `CloudflareTunnel` with a Cloudflare tunnel to preserve, read `.metadata.uid` and `.status.tunnelId`. Verify the tunnel ID and its current name in the Cloudflare account, including any legacy name. Use the site ID configured for the cluster that owns the tunnel. Each Cloudflare tunnel ID has one owner tuple.

Set the Worker secret `TUNNEL_MIGRATIONS_JSON` to a JSON array of those tuples. Use the name Cloudflare currently reports.

```json
[
  {"id":"existing-cloudflare-tunnel-id","site":"home","uid":"existing-kubernetes-tunnel-uid","name":"current-cloudflare-tunnel-name"}
]
```

From `coordinator/`, apply the verified entries before starting the upgraded operators.

```bash
npx wrangler secret put TUNNEL_MIGRATIONS_JSON < /path/to/tunnel-imports.json
```

The first authorized lookup verifies the live Cloudflare ID, exact name and remote management mode and records the site and Kubernetes UID in the Durable Object. A reconciler can then rename a legacy tunnel and keep its ID, so its connectors, DNS targets and private routes can keep using it. If the tunnel ID is missing from Kubernetes status, find and verify the Cloudflare ID and restore it on the existing CR after configuring the import. A status patch alone cannot authorize import. Verify each tunnel returns to `Ready=True` before removing the tunnel import secret with `npx wrangler secret delete TUNNEL_MIGRATIONS_JSON`. Removing the secret leaves the imported bindings in durable storage.

## Private-network routes

Import their target tunnels first. Preserve each `CloudflareTunnelRoute` UID and status route ID. The coordinator verifies the live route belongs to a tunnel bound to the authenticated site, and that the comment carries the existing `managed-by=cfzt source-uid=<CloudflareTunnelRoute UID>` marker. Routes with a foreign or missing marker produce a conflict. Verify route reconciliation before removing the migration secret. A tunnel with active private routes is protected from deletion.

## Access policies

Choose one site with policy administration permission for each operator-managed reusable policy. Preserve the owner `CloudflareAccessPolicy` UID and status policy ID. Verify the live Cloudflare policy ID and the exact managed name ending in `-cfzt`. Set the optional Worker secret `POLICY_MIGRATIONS_JSON` using the same array shape as the tunnel import, with the policy ID, administrative site ID, owning policy CR UID and live policy name in each entry.

```bash
npx wrangler secret put POLICY_MIGRATIONS_JSON < /path/to/policy-imports.json
```

Verify reconciliation on the administrative site before removing the policy import secret with `npx wrangler secret delete POLICY_MIGRATIONS_JSON`. Other sites can reference the existing policy by UUID in their Exposure configuration.

## Incomplete creation and deletion

Keep the Durable Object storage during upgrades and credential rotation. If a tunnel, private route or Access policy is deleted in Kubernetes before its Cloudflare ID reaches status, the finalizer uses the coordinator's recorded ownership or pending create. The coordinator checks live identity and applicable dependencies before deleting. If Cloudflare has not confirmed a pending create and the coordinator cannot find its result, the finalizer stays in place and retries. Check Cloudflare and the coordinator state before manually removing a finalizer.
