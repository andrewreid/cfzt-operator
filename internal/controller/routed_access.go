package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

const reasonRoutedAccessRequiresManagedDNS = "RoutedAccessRequiresManagedDNS"

type routedAccessPlan struct {
	apps []desiredAccessApplication
	hash string
}

type resolvedAccessPolicy struct {
	ID                string
	UID               types.UID
	Generation        int64
	decision          string
	conditionalBypass bool
}

func resolveAccessPolicy(ctx context.Context, reader client.Reader, ref cfztv1alpha1.AccessPolicyRef) (resolvedAccessPolicy, error) {
	if ref.UUID != "" {
		return resolvedAccessPolicy{ID: ref.UUID}, nil
	}
	if ref.Name == "" {
		return resolvedAccessPolicy{}, fmt.Errorf("%w: policyRef.name is empty", errPolicyNotFound)
	}
	var policy cfztv1alpha1.CloudflareAccessPolicy
	if err := reader.Get(ctx, types.NamespacedName{Name: ref.Name}, &policy); err != nil {
		if apierrors.IsNotFound(err) {
			return resolvedAccessPolicy{}, fmt.Errorf("%w: CloudflareAccessPolicy %q not found", errPolicyNotFound, ref.Name)
		}
		return resolvedAccessPolicy{}, err
	}
	ready := meta.FindStatusCondition(policy.Status.Conditions, ConditionReady)
	if !policy.DeletionTimestamp.IsZero() || policy.Status.PolicyId == "" || ready == nil || ready.Status != metav1.ConditionTrue || ready.ObservedGeneration != policy.Generation {
		return resolvedAccessPolicy{}, fmt.Errorf("%w: CloudflareAccessPolicy %q is not ready", errPolicyNotReady, ref.Name)
	}
	return resolvedAccessPolicy{
		ID: policy.Status.PolicyId, UID: policy.UID, Generation: policy.Generation,
		decision: policy.Spec.Decision, conditionalBypass: conditionalManagedBypass(&policy),
	}, nil
}

func conditionalManagedBypass(policy *cfztv1alpha1.CloudflareAccessPolicy) bool {
	rules := policy.Spec.Rules
	return policy.Spec.Decision == cloudflare.AccessDecisionBypass && !policy.Spec.PurposeJustification.Required &&
		!accessPolicyHasIdentitySelectors(rules) &&
		cloudflare.ConditionalBypassRules(translateRules(rules.Include), translateRules(rules.Exclude), translateRules(rules.Require))
}

func hasAccessBypass(bindings []cfztv1alpha1.AccessApplicationPolicyBinding) bool {
	return slices.ContainsFunc(bindings, func(binding cfztv1alpha1.AccessApplicationPolicyBinding) bool { return binding.Bypass })
}

func protectedPathExposure(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return len(exposure.Spec.Routes) != 0 && exposure.Spec.Access.Enabled
}

// effectiveAccessTargets derives native path targets without writing a projection
// into the persisted spec. An empty binding list denotes an explicit public path.
func effectiveAccessTargets(exposure *cfztv1alpha1.CloudflareExposure) []cfztv1alpha1.AccessApplicationTarget {
	if !protectedPathExposure(exposure) {
		return exposure.Spec.Access.Applications
	}
	hostname := exposure.Spec.Hostname
	targets := []cfztv1alpha1.AccessApplicationTarget{{
		Name: fallbackHealthName, Domains: []cfztv1alpha1.AccessApplicationDomain{cfztv1alpha1.AccessApplicationDomain(hostname)}, Policies: exposure.Spec.Access.Policies,
	}}
	for _, route := range exposure.Spec.Routes {
		if route.Access == nil {
			continue
		}
		policies := route.Access.Policies
		if route.Access.Authentication != nil && len(policies) == 0 && !route.Access.Public {
			policies = enclosingRoutePolicies(exposure, route.Match.PathPrefix)
		}
		targets = append(targets, cfztv1alpha1.AccessApplicationTarget{
			Name: route.Name, Domains: []cfztv1alpha1.AccessApplicationDomain{cfztv1alpha1.AccessApplicationDomain(hostname + route.Match.PathPrefix)},
			Policies: policies, Authentication: route.Access.Authentication,
		})
	}
	return targets
}

func enclosingRoutePolicies(exposure *cfztv1alpha1.CloudflareExposure, path string) []cfztv1alpha1.AccessApplicationPolicyBinding {
	policies := exposure.Spec.Access.Policies
	longest := 0
	for _, route := range exposure.Spec.Routes {
		prefix := route.Match.PathPrefix
		if route.Access == nil || (!route.Access.Public && len(route.Access.Policies) == 0) ||
			len(prefix) <= longest || !strings.HasPrefix(path, prefix+"/") {
			continue
		}
		longest = len(prefix)
		policies = route.Access.Policies
	}
	return policies
}

