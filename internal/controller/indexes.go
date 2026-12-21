package controller

import (
	"context"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const (
	exposureIndexTunnelRefName = "spec.tunnelRef.name"
	exposureIndexHostname      = "spec.hostname"
	exposureIndexPolicyRefName = "spec.access.applications.policies.policyRef.name"
	exposureIndexFailoverGroup = "spec.failover.group"
	exposureIndexCABundleRef   = "spec.origin.tls.caBundleRef.name"
	exposureIndexProfileRef    = "spec.profileRef.name"
	exposureIndexGatewaySource = "gatewayAPISource"
	profileIndexCABundleRef    = "spec.origin.tls.caBundleRef.name"
	tunnelRouteIndexTunnelRef  = "spec.tunnelRef.name"
)

func indexCloudflareExposureFields(ctx context.Context, mgr ctrl.Manager) error {
	if err := indexCloudflareExposureProfileFields(ctx, mgr); err != nil {
		return err
	}
	indexer := mgr.GetFieldIndexer()
	if err := indexer.IndexField(ctx, &cfztv1alpha1.CloudflareExposure{}, exposureIndexTunnelRefName, func(obj client.Object) []string {
		exposure := obj.(*cfztv1alpha1.CloudflareExposure)
		if exposure.Spec.TunnelRef.Name == "" {
			return nil
		}
		return []string{exposure.Spec.TunnelRef.Name}
	}); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &cfztv1alpha1.CloudflareExposure{}, exposureIndexHostname, func(obj client.Object) []string {
		exposure := obj.(*cfztv1alpha1.CloudflareExposure)
		if exposure.Spec.Hostname == "" {
			return nil
		}
		return []string{exposure.Spec.Hostname}
	}); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &cfztv1alpha1.CloudflareExposure{}, exposureIndexPolicyRefName, func(obj client.Object) []string {
		exposure := obj.(*cfztv1alpha1.CloudflareExposure)
		return exposurePolicyRefNames(exposure)
	}); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &cfztv1alpha1.CloudflareExposure{}, exposureIndexCABundleRef, func(obj client.Object) []string {
		exposure := obj.(*cfztv1alpha1.CloudflareExposure)
		origin := exposure.Spec.Origin
		if origin == nil || origin.TLS == nil || origin.TLS.CABundleRef == nil || origin.TLS.CABundleRef.Name == "" {
			return nil
		}
		return []string{origin.TLS.CABundleRef.Name}
	}); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &cfztv1alpha1.CloudflareExposure{}, exposureIndexProfileRef, func(obj client.Object) []string {
		exposure := obj.(*cfztv1alpha1.CloudflareExposure)
		if ref := exposure.Spec.ProfileRef; ref != nil && ref.Name != "" {
			return []string{ref.Name}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &cfztv1alpha1.CloudflareExposure{}, exposureIndexGatewaySource, gatewaySourceIndexValues); err != nil {
		return err
	}
	return indexer.IndexField(ctx, &cfztv1alpha1.CloudflareExposure{}, exposureIndexFailoverGroup, func(obj client.Object) []string {
		exposure := obj.(*cfztv1alpha1.CloudflareExposure)
		if exposure.Spec.Failover == nil || exposure.Spec.Failover.Group == "" {
			return nil
		}
		return []string{exposure.Spec.Failover.Group}
	})
}

func indexCloudflareExposureProfileFields(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &cfztv1alpha1.CloudflareExposureProfile{}, profileIndexCABundleRef, func(obj client.Object) []string {
		if ref := profileCABundleRef(obj.(*cfztv1alpha1.CloudflareExposureProfile)); ref != nil && ref.Name != "" {
			return []string{ref.Name}
		}
		return nil
	})
}

func profileCABundleRef(profile *cfztv1alpha1.CloudflareExposureProfile) *cfztv1alpha1.CABundleRef {
	if upstream := profile.Spec.Origin; upstream != nil && upstream.TLS != nil {
		return upstream.TLS.CABundleRef
	}
	return nil
}

