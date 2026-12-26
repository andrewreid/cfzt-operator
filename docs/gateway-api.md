# Publish through a Gateway API route

Set `origin.routingMode: Gateway` to send requests through a Gateway listener and keep its routing, filters and policy in effect. Use `Backend` only when the backend is safe to expose at the entire public hostname. **Backend mode bypasses the Gateway's path restrictions, redirects, filters and authorization.** It accepts an HTTPRoute or TLSRoute source and still checks its Gateway attachment.

Install standard Gateway API CRDs and a compatible Gateway controller. The operator detects served `gateway.networking.k8s.io/v1` kinds at startup. TLSRoute v1 requires Gateway API 1.5 or later and controller support. [Update the operator CRDs and chart](install.md) for current RBAC, and restart the operator if you added Gateway API CRDs after it started.

Grant publishing rights separately from Route attachment. Restrict writes to Exposures, Gateways, Routes, Services, endpoints and namespace labels to trusted users.

## Send requests through a listener

**This example publishes a public hostname without Access.** Add [Access protection](access.md) before applying it if the application requires restricted access. This example and the [direct HTTPS example](https-origins.md) use the same Exposure name and hostname with different immutable sources. Choose one. To switch, delete the existing Exposure and wait for cleanup before applying its replacement. Expect an interruption during the change.

This Exposure uses an existing TLSRoute named `kanidm` in namespace `kanidm`. Its parent Gateway `edge` in namespace `network` accepts it on listener `identity`, a TLS passthrough listener on port 443. Both allow `id.example.com`. The application serves HTTPS with a certificate for that name.

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: kanidm
  namespace: kanidm
spec:
  hostname: id.example.com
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
      caBundleRef:
        name: internal-roots
```

For a public CA, omit `tls`. For a private CA, [create the ConfigMap](https-origins.md#trust-a-private-ca). Save the Exposure as `kanidm-gateway.yaml` and apply it with `kubectl apply --validate=strict -f kanidm-gateway.yaml`. Cloudflare terminates client TLS. Cloudflared verifies the application on a fresh HTTPS connection, using the public hostname for SNI and HTTP Host.

For HTTPRoute, match `origin.protocol` to its HTTP or HTTPS listener. Set `sourceRef.kind: Gateway` to select a listener directly without checking a Route object.

Place the Exposure with its source. Routes can attach across namespaces if the listener allows their kind and namespace. `sourceRef.sectionName` selects a listener within the Route's parent restrictions. Set a concrete `spec.hostname` that matches both listener and Route. With Access disabled, the operator can derive and save a single concrete match. Hostname and source changes require replacement. Deleting a source can garbage-collect its Exposure.

Gateway mode uses the listener port. It requires one live, non-ExternalName Service in the Gateway namespace with that TCP port and a matching Gateway owner reference or `gateway.networking.k8s.io/gateway-name` label. To override discovery, set `origin.host` to a trusted Gateway address reachable from the connectors. Explicit ports must match the listener and explicit SNI or HTTP Host overrides must use the public hostname. Gateways that allow or have attached ListenerSets are unsupported in this mode.

## Strip a path prefix

Cloudflared forwards the full request path. To serve a root-based backend such as Stalwart under `/mail`, use an `HTTPRoute` with a `URLRewrite` filter and a Gateway controller that supports `HTTPRoutePathRewrite`. This example assumes the `edge` Gateway in `network` has an HTTP listener named `web` that accepts Routes from `mail` for `tools.example.com`. Adjust `backendRefs.port` to the Stalwart Service's HTTP port. [Cloudflared path forwarding](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/do-more-with-tunnels/local-management/configuration-file/#path-forwarding) · [Gateway API rewrites](https://gateway-api.sigs.k8s.io/guides/http-redirect-rewrite/)

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: stalwart
  namespace: mail
spec:
  parentRefs:
    - name: edge
      namespace: network
      sectionName: web
  hostnames:
    - tools.example.com
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /mail
      filters:
        - type: URLRewrite
          urlRewrite:
            path:
              type: ReplacePrefixMatch
              replacePrefixMatch: /
      backendRefs:
        - name: stalwart
          port: 8080
```

Use an Exposure like the following with ready `deny-everyone` and `family-only` reusable policies. Cloudflared uses `tools.example.com` as the HTTP Host so the listener can match the Route. Keep Access domains on the external hostname and paths because the Gateway rewrites after Access enforcement. [Reusable policies](access.md#bind-a-reusable-policy)

```yaml
apiVersion: cfzt.reid.ee/v1alpha1
kind: CloudflareExposure
metadata:
  name: stalwart
  namespace: mail
spec:
  hostname: tools.example.com
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
    name: stalwart
    sectionName: web
  origin:
    routingMode: Gateway
    protocol: http
  access:
    enabled: true
    applications:
      - name: root
        domains:
          - tools.example.com
        policies:
          - policyRef:
              name: deny-everyone
      - name: mail
        domains:
          - tools.example.com/mail
        policies:
          - policyRef:
              name: family-only
```

The Gateway sends `/mail` to `/` and `/mail/login` to `/login` upstream. This example covers inbound routing. Verify Stalwart's absolute redirects, cookie scope, discovery endpoints and root-relative assets separately for your deployment because the request rewrite leaves those behaviors unchanged. Backend mode sends traffic directly to Stalwart and can expose paths outside the intended `/mail` match. Keep `routingMode: Gateway` for this setup. `sourceRef` is incompatible with native `spec.routes`, which has no rewrite field.

## Send requests directly to a backend

Set these fields for an HTTPRoute named `jellyfin` in `media` that is accepted on listener `web` for `jellyfin.example.com`. Keep the `access` block from the [Jellyfin example](publish.md) to require sign-in.

```yaml
spec:
  hostname: jellyfin.example.com
  tunnelRef:
    name: homelab
  sourceRef:
    apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
    name: jellyfin
    sectionName: web
  origin:
    routingMode: Backend
    protocol: http
```

Inference requires one rule with one same-namespace, non-ExternalName Service of positive weight, without filters or advanced routing options. For HTTPRoute, omit matches or use only `PathPrefix /`. Use the Service's TCP `port`. For an override, set both `origin.host` and `origin.port`. The protocol follows the backend, and TLSRoute requires `https`.

For a backend independent of attachment, [publish the Service directly](publish.md). With no routing mode, an HTTPRoute source only supplies a missing hostname and requires a fully specified origin.

## Failure handling

```sh
kubectl -n kanidm describe cfe kanidm
kubectl -n kanidm get tlsroute kanidm -o yaml
kubectl -n network get gateway edge -o yaml
kubectl get cft homelab -o json |
  jq '.status.routes[]? | select(.namespace == "kanidm" and .name == "kanidm")'
curl -fsS https://id.example.com/status
```

- **Attachment missing or stale.** Check the Route's parent status from the GatewayClass controller for `Accepted=True` and `ResolvedRefs=True`. The Gateway needs `Accepted=True` and `Programmed=True`. Its listener needs both plus `ResolvedRefs=True`. Each condition must match the object's generation. Check parent references and the listener's allowed routes. Namespace label changes can take until the next refresh, ordinarily within a minute.
- **Attachment or Service ambiguous.** Set the hostname and listener explicitly, narrow the Route's parent references, or set a trusted Gateway dial host if the Service cannot be inferred.
- **Attachment revoked.** The operator withdraws a confirmed invalid route and adds a 503 rule to block wildcard fallback. DNS can remain. A transient read failure preserves the last confirmed route. Restore the attachment, check the accepted route, and test an application response. [Health checks](health-checks.md) require fresh evidence after relevant Route, Gateway or inferred Service changes.