func routedAccessHash(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure) (string, error) {
	_, hash, err := routedAccessIntent(ctx, reader, nil, exposure)
	return hash, err
}

func routedAccessIntent(ctx context.Context, reader client.Reader, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure) ([]desiredAccessApplication, string, error) {
	return buildRoutedAccessIntent(ctx, reader, exposure, func(ctx context.Context, apps []desiredAccessApplication) error {
		if exposure.Spec.Failover != nil {
			// Leave time to renew a live lease if the lookup stalls.
			lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return resolveAccessAuthentication(lookupCtx, cfClient, exposure, apps)
		}
		return resolveAccessAuthentication(ctx, cfClient, exposure, apps)
	})
}

func buildRoutedAccessIntent(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, resolveAuthentication func(context.Context, []desiredAccessApplication) error) ([]desiredAccessApplication, string, error) {
	if !protectedPathExposure(exposure) {
		return nil, "", nil
	}
	if len(exposure.Spec.Access.Policies) == 0 || len(exposure.Spec.Access.Applications) != 0 {
		return nil, "", fmt.Errorf("%w: native path Access requires hostname default policies", errAccessApplicationsUnsupported)
	}
	type pathIntent struct {
		Name        string
		Match       cfztv1alpha1.RouteMatch
		Application string
	}
	type appIntent struct {
		Name, DisplayName string
		Domains           []string
		Bindings          []cfztv1alpha1.AccessApplicationPolicyBinding
		Policies          []resolvedAccessPolicy
		Public            bool
		Authentication    *cloudflare.AccessAuthentication `json:",omitempty"`
	}
	intent := struct {
		Paths []pathIntent
		Apps  []appIntent
	}{}
	for _, route := range exposure.Spec.Routes {
		if access := route.Access; access != nil {
			override := len(access.Policies) != 0 || access.Authentication != nil
			if route.Match.ExactPath != "" || cloudflare.IngressPath(route.Match.PathPrefix, false) == "" || access.Public == override {
				return nil, "", fmt.Errorf("%w: invalid Access override for %q", errAccessApplicationsUnsupported, route.Name)
			}
			if access.Authentication != nil && len(access.Policies) == 0 && len(enclosingRoutePolicies(exposure, route.Match.PathPrefix)) == 0 {
				return nil, "", fmt.Errorf("%w: authentication on route %q requires protected policies", errAccessApplicationsUnsupported, route.Name)
			}
		}
		intent.Paths = append(intent.Paths, pathIntent{route.Name, route.Match, effectivePathApplication(route, exposure.Spec.Routes)})
	}
	slices.SortFunc(intent.Paths, func(a, b pathIntent) int { return strings.Compare(a.Name, b.Name) })
	policies := make(map[cfztv1alpha1.AccessPolicyRef]resolvedAccessPolicy)
	desired, err := buildAccessApplications(exposure, effectiveAccessTargets(exposure), func(bindings []cfztv1alpha1.AccessApplicationPolicyBinding) ([]string, error) {
		var ids []string
		for _, binding := range bindings {
			if (binding.PolicyRef.Name != "") == (binding.PolicyRef.UUID != "") {
				return nil, fmt.Errorf("%w: each Access binding requires exactly one policy name or UUID", errAccessApplicationsUnsupported)
			}
			policy, ok := policies[binding.PolicyRef]
			if !ok {
				resolved, err := resolveAccessPolicy(ctx, reader, binding.PolicyRef)
				if err != nil {
					return nil, err
				}
				policy = resolved
				policies[binding.PolicyRef] = policy
			}
			if binding.PolicyRef.Name != "" {
				switch {
				case binding.Bypass && !policy.conditionalBypass:
					return nil, fmt.Errorf("%w: bypass binding for CloudflareAccessPolicy %q requires a conditional Bypass policy", errAccessApplicationsUnsupported, binding.PolicyRef.Name)
				case !binding.Bypass && policy.decision == cloudflare.AccessDecisionBypass:
					return nil, fmt.Errorf("%w: CloudflareAccessPolicy %q has decision Bypass and requires bypass: true", errAccessApplicationsUnsupported, binding.PolicyRef.Name)
				}
			}
			if slices.Contains(ids, policy.ID) {
				return nil, fmt.Errorf("%w: duplicate Access policy ID %q in one application", errAccessApplicationsUnsupported, policy.ID)
			}
			ids = append(ids, policy.ID)
		}
		return ids, nil
	})
	if err != nil {
		return nil, "", err
	}
	if resolveAuthentication != nil {
		if err := resolveAuthentication(ctx, desired); err != nil {
			return nil, "", err
		}
	}
	for _, app := range desired {
		entry := appIntent{
			Name: app.spec.Name, DisplayName: app.input.Name, Domains: app.input.Domains,
			Bindings: app.spec.Policies, Public: app.input.Public, Authentication: app.input.Authentication,
		}
		for _, binding := range entry.Bindings {
			entry.Policies = append(entry.Policies, policies[binding.PolicyRef])
		}
		intent.Apps = append(intent.Apps, entry)
	}
	data, err := json.Marshal(intent)
	if err != nil {
		return nil, "", err
	}
	return desired, hashStrings([]string{string(data)}), nil
}

