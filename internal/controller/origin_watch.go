package controller

import (
	"context"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

// Profile status is informational. Only desired state and lifecycle events
// invalidate the consumer's effective settings.
var profileDependencyChanges = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		old, current := e.ObjectOld, e.ObjectNew
		return old.GetGeneration() != current.GetGeneration() || old.GetUID() != current.GetUID() ||
			!old.GetDeletionTimestamp().Equal(current.GetDeletionTimestamp())
	},
}

func exposureCABundleRefNames(exposure *cfztv1alpha1.CloudflareExposure) []string {
	var names []string
	add := func(spec *cfztv1alpha1.OriginSpec) {
		if spec != nil && spec.TLS != nil && spec.TLS.CABundleRef != nil {
			name := spec.TLS.CABundleRef.Name
			if name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	add(exposure.Spec.Origin)
	for _, route := range exposure.Spec.Routes {
		add(&route.Origin)
	}
	return names
}

func exposuresForProfile(ctx context.Context, c client.Client, name, namespace string) []cfztv1alpha1.CloudflareExposure {
	var exposures cfztv1alpha1.CloudflareExposureList
	if err := c.List(ctx, &exposures, client.InNamespace(namespace), client.MatchingFields{exposureIndexProfileRef: name}); err != nil {
		logf.FromContext(ctx).Error(err, "List exposures referencing profile", "profile", name, "exposureNamespace", namespace)
		return nil
	}
	return exposures.Items
}

func exposuresForCAConfigMap(ctx context.Context, c client.Client, obj client.Object) []cfztv1alpha1.CloudflareExposure {
	key := client.ObjectKeyFromObject(obj)
	var exposures cfztv1alpha1.CloudflareExposureList
	if err := c.List(ctx, &exposures, client.InNamespace(key.Namespace), client.MatchingFields{exposureIndexCABundleRef: key.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "List exposures referencing origin CA", "configMap", key)
	}
	profiles, err := listProfilesByCAConfigMap(ctx, c, key.Name)
	if err != nil {
		logf.FromContext(ctx).Error(err, "List exposure profiles referencing origin CA", "configMap", key)
		return exposures.Items
	}
	if len(profiles) == 0 {
		return exposures.Items
	}
	seen := make(map[string]struct{}, len(exposures.Items))
	for _, exposure := range exposures.Items {
		seen[exposure.Name] = struct{}{}
	}
	// A cluster-scoped profile's CA reference is relative to each consumer.
	for _, profile := range profiles {
		for _, exposure := range exposuresForProfile(ctx, c, profile.Name, key.Namespace) {
			if _, ok := seen[exposure.Name]; ok {
				continue
			}
			seen[exposure.Name] = struct{}{}
			exposures.Items = append(exposures.Items, exposure)
		}
	}
	return exposures.Items
}

func (r *CloudflareExposureReconciler) requestsForCAConfigMap(ctx context.Context, obj client.Object) []reconcile.Request {
	return requestsForExposures(exposuresForCAConfigMap(ctx, r.Client, obj))
}

func (r *CloudflareExposureReconciler) requestsForProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	return requestsForExposures(exposuresForProfile(ctx, r.Client, obj.GetName(), metav1.NamespaceAll))
}

func requestsForExposures(exposures []cfztv1alpha1.CloudflareExposure) []reconcile.Request {
	requests := make([]reconcile.Request, 0, len(exposures))
	for _, exposure := range exposures {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&exposure)})
	}
	return requests
}

func (r *CloudflareTunnelReconciler) requestsForCAConfigMap(ctx context.Context, obj client.Object) []reconcile.Request {
	return requestsForExposureTunnels(exposuresForCAConfigMap(ctx, r.Client, obj))
}

func (r *CloudflareTunnelReconciler) requestsForProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	return requestsForExposureTunnels(exposuresForProfile(ctx, r.Client, obj.GetName(), metav1.NamespaceAll))
}

func (r *CloudflareTunnelReconciler) requestsForProfilePolicy(ctx context.Context, obj client.Object) []reconcile.Request {
	exposures, err := listExposuresByPolicy(ctx, r.Client, obj.GetName())
	if err != nil {
		logf.FromContext(ctx).Error(err, "List exposures referencing Access policy", "policy", obj.GetName())
		return nil
	}
	exposures = slices.DeleteFunc(exposures, func(exposure cfztv1alpha1.CloudflareExposure) bool {
		return !profiledExposure(&exposure) && len(exposure.Spec.Routes) == 0
	})
	return requestsForExposureTunnels(exposures)
}

func requestsForExposureTunnels(exposures []cfztv1alpha1.CloudflareExposure) []reconcile.Request {
	requests := make([]reconcile.Request, 0, len(exposures))
	seen := make(map[string]struct{}, len(exposures))
	for _, exposure := range exposures {
		name := exposure.Spec.TunnelRef.Name
		if _, ok := seen[name]; ok || name == "" {
			continue
		}
		seen[name] = struct{}{}
		requests = append(requests, reconcile.Request{Name: name})
	}
	return requests
}
