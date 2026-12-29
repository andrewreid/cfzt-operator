package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

func (r *CloudflareTunnelReconciler) verifyTunnelPathRoute(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, expected *cfztv1alpha1.CloudflareExposure, route tunnelconfig.Route, options tunnelconfig.PlanOptions, willWrite bool) error {
	reader := r.tunnelReader()
	var current cfztv1alpha1.CloudflareExposure
	if err := reader.Get(ctx, client.ObjectKeyFromObject(expected), &current); err != nil {
		if apierrors.IsNotFound(err) {
			options.Withdrawn[route.ExposureUID] = true
			return errTunnelPlanChanged
		}
		return deferTunnelPath(route, options, err)
	}
	if current.UID != expected.UID || current.Spec.TunnelRef.Name != tunnel.Name || !current.DeletionTimestamp.IsZero() {
		options.Withdrawn[route.ExposureUID] = true
		return errTunnelPlanChanged
	}
	plannedAccess := options.PathAccess[route.ExposureUID]
	if willWrite && !plannedAccess.Blocked {
		ctx = withFreshIdentityLookups(ctx)
	}
	access, err := currentPathAccess(ctx, reader, cfClient, &current, tunnel, !plannedAccess.Blocked)
	if err != nil && !access.Blocked {
		return deferTunnelPath(route, options, err)
	}
	if plannedAccess.Blocked && access.Hash == plannedAccess.Hash {
		// A block for the current Access intent remains safe even when the
		// Exposure still advertises an approval for an expired lease.
		access = plannedAccess
	}
	if !equality.Semantic.DeepEqual(access, plannedAccess) || !pathAccessPlanMatches(route, access) {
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
		return deferTunnelPath(route, options, err)
	}
	if err := verifyOpeningPathLease(ctx, cfClient, tunnel, &current, access); errors.Is(err, errPromotionInputsChanged) {
		options.PathAccess[route.ExposureUID] = tunnelconfig.PathAccess{Hash: access.Hash, Blocked: true}
		return errTunnelPlanChanged
	} else if err != nil {
		return deferTunnelPath(route, options, err)
	}
	return nil
}

func deferTunnelPath(route tunnelconfig.Route, options tunnelconfig.PlanOptions, err error) error {
	options.Invalid[route.ExposureUID] = true
	if !options.PathAccess[route.ExposureUID].Blocked {
		delete(options.PathAccess, route.ExposureUID)
	}
	return fmt.Errorf("verify routed ingress for %s/%s: %w", route.Namespace, route.Name, err)
}

func pathAccessPlanMatches(route tunnelconfig.Route, access tunnelconfig.PathAccess) bool {
	if route.AccessBlocked != access.Blocked || route.RoutesAccessHash != access.Hash {
		return false
	}
	matches := func(name, id string, bypass, serving bool) bool {
		if !serving || access.Blocked {
			return id == "" && !bypass
		}
		return id == access.ApplicationIDs[name] && bypass == access.ApplicationBypass[name]
	}
	if !matches(fallbackHealthName, route.AccessAppID, route.AccessBypass, route.LastAppliedOrigin != nil) {
		return false
	}
	for _, path := range route.PathOrigins {
		if !matches(path.Name, path.AccessAppID, path.AccessBypass, path.LastAppliedOrigin != nil) {
			return false
		}
	}
	return true
}

func verifyOpeningPathLease(ctx context.Context, cfClient cloudflare.Client, tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure, access tunnelconfig.PathAccess) error {
	if !protectedPathExposure(exposure) || exposure.Spec.Failover == nil || access.Blocked {
		return nil
	}
	previous := tunnelRouteForExposure(tunnel, exposure)
	if previous != nil && !previous.AccessBlocked && previous.RoutesAccessHash == access.Hash && pathApplicationAssignmentsMatch(previous, exposure) {
		return nil
	}
	ctx = cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
	return verifyRoutedLease(ctx, cfClient, exposure.Status.Failover.SiteID, tunnel.Status.TunnelId,
		exposure.Status.Cloudflare.RoutesAccessLeaseGeneration, time.Now())
}

