package origin

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	testGatewayHostname          = "app.example.com"
	testGatewayNamespace         = "apps"
	testGatewayName              = "shared"
	testGatewayClassName         = "gateway-class"
	testGatewaySection           = "web"
	testGatewayController        = "gateway.example.com/controller"
	testGatewayListenersField    = "listeners"
	testGatewayConditionsField   = "conditions"
	testGatewayNameField         = "name"
	testGatewayKindField         = "kind"
	testGatewayPortField         = "port"
	testGatewayStatusField       = "status"
	testGatewayAlternateHostname = "other.example.com"
	testGatewayWildcard          = "*.example.com"
	testGatewayNarrowWildcard    = "*.app.example.com"
	testGatewayStaleCondition    = "current Accepted=True"
	testGatewaySectionField      = "sectionName"
	testGatewayNamespaceField    = "namespace"
	testGatewayNetworkLabel      = "network"
	testGatewayFromField         = "from"
	testGatewayNamespaceSelector = "Selector"
	testGatewayNoNamespaces      = "None"
	testGatewayTypeField         = "type"
	testGatewayNestedHostname    = "nested.app.example.com"
)

func testGatewayClass() *unstructured.Unstructured {
	obj := newGatewayObject(GatewayClassKind)
	obj.SetName(testGatewayClassName)
	obj.Object["spec"] = map[string]any{"controllerName": testGatewayController}
	return obj
}

func testGateway() *unstructured.Unstructured {
	return testGatewayWithListener(testGatewaySection, httpListener, testGatewayHostname, 80)
}

func testGatewayWithListener(section, protocol, hostname string, port int64) *unstructured.Unstructured {
	obj := newGatewayObject(GatewayKind)
	obj.SetName(testGatewayName)
	obj.SetNamespace(testGatewayNamespace)
	obj.SetUID("gateway-uid")
	obj.SetGeneration(2)
	obj.Object["spec"] = map[string]any{
		"gatewayClassName":        testGatewayClassName,
		testGatewayListenersField: []any{testGatewayListener(section, protocol, hostname, port)},
	}
	obj.Object[testGatewayStatusField] = map[string]any{
		testGatewayConditionsField: testGatewayConditions(2, "Accepted", "Programmed"),
		testGatewayListenersField:  []any{testGatewayListenerStatus(section, 2)},
	}
	return obj
}

func testGatewayListener(name, protocol, hostname string, port int64) map[string]any {
	listener := map[string]any{testGatewayNameField: name, "protocol": protocol, testGatewayPortField: port}
	if hostname != "" {
		listener["hostname"] = hostname
	}
	switch protocol {
	case httpsListener:
		listener["tls"] = map[string]any{"mode": "Terminate"}
	case tlsListener:
		listener["tls"] = map[string]any{"mode": "Passthrough"}
	}
	return listener
}

func testGatewayListenerStatus(name string, generation int64) map[string]any {
	return map[string]any{
		testGatewayNameField:       name,
		testGatewayConditionsField: testGatewayConditions(generation, "Accepted", "Programmed", "ResolvedRefs"),
	}
}

func testGatewayRoute(kind string) *unstructured.Unstructured {
	obj := newGatewayObject(kind)
	obj.SetName("route")
	obj.SetNamespace(testGatewayNamespace)
	obj.SetUID("route-uid")
	obj.SetGeneration(3)
	obj.Object["spec"] = map[string]any{
		"parentRefs": []any{map[string]any{testGatewayNameField: testGatewayName}},
		"hostnames":  []any{testGatewayHostname},
	}
	obj.Object[testGatewayStatusField] = map[string]any{
		"parents": []any{testGatewayParentStatus(map[string]any{testGatewayNameField: testGatewayName})},
	}
	return obj
}

func testGatewayParentStatus(parentRef map[string]any) map[string]any {
	return map[string]any{
		"parentRef":                parentRef,
		"controllerName":           testGatewayController,
		testGatewayConditionsField: testGatewayConditions(3, "Accepted", "ResolvedRefs"),
	}
}

func testGatewayConditions(generation int64, types ...string) []any {
	conditions := make([]any, 0, len(types))
	for _, kind := range types {
		status := string(metav1.ConditionTrue)
		if kind == "Conflicted" {
			status = string(metav1.ConditionFalse)
		}
		conditions = append(conditions, map[string]any{testGatewayTypeField: kind, testGatewayStatusField: status, "observedGeneration": generation})
	}
	return conditions
}