// An unavailable API does not invalidate an observed Access binding.
func invalidRoutedAccessIntent(err error) bool {
	return errors.Is(err, errPolicyNotFound) || errors.Is(err, errPolicyNotReady) ||
		errors.Is(err, errAccessApplicationsUnsupported) || errors.Is(err, errHostnameConflict) ||
		errors.Is(err, errIdentityProvidersUnresolved)
}

func invalidateRoutedAccess(status *cfztv1alpha1.ExposureCloudflareStatus) {
	status.RoutesAccessReady = false
	status.RoutesAccessHash = ""
	status.RoutesAccessObservedGeneration = 0
	status.RoutesAccessRouteHash = ""
	status.RoutesAccessTunnelID = ""
	status.RoutesAccessLeaseGeneration = 0
}

// routedAccessApprovalMatches checks the local evidence available when an
// identity provider lookup cannot finish. Only successful verification can
// bind an approval to a new Exposure generation or profile revision.
func routedAccessApprovalMatches(exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, desiredRouteHash string) bool {
	status := exposure.Status.Cloudflare
	if !tunnel.Spec.Dns.Manage || !status.RoutesAccessReady || status.RoutesAccessHash == "" ||
		tunnel.Status.TunnelId == "" || status.RoutesAccessTunnelID != tunnel.Status.TunnelId ||
		desiredRouteHash == "" || status.PublicHostnameRouteHash != desiredRouteHash {
		return false
	}
	if exposure.Spec.Failover != nil {
		lease := exposure.Status.Failover
		if status.RoutesAccessLeaseGeneration <= 0 || lease.Role != rolePrimary || lease.SiteID == "" ||
			lease.LeaseOwner != lease.SiteID || lease.ObservedPrimaryTunnelID != tunnel.Status.TunnelId {
			return false
		}
	}
	if status.RoutesAccessObservedGeneration != 0 || status.RoutesAccessRouteHash != "" {
		return status.RoutesAccessObservedGeneration == exposure.Generation && status.RoutesAccessRouteHash == desiredRouteHash
	}
	// Existing approvals predate the explicit generation and route binding.
	publication := meta.FindStatusCondition(exposure.Status.Conditions, ConditionPublicationReady)
	if publication == nil {
		publication = meta.FindStatusCondition(exposure.Status.Conditions, ConditionReady)
	}
	return publication != nil && publication.Status == metav1.ConditionTrue &&
		publication.ObservedGeneration == exposure.Generation && publication.Reason == ReasonReconciled
}

func recordRoutedAccessApproval(status *cfztv1alpha1.ExposureCloudflareStatus, exposure *cfztv1alpha1.CloudflareExposure) {
	status.RoutesAccessObservedGeneration = exposure.Generation
	status.RoutesAccessRouteHash = status.PublicHostnameRouteHash
}

func tunnelIngressConfirmed(tunnel *cfztv1alpha1.CloudflareTunnel) bool {
	return tunnel.Status.TunnelId != "" && tunnel.Status.IngressDocHash != "" && tunnel.Status.PendingIngressDocHash == "" &&
		tunnel.Status.IngressObservedGeneration == tunnel.Generation
}

// Connector probes target origins directly. A pending public ingress write
// does not invalidate a confirmed, still-current logical path plan.
func acceptedProtectedPathRoute(tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure, hash string) bool {
	return protectedPathExposure(exposure) && hash != "" && tunnel.Status.TunnelId != "" &&
		tunnel.Status.IngressDocHash != "" && tunnel.Status.IngressObservedGeneration == tunnel.Generation &&
		tunnel.DeletionTimestamp.IsZero() && routeHashForExposure(tunnel, exposure) == hash
}

func pathExposureWithdrawn(tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure) bool {
	return tunnelIngressConfirmed(tunnel) && !slices.ContainsFunc(tunnel.Status.Routes, func(route cfztv1alpha1.RouteStatus) bool {
		return route.ExposureUid == exposure.UID
	})
}