func inspectBypassLease(ctx context.Context, cfClient cloudflare.Client, tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure, siteID string) error {
	status := exposure.Status.Cloudflare
	if !status.RoutesAccessReady || status.RoutesAccessLeaseGeneration <= 0 || status.RoutesAccessTunnelID != tunnel.Status.TunnelId {
		return errPromotionInputsChanged
	}
	ctx = cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
	lease, err := cfClient.Failover().Inspect(ctx, cloudflare.FailoverInput{SiteID: siteID})
	if err := failoverStateError(lease, err); err != nil {
		return err
	}
	if lease.Action != cloudflare.FailoverHold || !matchesFailoverLease(lease, siteID, tunnel.Status.TunnelId) ||
		routedLeaseAcquisition(lease) != status.RoutesAccessLeaseGeneration || lease.ExpiresAt <= time.Now().Unix() {
		return errPromotionInputsChanged
	}
	return nil
}

// An old primary can replay an unchanged Bypass proof. On rejection, withdraw
// only the hosts whose lease demonstrably no longer authorizes the approval.
func blockRejectedBypassRoutes(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, exposures []cfztv1alpha1.CloudflareExposure, routes []tunnelconfig.Route, options tunnelconfig.PlanOptions) (bool, error) {
	failover := make(map[types.UID]*cfztv1alpha1.CloudflareExposure)
	for i := range exposures {
		exposure := &exposures[i]
		if exposure.Spec.Failover != nil {
			failover[exposure.UID] = exposure
		}
	}
	var blocked bool
	var verifyErr error
	for _, route := range routes {
		exposure := failover[route.ExposureUID]
		if exposure == nil || !routeUsesBypass(route) || options.PathAccess[route.ExposureUID].Blocked {
			continue
		}
		err := inspectBypassLease(ctx, cfClient, tunnel, exposure, exposure.Status.Failover.SiteID)
		if errors.Is(err, errPromotionInputsChanged) {
			options.PathAccess[route.ExposureUID] = tunnelconfig.PathAccess{Hash: route.RoutesAccessHash, Blocked: true}
			blocked = true
		} else if err != nil {
			verifyErr = errors.Join(verifyErr, fmt.Errorf("inspect conditional Bypass lease for %s: %w", client.ObjectKeyFromObject(exposure), err))
		}
	}
	return blocked, verifyErr
}