func testGatewayExposure(kind string) *cfztv1alpha1.CloudflareExposure {
	name := "route"
	if kind == GatewayKind {
		name = testGatewayName
	}
	protocol := DefaultProtocol
	if kind == TLSRouteKind {
		protocol = httpsProtocol
	}
	return &cfztv1alpha1.CloudflareExposure{
		Namespace: testGatewayNamespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			SourceRef: &cfztv1alpha1.SourceRef{Kind: kind, Name: name, ApiVersion: HTTPRouteAPIVersion},
			Origin:    &cfztv1alpha1.OriginSpec{RoutingMode: cfztv1alpha1.RoutingModeGateway, Protocol: protocol},
		},
	}
}

func testGatewayReader(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func TestSelectGatewayListenerHostnames(t *testing.T) {
	cases := []struct {
		name     string
		listener string
		route    []any
		explicit string
		want     string
		invalid  bool
	}{
		{name: "exact intersection", listener: testGatewayHostname, route: []any{testGatewayHostname, testGatewayAlternateHostname}, want: testGatewayHostname},
		{name: "listener wildcard admits multiple labels", listener: testGatewayWildcard, route: []any{testGatewayNestedHostname}, want: testGatewayNestedHostname},
		{name: "route wildcard admits exact listener", listener: testGatewayHostname, route: []any{testGatewayWildcard}, want: testGatewayHostname},
		{name: "wildcard does not include apex", listener: testGatewayWildcard, route: []any{"example.com"}, invalid: true},
		{name: "wildcard requires dot boundary", listener: testGatewayWildcard, route: []any{"app.notexample.com"}, invalid: true},
		{name: "wildcard only", listener: testGatewayWildcard, route: []any{testGatewayNarrowWildcard}, invalid: true},
		{name: "explicit narrowed wildcard", listener: testGatewayWildcard, route: []any{testGatewayNarrowWildcard}, explicit: testGatewayNestedHostname, want: testGatewayNestedHostname},
		{name: "explicit outside route", listener: testGatewayWildcard, route: []any{testGatewayNarrowWildcard}, explicit: testGatewayAlternateHostname, invalid: true},
		{name: "explicit wildcard refused", listener: testGatewayWildcard, route: []any{testGatewayWildcard}, explicit: testGatewayWildcard, invalid: true},
		{name: "listener supplies omitted route hostnames", listener: testGatewayHostname, want: testGatewayHostname},
		{name: "route supplies omitted listener hostname", route: []any{testGatewayHostname}, want: testGatewayHostname},
		{name: "no hostname on either side", invalid: true},
		{name: "explicit allowed by both catchalls", explicit: testGatewayHostname, want: testGatewayHostname},
		{name: "multiple exact hostnames", route: []any{testGatewayHostname, testGatewayAlternateHostname}, invalid: true},
		{name: "explicit among multiple names", route: []any{testGatewayHostname, testGatewayAlternateHostname}, explicit: testGatewayHostname, want: testGatewayHostname},
		{name: "one exact and an open intersection", route: []any{testGatewayHostname, "*.other.example.com"}, invalid: true},
		{name: "IP cannot be public hostname", listener: "203.0.113.2", invalid: true},
		{name: "public hostname requires multiple labels", listener: "app", invalid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exposure, route, gateway := testGatewayExposure(HTTPRouteKind), testGatewayRoute(HTTPRouteKind), testGateway()
			exposure.Spec.Hostname = tc.explicit
			route.Object["spec"].(map[string]any)["hostnames"] = tc.route
			gateway.Object["spec"].(map[string]any)[testGatewayListenersField] = []any{testGatewayListener(testGatewaySection, httpListener, tc.listener, 80)}
			got, err := SelectGateway(t.Context(), testGatewayReader(t, gateway, testGatewayClass()), exposure, route)
			if tc.invalid {
				requireInvalidGatewaySelection(t, got, err, "")
				return
			}
			if err != nil || got.Hostname != tc.want || got.Port != 80 || got.SectionName != testGatewaySection || got.Protocol != httpListener {
				t.Fatalf("SelectGateway returned %#v, %v; want hostname %q on HTTP listener %s port 80", got, err, tc.want, testGatewaySection)
			}
		})
	}
}