func listProfilesByCAConfigMap(ctx context.Context, c client.Client, key client.ObjectKey) ([]cfztv1alpha1.CloudflareExposureProfile, error) {
	var profiles cfztv1alpha1.CloudflareExposureProfileList
	if err := c.List(ctx, &profiles, client.InNamespace(key.Namespace), client.MatchingFields{profileIndexCABundleRef: key.Name}); err != nil {
		return nil, err
	}
	return profiles.Items, nil
}

func listExposuresByProfile(ctx context.Context, c client.Client, key client.ObjectKey) ([]cfztv1alpha1.CloudflareExposure, error) {
	var exposures cfztv1alpha1.CloudflareExposureList
	if err := c.List(ctx, &exposures, client.InNamespace(key.Namespace), client.MatchingFields{exposureIndexProfileRef: key.Name}); err != nil {
		return nil, err
	}
	return exposures.Items, nil
}

func gatewaySourceIndexValues(obj client.Object) []string {
	exposure := obj.(*cfztv1alpha1.CloudflareExposure)
	ref, upstream := exposure.Spec.SourceRef, exposure.Spec.Origin
	if ref == nil || ref.ApiVersion != origin.HTTPRouteAPIVersion || upstream == nil || upstream.RoutingMode == "" {
		return nil
	}
	return []string{gatewayWatchKey{kind: ref.Kind, namespace: exposure.Namespace, name: ref.Name}.indexValue()}
}

func indexCloudflareTunnelRouteFields(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &cfztv1alpha1.CloudflareTunnelRoute{}, tunnelRouteIndexTunnelRef, func(obj client.Object) []string {
		route := obj.(*cfztv1alpha1.CloudflareTunnelRoute)
		if route.Spec.TunnelRef.Name == "" {
			return nil
		}
		return []string{route.Spec.TunnelRef.Name}
	})
}

func listCloudflareTunnelRoutesByField(ctx context.Context, c client.Client, field, value string) ([]cfztv1alpha1.CloudflareTunnelRoute, error) {
	var list cfztv1alpha1.CloudflareTunnelRouteList
	if err := c.List(ctx, &list, client.MatchingFields{field: value}); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func listCloudflareExposuresByField(ctx context.Context, c client.Client, field, value string) ([]cfztv1alpha1.CloudflareExposure, error) {
	var list cfztv1alpha1.CloudflareExposureList
	if err := c.List(ctx, &list, client.MatchingFields{field: value}); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func listExposuresByTunnel(ctx context.Context, c client.Client, tunnelName string) ([]cfztv1alpha1.CloudflareExposure, error) {
	return listCloudflareExposuresByField(ctx, c, exposureIndexTunnelRefName, tunnelName)
}

func listExposuresByHostname(ctx context.Context, c client.Client, hostname string) ([]cfztv1alpha1.CloudflareExposure, error) {
	return listCloudflareExposuresByField(ctx, c, exposureIndexHostname, hostname)
}

func listExposuresByPolicy(ctx context.Context, c client.Client, policyName string) ([]cfztv1alpha1.CloudflareExposure, error) {
	return listCloudflareExposuresByField(ctx, c, exposureIndexPolicyRefName, policyName)
}

func listExposuresByFailoverGroup(ctx context.Context, c client.Client, group string) ([]cfztv1alpha1.CloudflareExposure, error) {
	return listCloudflareExposuresByField(ctx, c, exposureIndexFailoverGroup, group)
}

func listRoutesByTunnel(ctx context.Context, c client.Client, tunnelName string) ([]cfztv1alpha1.CloudflareTunnelRoute, error) {
	return listCloudflareTunnelRoutesByField(ctx, c, tunnelRouteIndexTunnelRef, tunnelName)
}

func exposurePolicyRefNames(exposure *cfztv1alpha1.CloudflareExposure) []string {
	names := make(map[string]struct{})
	for _, app := range exposure.Spec.Access.Applications {
		for _, policy := range app.Policies {
			if policy.PolicyRef.Name == "" {
				continue
			}
			names[policy.PolicyRef.Name] = struct{}{}
		}
	}
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	return out
}