func routeUsesBypass(route tunnelconfig.Route) bool {
	return route.AccessBypass || slices.ContainsFunc(route.PathOrigins, func(path cfztv1alpha1.PathOriginStatus) bool { return path.AccessBypass })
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

func currentPathAccess(ctx context.Context, reader client.Reader, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, verifyOpening bool) (tunnelconfig.PathAccess, error) {
	if !exposure.Spec.Access.Enabled {
		return tunnelconfig.PathAccess{}, nil
	}
	if profiledExposure(exposure) && exposure.Spec.Access.Authentication == nil {
		profile, err := loadExposureProfile(ctx, reader, exposure)
		if err != nil {
			return pathAccessAfterLookupError(ctx, reader, exposure, tunnel, err), err
		}
		exposure = exposure.DeepCopy()
		exposure.Spec.Access.Authentication = profileAccessAuthentication(exposure, profile)
	}
	ctx = cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
	previous := tunnelRouteForExposure(tunnel, exposure)
	if verifyOpening && (previous == nil || previous.AccessBlocked || previous.RoutesAccessHash != exposure.Status.Cloudflare.RoutesAccessHash ||
		!pathApplicationAssignmentsMatch(previous, exposure)) {
		ctx = withFreshIdentityLookups(ctx)
	}
	desired, hash, err := routedAccessIntent(ctx, reader, cfClient, exposure)
	if err != nil {
		return pathAccessAfterLookupError(ctx, reader, exposure, tunnel, err), err
	}
	status := exposure.Status.Cloudflare
	if !tunnel.Spec.Dns.Manage || hash == "" || !status.RoutesAccessReady || status.RoutesAccessHash != hash ||
		tunnel.Status.TunnelId == "" || status.RoutesAccessTunnelID != tunnel.Status.TunnelId ||
		(exposure.Spec.Failover != nil && (status.RoutesAccessLeaseGeneration <= 0 || exposure.Status.Failover.SiteID == "")) {
		return tunnelconfig.PathAccess{Hash: hash, Blocked: true}, nil
	}
	appIDs, err := pathOriginAccessAppIDs(exposure)
	if err != nil {
		return tunnelconfig.PathAccess{Hash: hash, Blocked: true}, err
	}
	if verifyOpening && hasManagedApplicationAuthentication(desired, status.AccessApplications) {
		if previous == nil || previous.AccessBlocked || previous.RoutesAccessHash != hash || !pathApplicationAssignmentsMatch(previous, exposure) {
			if err := verifyPathApplicationAuthentication(ctx, exposure, cfClient, desired); err != nil {
				return pathAccessAfterLookupError(ctx, reader, exposure, tunnel, err), err
			}
		}
	}
	return tunnelconfig.PathAccess{Hash: hash, ApplicationIDs: appIDs, ApplicationBypass: pathOriginAccessBypass(exposure)}, nil
}

// A lookup outage can preserve a serving document only while the local approval
// and the accepted application assignments still authorize it.
func pathAccessAfterLookupError(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, lookupErr error) tunnelconfig.PathAccess {
	status := exposure.Status.Cloudflare
	previous := tunnelRouteForExposure(tunnel, exposure)
	access := tunnelconfig.PathAccess{Hash: status.RoutesAccessHash}
	acceptedHash := status.PublicHostnameRouteHash
	if previous != nil {
		acceptedHash = acceptedExposureRouteHash(previous.Hash, previous.SourceHash)
		if previous.AccessBlocked {
			access.Hash = previous.RoutesAccessHash
		}
	}
	access.Blocked = invalidRoutedAccessIntent(lookupErr) || errors.Is(lookupErr, errInvalidProfile) ||
		!routedAccessApprovalMatches(exposure, tunnel, acceptedHash)
	if access.Blocked || previous == nil || previous.AccessBlocked {
		return access
	}
	if previous.RoutesAccessHash != status.RoutesAccessHash || !pathApplicationAssignmentsMatch(previous, exposure) {
		access.Blocked = true
		return access
	}
	resolved, sourceHash, err := currentExposureOrigin(ctx, reader, GatewayAPIAvailability{}, exposure)
	if err == nil {
		var desiredHash string
		desiredHash, err = resolvedExposureRouteHash(ctx, reader, resolved, sourceHash)
		if err == nil {
			access.Blocked = !routedAccessApprovalMatches(exposure, tunnel, desiredHash)
		}
	}
	if errors.Is(err, origin.ErrInvalidOrigin) || errors.Is(err, errInvalidProfile) || errors.Is(err, errExposureSourceDefaultsPending) {
		access.Blocked = true
	}
	return access
}

func verifyPathApplicationAuthentication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfClient cloudflare.Client, desired []desiredAccessApplication) error {
	applications := cfClient.AccessApplications()
	apps, err := applications.List(ctx, exposure.Spec.Hostname)
	if err != nil {
		return err
	}
	owned, err := prepareRoutedAccessApplications(exposure, desired, apps)
	if err != nil {
		return err
	}
	status := exposure.Status.Cloudflare.AccessApplications
	applyManagedAuthentication(desired, owned, status, true)
	if !routedAccessApplicationsMatch(desired, owned, status, applications.TracksAuthenticationOwnership()) {
		return fmt.Errorf("%w: Cloudflare could not confirm the approved path Access applications", errIdentityProvidersUnresolved)
	}
	return nil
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

func pathOriginAccessBypass(exposure *cfztv1alpha1.CloudflareExposure) map[string]bool {
	if !protectedPathExposure(exposure) {
		return nil
	}
	applications := make(map[string]bool)
	for _, target := range effectiveAccessTargets(exposure) {
		if hasAccessBypass(target.Policies) {
			applications[target.Name] = true
		}
	}
	if len(applications) == 0 {
		return nil
	}
	routes := make(map[string]bool)
	if applications[fallbackHealthName] {
		routes[fallbackHealthName] = true
	}
	for _, route := range exposure.Spec.Routes {
		if applications[effectivePathApplication(route, exposure.Spec.Routes)] {
			routes[route.Name] = true
		}
	}
	return routes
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