func TestSelectGatewayStatus(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(source, gateway, class *unstructured.Unstructured)
		want   string
	}{
		{name: "valid"},
		{name: "stale source", mutate: func(source, _, _ *unstructured.Unstructured) { source.SetGeneration(4) }, want: testGatewayStaleCondition},
		{name: "stale gateway", mutate: func(_, gateway, _ *unstructured.Unstructured) { gateway.SetGeneration(3) }, want: testGatewayStaleCondition},
		{name: "deleting source", mutate: func(source, _, _ *unstructured.Unstructured) { source.SetDeletionTimestamp(new(metav1.Now())) }, want: "is deleting"},
		{name: "deleting gateway class", mutate: func(_, _, class *unstructured.Unstructured) {
			class.SetDeletionTimestamp(new(metav1.Now()))
			class.SetFinalizers([]string{"example.com/test"})
		}, want: "is deleting"},
		{name: "foreign controller", mutate: func(_, _, class *unstructured.Unstructured) {
			class.Object["spec"].(map[string]any)["controllerName"] = "other.example.com/controller"
		}, want: "has no status from GatewayClass controller"},
		{name: "unqualified listener", mutate: func(_, gateway, _ *unstructured.Unstructured) {
			gateway.Object[testGatewayStatusField].(map[string]any)[testGatewayListenersField] = []any{testGatewayListenerStatus(testGatewaySection, 1)}
		}, want: testGatewayStaleCondition},
		{name: "duplicate listener status", mutate: func(_, gateway, _ *unstructured.Unstructured) {
			status := testGatewayListenerStatus(testGatewaySection, 2)
			gateway.Object[testGatewayStatusField].(map[string]any)[testGatewayListenersField] = []any{status, status}
		}, want: "duplicate status"},
		{name: "unresolved listener", mutate: func(_, gateway, _ *unstructured.Unstructured) {
			listener := testGatewayListenerStatus(testGatewaySection, 2)
			listener[testGatewayConditionsField] = testGatewayConditions(2, "Accepted", "Programmed")
			gateway.Object[testGatewayStatusField].(map[string]any)[testGatewayListenersField] = []any{listener}
		}, want: "missing its ResolvedRefs"},
		{name: "explicitly conflicted", mutate: func(_, gateway, _ *unstructured.Unstructured) {
			conditions := testGatewayConditions(2, "Accepted", "Programmed", "ResolvedRefs", "Conflicted")
			conditions[3].(map[string]any)[testGatewayStatusField] = string(metav1.ConditionTrue)
			listener := testGatewayListenerStatus(testGatewaySection, 2)
			listener[testGatewayConditionsField] = conditions
			gateway.Object[testGatewayStatusField].(map[string]any)[testGatewayListenersField] = []any{listener}
		}, want: "current Conflicted=False"},
		{name: "supported kinds missing route", mutate: func(_, gateway, _ *unstructured.Unstructured) {
			listener := testGatewayListenerStatus(testGatewaySection, 2)
			listener["supportedKinds"] = []any{map[string]any{testGatewayKindField: TLSRouteKind}}
			gateway.Object[testGatewayStatusField].(map[string]any)[testGatewayListenersField] = []any{listener}
		}, want: "does not support HTTPRoute"},
		{name: "no supported kinds", mutate: func(_, gateway, _ *unstructured.Unstructured) {
			listener := testGatewayListenerStatus(testGatewaySection, 2)
			listener["supportedKinds"] = []any{}
			gateway.Object[testGatewayStatusField].(map[string]any)[testGatewayListenersField] = []any{listener}
		}, want: "does not support HTTPRoute"},
		{name: "disallowed route kind", mutate: func(_, gateway, _ *unstructured.Unstructured) {
			listener := testGatewayListener(testGatewaySection, httpListener, testGatewayHostname, 80)
			listener["allowedRoutes"] = map[string]any{"kinds": []any{map[string]any{testGatewayKindField: TLSRouteKind}}}
			gateway.Object["spec"].(map[string]any)[testGatewayListenersField] = []any{listener}
		}, want: "does not allow HTTPRoute"},
		{name: "duplicate parent status", mutate: func(source, _, _ *unstructured.Unstructured) {
			status := testGatewayParentStatus(map[string]any{testGatewayNameField: testGatewayName})
			source.Object[testGatewayStatusField].(map[string]any)["parents"] = []any{status, status}
		}, want: "duplicate status"},
		{name: "foreign parent section", mutate: func(source, _, _ *unstructured.Unstructured) {
			status := testGatewayParentStatus(map[string]any{testGatewayNameField: testGatewayName, testGatewaySectionField: testGatewaySection})
			source.Object[testGatewayStatusField].(map[string]any)["parents"] = []any{status}
		}, want: "has no status from GatewayClass controller"},
		{name: "malformed parent ref port", mutate: func(source, _, _ *unstructured.Unstructured) {
			source.Object["spec"].(map[string]any)["parentRefs"] = []any{map[string]any{testGatewayNameField: testGatewayName, testGatewayPortField: "80"}}
		}, want: "invalid HTTPRoute"},
		{name: "parent ref selects a different port", mutate: func(source, _, _ *unstructured.Unstructured) {
			source.Object["spec"].(map[string]any)["parentRefs"] = []any{map[string]any{testGatewayNameField: testGatewayName, testGatewayPortField: int64(8888)}}
		}, want: "no listener matching"},
		{name: "missing required route conditions", mutate: func(source, _, _ *unstructured.Unstructured) {
			status := testGatewayParentStatus(map[string]any{testGatewayNameField: testGatewayName})
			status[testGatewayConditionsField] = testGatewayConditions(3, "Accepted")
			source.Object[testGatewayStatusField].(map[string]any)["parents"] = []any{status}
		}, want: "missing its ResolvedRefs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source, gateway, class := testGatewayRoute(HTTPRouteKind), testGateway(), testGatewayClass()
			if tc.mutate != nil {
				tc.mutate(source, gateway, class)
			}
			got, err := SelectGateway(t.Context(), testGatewayReader(t, gateway, class), testGatewayExposure(HTTPRouteKind), source)
			if tc.want != "" {
				requireInvalidGatewaySelection(t, got, err, tc.want)
			} else if err != nil || got.Hostname != testGatewayHostname {
				t.Fatalf("SelectGateway returned %#v, %v", got, err)
			}
		})
	}
}

