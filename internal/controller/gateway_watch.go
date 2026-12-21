package controller

import (
	"context"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const (
	gatewayIndexClass          = "spec.gatewayClassName"
	routeIndexGatewayOrService = "gatewayOrServiceRef"
)

type gatewayWatchKey struct {
	kind, namespace, name string
}

func (key gatewayWatchKey) indexValue() string {
	return key.kind + "/" + key.namespace + "/" + key.name
}

func watchKeyFor(kind string, obj client.Object) gatewayWatchKey {
	return gatewayWatchKey{kind: kind, namespace: obj.GetNamespace(), name: obj.GetName()}
}

// These indexes are shared by both controller watches and registered once on
// the manager by the Exposure controller alongside its other dependency indexes.
func indexGatewayAPIDependencies(ctx context.Context, indexer client.FieldIndexer, available GatewayAPIAvailability) error {
	if available.Gateway && available.GatewayClass {
		if err := indexer.IndexField(ctx, gatewayAPIObject(origin.GatewayKind), gatewayIndexClass, gatewayClassIndexValues); err != nil {
			return err
		}
	}
	for _, kind := range available.routeKinds() {
		if err := indexer.IndexField(ctx, gatewayAPIObject(kind), routeIndexGatewayOrService, routeDependencyIndexValues); err != nil {
			return err
		}
	}
	return nil
}

func gatewayClassIndexValues(obj client.Object) []string {
	gateway := obj.(*unstructured.Unstructured)
	name, _, _ := unstructured.NestedString(gateway.Object, "spec", "gatewayClassName")
	if name == "" {
		return nil
	}
	return []string{name}
}

func routeDependencyIndexValues(obj client.Object) []string {
	route := obj.(*unstructured.Unstructured)
	parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
	keys := make([]string, 0, len(parents))
	for _, parent := range parents {
		ref, _ := parent.(map[string]any)
		key := gatewayWatchKey{kind: origin.GatewayKind, namespace: route.GetNamespace()}
		if key, ok := indexedReference(ref, origin.GatewayAPIGroup, key); ok {
			keys = append(keys, key.indexValue())
		}
	}
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	for _, rule := range rules {
		fields, _ := rule.(map[string]any)
		backends, _, _ := unstructured.NestedSlice(fields, "backendRefs")
		for _, backend := range backends {
			ref, _ := backend.(map[string]any)
			key := gatewayWatchKey{kind: origin.ServiceKind, namespace: route.GetNamespace()}
			if key, ok := indexedReference(ref, "", key); ok && key.namespace == route.GetNamespace() {
				keys = append(keys, key.indexValue())
			}
		}
	}
	return keys
}

func indexedReference(ref map[string]any, group string, key gatewayWatchKey) (gatewayWatchKey, bool) {
	if value, found := ref["group"]; found && value != group {
		return gatewayWatchKey{}, false
	}
	if value, found := ref["kind"]; found && value != key.kind {
		return gatewayWatchKey{}, false
	}
	if value, found := ref["namespace"]; found {
		key.namespace, _ = value.(string)
	}
	key.name, _ = ref["name"].(string)
	return key, key.name != "" && key.namespace != ""
}

type gatewayDependencyMapper struct {
	// Indexed unstructured lookups must use the cache explicitly.
	reader    client.Reader
	available GatewayAPIAvailability
}

func watchGatewayAPIDependencies(b *builder.Builder, cache client.Reader, available GatewayAPIAvailability, target func(*cfztv1alpha1.CloudflareExposure) types.NamespacedName) *builder.Builder {
	mapper := gatewayDependencyMapper{reader: cache, available: available}
	// The mapping handler maps both versions of an updated Service so changing
	// its association also reconciles the previous Gateway's Exposures.
	mapHandler := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		return mapper.requests(ctx, obj, target)
	})
	changes := builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})
	for _, kind := range []string{origin.GatewayKind, origin.GatewayClassKind, origin.HTTPRouteKind, origin.TLSRouteKind} {
		if available.SupportsKind(kind) {
			b.Watches(gatewayAPIObject(kind), mapHandler, changes)
		}
	}
	if available.Gateway {
		b.Watches(&corev1.Service{}, mapHandler, changes)
	}
	return b
}

