package controller

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

func TestDiscoverGatewayAPIServedVersions(t *testing.T) {
	const servedKey = "served"
	crd := func(resource string, versions ...any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			testKeyAPIVersion: "apiextensions.k8s.io/v1",
			testKeyKind:       "CustomResourceDefinition",
			testKeyMetadata:   map[string]any{testKeyName: resource + "." + origin.GatewayAPIGroup},
			testKeySpec:       map[string]any{"versions": versions},
		}}
	}
	served := map[string]any{testKeyName: "v1", servedKey: true}
	legacy := map[string]any{testKeyName: "v1beta1", servedKey: true}
	disabled := map[string]any{testKeyName: "v1", servedKey: false}
	c := fake.NewClientBuilder().WithObjects(
		crd("gateways", served),
		crd("gatewayclasses", legacy, disabled),
		crd("tlsroutes", legacy, served),
	).Build()

	got, err := DiscoverGatewayAPI(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	want := GatewayAPIAvailability{Gateway: true, TLSRoute: true}
	if got != want {
		t.Fatalf("Gateway API availability = %+v, want %+v", got, want)
	}
}

func TestGatewayDependencyRequests(t *testing.T) {
	const (
		sharedTunnel   = "shared-tunnel"
		tlsTunnel      = "tls-tunnel"
		backend        = "backend"
		custom         = "custom"
		appsNamespace  = "apps"
		edgeNamespace  = "edge"
		gatewayRequest = "edge/gateway"
		httpRequest    = "apps/http"
		tlsRequest     = "edge/tls"
	)
	scheme := runtime.NewScheme()
	if err := cfztv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	class := watchTestObject(origin.GatewayClassKind, "", "mesh", nil)
	parent := watchTestObject(origin.GatewayKind, edgeNamespace, "shared", map[string]any{testKeyGatewayClassName: class.GetName()})
	unrelatedParent := watchTestObject(origin.GatewayKind, appsNamespace, parent.GetName(), map[string]any{testKeyGatewayClassName: "other"})
	http := watchTestObject(origin.HTTPRouteKind, appsNamespace, "app-route", map[string]any{
		testKeyParentRefs: []any{map[string]any{testKeyName: parent.GetName(), testKeyNamespace: parent.GetNamespace()}},
		testKeyRules: []any{map[string]any{testKeyBackendRefs: []any{
			map[string]any{testKeyName: backend},
			map[string]any{testKeyName: custom, testKeyGroup: "custom.example", testKeyKind: "Other"},
		}}},
	})
	tls := watchTestObject(origin.TLSRouteKind, edgeNamespace, "secure", map[string]any{
		testKeyParentRefs: []any{map[string]any{testKeyName: parent.GetName()}},
	})
	unrelated := watchTestObject(origin.HTTPRouteKind, appsNamespace, "another-route", map[string]any{
		testKeyParentRefs: []any{map[string]any{testKeyName: unrelatedParent.GetName()}},
	})
	mappedService := &corev1.Service{
		Namespace: parent.GetNamespace(), Name: "mapped", Labels: map[string]string{origin.GatewayNameLabel: parent.GetName()},
	}
	ownedService := &corev1.Service{
		Namespace: parent.GetNamespace(), Name: "owned", OwnerReferences: []metav1.OwnerReference{{
			Name: parent.GetName(), APIVersion: origin.GatewayAPIGroup + "/v1beta1", Kind: origin.GatewayKind, UID: "old-gateway",
		}},
	}
	backendService := &corev1.Service{Namespace: http.GetNamespace(), Name: backend}
	customService := &corev1.Service{Namespace: http.GetNamespace(), Name: custom}
	otherBackendService := &corev1.Service{Namespace: parent.GetNamespace(), Name: backendService.Name}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&cfztv1alpha1.CloudflareExposure{}, exposureIndexGatewaySource, gatewaySourceIndexValues).
		WithIndex(parent, gatewayIndexClass, gatewayClassIndexValues).
		WithIndex(http, routeIndexGatewayOrService, routeDependencyIndexValues).
		WithIndex(tls, routeIndexGatewayOrService, routeDependencyIndexValues).
		WithObjects(parent, unrelatedParent, http, tls, unrelated,
			watchTestExposure("gateway", sharedTunnel, parent, cfztv1alpha1.RoutingModeGateway),
			watchTestExposure("http", sharedTunnel, http, cfztv1alpha1.RoutingModeBackend),
			watchTestExposure("tls", tlsTunnel, tls, cfztv1alpha1.RoutingModeGateway),
			watchTestExposure("legacy", "legacy-tunnel", http, ""),
			watchTestExposure("unrelated", "other-tunnel", unrelated, cfztv1alpha1.RoutingModeGateway),
		).Build()
	mapper := gatewayDependencyMapper{reader: c, available: GatewayAPIAvailability{Gateway: true, GatewayClass: true, HTTPRoute: true, TLSRoute: true}}

	parentExposures := []string{httpRequest, gatewayRequest, tlsRequest}
	parentTunnels := []string{sharedTunnel, tlsTunnel}
	for _, tc := range []struct {
		name      string
		changed   client.Object
		exposures []string
		tunnels   []string
	}{
		{"class", class, parentExposures, parentTunnels},
		{"parent", parent, parentExposures, parentTunnels},
		{"gateway service label", mappedService, parentExposures, parentTunnels},
		{"gateway service owner", ownedService, parentExposures, parentTunnels},
		{"http route", http, []string{httpRequest}, []string{sharedTunnel}},
		{"tls route", tls, []string{tlsRequest}, []string{tlsTunnel}},
		{"backend service", backendService, []string{httpRequest}, []string{sharedTunnel}},
		{"backend in a different namespace", otherBackendService, nil, nil},
		{"backend from another API group", customService, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exposures := mapper.requests(t.Context(), tc.changed, func(exposure *cfztv1alpha1.CloudflareExposure) types.NamespacedName {
				return client.ObjectKeyFromObject(exposure)
			})
			tunnels := mapper.requests(t.Context(), tc.changed, func(exposure *cfztv1alpha1.CloudflareExposure) types.NamespacedName {
				return types.NamespacedName{Name: exposure.Spec.TunnelRef.Name}
			})
			if got := watchTestRequestNames(exposures); !slices.Equal(got, tc.exposures) {
				t.Errorf("Exposure requests = %v, want %v", got, tc.exposures)
			}
			if got := watchTestRequestNames(tunnels); !slices.Equal(got, tc.tunnels) {
				t.Errorf("Tunnel requests = %v, want %v", got, tc.tunnels)
			}
		})
	}
}

func watchTestObject(kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	obj := gatewayAPIObject(kind)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	obj.Object[testKeySpec] = spec
	return obj
}

func watchTestExposure(name, tunnel string, source *unstructured.Unstructured, mode string) *cfztv1alpha1.CloudflareExposure {
	return &cfztv1alpha1.CloudflareExposure{
		Namespace: source.GetNamespace(),
		Name:      name,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			TunnelRef: cfztv1alpha1.TunnelRef{Name: tunnel},
			SourceRef: &cfztv1alpha1.SourceRef{ApiVersion: source.GetAPIVersion(), Kind: source.GetKind(), Name: source.GetName()},
			Origin:    &cfztv1alpha1.OriginSpec{RoutingMode: mode},
		},
	}
}

func watchTestRequestNames(requests []reconcile.Request) []string {
	names := make([]string, 0, len(requests))
	for _, req := range requests {
		name := req.Name
		if req.Namespace != "" {
			name = req.Namespace + "/" + name
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