func TestSelectGatewayCrossNamespaceParent(t *testing.T) {
	gateway := testGateway()
	gateway.SetNamespace("infrastructure")
	exposure, route := testGatewayExposure(HTTPRouteKind), testGatewayRoute(HTTPRouteKind)
	parent := map[string]any{testGatewayNameField: testGatewayName, testGatewayNamespaceField: gateway.GetNamespace(), testGatewayPortField: int64(80), testGatewaySectionField: testGatewaySection}
	route.Object["spec"].(map[string]any)["parentRefs"] = []any{parent, map[string]any{"group": "", testGatewayKindField: "Service", testGatewayNameField: "ignored"}}
	statusParent := runtime.DeepCopyJSON(parent)
	statusParent["group"], statusParent[testGatewayKindField] = GatewayAPIGroup, GatewayKind
	route.Object[testGatewayStatusField].(map[string]any)["parents"] = []any{testGatewayParentStatus(statusParent)}
	namespace := &corev1.Namespace{Name: route.GetNamespace(), Labels: map[string]string{testGatewayNetworkLabel: "published"}}

	for _, tc := range []struct {
		name        string
		namespaces  map[string]any
		wantInvalid bool
	}{
		{name: "default same namespace", wantInvalid: true},
		{name: "no allowed namespaces", namespaces: map[string]any{testGatewayFromField: testGatewayNoNamespaces}, wantInvalid: true},
		{name: "all namespaces", namespaces: map[string]any{testGatewayFromField: "All"}},
		{name: "selector matches", namespaces: map[string]any{testGatewayFromField: testGatewayNamespaceSelector, "selector": map[string]any{"matchLabels": map[string]any{testGatewayNetworkLabel: "published"}}}},
		{name: "selector denies", namespaces: map[string]any{testGatewayFromField: testGatewayNamespaceSelector, "selector": map[string]any{"matchLabels": map[string]any{testGatewayNetworkLabel: "internal"}}}, wantInvalid: true},
		{name: "selector missing", namespaces: map[string]any{testGatewayFromField: testGatewayNamespaceSelector}, wantInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener := testGatewayListener(testGatewaySection, httpListener, testGatewayHostname, 80)
			if tc.namespaces != nil {
				listener["allowedRoutes"] = map[string]any{"namespaces": tc.namespaces}
			}
			gateway.Object["spec"].(map[string]any)[testGatewayListenersField] = []any{listener}
			got, err := SelectGateway(t.Context(), testGatewayReader(t, gateway, testGatewayClass(), namespace), exposure, route)
			if tc.wantInvalid {
				requireInvalidGatewaySelection(t, got, err, "")
			} else if err != nil || got.Gateway.GetNamespace() != gateway.GetNamespace() {
				t.Fatalf("SelectGateway returned %#v, %v", got, err)
			}
		})
	}
}