func (m gatewayDependencyMapper) requests(ctx context.Context, obj client.Object, target func(*cfztv1alpha1.CloudflareExposure) types.NamespacedName) []reconcile.Request {
	keys := make(map[gatewayWatchKey]struct{})
	switch obj := obj.(type) {
	case *corev1.Service:
		m.addRoutesFor(ctx, watchKeyFor(origin.ServiceKind, obj), keys)
		for _, gateway := range serviceGatewayKeys(obj) {
			m.addGateway(ctx, gateway, keys)
		}
	case *unstructured.Unstructured:
		key := watchKeyFor(obj.GetKind(), obj)
		switch key.kind {
		case origin.GatewayClassKind:
			m.addGatewaysForClass(ctx, key.name, keys)
		case origin.GatewayKind:
			m.addGateway(ctx, key, keys)
		case origin.HTTPRouteKind, origin.TLSRouteKind:
			keys[key] = struct{}{}
		}
	}
	var requests []reconcile.Request
	seen := make(map[types.NamespacedName]struct{})
	for key := range keys {
		var exposures cfztv1alpha1.CloudflareExposureList
		if err := m.reader.List(ctx, &exposures, client.MatchingFields{exposureIndexGatewaySource: key.indexValue()}); err != nil {
			logf.FromContext(ctx).Error(err, "List Exposures referencing Gateway API source", "sourceKind", key.kind, "source", types.NamespacedName{Namespace: key.namespace, Name: key.name})
			continue
		}
		for i := range exposures.Items {
			request := target(&exposures.Items[i])
			if _, exists := seen[request]; exists || request.Name == "" {
				continue
			}
			seen[request] = struct{}{}
			requests = append(requests, reconcile.Request{NamespacedName: request})
		}
	}
	return requests
}

func (m gatewayDependencyMapper) addGateway(ctx context.Context, key gatewayWatchKey, sources map[gatewayWatchKey]struct{}) {
	if _, exists := sources[key]; exists {
		return
	}
	sources[key] = struct{}{}
	m.addRoutesFor(ctx, key, sources)
}

func (m gatewayDependencyMapper) addGatewaysForClass(ctx context.Context, name string, sources map[gatewayWatchKey]struct{}) {
	if !m.available.Gateway {
		return
	}
	gateways := gatewayObjectList(origin.GatewayKind)
	if err := m.reader.List(ctx, gateways, client.MatchingFields{gatewayIndexClass: name}); err != nil {
		logf.FromContext(ctx).Error(err, "List Gateways referencing GatewayClass", "gatewayClass", name)
		return
	}
	for i := range gateways.Items {
		m.addGateway(ctx, watchKeyFor(origin.GatewayKind, &gateways.Items[i]), sources)
	}
}

func (m gatewayDependencyMapper) addRoutesFor(ctx context.Context, key gatewayWatchKey, sources map[gatewayWatchKey]struct{}) {
	for _, kind := range m.available.routeKinds() {
		routes := gatewayObjectList(kind)
		if err := m.reader.List(ctx, routes, client.MatchingFields{routeIndexGatewayOrService: key.indexValue()}); err != nil {
			logf.FromContext(ctx).Error(err, "List Gateway API routes referencing dependency", "routeKind", kind, "dependencyKind", key.kind,
				"dependency", types.NamespacedName{Namespace: key.namespace, Name: key.name})
			continue
		}
		for i := range routes.Items {
			sources[watchKeyFor(kind, &routes.Items[i])] = struct{}{}
		}
	}
}

func gatewayObjectList(kind string) *unstructured.UnstructuredList {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(origin.HTTPRouteAPIVersion)
	list.SetKind(kind + "List")
	return list
}

func serviceGatewayKeys(service *corev1.Service) []gatewayWatchKey {
	var keys []gatewayWatchKey
	if name := service.Labels[origin.GatewayNameLabel]; name != "" {
		keys = append(keys, gatewayWatchKey{kind: origin.GatewayKind, namespace: service.Namespace, name: name})
	}
	for _, owner := range service.OwnerReferences {
		group, _, _ := strings.Cut(owner.APIVersion, "/")
		if group == origin.GatewayAPIGroup && owner.Kind == origin.GatewayKind && owner.Name != "" {
			keys = append(keys, gatewayWatchKey{kind: origin.GatewayKind, namespace: service.Namespace, name: owner.Name})
		}
	}
	return keys
}
