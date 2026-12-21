# Planned switchover and maintenance

Use a `CloudflareFailoverRequest` to move one [HealthAware](health-aware-failover.md) Exposure from its current primary to a named site, for example before upgrading the home cluster. The current primary must still be operational. If the primary has failed, use the HealthAware recovery procedure. The request does not promote a database, fence writers, drain existing connections or guarantee a propagation time.

## Prepare both sites

1. Upgrade the [coordinator](../coordinator/README.md) first. Apply the updated CRDs explicitly on both clusters, including `cloudflarefailoverrequests.cfzt.reid.ee`, then upgrade the operators and their RBAC. Helm skips existing CRDs during upgrades. Keep the same Durable Object namespace and site identities.
2. Enable `"switchover": true` on the initiating site's entry in the coordinator's `SITES_JSON`. Grant it to both sites for a round trip. The `force` permission is independent. Grant Kubernetes create and delete access to requests only to trusted operators. Creating a request can move traffic for **any eligible Exposure in that namespace**.
3. Use an exact public hostname with managed DNS in an active, full Cloudflare zone. The name must be in the selected zone's authority, with no intervening NS delegation. Check both sites' health, the [readiness gates and configuration fingerprint](promotion-evidence.md), and that the primary has confirmed its publication. Each site needs its own tunnel. Leave the destination out of maintenance. Remove any outstanding emergency promotion annotations.
4. Provide the site identity endpoint below on **each origin** and test it through the public hostname. Configure Access credentials first if the endpoint needs them. Use a disposable group for the first drill.

### Public endpoint contract

Each proof has a five-second budget for Cloudflare lookup and HTTPS combined, including at most three seconds for the HTTPS response. The Worker reads the Cloudflare DNS record and requires one owned, proxied CNAME pointing at the expected tunnel. It then makes a GET request to `https://<hostname>/.well-known/cfzt-site` with a fresh `X-Cfzt-Nonce` header. Return HTTP 200 with both of these response headers.

| Header | Value |
| --- | --- |
| `X-Cfzt-Site` | A constant on that backend, exactly equal to the authenticated operator site ID, for example `oci-dr`. |
| `X-Cfzt-Nonce` | The exact nonce from this request. |

Serve the response through the same tunnel and origin as the workload. Set `Cache-Control: no-store` and disable caching for the path. Keep the site ID local to the backend. An edge rule that manufactures a site ID would defeat the test. Do not return credentials, diagnostics or personal data. A redirect to Access, a cached reply, a generic success page or a response from the old site fails verification.

For a protected endpoint, authorize a dedicated service token through a narrowly scoped Access Service Auth policy. Store the following JSON in the **Worker secret** `SWITCHOVER_ACCESS_JSON`, using the exact lower-case hostname as the key. From `coordinator/`, run `npm exec wrangler -- secret put SWITCHOVER_ACCESS_JSON` and provide the whole mapping at the prompt. Keep real values out of manifests, shell history and logs.

```json
{
  "id.example.com": {
    "clientId": "<Access service token client ID>",
    "clientSecret": "<Access service token client secret>"
  }
}
```

The Worker sends the Access service token only for that exact host and never follows redirects. Only configure tokens for hostnames where you trust the DNS administrators, edge rules and origins on both sites. A backend that controls the response can claim an arbitrary identity. The nonce protects against stale replies. For a public verification endpoint omit its entry. No management API credential or Kubernetes Secret reference belongs in the request.

## Move from home to OCI

Save the following as `move.yaml`. Create it **only on the current primary**, in the same namespace as the Exposure. The reference uses the local Exposure name and the target uses the remote coordinator site ID. The immutable timeout defaults to five minutes and accepts whole seconds from 30 seconds through one hour. It runs from Kubernetes creation time, including time spent waiting for the controller.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareFailoverRequest
metadata:
  name: kanidm-oci-maintenance
  namespace: kanidm
spec:
  exposureRef:
    name: kanidm
  operation: Switchover
  targetSite: oci-dr
  timeout: 5m
```

```sh
kubectl --context home create -f move.yaml
kubectl --context home -n kanidm get cloudflarefailoverrequests kanidm-oci-maintenance -w
kubectl --context home -n kanidm get cloudflarefailoverrequests kanidm-oci-maintenance -o yaml
```

The operator records the original Exposure UID, tunnel, configuration fingerprint and ownership generation before sending the request. The coordinator verifies the current public endpoint before accepting the handoff. The primary continues to renew while the coordinator waits for a fresh eligible decision from the named destination. Maintenance, stale evidence, a failed gate or a configuration mismatch blocks that transfer.

The coordinator moves the lease directly to the destination in a new generation. A planned handoff can bypass election priority and cooldown. The destination rechecks its local inputs, reconciles Access and DNS, then confirms publication through the ordinary HealthAware path. Only a confirmed matching generation with the correct CNAME and a successful destination response can produce `Succeeded`.

| Phase | Action |
| --- | --- |
| `Pending`, `AwaitingTarget` | Keep both sites running. Check the target's readiness, maintenance flag, coordinator permission and security comparison. |
| `Verifying` | Ownership moved. Keep the source running while publication and public verification complete. |
| `Succeeded` | Check the destination's current serving status and application behavior before taking the source offline. |
| `Failed`, `TimedOut`, `Cancelled` | The planned handoff did not complete. Inspect the reason and current routing before starting a new operation. An independent election can still occur. |
| `Uncertain` | Ownership may have moved. Keep both sites available. Check the current lease, CNAME, Access configuration, site identity and application data before intervening. |

The coordinator records outcomes by request UID. A retry after a lost response cannot perform the same handoff twice. Deleting an outstanding request asks the coordinator to cancel it. Cancellation can race with acquisition. **There is no automatic rollback.** A completed request records a point-in-time result. Keep the original tunnel and its credentials available until completion or acknowledged cancellation. Retain the request for audit and use a new name for a later operation. Avoid GitOps policies that automatically recreate deleted requests.

## Maintenance and return

Set maintenance on the site being serviced. You can set it while that site is still primary if you wait for fresh health and stable publication before submitting the request. Maintenance prevents acquisition, including forced and planned acquisition, and lets an existing primary continue serving.

```sh
kubectl --context home -n kanidm patch cfe kanidm --type=merge \
  -p '{"spec":{"failover":{"maintenance":true}}}'
```

After the upgrade, clear maintenance by setting the same field to `false`. Wait for fresh health and passing gates. A recovered higher-priority site stays on standby while OCI is healthy. To return deliberately, create a **new** request in the OCI cluster with its local Exposure name and `targetSite: home`. Repeat the same verification before changing the OCI site.
