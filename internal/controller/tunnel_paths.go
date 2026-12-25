package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

func (r *CloudflareTunnelReconciler) verifyTunnelPathRoute(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, expected *cfztv1alpha1.CloudflareExposure, route tunnelconfig.Route, options tunnelconfig.PlanOptions) error {
	reader := r.tunnelReader()
	var current cfztv1alpha1.CloudflareExposure
	if err := reader.Get(ctx, client.ObjectKeyFromObject(expected), &current); err != nil {
		if apierrors.IsNotFound(err) {
			options.Withdrawn[route.ExposureUID] = true
			return errTunnelPlanChanged
		}
		return err
	}
	if current.UID != expected.UID || current.Spec.TunnelRef.Name != tunnel.Name || !current.DeletionTimestamp.IsZero() {
		options.Withdrawn[route.ExposureUID] = true
		return errTunnelPlanChanged
	}
	access, err := currentPathAccess(ctx, reader, &current, tunnel)
	if err != nil && !access.Blocked {
		options.Invalid[route.ExposureUID] = true
		delete(options.PathAccess, route.ExposureUID)
		return err
	}
	plannedAccess := options.PathAccess[route.ExposureUID]
	if plannedAccess.Blocked && access.Hash == plannedAccess.Hash {
		// A block for the current Access intent remains safe even when the
		// Exposure still advertises an approval for an expired lease.
		access = plannedAccess
	}
	if !equality.Semantic.DeepEqual(access, plannedAccess) {
		if access.Blocked {
			options.PathAccess[route.ExposureUID] = access
		}
		return errTunnelPlanChanged
	}
	if current.Generation != expected.Generation {
		return errTunnelPlanChanged
	}
	resolved, sourceHash, err := currentExposureOrigin(ctx, reader, r.GatewayAPI, &current)
	if err == nil {
		var plan tunnelconfig.ExposurePlan
		plan, _, err = resolveExposurePathPlan(ctx, reader, resolved)
		if err == nil && (plan.Hash != route.Hash || sourceHash != route.SourceHash) {
			if plan.HasUnavailableOrigins() {
				options.PathPlans[route.ExposureUID] = plan
				options.SourceHashes[route.ExposureUID] = sourceHash
			}
			return errTunnelPlanChanged
		}
	}
	if errors.Is(err, origin.ErrInvalidOrigin) {
		options.Withdrawn[route.ExposureUID] = true
		return errTunnelPlanChanged
	}
	if errors.Is(err, errExposureSourceDefaultsPending) {
		return errTunnelPlanChanged
	}
	if err != nil {
		return err
	}
	if err := verifyOpeningPathLease(ctx, cfClient, tunnel, &current, access); errors.Is(err, errPromotionInputsChanged) {
		options.PathAccess[route.ExposureUID] = tunnelconfig.PathAccess{Hash: access.Hash, Blocked: true}
		return errTunnelPlanChanged
	} else if err != nil {
		options.Invalid[route.ExposureUID] = true
		delete(options.PathAccess, route.ExposureUID)
		return err
	}
	return nil
}

func verifyOpeningPathLease(ctx context.Context, cfClient cloudflare.Client, tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure, access tunnelconfig.PathAccess) error {
	if !protectedPathExposure(exposure) || exposure.Spec.Failover == nil || access.Blocked {
		return nil
	}
	previous := tunnelRouteForExposure(tunnel, exposure)
	if previous != nil && !previous.AccessBlocked && previous.RoutesAccessHash == access.Hash {
		return nil
	}
	leaseCtx := cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
	return verifyRoutedLease(leaseCtx, cfClient, exposure.Status.Failover.SiteID, tunnel.Status.TunnelId,
		exposure.Status.Cloudflare.RoutesAccessLeaseGeneration, time.Now())
}

// resolveExposurePathPlan expects an Exposure with effective profile settings.
// A bad origin or private CA disables only its match in the ingress document.
func resolveExposurePathPlan(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure) (tunnelconfig.ExposurePlan, map[string][]byte, error) {
	bundles := make(map[string][]byte)
	fallback, err := resolvePathOrigin(ctx, reader, exposure.Namespace, exposure.Spec.Origin, bundles)
	if err != nil {
		return tunnelconfig.ExposurePlan{}, nil, fmt.Errorf("read fallback origin CA: %w", err)
	}
	paths := make(map[string]tunnelconfig.PathOriginResult, len(exposure.Spec.Routes))
	for _, route := range exposure.Spec.Routes {
		resolved, err := resolvePathOrigin(ctx, reader, exposure.Namespace, &route.Origin, bundles)
		if err != nil {
			return tunnelconfig.ExposurePlan{}, nil, fmt.Errorf("read %q path origin CA: %w", route.Name, err)
		}
		paths[route.Name] = resolved
	}
	plan, err := tunnelconfig.PathPlan(exposure, fallback, paths)
	if err != nil {
		return tunnelconfig.ExposurePlan{}, nil, fmt.Errorf("%w: %w", origin.ErrInvalidOrigin, err)
	}
	return plan, bundles, nil
}