func (r *CloudflareExposureReconciler) prepareProtectedPathPublication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, routeHash, hash string, err error) (ctrl.Result, bool, error) {
	status := exposure.Status.Cloudflare
	if err != nil && !invalidRoutedAccessIntent(err) {
		result, retryErr := r.retryRoutedIdentityProviderLookup(ctx, exposure, tunnel, cfClient, err)
		return result, true, retryErr
	}
	if status.RoutesAccessReady && (err != nil || status.RoutesAccessHash != hash || status.RoutesAccessTunnelID != tunnel.Status.TunnelId || !tunnel.Spec.Dns.Manage) {
		invalidateRoutedAccess(&status)
		return ctrl.Result{RequeueAfter: immediateRequeueDelay}, true, r.setExposureStatus(ctx, exposure, status, false, ReasonAccessPending, "Waiting for the tunnel to block ingress for the current Access configuration")
	}
	if !tunnel.Spec.Dns.Manage {
		result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, status, reasonRoutedAccessRequiresManagedDNS, "Protected path routes require the referenced CloudflareTunnel to set dns.manage: true")
		return result, true, statusErr
	}
	if err != nil {
		var leaseRequeue ctrl.Result
		if exposure.Spec.Failover != nil {
			var leaseErr error
			leaseRequeue, leaseErr = r.waitForIngress(ctx, exposure, tunnel, cfClient, routeHashForExposure(tunnel, exposure), "waiting for the path Access policy bindings to resolve")
			if leaseErr != nil {
				return leaseRequeue, true, leaseErr
			}
		}
		result, statusErr := r.reportDesiredAccessError(ctx, exposure, status, err)
		return exposureRequeue(result, leaseRequeue), true, statusErr
	}
	route := tunnelRouteForExposure(tunnel, exposure)
	if !tunnelIngressConfirmed(tunnel) || !tunnel.DeletionTimestamp.IsZero() || route == nil ||
		acceptedExposureRouteHash(route.Hash, route.SourceHash) != routeHash || route.RoutesAccessHash != hash ||
		(!status.RoutesAccessReady && !route.AccessBlocked) {
		result, err := r.waitForProtectedPathIngress(ctx, exposure, tunnel, cfClient, routeHash, hash)
		return result, true, err
	}
	return ctrl.Result{}, false, nil
}