func TestSelectGatewayAmbiguity(t *testing.T) {
	gateway, class := testGateway(), testGatewayClass()
	exposure, route := testGatewayExposure(HTTPRouteKind), testGatewayRoute(HTTPRouteKind)
	second := "alternate"
	gateway.Object["spec"].(map[string]any)[testGatewayListenersField] = []any{
		testGatewayListener(testGatewaySection, httpListener, testGatewayHostname, 80),
		testGatewayListener(second, httpListener, testGatewayHostname, 8080),
	}
	gateway.Object[testGatewayStatusField].(map[string]any)[testGatewayListenersField] = []any{
		testGatewayListenerStatus(testGatewaySection, 2), testGatewayListenerStatus(second, 2),
	}
	reader := testGatewayReader(t, gateway, class)
	got, err := SelectGateway(t.Context(), reader, exposure, route)
	requireInvalidGatewaySelection(t, got, err, "multiple Gateway attachments")
	exposure.Spec.SourceRef.SectionName = second
	got, err = SelectGateway(t.Context(), reader, exposure, route)
	if err != nil || got.Port != 8080 {
		t.Fatalf("explicit section SelectGateway returned %#v, %v", got, err)
	}

	exposure.Spec.SourceRef.SectionName = testGatewaySection
	anotherGateway := gateway.DeepCopy()
	anotherGateway.SetName("other")
	anotherParent := map[string]any{testGatewayNameField: anotherGateway.GetName(), testGatewaySectionField: testGatewaySection}
	route.Object["spec"].(map[string]any)["parentRefs"] = []any{map[string]any{testGatewayNameField: testGatewayName}, anotherParent}
	route.Object[testGatewayStatusField].(map[string]any)["parents"] = []any{
		testGatewayParentStatus(map[string]any{testGatewayNameField: testGatewayName}), testGatewayParentStatus(anotherParent),
	}
	got, err = SelectGateway(t.Context(), testGatewayReader(t, gateway, anotherGateway, class), exposure, route)
	requireInvalidGatewaySelection(t, got, err, "multiple Gateway attachments")
}

func TestSelectGatewayListenerPrecedence(t *testing.T) {
	gateway := testGateway()
	exposure := testGatewayExposure(GatewayKind)
	exposure.Spec.Hostname = testGatewayHostname
	exposure.Spec.SourceRef.SectionName = testGatewaySection
	gateway.Object["spec"].(map[string]any)[testGatewayListenersField] = []any{
		testGatewayListener(testGatewaySection, httpListener, testGatewayWildcard, 80),
		testGatewayListener("exact", httpListener, testGatewayHostname, 80),
	}
	gateway.Object[testGatewayStatusField].(map[string]any)[testGatewayListenersField] = []any{
		testGatewayListenerStatus(testGatewaySection, 2), testGatewayListenerStatus("exact", 2),
	}
	got, err := SelectGateway(t.Context(), nil, exposure, gateway)
	requireInvalidGatewaySelection(t, got, err, "may take precedence")
	exposure.Spec.SourceRef.SectionName = "exact"
	got, err = SelectGateway(t.Context(), nil, exposure, gateway)
	if err != nil || got.SectionName != "exact" {
		t.Fatalf("explicit section SelectGateway returned %#v, %v", got, err)
	}
}

func TestSelectGatewayListenerSets(t *testing.T) {
	for _, tc := range []struct {
		name        string
		from        string
		attached    int64
		wantInvalid bool
	}{
		{name: "default none"},
		{name: "explicit none", from: testGatewayNoNamespaces},
		{name: "allows external listeners", from: testGatewayNamespaceSelector, wantInvalid: true},
		{name: "attached ListenerSets despite current namespace policy", from: testGatewayNoNamespaces, attached: 1, wantInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := testGateway()
			if tc.from != "" {
				gateway.Object["spec"].(map[string]any)["allowedListeners"] = map[string]any{"namespaces": map[string]any{testGatewayFromField: tc.from}}
			}
			gateway.Object[testGatewayStatusField].(map[string]any)["attachedListenerSets"] = tc.attached
			exposure := testGatewayExposure(GatewayKind)
			got, err := SelectGateway(t.Context(), nil, exposure, gateway)
			if tc.wantInvalid {
				requireInvalidGatewaySelection(t, got, err, "ListenerSets")
			} else if err != nil || got.Hostname != testGatewayHostname {
				t.Fatalf("SelectGateway returned %#v, %v", got, err)
			}
		})
	}
}