func resolvePathOrigin(ctx context.Context, reader client.Reader, namespace string, spec *cfztv1alpha1.OriginSpec, bundles map[string][]byte) (tunnelconfig.PathOriginResult, error) {
	if spec == nil {
		return tunnelconfig.PathOriginResult{}, nil
	}
	if err := origin.Validate(spec); err != nil {
		return tunnelconfig.PathOriginResult{Reason: tunnelconfig.InvalidPathOrigin}, nil
	}
	if spec.TLS == nil || spec.TLS.CABundleRef == nil {
		return tunnelconfig.PathOriginResult{}, nil
	}
	hash, bundle, err := origin.ResolveCABundle(ctx, reader, namespace, spec.TLS.CABundleRef)
	if errors.Is(err, origin.ErrInvalidOrigin) || apierrors.IsForbidden(err) {
		return tunnelconfig.PathOriginResult{Reason: tunnelconfig.InvalidPathCA}, nil
	}
	if err != nil {
		return tunnelconfig.PathOriginResult{}, err
	}
	bundles[hash] = bundle
	return tunnelconfig.PathOriginResult{CAHash: hash}, nil
}

func currentPathAccess(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) (tunnelconfig.PathAccess, error) {
	if !exposure.Spec.Access.Enabled {
		return tunnelconfig.PathAccess{}, nil
	}
	hash, err := routedAccessHash(ctx, reader, exposure)
	if err != nil {
		return tunnelconfig.PathAccess{Blocked: invalidRoutedAccessIntent(err)}, err
	}
	status := exposure.Status.Cloudflare
	if !tunnel.Spec.Dns.Manage || hash == "" || !status.RoutesAccessReady || status.RoutesAccessHash != hash ||
		tunnel.Status.TunnelId == "" || status.RoutesAccessTunnelID != tunnel.Status.TunnelId ||
		(exposure.Spec.Failover != nil && (status.RoutesAccessLeaseGeneration <= 0 || exposure.Status.Failover.SiteID == "")) {
		return tunnelconfig.PathAccess{Hash: hash, Blocked: true}, nil
	}
	appIDs, err := pathOriginAccessAppIDs(exposure)
	return tunnelconfig.PathAccess{Hash: hash, Blocked: err != nil, ApplicationIDs: appIDs}, err
}

func pathOriginAccessAppIDs(exposure *cfztv1alpha1.CloudflareExposure) (map[string]string, error) {
	appIDs := make(map[string]string, len(exposure.Status.Cloudflare.AccessApplications))
	for _, app := range exposure.Status.Cloudflare.AccessApplications {
		appIDs[app.Name] = app.AppID
	}
	seen := make(map[string]bool, len(appIDs))
	for _, target := range effectiveAccessTargets(exposure) {
		id := appIDs[target.Name]
		if id == "" || seen[id] {
			return nil, fmt.Errorf("routed Access has a missing or duplicate application ID for %q", target.Name)
		}
		seen[id] = true
	}
	routeIDs := map[string]string{fallbackHealthName: appIDs[fallbackHealthName]}
	for _, route := range exposure.Spec.Routes {
		app := effectivePathApplication(route, exposure.Spec.Routes)
		if app == "" {
			continue
		}
		if appIDs[app] == "" {
			return nil, fmt.Errorf("routed Access is missing application ID for %q", app)
		}
		routeIDs[route.Name] = appIDs[app]
	}
	return routeIDs, nil
}

func effectivePathApplication(route cfztv1alpha1.ExposureRoute, routes []cfztv1alpha1.ExposureRoute) string {
	path := route.Match.PathPrefix
	if route.Match.ExactPath != "" {
		path = route.Match.ExactPath
	}
	name, longest := fallbackHealthName, 0
	for _, candidate := range routes {
		prefix := candidate.Match.PathPrefix
		if candidate.Access == nil || len(prefix) <= longest || (path != prefix && !strings.HasPrefix(path, prefix+"/")) {
			continue
		}
		longest = len(prefix)
		name = candidate.Name
		if candidate.Access.Public {
			name = ""
		}
	}
	return name
}