func (r *CloudflareExposureReconciler) retryRoutedIdentityProviderLookup(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, lookupErr error) (ctrl.Result, error) {
	if !errors.Is(lookupErr, errIdentityProviderLookup) {
		return ctrl.Result{}, lookupErr
	}
	if exposure.Status.Cloudflare.RoutesAccessReady {
		approved, err := r.proveRoutedAccessApproval(ctx, exposure, tunnel)
		if approved {
			renewErr := r.renewRoutedLeaseWhileAccessUnavailable(ctx, exposure, tunnel, cfClient)
			return ctrl.Result{}, errors.Join(lookupErr, renewErr)
		}
		message := "Waiting for Cloudflare identity providers to verify the current path Access configuration"
		if identityProviderLookupDenied(lookupErr) {
			message = messageIdentityProviderLookupDenied
		}
		statusErr := r.updateExposurePublication(ctx, exposure, false, ReasonIdentityProvidersUnresolved, message, func(latest *cfztv1alpha1.CloudflareExposure) {
			invalidateRoutedAccess(&latest.Status.Cloudflare)
		})
		if identityProviderLookupDenied(lookupErr) && statusErr == nil {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		return ctrl.Result{}, errors.Join(lookupErr, err, statusErr)
	}
	if identityProviderLookupDenied(lookupErr) {
		result, statusErr := r.reportDesiredAccessError(ctx, exposure, exposure.Status.Cloudflare, lookupErr)
		return result, statusErr
	}
	return ctrl.Result{}, lookupErr
}

func (r *CloudflareExposureReconciler) proveRoutedAccessApproval(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) (bool, error) {
	current, err := r.currentPromotionExposure(ctx, exposure)
	if err != nil {
		return false, err
	}
	reader := r.exposureReader()
	var currentTunnel cfztv1alpha1.CloudflareTunnel
	if err := reader.Get(ctx, client.ObjectKeyFromObject(tunnel), &currentTunnel); err != nil {
		return false, err
	}
	routeHash := current.Status.Cloudflare.PublicHostnameRouteHash
	if !samePromotionTunnel(tunnel, &currentTunnel) || !routedAccessApprovalMatches(current, &currentTunnel, routeHash) {
		return false, nil
	}
	route := tunnelRouteForExposure(&currentTunnel, current)
	if route == nil || route.RoutesAccessHash != current.Status.Cloudflare.RoutesAccessHash ||
		(!route.AccessBlocked && !pathApplicationAssignmentsMatch(route, current)) {
		return false, nil
	}
	_, err = resolveAcceptedPromotionRoute(ctx, reader, r.GatewayAPI, current, &currentTunnel, routeHash)
	return err == nil, err
}

type preservePathHealthKey struct{}

func (r *CloudflareExposureReconciler) waitForProtectedPathIngress(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, routeHash, accessHash string) (ctrl.Result, error) {
	const message = "Waiting for the tunnel to confirm the path ingress configuration"
	if !acceptedProtectedPathRoute(tunnel, exposure, routeHash) {
		return r.waitForIngress(ctx, exposure, tunnel, cfClient, routeHashForExposure(tunnel, exposure), message)
	}
	exposure.Status.Cloudflare.PublicHostnameRouteHash = routeHash
	ctx = context.WithValue(ctx, preservePathHealthKey{}, routeHash)
	if !healthAware(exposure) {
		return r.waitForIngress(ctx, exposure, tunnel, cfClient, routeHash, message)
	}

	ctx = cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
	promotion := r.evaluatePromotion(ctx, cfClient, exposure, tunnel, true, nil)
	if promotion.accessErr != nil && !invalidRoutedAccessIntent(promotion.accessErr) {
		return r.retryRoutedIdentityProviderLookup(ctx, exposure, tunnel, cfClient, promotion.accessErr)
	}
	promotion.pathPublicationPending = true
	state, requeue, err := r.reconcileFailoverRole(ctx, exposure, tunnel, cfClient, &promotion)
	if state == nil || err != nil {
		return requeue, err
	}
	status := exposure.Status.Cloudflare
	if status.RoutesAccessReady && status.RoutesAccessLeaseGeneration != routedLeaseAcquisition(state) {
		return r.blockRoutedAccess(ctx, exposure, status, "Waiting for blocked ingress before verifying Access under the current publication binding")
	}
	route := tunnelRouteForExposure(tunnel, exposure)
	publication := meta.FindStatusCondition(exposure.Status.Conditions, ConditionPublicationReady)
	if !route.AccessBlocked && route.RoutesAccessHash == accessHash && status.RoutesAccessReady &&
		publication != nil && publication.ObservedGeneration == exposure.Generation && publication.Status == metav1.ConditionTrue {
		return requeue, nil
	}
	result, err := r.waitForRoutedAccess(ctx, exposure, exposure.Status.Cloudflare, message)
	return exposureRequeue(result, requeue), err
}

type publicationWriteCheckKey struct{}
type pathApprovalCheckKey struct{}

func checkPublicationWrite(ctx context.Context) error {
	if check, _ := ctx.Value(publicationWriteCheckKey{}).(func() error); check != nil {
		return check()
	}
	return nil
}

// verifyPathPublication checks the staged route and Access intent again at the
// write boundary. The accepted route reports the logical origin plan even when
// ingress consists only of an HTTP 503.
func (r *CloudflareExposureReconciler) verifyPathPublication(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, hash string, blocked bool) error {
	current, err := r.currentPromotionExposure(ctx, exposure)
	if err != nil {
		return err
	}
	reader := r.exposureReader()
	var currentTunnel cfztv1alpha1.CloudflareTunnel
	if err := reader.Get(ctx, client.ObjectKeyFromObject(tunnel), &currentTunnel); err != nil {
		return err
	}
	if !samePromotionTunnel(tunnel, &currentTunnel) || currentTunnel.Generation != tunnel.Generation || !tunnelIngressConfirmed(&currentTunnel) ||
		current.Spec.TunnelRef.Name != currentTunnel.Name {
		return errPromotionInputsChanged
	}
	published := exposure.Status.Cloudflare.PublicHostnameRouteHash
	effective, err := resolveExpectedPromotionRoute(ctx, reader, r.GatewayAPI, current, &currentTunnel, published)
	if err != nil {
		return err
	}
	_, currentHash, err := routedAccessIntent(ctx, reader, cfClient, effective)
	if err != nil && !invalidRoutedAccessIntent(err) {
		return err
	}
	if err != nil || currentHash != hash || current.Status.Cloudflare.RoutesAccessReady == blocked {
		return errPromotionInputsChanged
	}
	route := tunnelRouteForExposure(&currentTunnel, current)
	if route == nil || route.RoutesAccessHash != hash || route.AccessBlocked != blocked {
		return errPromotionInputsChanged
	}
	if !blocked && !pathApplicationAssignmentsMatch(route, current) {
		return errPromotionInputsChanged
	}
	return nil
}

func pathApplicationAssignmentsMatch(route *cfztv1alpha1.RouteStatus, exposure *cfztv1alpha1.CloudflareExposure) bool {
	apps, err := pathOriginAccessAppIDs(exposure)
	if err != nil {
		return false
	}
	bypass := pathOriginAccessBypass(exposure)
	if route.LastAppliedOrigin != nil && (route.AccessAppID != apps[fallbackHealthName] || route.AccessBypass != bypass[fallbackHealthName]) {
		return false
	}
	for _, path := range route.PathOrigins {
		if path.LastAppliedOrigin != nil && (path.AccessAppID != apps[path.Name] || path.AccessBypass != bypass[path.Name]) {
			return false
		}
	}
	return true
}

// The coordinator fences write scopes whenever publication is suspended or
// the proposed configuration is replaced. Only a new acquisition invalidates
// an otherwise identical Access approval.
func routedLeaseAcquisition(state *cloudflare.FailoverState) int64 {
	if state == nil {
		return 0
	}
	if state.AcquisitionGeneration > 0 {
		return state.AcquisitionGeneration
	}
	return state.Generation
}

func verifyRoutedLease(ctx context.Context, cfClient cloudflare.Client, siteID, tunnelID string, acquisition int64, now time.Time) error {
	if acquisition == 0 {
		return nil
	}
	live, err := cfClient.Failover().Inspect(ctx, cloudflare.FailoverInput{SiteID: siteID})
	if err != nil {
		return err
	}
	if live == nil || live.Action != cloudflare.FailoverHold || !live.PublicationAllowed || !matchesFailoverLease(live, siteID, tunnelID) ||
		routedLeaseAcquisition(live) != acquisition || live.ExpiresAt <= now.Unix() {
		return errPromotionInputsChanged
	}
	return nil
}

func (r *CloudflareExposureReconciler) reconcileProtectedPathPublication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, state *cloudflare.FailoverState, promotion *promotionEvaluation, leaseRequeue ctrl.Result, plan routedAccessPlan) (ctrl.Result, error) {
	status := exposure.Status.Cloudflare
	desired, hash := plan.apps, plan.hash
	acquisition := routedLeaseAcquisition(state)
	approvalCurrent := status.RoutesAccessReady && status.RoutesAccessHash == hash &&
		status.RoutesAccessTunnelID == tunnel.Status.TunnelId && status.RoutesAccessLeaseGeneration == acquisition
	if status.RoutesAccessReady && !approvalCurrent {
		return r.blockRoutedAccess(ctx, exposure, status, "Waiting for blocked ingress before verifying Access under the current publication binding")
	}
	apps, err := cfClient.AccessApplications().List(ctx, exposure.Spec.Hostname)
	if err != nil {
		return ctrl.Result{}, err
	}
	owned, err := prepareRoutedAccessApplications(exposure, desired, apps)
	if err != nil {
		invalidateRoutedAccess(&status)
		result, err := r.reportDesiredAccessError(ctx, exposure, status, err)
		return result, err
	}
	applyManagedAuthentication(desired, owned, status.AccessApplications, true)
	if approvalCurrent {
		return r.reconcileVerifiedPathPublication(ctx, exposure, tunnel, cfClient, state, promotion, leaseRequeue, desired, owned)
	}
	return r.stageProtectedPathPublication(ctx, exposure, tunnel, cfClient, promotion, desired, owned, hash, acquisition)
}

