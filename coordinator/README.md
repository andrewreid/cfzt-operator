# Cloudflare coordinator

Deploy one coordinator per Cloudflare account. Every site in that account uses the same Worker URL and its own bearer token. The Worker uses a SQLite Durable Object named by account ID. Keep the Worker name, Durable Object binding, class and migration history when updating it. Those settings identify the durable ownership records and epochs.

## Deploy

From this directory, install the Wrangler version in the lockfile and check the bundle locally.

```sh
npm ci
npm test
WRANGLER_SEND_METRICS=false npm run build
```

Use a Wrangler credential with permission to deploy Workers in this account. Set `CLOUDFLARE_ACCOUNT_ID` to the account ID. Create a separate Worker runtime API token scoped to this account and the zones it manages. Grant Cloudflare Tunnel edit and add Zone Read and DNS Edit for managed DNS, Access Apps and Policies Edit for Access, and private network route permissions where used. See the permissions in the project README. Store the runtime token as `CF_API_TOKEN` in Wrangler. A site receives only its coordinator token.

Generate a high-entropy token and its SHA-256 digest for each site. Give the first line to the site as `coordinatorToken` in its Kubernetes credentials Secret. Put the second line in that site's Worker configuration entry.

```sh
node -e 'const {createHash, randomBytes} = require("node:crypto"); const token = randomBytes(32).toString("base64url"); console.log(token); console.log(createHash("sha256").update(token).digest("hex"))'
```

