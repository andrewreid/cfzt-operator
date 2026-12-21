# Publishing Gateway API applications

Choose `origin.routingMode: Gateway` to keep an application's Gateway in the request path. Choose `Backend` when cloudflared should go directly to a backend. Both modes check the attachment for a route source. **Backend bypasses the Gateway's filters, redirects, authorization and path restrictions.** Only use it when exposing the backend at the entire public hostname is safe.

| Source | Mode | Destination |
| --- | --- | --- |
| Gateway | Gateway | A selected listener on that Gateway |
| HTTPRoute | Gateway | An HTTP or HTTPS listener on an accepted parent |
| TLSRoute | Gateway | A TLS passthrough listener reaching an HTTPS application |
| HTTPRoute or TLSRoute | Backend | One unambiguous Service backend, or the explicit host and port |
| HTTPRoute | Omitted | Existing hostname-only defaulting with an explicit origin and no attachment checks |
| Service | Omitted | Existing Service origin defaults |

## Install and permissions

Gateway API is optional. Install the standard CRDs and a compatible Gateway controller separately. The operator discovers each served `gateway.networking.k8s.io/v1` kind at startup. TLSRoute v1 requires Gateway API 1.5 or later and a controller implementing it. Older alpha or beta resources alone do not enable these modes.

Apply the operator CRDs explicitly when upgrading, including CloudflareExposure and CloudflareTunnel. Helm skips existing CRDs in the chart's `crds` directory. Upgrade the chart's RBAC and restart the operator after adding Gateway API CRDs. Wait for the new operator rollout to complete before creating native Exposures. Older versions do not enforce attachment checks. The operator reads Gateways, GatewayClasses, HTTPRoutes, TLSRoutes and Services. It can read a Namespace to evaluate a listener's namespace selector. It does not create or configure Gateway API resources.

Changes to a watched Route, Gateway, GatewayClass or Service enqueue both the Exposure and its tunnel. The operator reads Namespace labels on demand. Changes to those labels alone can take up to the next scheduled check to take effect. Native sources schedule a refresh at least once a minute under normal operation.

Trust the administrators of the source, Gateway, Service labels, endpoint data and namespace labels. Restrict Exposure writers, particularly those allowed to supply explicit origins. Route acceptance by a Gateway controller does not authorize every user of that namespace to publish an application on the public internet.

## Send HTTPS through the Gateway

This example assumes an existing `kanidm` TLSRoute in namespace `kanidm`. Its accepted Gateway has a TLS listener named `identity` on port 443 with `tls.mode: Passthrough`. The Route and listener match exactly one public name, `id.example.com`.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: kanidm
  namespace: kanidm
spec:
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: TLSRoute
    name: kanidm
    sectionName: identity
  origin:
    routingMode: Gateway
    protocol: https
    tls:
      verify: true
      caBundleRef:
        name: internal-roots
```

Omit `caBundleRef` for a publicly trusted certificate. Otherwise put the trusted CA PEM in the `ca.crt` key of ConfigMap `internal-roots` in the Exposure namespace. See [CA distribution and rotation](https-origins.md).

For a Gateway Service named `edge` in namespace `network`, cloudflared connects to `https://edge.network.svc.cluster.local:443`. The default TLS server name and HTTP Host are both `id.example.com`. Cloudflare terminates the client's TLS session. Cloudflared initiates a fresh TLS connection whose SNI selects the route. The application must speak HTTPS. This setup does not transport an arbitrary TLS stream or preserve client TLS authentication end to end.

To target a Gateway directly, use `kind: Gateway`, its name in the Exposure namespace and the desired listener's `sectionName`. For an HTTPRoute source use `kind: HTTPRoute` and select an HTTP or HTTPS listener. Set `origin.protocol` to match the listener. A direct Gateway source checks the listener without requiring a particular Route object.

## How selection works

