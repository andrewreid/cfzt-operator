# Cloudflare coordinator

Deploy one coordinator Worker per Cloudflare account, including single-site installs. Each cluster uses the same HTTPS URL and a distinct site ID and bearer token. A SQLite Durable Object stores ownership records and epochs.

## Deploy the Worker

Run these steps in a Bash shell from the root of the source checkout matching your operator release. This setup writes a new, single-site `SITES_JSON`. For an existing Worker, [configure sites](#configure-sites) or [upgrade the Worker](#upgrade-the-worker).

Enable the account's `workers.dev` subdomain. Authenticate Wrangler with `npm exec wrangler -- login` after installing dependencies below, or supply a deployment token through the `CLOUDFLARE_API_TOKEN` environment variable. A deployment token needs **Workers Scripts Edit** for this account and must be able to read Worker settings and the account's `workers.dev` subdomain.

Create a separate API token for the Worker's runtime. Scope it to this Cloudflare account and the zones where it will manage records.

| Scope | Permission | When needed |
| --- | --- | --- |
| Account | Cloudflare Tunnel: Edit | Always, including private-network routes |
| Account | Access: Apps and Policies: Edit | Managing Access apps or reusable policies |
| Account | Access: Identity Providers: Read | Resolving identity provider names or UUIDs for application authentication and Login Methods rules |
| Zone | Zone: Read | Resolving zones for managed DNS |
| Zone | DNS: Edit | Managing DNS records |

For the publishing example, grant Tunnel Edit, Apps and Policies Edit, Zone Read, and DNS Edit. [Publish a hostname](../docs/publish.md)

Grant Identity Providers Read when using `authentication.allowedIdPs` or `loginMethod`, including references written as UUIDs. Configure the providers separately in Cloudflare Zero Trust. [Choose identity providers](../docs/access.md#choose-identity-providers)

```sh
cd coordinator
npm ci
```

Run each prompt on its own and enter the requested value before continuing.

```sh
IFS= read -r -p 'Cloudflare account ID: ' CLOUDFLARE_ACCOUNT_ID && export CLOUDFLARE_ACCOUNT_ID
```

```sh
IFS= read -r -p 'Site hostname suffix: ' CFZT_SUFFIX
```

Generate the site credential for `home`. The private token file holds the exact token bytes. The JSON records its digest for authentication.

```sh
CFZT_SETUP_DIR=$(mktemp -d)
node --input-type=module - "${CFZT_SETUP_DIR:?}" "${CFZT_SUFFIX:?}" <<'JS'
import { createHash, randomBytes } from 'node:crypto';
import { writeFileSync } from 'node:fs';
import { join } from 'node:path';

const [directory, suffix] = process.argv.slice(2);
const token = randomBytes(32).toString('base64url');
const tokenSHA256 = createHash('sha256').update(token).digest('hex');
const sites = [{ id: 'home', tokenSHA256, suffixes: [suffix], groups: [] }];

writeFileSync(join(directory, 'home.token'), token, { mode: 0o600 });
writeFileSync(join(directory, 'sites.json'), JSON.stringify(sites), { mode: 0o600 });
JS
```

Deploy from `coordinator/`. Run the `CF_API_TOKEN` command on its own and enter the runtime token when prompted.

```sh
npm exec wrangler -- deploy --var "ACCOUNT_ID:${CLOUDFLARE_ACCOUNT_ID:?}"
```

```sh
npm exec wrangler -- secret put CF_API_TOKEN
```

```sh
npm exec wrangler -- secret put SITES_JSON < "${CFZT_SETUP_DIR:?}/sites.json"
```

Enter the deployed HTTPS origin at this prompt.

```sh
IFS= read -r -p 'Deployed coordinator HTTPS origin: ' COORDINATOR_URL
```

Resume [Install the chart and site credentials](../docs/install.md#install-the-chart-and-site-credentials).

## Configure sites

`SITES_JSON` contains all site entries. Keep a secure copy for edits. Each site needs a unique `id` and token. Store the raw token in that site's Kubernetes Secret as `coordinatorToken` and its lowercase SHA-256 digest in `tokenSHA256`. To connect a second cluster, [add a backup site](#add-a-backup-site) to the existing array.

This example grants two trusted sites wildcard group access within the `jellyfin.example.com` suffix. Replace the two digest placeholders with each site's distinct 64-character lowercase hexadecimal digest.

```json
[
  { "id": "home", "tokenSHA256": "HOME_TOKEN_DIGEST", "suffixes": ["jellyfin.example.com"], "groups": ["*"] },
  { "id": "backup", "tokenSHA256": "BACKUP_TOKEN_DIGEST", "suffixes": ["jellyfin.example.com"], "groups": ["*"] }
]
```

`suffixes` authorizes each exact DNS suffix and its subdomains, including hostnames with a leading-label wildcard. Use plain DNS names in the suffix list. The optional flags default to `false`.

| Flag | Grants |
| --- | --- |
| `policyAdmin` | Manage reusable Access policies |
| `force` | Request emergency promotion for authorized groups |
| `switchover` | Initiate a planned transfer from the primary site |
| `groupAdmin` | [Retire a group's reservation](../docs/failover.md#retire-a-group) |

Save the full revised array as `sites.json` in your private directory and set `CFZT_SETUP_DIR` to that directory. From `coordinator/`, upload with `npm exec wrangler -- secret put SITES_JSON < "${CFZT_SETUP_DIR:?}/sites.json"`. Invalid configuration blocks every site. Coordinate changes to a site's token digest and Kubernetes Secret because only one digest per site is active. Restart the operator if its site ID or coordinator URL changes.

For [planned switchovers](../docs/switchover.md), explicitly grant `switchover` to each initiating site. If Access protects the verification endpoint, use the runbook's hostname-to-service-token mapping in the optional `SWITCHOVER_ACCESS_JSON` Worker secret.

### Configure Access for path routing

The Worker normally learns the Access team name from a browser login challenge. If an account uses deny-only or Service Auth applications without a discoverable login challenge, set `ACCESS_TEAM_NAME` to the lowercase team name in `<team>.cloudflareaccess.com`. Any observed team must match the configured name.

To allow an explicit `public: true` prefix, set `PUBLIC_BYPASS_POLICY_ID` to the UUID of a reusable Bypass policy in this account. Its only Include selector must be Everyone. Leave Exclude and Require empty and disable approval. The Worker verifies these rules before binding and verifying public applications. Omit this setting to disallow public overrides on Access-enabled Exposures. Run the applicable commands in `coordinator/` and enter the requested values.

```sh
npm exec wrangler -- secret put ACCESS_TEAM_NAME
npm exec wrangler -- secret put PUBLIC_BYPASS_POLICY_ID
```

Conditional Bypass uses a routed policy binding marked `bypass: true` and needs no `PUBLIC_BYPASS_POLICY_ID` setting. The Worker verifies the live reusable policies before permitting ingress without a JWT for that application. [Conditional Bypass example](../docs/path-routing.md#allow-anonymous-access-from-australia)

[Path routing guide](../docs/path-routing.md) · [Protected path publication](../docs/coordinator.md#protected-path-publication)

### Add a backup site

From `coordinator/`, generate a separate token for `backup` and print its digest. Keep the token file private.

```sh
CFZT_SETUP_DIR=$(mktemp -d)
node --input-type=module - "${CFZT_SETUP_DIR:?}/backup.token" <<'JS'
import { createHash, randomBytes } from 'node:crypto';
import { writeFileSync } from 'node:fs';

const token = randomBytes(32).toString('base64url');
writeFileSync(process.argv[2], token, { mode: 0o600, flag: 'wx' });
console.log(createHash('sha256').update(token).digest('hex'));
JS
```

Copy the complete current `SITES_JSON` array into `$CFZT_SETUP_DIR/sites.json` and append the `backup` entry using its new digest. Preserve every existing entry and digest. For the failover example, authorize `media-dr` and a suffix covering `jellyfin.example.com` on both sites. Keep any existing wildcard group setting. Use the upload command above for the existing Worker and save the updated array.

[Install the chart and site credentials](../docs/install.md#install-the-chart-and-site-credentials) on the backup cluster. Verify its kubeconfig context and use `kubectl --context backup` and `helm --kube-context backup` if it is named `backup`. Substitute `backup.token` and `site.id=backup`, keeping the existing account ID, Worker URL, and chart version. Remove the temporary token file after storing the credential.

### Failover group access

Use `"groups": []` for a standalone site or list group IDs such as `"groups": ["media-dr"]`. For trusted sites that can join any group within their allowed suffixes, including future groups, use `"groups": ["*"]`. The full wildcard must be the sole entry. Partial patterns such as `"media-*"` are invalid. Suffix restrictions and the separate permission flags still apply.

For example, authorize `media-dr` in both `home` and `backup` and allow `jellyfin.example.com` on both. Each Exposure uses `spec.failover.group: media-dr` and `spec.hostname: jellyfin.example.com`. Use a concrete lowercase RFC 1123 label of 3–63 characters. Group IDs are account-wide. Reuse an ID only within the same group on the same hostname. See [Configure failover](../docs/failover.md#configure-both-clusters).

Deploy the v0.5.2 Worker before adding wildcard entries. Before downgrading to a Worker without wildcard support, replace each wildcard with the site's full list of group IDs. Keep every ID created under wildcard access in at least one explicit list to preserve its protection against reuse as a standalone Exposure UID.

## Upgrade the Worker

Use the target release checkout and the existing account, Worker name, Durable Object binding, class, and migration history. Keep the site configuration and runtime secrets. From the target checkout's `coordinator/` directory, with `CLOUDFLARE_ACCOUNT_ID` set to the existing account ID, run the same deployment command.

```sh
npm ci
npm exec wrangler -- deploy --var "ACCOUNT_ID:${CLOUDFLARE_ACCOUNT_ID:?}"
```

For path routing and conditional Bypass, deploy the compatible Worker before applying the Exposure and Tunnel CRDs and upgrading the operator. For the identity provider settings planned for v0.7.0, deploy the matching Worker before applying the Exposure, ExposureProfile, and AccessPolicy CRDs and upgrading the operator. [Upgrade procedure](../docs/install.md#upgrade) · [Protected DNS publication](../docs/access.md#first-publication-and-recovery)
