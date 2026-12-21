package origin

import (
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

func resolveBackendOrigin(ctx context.Context, reader client.Reader, resolved *cfztv1alpha1.OriginSpec, route *unstructured.Unstructured) (*corev1.Service, error) {
	if resolved.Host != "" {
		return nil, nil
	}
	key, port, err := routeBackendService(route)
	if err != nil {
		return nil, gatewayInvalidf("cannot infer backend for %s %s: %v. Specify both origin.host and origin.port", route.GetKind(), client.ObjectKeyFromObject(route), err)
	}
	svc := &corev1.Service{}
	if err := reader.Get(ctx, key, svc); err != nil {
		return nil, gatewayServiceReadError(fmt.Sprintf("read backend Service %s", key), err)
	}
	if !serviceAllowsOrigin(svc, port) {
		return nil, gatewayInvalidf("backend Service %s must be a live non-ExternalName Service with TCP port %d", key, port)
	}
	resolved.Host, resolved.Port = serviceDNSName(svc), port
	return svc, nil
}

func routeBackendService(route *unstructured.Unstructured) (client.ObjectKey, int32, error) {
	rules, _, err := unstructured.NestedSlice(route.Object, "spec", "rules")
	if err != nil || len(rules) != 1 {
		return client.ObjectKey{}, 0, errors.New("a single rule is required")
	}
	rule, ok := rules[0].(map[string]any)
	if !ok || !onlyFields(rule, "name", "backendRefs", "filters", "matches") || !emptyList(rule, "filters") {
		return client.ObjectKey{}, 0, errors.New("the rule must have no filters or routing options")
	}
	if route.GetKind() == HTTPRouteKind && !onlyDefaultHTTPMatch(rule) {
		return client.ObjectKey{}, 0, errors.New("HTTPRoute matches must be omitted or use only PathPrefix /")
	}
	if route.GetKind() == TLSRouteKind && !emptyList(rule, "matches") {
		return client.ObjectKey{}, 0, errors.New("TLSRoute rules must have no matches")
	}

	backends, _, err := unstructured.NestedSlice(rule, "backendRefs")
	if err != nil || len(backends) != 1 {
		return client.ObjectKey{}, 0, errors.New("a single backend reference is required")
	}
	backend, ok := backends[0].(map[string]any)
	if !ok || !onlyFields(backend, "group", "kind", "name", "namespace", "port", "weight", "filters") || !emptyList(backend, "filters") {
		return client.ObjectKey{}, 0, errors.New("the backend must have no filters or routing options")
	}
	return backendServiceRef(backend, route.GetNamespace())
}

func backendServiceRef(backend map[string]any, routeNamespace string) (client.ObjectKey, int32, error) {
	group, _, err := unstructured.NestedString(backend, "group")
	if err != nil || group != "" {
		return client.ObjectKey{}, 0, errors.New("the backend reference must use the core API group")
	}
	kind, hasKind, err := unstructured.NestedString(backend, "kind")
	if err != nil || (hasKind && kind != ServiceKind) {
		return client.ObjectKey{}, 0, errors.New("the backend reference must be a Service")
	}
	namespace, hasNamespace, err := unstructured.NestedString(backend, "namespace")
	if err != nil || (hasNamespace && namespace != routeNamespace) {
		return client.ObjectKey{}, 0, errors.New("the backend reference must be in the route namespace")
	}
	name, _, err := unstructured.NestedString(backend, "name")
	if err != nil || len(validation.IsDNS1123Label(name)) != 0 {
		return client.ObjectKey{}, 0, errors.New("the backend reference must specify a valid Service name")
	}
	port, _, err := unstructured.NestedInt64(backend, "port")
	if err != nil || !validGatewayPort(port) {
		return client.ObjectKey{}, 0, errors.New("the backend reference must specify a port from 1 to 65535")
	}
	weight, hasWeight, err := unstructured.NestedInt64(backend, "weight")
	if err != nil || (hasWeight && weight <= 0) {
		return client.ObjectKey{}, 0, errors.New("the backend weight must be positive")
	}
	return client.ObjectKey{Namespace: routeNamespace, Name: name}, int32(port), nil
}

func onlyDefaultHTTPMatch(rule map[string]any) bool {
	matches, _, err := unstructured.NestedSlice(rule, "matches")
	if err != nil || len(matches) > 1 {
		return false
	}
	if len(matches) == 0 {
		return true
	}
	match, ok := matches[0].(map[string]any)
	if !ok || !onlyFields(match, "path", "headers", "queryParams") || !emptyList(match, "headers") || !emptyList(match, "queryParams") {
		return false
	}
	path, _, err := unstructured.NestedMap(match, "path")
	if err != nil || !onlyFields(path, "type", "value") {
		return false
	}
	pathType, hasType, err := unstructured.NestedString(path, "type")
	if err != nil || (hasType && pathType != "PathPrefix") {
		return false
	}
	value, hasValue, err := unstructured.NestedString(path, "value")
	return err == nil && (!hasValue || value == "/")
}

func onlyFields(object map[string]any, fields ...string) bool {
	for field := range object {
		if !slices.Contains(fields, field) {
			return false
		}
	}
	return true
}

func emptyList(object map[string]any, field string) bool {
	entries, _, err := unstructured.NestedSlice(object, field)
	return err == nil && len(entries) == 0
}