1. The source must be in the Exposure's namespace. The operator adds an owner reference to that source so Kubernetes garbage collection can delete the Exposure when the source disappears. A Route may refer to a Gateway in another namespace if the listener permits the attachment.
2. For a Route, the parent reference must identify a Gateway. The operator checks matching parent identities, section and port, listener protocol and allowed route kinds and namespaces. The status entry must match the GatewayClass controller and report `Accepted=True` and `ResolvedRefs=True` for the current Route generation.
3. The Gateway must report current `Accepted=True` and `Programmed=True`. The selected listener must also report current acceptance, programming and resolved references. Use `sourceRef.sectionName` to select a listener by name. It cannot override the Route's own parent restrictions. Gateway mode supports listeners on the Gateway itself. It rejects Gateways that permit or report attached ListenerSets because an additional listener could take precedence.
4. Supply an exact `spec.hostname` that matches both the route and listener, or let the operator derive the single concrete match. For a wildcard or multiple possible names, set the hostname explicitly. **Access-enabled Exposures always require an explicit hostname.** The operator persists a derived public name once. Changing it or the immutable source reference requires a replacement Exposure.
5. Gateway mode finds a single live Service in the Gateway namespace with a matching TCP port and either a Gateway owner reference or the label `gateway.networking.k8s.io/gateway-name` matching the Gateway name. Conflicting ownership, multiple matching Services and missing matches prevent inference. For controllers with another convention, set `origin.host` to a trusted Gateway address reachable from the connectors. The selected listener determines the port. Any explicit port must agree. Use the public hostname for SNI and HTTP authority.

The effective dial address and port stay out of the Exposure spec unless you supply them. A Service or Route change can therefore update the tunnel without rewriting user intent. The tunnel writer, health checks and failover preflight resolve the same destination. The tunnel records `status.routes[].sourceHash` for native sources. A new Route or Gateway generation invalidates earlier health evidence. Replacing or reconfiguring the inferred Service also requires fresh evidence, even if the connector still dials the same address. HTTPS certificate verification defaults to enabled.

## Connect directly to a backend

For an HTTPRoute named `api` with one simple rule and one same-namespace Service backend, use the following fragment under `spec`.

```yaml
hostname: api.example.com
tunnelRef:
  name: homelab
sourceRef:
  apiVersion: gateway.networking.k8s.io/v1
  kind: HTTPRoute
  name: api
  sectionName: web
origin:
  routingMode: Backend
  protocol: http
```

The operator dials the referenced Service's TCP **port**. Kubernetes forwards that connection to the targetPort. Automatic inference requires one rule, one positive-weight core Service reference and no filters or advanced routing behavior. An HTTPRoute may omit matches or use the default `PathPrefix /`. Multiple backends, special matches, other namespaces and ExternalName Services are outside automatic inference.

For a deliberate override, supply **both** `origin.host` and `origin.port`. With an HTTPRoute the backend protocol may differ from the listener protocol. TLSRoute always requires HTTPS. The following example dials a private Service using its own certificate name.

```yaml
origin:
  routingMode: Backend
  protocol: https
  host: kanidm-frontend.kanidm.svc.cluster.local
  port: 443
  tls:
    serverName: id.example.com
    verify: true
```

An explicit destination skips backend inference. It still requires a valid attachment and matching hostname. If the backend is independent of the Gateway, use a Service source or an explicit standalone origin instead.

## Failure handling

Inspect the selected parent and its listener before investigating Cloudflare. Substitute the Gateway's actual namespace and name.

```sh
kubectl -n kanidm get cfe kanidm -o yaml
kubectl -n kanidm get tlsroute kanidm -o yaml
kubectl -n network get gateway edge -o yaml
kubectl -n network get services -l gateway.networking.k8s.io/gateway-name=edge
kubectl get cft homelab -o jsonpath='{.status.routes}'
```

A stale, rejected, missing or ambiguous attachment blocks new publication and promotion. The tunnel writer withdraws a confirmed invalid native route and protects the hostname from fallback to a wildcard. Other valid rules stay in the document. Transient Kubernetes read errors preserve the last confirmed route. While a rejected hostname overlaps a wildcard, a more specific rule returns HTTP 503. A DNS record can still exist while a rule is unavailable. Restore a valid attachment and wait for the tunnel to confirm the new ingress before relying on readiness.

A successful status check does not establish that the application's response is correct. Use [connector health checks](health-checks.md) against a path served by the selected route. For disaster recovery, also check [promotion evidence](promotion-evidence.md) at both sites.
