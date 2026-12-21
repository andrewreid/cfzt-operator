package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

func exposuresForCAConfigMap(ctx context.Context, c client.Client, obj client.Object) []cfztv1alpha1.CloudflareExposure {
	var exposures cfztv1alpha1.CloudflareExposureList
	if err := c.List(ctx, &exposures, client.InNamespace(obj.GetNamespace()), client.MatchingFields{exposureIndexCABundleRef: obj.GetName()}); err != nil {
		logf.FromContext(ctx).Error(err, "List exposures referencing origin CA", "configMap", client.ObjectKeyFromObject(obj))
		return nil
	}
	return exposures.Items
}

func (r *CloudflareExposureReconciler) requestsForCAConfigMap(ctx context.Context, obj client.Object) []reconcile.Request {
	exposures := exposuresForCAConfigMap(ctx, r.Client, obj)
	requests := make([]reconcile.Request, 0, len(exposures))
	for _, exposure := range exposures {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&exposure)})
	}
	return requests
}

func (r *CloudflareTunnelReconciler) requestsForCAConfigMap(ctx context.Context, obj client.Object) []reconcile.Request {
	exposures := exposuresForCAConfigMap(ctx, r.Client, obj)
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
