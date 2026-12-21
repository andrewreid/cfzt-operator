package origin

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	backendOriginNamespace = "applications"
	backendOriginService   = "demo-service"
	backendOriginPort      = 8080
)

func TestRouteBackendService(t *testing.T) {
	for _, test := range []struct {
		name    string
		kind    string
		edit    func(rule, backend map[string]any)
		invalid bool
	}{
		{name: "HTTPRoute omitted defaults"},
		{name: "TLSRoute omitted defaults", kind: TLSRouteKind},
		{name: "standard HTTPRoute defaults", edit: func(rule, backend map[string]any) {
			rule["matches"] = backendHTTPPathMatch("PathPrefix", "/")
			backend["group"], backend["kind"], backend["weight"] = "", ServiceKind, int64(1)
			backend["namespace"] = backendOriginNamespace
		}},
		{name: "multiple backends", invalid: true, edit: func(rule, backend map[string]any) {
			rule["backendRefs"] = []any{backend, map[string]any{testGatewayNameField: "additional", testGatewayPortField: int64(backendOriginPort)}}
		}},
		{name: "rule filter", invalid: true, edit: func(rule, _ map[string]any) {
			rule["filters"] = []any{map[string]any{testGatewayTypeField: "URLRewrite"}}
		}},
		{name: "backend filter", invalid: true, edit: func(_, backend map[string]any) {
			backend["filters"] = []any{map[string]any{testGatewayTypeField: "RequestHeaderModifier"}}
		}},
		{name: "path prefix", invalid: true, edit: func(rule, _ map[string]any) {
			rule["matches"] = backendHTTPPathMatch("PathPrefix", "/api")
		}},
		{name: "exact root path", invalid: true, edit: func(rule, _ map[string]any) {
			rule["matches"] = backendHTTPPathMatch("Exact", "/")
		}},
		{name: "method match", invalid: true, edit: func(rule, _ map[string]any) {
			rule["matches"] = []any{map[string]any{"method": "GET"}}
		}},
		{name: "request timeout", invalid: true, edit: func(rule, _ map[string]any) {
			rule["timeouts"] = map[string]any{"request": "2s"}
		}},
		{name: "other group", invalid: true, edit: func(_, backend map[string]any) {
			backend["group"] = "example.com"
		}},
		{name: "other kind", invalid: true, edit: func(_, backend map[string]any) {
			backend["kind"] = "ServiceImport"
		}},
		{name: "other namespace", invalid: true, edit: func(_, backend map[string]any) {
			backend["namespace"] = originGatewayNamespace
		}},
		{name: "zero weight", invalid: true, edit: func(_, backend map[string]any) {
			backend["weight"] = int64(0)
		}},
		{name: "no port", invalid: true, edit: func(_, backend map[string]any) {
			delete(backend, "port")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			kind := test.kind
			if kind == "" {
				kind = HTTPRouteKind
			}
			key, port, err := routeBackendService(newBackendOriginRoute(kind, test.edit))
			if test.invalid {
				if err == nil {
					t.Fatal("inferred an unsafe backend")
				}
				return
			}
			if err != nil || key.Namespace != backendOriginNamespace || key.Name != backendOriginService || port != backendOriginPort {
				t.Fatalf("expected backend Service %s/%s:%d, got %s:%d, %v", backendOriginNamespace, backendOriginService, backendOriginPort, key, port, err)
			}
		})
	}
}

func TestResolveBackendOrigin(t *testing.T) {
	route := newBackendOriginRoute(TLSRouteKind, nil)
	tcp := newOriginService(backendOriginNamespace, backendOriginService, backendOriginPort)
	tcp.Spec.Ports = append(tcp.Spec.Ports, corev1.ServicePort{Port: 443, Protocol: corev1.ProtocolTCP})
	udp := tcp.DeepCopy()
	udp.Spec.Ports[0].Protocol = corev1.ProtocolUDP
	externalName := tcp.DeepCopy()
	externalName.Spec.Type = corev1.ServiceTypeExternalName
	t.Run("matching Service port", func(t *testing.T) {
		resolved := &cfztv1alpha1.OriginSpec{Protocol: httpsProtocol}
		if _, err := resolveBackendOrigin(t.Context(), testGatewayReader(t, tcp), resolved, route); err != nil {
			t.Fatal(err)
		}
		if resolved.Host != serviceDNSName(tcp) || resolved.Port != backendOriginPort {
			t.Fatalf("expected inferred Service DNS and port, got %#v", resolved)
		}
	})
	for name, services := range map[string][]client.Object{
		"missing": nil, "UDP": {udp}, "ExternalName": {externalName},
	} {
		t.Run(name, func(t *testing.T) {
			resolved := &cfztv1alpha1.OriginSpec{Protocol: httpsProtocol}
			if _, err := resolveBackendOrigin(t.Context(), testGatewayReader(t, services...), resolved, route); !errors.Is(err, ErrInvalidOrigin) {
				t.Fatalf("expected invalid backend Service, got %v", err)
			}
		})
	}
	t.Run("explicit backend bypasses inference", func(t *testing.T) {
		resolved := &cfztv1alpha1.OriginSpec{Protocol: httpsProtocol, Host: "custom.example.com", Port: 443}
		unsafe := newBackendOriginRoute(TLSRouteKind, func(rule, _ map[string]any) {
			delete(rule, "backendRefs")
		})
		if _, err := resolveBackendOrigin(t.Context(), nil, resolved, unsafe); err != nil {
			t.Fatal(err)
		}
		if resolved.Host != "custom.example.com" || resolved.Port != 443 {
			t.Fatalf("expected preserved explicit target, got %#v", resolved)
		}
	})
}

func newBackendOriginRoute(kind string, edit func(rule, backend map[string]any)) *unstructured.Unstructured {
	backend := map[string]any{testGatewayNameField: backendOriginService, testGatewayPortField: int64(backendOriginPort)}
	rule := map[string]any{"backendRefs": []any{backend}}
	if edit != nil {
		edit(rule, backend)
	}
	route := newGatewayObject(kind)
	route.SetName("demo-route")
	route.SetNamespace(backendOriginNamespace)
	route.Object["spec"] = map[string]any{"rules": []any{rule}}
	return route
}

func backendHTTPPathMatch(pathType, pathValue string) []any {
	return []any{map[string]any{"path": map[string]any{testGatewayTypeField: pathType, "value": pathValue}}}
}