func (r *CloudflareExposureReconciler) blockRoutedAccess(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureCloudflareStatus, message string) (ctrl.Result, error) {
	invalidateRoutedAccess(&status)
	return r.waitForRoutedAccess(ctx, exposure, status, message)
}

func (r *CloudflareExposureReconciler) waitForRoutedAccess(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureCloudflareStatus, message string) (ctrl.Result, error) {
	return ctrl.Result{RequeueAfter: 5 * time.Second}, r.setExposureStatus(ctx, exposure, status, false, ReasonAccessPending, message)
}

func (r *CloudflareExposureReconciler) reconcileVerifiedPathPublication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, state *cloudflare.FailoverState, promotion *promotionEvaluation, leaseRequeue ctrl.Result, desired []desiredAccessApplication, owned []ownedAccessApplication) (ctrl.Result, error) {
	status := exposure.Status.Cloudflare
	if !routedAccessApplicationsMatch(desired, owned, status.AccessApplications, cfClient.AccessApplications().TracksAuthenticationOwnership()) {
		return r.blockRoutedAccess(ctx, exposure, status, "Waiting for blocked ingress before repairing the managed path Access applications")
	}
	if slices.ContainsFunc(desired, func(app desiredAccessApplication) bool { return len(app.bypassPolicyUUIDs) != 0 }) {
		expected, err := exactRoutedAccessExpectations(desired, status.AccessApplications)
		if err != nil {
			return ctrl.Result{}, err
		}
		expected.RecheckBypass = true
		if err := cfClient.AccessApplications().Verify(ctx, expected); err != nil {
			if errors.Is(err, cloudflare.ErrConflict) || errors.Is(err, cloudflare.ErrNotFound) {
				return r.blockRoutedAccess(ctx, exposure, status, "Cloudflare could not confirm the active conditional Bypass policies. Waiting for blocked ingress before verifying Access again")
			}
			return ctrl.Result{}, err
		}
	}
	wantDNS, record, err := desiredExposureDNS(ctx, exposure, tunnel, cfClient)
	if err != nil {
		if errors.Is(err, errHostnameConflict) || errors.Is(err, cloudflare.ErrConflict) || errors.Is(err, cloudflare.ErrNotFound) {
			return r.blockRoutedAccess(ctx, exposure, status, "Waiting for blocked ingress before repairing the managed DNS record")
		}
		return ctrl.Result{}, err
	}
	if !dnsMatchesDesired(record, wantDNS) || record.ID != status.DnsRecordId {
		return r.blockRoutedAccess(ctx, exposure, status, "Waiting for blocked ingress before repairing the managed DNS record")
	}
	route := tunnelRouteForExposure(tunnel, exposure)
	if route == nil || route.AccessBlocked {
		return r.waitForRoutedAccess(ctx, exposure, status, "Waiting for the tunnel to confirm the verified path ingress")
	}
	if err := r.verifyPathPublication(ctx, cfClient, exposure, tunnel, status.RoutesAccessHash, false); err != nil {
		return r.retryRoutedIdentityProviderLookup(ctx, exposure, tunnel, cfClient, err)
	}
	if promotion != nil {
		return r.confirmPromotion(ctx, exposure, tunnel, cfClient, status, state, promotion, leaseRequeue)
	}
	recordRoutedAccessApproval(&status, exposure)
	if message := unavailablePathOrigins(tunnel, exposure); message != "" {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.setExposureStatus(ctx, exposure, status, false, ReasonOriginInvalid, message)
	}
	requeue := ctrl.Result{}
	if scheduledExposureWork(ctx) == nil {
		requeue.RequeueAfter = 30 * time.Second
	}
	return r.completeExposurePublication(ctx, exposure, status, requeue)
}

