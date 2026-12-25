# Publish a Service

After [installing the operator](install.md), use the ready `homelab` tunnel to publish Jellyfin at `jellyfin.example.com`. The tunnel's connectors run in `cfzt-system`. The Exposure goes in `media`, alongside the existing `jellyfin` Service on port `8096`.

Choose an unused hostname under your site's allowed suffix. For this browser login example, use an active, unpaused full Cloudflare zone with an edge certificate that covers the hostname and no separate delegation for it. In the same Cloudflare account, choose a reusable Access Allow policy that grants your test identity access. [Access setup and troubleshooting](access.md)

## Create the Exposure

Save this as `jellyfin.yaml`. Replace the example hostname and the policy UUID with your own values. Use the same hostname in `spec.hostname` and the Access application domain.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: jellyfin
  namespace: media
spec:
  hostname: jellyfin.example.com
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: v1
    kind: Service
    name: jellyfin
  origin:
    protocol: http
    port: 8096
  access:
    enabled: true
    applications:
      - name: root
        domains:
          - jellyfin.example.com
        policies:
          - policyRef:
              uuid: 00000000-0000-4000-8000-000000000001
```

```sh
kubectl apply --validate=strict -f jellyfin.yaml
kubectl -n media wait cfe/jellyfin --for=condition=Ready --timeout=5m
```

The operator configures tunnel ingress and Access, then publishes a proxied DNS CNAME. Expect a short wait while the coordinator verifies Access. If the wait times out, read the condition reason and events with `kubectl -n media describe cfe jellyfin`. [First publication and recovery](access.md#first-publication-and-recovery)

## Verify the hostname

```sh
kubectl -n media get cfe jellyfin -o yaml
kubectl get cft homelab -o jsonpath='{.status.routes[*].hostname}{"\n"}'
curl -sS -D - -o /dev/null https://jellyfin.example.com/
```

- Check that the Exposure reports `Ready=True` and has a DNS record ID and an Access app ID under `status.cloudflare`. Confirm that `jellyfin.example.com` appears in the tunnel's route list and that the proxied CNAME in Cloudflare points to `<tunnel-id>.cfargotunnel.com`.
- The unauthenticated request should return HTTP `302` with a `Location` on your team's `cloudflareaccess.com` login URL. Use your own hostname in the command.
- Open the URL in a private browser window. Sign in as an identity allowed by the policy and confirm that you reach Jellyfin.

## Choose an origin and DNS settings

To send different paths on this hostname to different applications, use [native path routing](path-routing.md) when creating the Exposure. For a single origin, choose one of the following options.

For a Service reference, the operator fills in the missing host as `<service>.<namespace>.svc.cluster.local`. It defaults the protocol to `http` and fills in the port if the Service has exactly one. Set `origin.port` explicitly for a multiport Service and use the Service port. The operator persists these defaults and adds an owner reference so Kubernetes removes the Exposure when you delete the Service. A [Gateway API source](gateway-api.md) can also resolve a listener or route backend.

For a standalone origin, leave out `sourceRef` and set `origin.protocol`, `origin.host`, and `origin.port` when creating the Exposure. The host can be a DNS name or a bare IP address reachable from `cloudflared`. HTTPS origins verify the certificate by default. [HTTPS origins](https-origins.md)

An Exposure manages one hostname. Choose its tunnel and any source reference at creation. Changing them or an assigned hostname requires replacing the Exposure. The tunnel manages DNS by default. If you set `spec.dns.manage: false` on the tunnel, arrange DNS separately for its Exposures and verify Access before pointing DNS at the tunnel. [First publication and recovery](access.md#first-publication-and-recovery)

### Publish a public hostname

For a workload intended for public access, replace the `access` block with `access: {enabled: false}`. Access defaults to disabled when omitted. Disabling it on a live Exposure removes its managed Access applications and can make the workload reachable without sign-in.

### Publish a wildcard hostname

Quote a wildcard such as `"*.example.com"` in YAML. Use it only in the leftmost label with at least two labels after it. The operator manages one wildcard CNAME and one ingress rule. Plan for a single subdomain level, such as `tv.example.com`. Publish the apex or deeper names separately. [Gateway routing modes](gateway-api.md) require a concrete hostname.

An exact ingress rule takes precedence over a wildcard on the same tunnel. Access supports a wildcard application, but the coordinator rejects overlapping wildcard and concrete Access applications. For HTTPS, use an edge certificate covering the served hostname. A deeper wildcard such as `*.apps.example.com` needs coverage beyond Universal SSL on `example.com`.

## Remove the example

```sh
kubectl -n media delete cfe jellyfin --timeout=5m
kubectl get cft homelab -o jsonpath='{.status.routes[*].hostname}{"\n"}'
```

Confirm the route drops from the list and the owned CNAME and Access application disappear in Cloudflare. Keep the tunnel, operator and credentials available until cleanup completes. You can reuse the Service and the existing Access policy.
