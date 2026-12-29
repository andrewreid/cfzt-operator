# Planned switchover

Move a HealthAware Exposure from a live primary to a specific standby, such as before upgrading the `home` cluster. Complete any application or database recovery and writer fencing needed at the destination before transferring traffic. [Health-aware failover](health-aware-failover.md)

## Prepare both sites

1. Upgrade the coordinator, then explicitly apply the current CRDs on both clusters, including `cloudflarefailoverrequests.cfzt.reid.ee`. Upgrade the operators and their RBAC. Keep the Durable Object namespace and site identities. [Upgrade procedure](install.md#upgrade)
2. Set `"switchover": true` on the initiating site's `SITES_JSON` entry. Grant it to both sites for a round trip. The force permission is separate. Limit Kubernetes request creation and deletion to trusted operators. A request can move traffic for any eligible Exposure in its namespace.
3. Use an exact hostname with managed DNS in an active, full Cloudflare zone, with no intervening NS delegation. Verify that the primary has confirmed its publication, both sites have matching configuration and the destination has accepted ingress, fresh health and passing gates. Clear destination maintenance and remove outstanding force annotations.

### Public endpoint contract

On each origin, serve `GET /.well-known/cfzt-site` through the same tunnel and workload origin as the Exposure. Your application or its reverse proxy must implement this endpoint. Disable caching for this path and return HTTP 200 with these response headers.

| Header | Value |
| --- | --- |
| `X-Cfzt-Site` | The site ID configured on this backend, such as `home` or `backup`. |
| `X-Cfzt-Nonce` | The exact value of the request's `X-Cfzt-Nonce` header. |
| `Cache-Control` | `no-store` |

Keep credentials and diagnostics out of the response.

The Worker checks for one owned, proxied CNAME pointing at the expected tunnel. It then sends a fresh nonce in an HTTPS GET to the public hostname. Each proof has five seconds for the Cloudflare and HTTPS checks combined, with at most three seconds for HTTPS. A redirect, cached response or response from the wrong site fails verification.

For Access-protected Jellyfin, authorize a dedicated service token through a narrowly scoped Access Service Auth policy. [Reusable policies](access.md#bind-a-reusable-policy)

From `coordinator/`, run `npm exec wrangler -- secret put SWITCHOVER_ACCESS_JSON` and enter this mapping at the prompt.

```json
{
  "jellyfin.example.com": {
    "clientId": "<Access service token client ID>",
    "clientSecret": "<Access service token client secret>"
  }
}
```

The Worker sends the token only to the exact lowercase hostname and rejects redirects. Configure credentials only where you trust the DNS administrators, edge rules and both origins. Omit the secret entry for a public endpoint. Test the path through the public hostname on the current primary and run your first drill in a disposable group.

## Move from home to backup

Save this as `move.yaml` and create it on the **current primary** in the Exposure's namespace. `targetSite` is the remote site ID. The spec is immutable. The timeout runs from object creation, defaults to 5m and accepts whole seconds from 30s through 1h.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareFailoverRequest
metadata:
  name: jellyfin-move-to-backup
  namespace: media
spec:
  exposureRef:
    name: jellyfin
  operation: Switchover
  targetSite: backup
  timeout: 5m
```

```sh
kubectl --context home create -f move.yaml
kubectl --context home -n media get cfr jellyfin-move-to-backup -w
```

The coordinator verifies the source endpoint, then waits for an eligible decision from the target while the primary still renews. It can transfer ownership without waiting for expiry, election or cooldown. The destination reconciles Access and DNS and confirms publication. The coordinator verifies that specific generation, CNAME and destination endpoint before reporting success.

A healthy standby can take up to 24 seconds to send its next decision. The minimum 30-second timeout leaves little time for queueing, publication and endpoint checks. Use the default five minutes for planned moves.

| Phase | Action |
| --- | --- |
| `Pending`, `AwaitingTarget` | Keep both sites running. Check the request status, site permissions and target eligibility. |
| `Verifying` | Ownership moved. Keep the source available while the destination publishes and the Worker verifies the endpoint. |
| `Succeeded` | Check current destination serving status and application behavior before stopping the source. |
| `Failed`, `TimedOut`, `Cancelled` | Inspect the reason and current routing before retrying. An independent election can still occur. |
| `Uncertain` | Ownership may have moved. Keep both sites available. Check the lease, CNAME, Access configuration, site identity and application data before intervening. |

Retries of the same Kubernetes request UID reuse the recorded outcome. Deleting an outstanding request asks the coordinator to cancel it and can race with transfer. Cancellation and verification failures leave ownership as last decided. Keep the original tunnel and its credentials available until completion or acknowledged cancellation. Use a new request name for each move and keep completed requests for audit. Avoid GitOps policies that recreate deleted requests.

## Put a site into maintenance

Set maintenance at the site you plan to service. Maintenance blocks acquisitions, including force and planned transfers, and allows a confirmed primary to keep serving. If you set it on the source before the move, allow fresh health evidence and publication to settle before creating the request.

```sh
kubectl --context home -n media patch cfe jellyfin --type=merge \
  -p '{"spec":{"failover":{"maintenance":true}}}'
```

After the upgrade, set `maintenance` back to `false` and wait for fresh health and passing gates. To return to home, create a new request on `backup` with its local Exposure name and `targetSite: home`. Wait for verified success before taking backup offline.