Store the site configuration as the `SITES_JSON` Worker secret. Use an array of entries like the example below. `suffixes` authorizes the exact suffix and DNS names below it, including a leading-label wildcard. `policyAdmin` grants account policy management, `force` grants emergency promotion for permitted groups, `switchover` lets a primary initiate a planned transfer, and `groupAdmin` grants the ability to retire a permitted group's hostname reservation. Each is optional and defaults to `false`. To change a site's token, update its digest and the Kubernetes Secret together. Restart the deployment if its configured site ID or coordinator endpoint changes. [Configure failover group access](#failover-group-access)

```json
[
  {
    "id": "home",
    "tokenSHA256": "<64 lowercase hexadecimal characters>",
    "suffixes": ["example.com"],
    "groups": ["media-dr"],
    "policyAdmin": true,
    "force": true,
    "groupAdmin": true
  },
  {
    "id": "backup",
    "tokenSHA256": "<a different SHA-256 digest>",
    "suffixes": ["media.example.com"],
    "groups": ["media-dr"],
    "force": true
  }
]
```

Deploy the Worker, then install the runtime secrets with Wrangler's prompted input. Use the same `--var` on subsequent deploys. The Worker returns an error until configuration and runtime secrets are in place.

```sh
npm exec wrangler -- deploy --var "ACCOUNT_ID:$CLOUDFLARE_ACCOUNT_ID"
npm exec wrangler -- secret put CF_API_TOKEN
npm exec wrangler -- secret put SITES_JSON
```

Use the deployed HTTPS URL for `--coordinator-url` or Helm `coordinator.url`. Set the operator site ID to its entry's `id` and configure its Kubernetes Secret with `accountId` and `coordinatorToken`.

For [planned switchovers](../docs/switchover.md), grant `"switchover": true` explicitly on each initiating site. The Worker verifies the managed CNAME and requests `/.well-known/cfzt-site` at the public hostname before and after transfer. For protected endpoints, configure the optional hostname-to-service-token mapping in `SWITCHOVER_ACCESS_JSON` with `npm exec wrangler -- secret put SWITCHOVER_ACCESS_JSON`. Use separate credentials scoped to verification and follow the endpoint contract in the runbook.

### Failover group access

Use `"groups": []` for a standalone site or list concrete group IDs such as `"groups": ["media-dr"]` to limit which groups a site can join. To let trusted sites add failover groups through GitOps without updating the Worker secret for each group, set `"groups": ["*"]` on each participating site. `"*"` must be the sole entry. The Worker rejects partial patterns such as `"media-*"` and lists mixing `"*"` with other entries. Invalid `SITES_JSON` makes the coordinator unavailable to every site in the account.

For example, set `"groups": ["*"]` on both `home` and `backup` above, then apply an Exposure with `spec.failover.group: media-dr` and `spec.hostname: media.example.com` to both clusters. Each Exposure still needs a concrete group ID that is a lowercase RFC 1123 label of 3–63 characters. Group IDs are account-wide. Reuse an ID only for members of the same failover group on the same hostname. A wildcard grants access to every group on the site's allowed hostname suffixes, including future groups. Grant it only to sites you trust with that scope. The hostname suffixes and separate `policyAdmin`, `force`, `switchover`, and `groupAdmin` permissions still apply.

Deploy a Worker version that supports wildcard groups before updating `SITES_JSON`. Before downgrading to an older Worker, replace each wildcard entry with the full list of concrete group IDs that site needs. Keep every ID created under wildcard access in at least one explicit list to preserve its standalone UID protection on the older Worker.

## First publication with Access

Upgrade the coordinator before upgrading operators that publish managed DNS for Access-enabled Exposures. The operator uses the new protected DNS operations and requires coordinator support before it can publish. [Coordinator contract](../docs/coordinator.md#protected-dns-publication)

The first managed CNAME points to the disconnected target `00000000-0000-0000-0000-000000000000.cfargotunnel.com` while Access settles. The Exposure reports `Ready=False` with reason `AccessPending`, and `status.cloudflare.dnsRecordId` stays empty during this wait. The coordinator reads back the owned Access apps, waits at least 30 seconds, and for supported browser login paths requires the expected Access login redirect before pointing DNS at the workload tunnel. The Worker observes its own request path through Cloudflare. Access enforcement can converge at different times elsewhere. DNS managed outside the operator and changes to already published CNAMEs are outside this first-publication gate.

If `AccessPending` persists, inspect the owned Access apps and their policy bindings, and confirm the temporary CNAME is proxied. For a host that requires a browser login probe, check that its Cloudflare zone is active, unpaused, and configured as a full zone with no separate delegation for the hostname. Check that Cloudflare has issued a covering edge certificate and request the browser login path over HTTPS with no cookies or credentials and redirect following disabled. Expect HTTP 302 to the Access login URL for the hostname. Leave the temporary CNAME in place while diagnosing the delay. A DNS write error after an operator upgrade warrants checking the deployed Worker version and its DNS and Access permissions.

## Migrate

Stop every previous direct API writer for the account before handing ownership to the coordinator. List each existing failover group explicitly for its participating sites before starting operators. This reserves the group ID against use as a standalone Exposure UID until the coordinator records the group. Verify that all members of each group have matching hostname, policy and lease duration. Existing shared DNS and Access resources can be reconciled when their ownership markers match. If a group is already serving, bring up the intended owner first and verify ownership and public state before enabling its peer. Use a new force token for Manual groups. If you want wildcard access, enable it after the coordinator has recorded the existing groups. Retire old TXT records separately after confirming the migration.

Legacy tunnels and account policies require explicit administrator import grants, using the exact site ID, Kubernetes UID and live resource name. Allow each existing operator-managed DNS or Access feature to reconcile while its permissions and configuration are still present. For resources created before migration, keep the Kubernetes ownership status available for cleanup, or independently verify that the expected DNS and Access resources are absent before removing the older configuration. [Migration procedure](MIGRATION.md)

## Retire or move a reservation

Deleting a standalone Exposure releases its hostname after the coordinator verifies cleanup. A newly created Exposure can then claim the hostname. A released UID cannot claim it again. Deleting the current owner of a failover group releases its lease after cleanup. The coordinator retains the epoch and group reservation so another configured member of the same group can acquire safely.

To give a released hostname to another group or a standalone Exposure, first stop reconciling the old group and clean up its managed DNS and Access resources. A group administrator can execute `Groups.Unreserve` once the lease has been released or expired. Set both checks for features used before migration so that old assets are included. The Worker always verifies resource families it recorded. If the API credential lacks permissions for an unused feature, omit that feature's check. A successful unreserve retires the old group and hostname pairing. Use a new group ID to reuse that hostname in a future failover group.

Send this envelope as an authorized `POST /v1/execute` request to the coordinator using the administrator site's bearer token. `UID` in this administrative request is an operation label. Use the actual account, site, hostname and group values.

```json
{
  "AccountID": "<account-id>",
  "SiteID": "home",
  "Op": "Groups.Unreserve",
  "Scope": {
    "Kind": "Exposure",
    "UID": "group-retirement",
    "Hostname": "media.example.com",
    "Group": "media-dr"
  },
  "Input": { "CheckDNS": true, "CheckAccess": true }
}
```

## Failure handling

The coordinator serializes operations for an account through a bounded queue. Lease decisions and inspections have reserved queue space and get priority for up to four consecutive operations. A group acquisition can wait behind a Cloudflare request that has already started. Each later public write checks the current ownership epoch. An expired last owner can delete its shared resources until another acquisition replaces its epoch. Reconciliation reads live Cloudflare state before retrying an ambiguous mutation. Cloudflare's management API applies writes externally, so a request whose response was interrupted can still finish there. Verify public state after control-plane interruptions and keep application-level writer fencing where the workload needs it.