func TestSelectGatewayListenerProtocol(t *testing.T) {
	for _, tc := range []struct {
		name        string
		source      string
		mode        string
		origin      string
		listener    string
		tlsMode     string
		wantInvalid bool
	}{
		{name: "HTTPRoute HTTPS", source: HTTPRouteKind, mode: cfztv1alpha1.RoutingModeGateway, origin: httpsProtocol, listener: httpsListener},
		{name: "Gateway protocol mismatch", source: GatewayKind, mode: cfztv1alpha1.RoutingModeGateway, origin: DefaultProtocol, listener: httpsListener, wantInvalid: true},
		{name: "HTTPRoute Backend protocol independent", source: HTTPRouteKind, mode: cfztv1alpha1.RoutingModeBackend, origin: DefaultProtocol, listener: httpsListener},
		{name: "TLSRoute Passthrough", source: TLSRouteKind, mode: cfztv1alpha1.RoutingModeGateway, origin: httpsProtocol, listener: tlsListener},
		{name: "TLSRoute requires HTTPS", source: TLSRouteKind, mode: cfztv1alpha1.RoutingModeBackend, origin: DefaultProtocol, listener: tlsListener, wantInvalid: true},
		{name: "TLSRoute requires Passthrough", source: TLSRouteKind, mode: cfztv1alpha1.RoutingModeGateway, origin: httpsProtocol, listener: tlsListener, tlsMode: "Terminate", wantInvalid: true},
		{name: "TLSRoute requires TLS listener", source: TLSRouteKind, mode: cfztv1alpha1.RoutingModeGateway, origin: httpsProtocol, listener: httpsListener, wantInvalid: true},
		{name: "HTTPRoute excludes TLS listener", source: HTTPRouteKind, mode: cfztv1alpha1.RoutingModeGateway, origin: httpsProtocol, listener: tlsListener, wantInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := testGateway()
			listener := testGatewayListener(testGatewaySection, tc.listener, testGatewayHostname, 443)
			if tc.tlsMode != "" {
				listener["tls"].(map[string]any)["mode"] = tc.tlsMode
			}
			gateway.Object["spec"].(map[string]any)[testGatewayListenersField] = []any{listener}
			exposure := testGatewayExposure(tc.source)
			exposure.Spec.Origin.Protocol = tc.origin
			exposure.Spec.Origin.RoutingMode = tc.mode
			source := gateway
			if tc.source != GatewayKind {
				source = testGatewayRoute(tc.source)
			}
			got, err := SelectGateway(t.Context(), testGatewayReader(t, gateway, testGatewayClass()), exposure, source)
			if tc.wantInvalid {
				requireInvalidGatewaySelection(t, got, err, "")
			} else if err != nil || got.Protocol != tc.listener {
				t.Fatalf("SelectGateway returned %#v, %v", got, err)
			}
		})
	}
}

type testGatewayErrorReader struct {
	client.Reader
	err error
}

func (r testGatewayErrorReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

func TestSelectGatewayReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		invalid bool
	}{
		{name: "missing parent", err: apierrors.NewNotFound(schema.GroupResource{Group: GatewayAPIGroup, Resource: "gateways"}, testGatewayName), invalid: true},
		{name: "forbidden parent", err: apierrors.NewForbidden(schema.GroupResource{Group: GatewayAPIGroup, Resource: "gateways"}, testGatewayName, errors.New("denied")), invalid: true},
		{name: "transient failure", err: apierrors.NewTimeoutError("temporary failure", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SelectGateway(t.Context(), testGatewayErrorReader{err: tc.err}, testGatewayExposure(HTTPRouteKind), testGatewayRoute(HTTPRouteKind))
			if got != nil || !errors.Is(err, tc.err) || errors.Is(err, ErrInvalidOrigin) != tc.invalid {
				t.Fatalf("SelectGateway returned %#v, %v; want input error and ErrInvalidOrigin=%t", got, err, tc.invalid)
			}
		})
	}
}

func requireInvalidGatewaySelection(t *testing.T, got *GatewaySelection, err error, message string) {
	t.Helper()
	if got != nil || !errors.Is(err, ErrInvalidOrigin) || !strings.Contains(err.Error(), message) {
		t.Fatalf("SelectGateway returned %#v, %v; want ErrInvalidOrigin containing %q", got, err, message)
	}
}
