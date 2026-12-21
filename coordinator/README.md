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

Store the site configuration as the `SITES_JSON` Worker secret. Use an array of entries like the example below. `suffixes` authorizes the exact suffix and DNS names below it, including a leading-label wildcard. Use `groups: []` for a standalone site. `policyAdmin` grants account policy management, `force` grants emergency promotion for permitted groups, `switchover` lets a primary initiate a planned transfer, and `groupAdmin` grants the ability to retire a permitted group's hostname reservation. Each is optional and defaults to `false`. To change a site's token, update its digest and the Kubernetes Secret together. Restart the deployment if its configured site ID or coordinator endpoint changes.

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

## Migrate

Stop every previous direct API writer for the account before handing ownership to the coordinator. Configure every existing failover group before starting operators. The coordinator reserves a group ID against use as a standalone resource UID. Verify that all members of each group have matching hostname, policy and lease duration. Existing shared DNS and Access resources can be reconciled when their ownership markers match. If a group is already serving, bring up the intended owner first and verify ownership and public state before enabling its peer. Use a new force token for Manual groups. Retire old TXT records separately after confirming the migration.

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