func (r *CloudflareExposureReconciler) stageProtectedPathPublication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, promotion *promotionEvaluation, desired []desiredAccessApplication, owned []ownedAccessApplication, hash string, acquisition int64) (ctrl.Result, error) {
	status := exposure.Status.Cloudflare
	check := func() error { return r.verifyPathPublication(ctx, cfClient, exposure, tunnel, hash, true) }
	if err := check(); err != nil {
		return ctrl.Result{}, err
	}
	writeCtx := context.WithValue(ctx, publicationWriteCheckKey{}, func() error {
		return r.verifyPathPublication(withFreshIdentityLookups(ctx), cfClient, exposure, tunnel, hash, true)
	})
	applications, err := r.reconcileOwnedAccessApplications(writeCtx, exposure, cfClient, desired, owned)
	if err != nil {
		status.AccessApplications = retainManagedAuthentication(applications, status.AccessApplications)
		if errors.Is(err, errPromotionInputsChanged) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, errors.Join(err, r.setExposureStatus(ctx, exposure, status, false, ReasonAccessAppPending, err.Error()))
	}
	status.AccessApplications = applications
	if healthAware(exposure) && !promotion.geoHealthExpiry.After(r.promotionTime()) {
		return ctrl.Result{}, r.setExposureStatus(ctx, exposure, status, false, ReasonFailoverHealthUnknown, messageGeographicHealthUnknown)
	}
	result, done, err := r.reconcileExposureDNS(writeCtx, exposure, tunnel, cfClient, &status, true, desired)
	if done || err != nil {
		return result, err
	}

	authorizations, err := exactRoutedAccessExpectations(desired, status.AccessApplications)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := cfClient.AccessApplications().Verify(ctx, authorizations); err != nil {
		switch {
		case errors.Is(err, cloudflare.ErrAccessPending):
			return r.waitForRoutedAccess(ctx, exposure, status, "Waiting for Cloudflare to verify the desired path Access applications and managed DNS")
		case errors.Is(err, cloudflare.ErrConflict):
			result, statusErr := r.reportDesiredAccessError(ctx, exposure, status, fmt.Errorf("%w: Cloudflare could not verify the expected path Access and DNS resources", errHostnameConflict))
			return result, statusErr
		default:
			return ctrl.Result{}, errors.Join(err, r.setExposureStatus(ctx, exposure, status, false, ReasonAccessAppPending, err.Error()))
		}
	}
	status.RoutesAccessHash = hash
	status.RoutesAccessReady = true
	recordRoutedAccessApproval(&status, exposure)
	status.RoutesAccessTunnelID = tunnel.Status.TunnelId
	status.RoutesAccessLeaseGeneration = acquisition
	ctx = context.WithValue(ctx, pathApprovalCheckKey{}, func() error {
		if err := verifyRoutedLease(ctx, cfClient, r.SiteID, tunnel.Status.TunnelId, acquisition, r.promotionTime()); err != nil {
			return err
		}
		return r.verifyPathPublication(withFreshIdentityLookups(ctx), cfClient, exposure, tunnel, hash, true)
	})
	return r.waitForRoutedAccess(ctx, exposure, status, "Waiting for the tunnel to confirm the verified path ingress")
}

func prepareRoutedAccessApplications(exposure *cfztv1alpha1.CloudflareExposure, desired []desiredAccessApplication, apps []cloudflare.AccessApplication) ([]ownedAccessApplication, error) {
	owner := exposureOwner(exposure)
	// A more specific foreign Access path could override the desired application.
	// Verification is only possible when this exposure owns every app at the host.
	for _, app := range apps {
		if !owner.MatchesTags(app.Tags) {
			return nil, fmt.Errorf("%w: Access application %s for hostname %s", errHostnameConflict, app.ID, exposure.Spec.Hostname)
		}
	}
	return prepareOwnedAccessApplications(exposure.Spec.Hostname, owner, desired, apps)
}

func routedAccessApplicationsMatch(desired []desiredAccessApplication, owned []ownedAccessApplication, status []cfztv1alpha1.ExposureAccessApplicationStatus, trackAuthentication bool) bool {
	expected, err := exactRoutedAccessExpectations(desired, status)
	if err != nil || len(owned) != len(desired) {
		return false
	}
	byID := make(map[string]cloudflare.AccessApplication, len(owned))
	for _, app := range owned {
		byID[app.app.ID] = app.app
	}
	for i, want := range desired {
		app := byID[expected.Applications[i].ID]
		if app.Public != want.input.Public || !accessApplicationMatchesDesired(app, want.input, trackAuthentication) {
			return false
		}
	}
	return true
}

func exactRoutedAccessExpectations(desired []desiredAccessApplication, status []cfztv1alpha1.ExposureAccessApplicationStatus) (cloudflare.AccessApplicationVerification, error) {
	var expected cloudflare.AccessApplicationVerification
	byName := make(map[string]string, len(status))
	for _, app := range status {
		if _, exists := byName[app.Name]; exists {
			return cloudflare.AccessApplicationVerification{}, fmt.Errorf("access application %q has duplicate status entries", app.Name)
		}
		byName[app.Name] = app.AppID
	}
	seenIDs := make(map[string]bool, len(desired))
	for _, want := range desired {
		id := byName[want.spec.Name]
		if id == "" {
			return cloudflare.AccessApplicationVerification{}, fmt.Errorf("access application %q has no confirmed ID", want.spec.Name)
		}
		if seenIDs[id] {
			return cloudflare.AccessApplicationVerification{}, fmt.Errorf("access application %q shares the confirmed ID %q with another application", want.spec.Name, id)
		}
		seenIDs[id] = true
		expected.Applications = append(expected.Applications, cloudflare.AccessApplicationExpectation{
			ID: id, Domains: want.input.Domains, PolicyUUIDs: want.input.PolicyUUIDs, Public: want.input.Public,
			BypassPolicyUUIDs: want.bypassPolicyUUIDs, Authentication: expectedAccessAuthentication(want.input),
		})
	}
	return expected, nil
}

func unavailablePathOrigins(tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure) string {
	route := tunnelRouteForExposure(tunnel, exposure)
	if route == nil || len(route.PathOrigins) == 0 {
		return ""
	}
	var unavailable []string
	for _, path := range route.PathOrigins {
		if path.Reason != "" {
			unavailable = append(unavailable, fmt.Sprintf("%s (%s)", path.Name, path.Reason))
		}
	}
	if route.FallbackReason != "" {
		unavailable = append(unavailable, fmt.Sprintf("default (%s)", route.FallbackReason))
	}
	if len(unavailable) == 0 {
		return ""
	}
	return "Unavailable path origins " + strings.Join(unavailable, ", ")
}
