package controller

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const (
	ReasonFailoverDraining          = "FailoverDraining"
	ReasonFailoverHealthUnknown     = "FailoverHealthUnknown"
	ReasonFailoverCutoverBlocked    = "FailoverCutoverBlocked"
	ReasonFailoverInputsUnavailable = "FailoverInputsUnavailable"

	messageGeographicHealthUnknown  = "Shared publication is waiting for fresh sustained health on the accepted route"
	messageGeographicCutoverBlocked = "Current readiness gates or maintenance prevent completing the cutover"
	geographicPollInterval          = 5 * time.Second
)

var (
	errGeographicHealthChanged  = errors.New("current health evidence changed")
	errGeographicCutoverBlocked = errors.New("acquisition gates or maintenance block cutover")
)

func (r *CloudflareExposureReconciler) promotionTime(exposure *cfztv1alpha1.CloudflareExposure) time.Time {
	if healthAware(exposure) && r.geoClock != nil {
		return r.geoClock()
	}
	return time.Now()
}

// geographicInputs checks the binding before sending any decision, including a
// renewal that does not need a ready route. The controller's watch cache can
// lag probe writes, force tokens, and deletion.
func (r *CloudflareExposureReconciler) geographicInputs(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) (*cfztv1alpha1.CloudflareExposure, *cfztv1alpha1.CloudflareTunnel, error) {
	if r.APIReader == nil {
		return nil, nil, errors.New("HealthAware failover requires an uncached API reader")
	}
	current, err := r.currentPromotionExposure(ctx, exposure)
	if err != nil {
		return nil, nil, err
	}
	var currentTunnel cfztv1alpha1.CloudflareTunnel
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(tunnel), &currentTunnel); err != nil {
		return nil, nil, err
	}
	if !samePromotionTunnel(tunnel, &currentTunnel) || credentialsRefFromTunnel(tunnel) != credentialsRefFromTunnel(&currentTunnel) {
		return nil, nil, errPromotionInputsChanged
	}
	return current, &currentTunnel, nil
}

func (r *CloudflareExposureReconciler) prepareGeographicDecision(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, promotion *promotionEvaluation, input *cloudflare.FailoverInput) error {
	ctx, cancel := context.WithTimeout(ctx, geographicPollInterval)
	defer cancel()
	current, currentTunnel, err := r.geographicInputs(ctx, exposure, tunnel)
	if err != nil {
		return err
	}
	failover := current.Spec.Failover
	input.Priority = failover.Priority
	input.CooldownSeconds = int64(failover.EffectiveCooldown() / time.Second)
	input.Maintenance = failover.Maintenance
	input.HealthState = cloudflare.FailoverHealthUnknown
	route := exposure.Status.Cloudflare.PublicHostnameRouteHash
	if profiledExposure(current) && !promotion.routeReady {
		return errPromotionInputsChanged
	}
	if promotion.routeReady && !profiledExposure(current) {
		err := r.verifyGeographicDecisionRoute(ctx, current, currentTunnel, route, promotion.pathPublicationPending)
		if err != nil && !errors.Is(err, errPromotionInputsChanged) {
			if (nativeGatewaySource(current) && errors.Is(err, origin.ErrInvalidOrigin)) ||
				!r.isGeographicIncumbent(current, currentTunnel) || routeHashForExposure(currentTunnel, current) != route {
				return err
			}
			// The accepted route and incumbent binding are unchanged, but the
			// dependencies needed to revalidate the route are unavailable.
			promotion.geoRouteFailure, promotion.geoRouteMessage = ReasonOriginInvalid, err.Error()
			input.ConfigurationFingerprint = ""
			promotion.status.ConfigurationFingerprint = ""
		}
		promotion.routeReady = err == nil
	}
	current, err = r.currentPromotionExposure(ctx, current)
	if err != nil {
		return err
	}
	if promotion.routeReady {
		current, err = r.geographicDecisionHealth(ctx, cfClient, current, currentTunnel, input, promotion, route)
		if err != nil {
			return err
		}
		if !promotion.geoHealthExpiry.IsZero() {
			input.HealthExpiresAtMillis = promotion.geoHealthExpiry.UnixMilli()
			promotion.geoHealthExpiry = time.UnixMilli(input.HealthExpiresAtMillis)
		}
	}
	input.ForceToken = ""
	if token := current.Annotations[annotationForcePromote]; promotion.routeReady && token != current.Status.Failover.LastForcePromoteToken {
		input.ForceToken = token
	}
	return nil
}

func (r *CloudflareExposureReconciler) isGeographicIncumbent(exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) bool {
	prior := exposure.Status.Failover
	return prior.Role == rolePrimary && prior.LeaseOwner == r.SiteID && prior.SiteID == r.SiteID && prior.ObservedPrimaryTunnelID == tunnel.Status.TunnelId
}

func (r *CloudflareExposureReconciler) geographicDecisionHealth(ctx context.Context, cfClient cloudflare.Client, current *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, input *cloudflare.FailoverInput, promotion *promotionEvaluation, route string) (*cfztv1alpha1.CloudflareExposure, error) {
	effective := current
	if profiledExposure(current) {
		var err error
		effective, err = r.profiledGeographicDecisionRoute(ctx, current, tunnel, route, promotion.pathPublicationPending)
		if err != nil {
			return nil, err
		}
	}
	input.HealthState, promotion.geoHealthExpiry = geographicHealth(effective, route, r.promotionTime(effective))
	if input.HealthState != cloudflare.FailoverHealthHealthy || input.ConfigurationFingerprint == "" {
		return current, nil
	}
	// A known failure can drain even if an Access policy changed meanwhile.
	// For a healthy proposal, confirm the bindings and reread health and force.
	if err := r.verifyPromotionFingerprint(ctx, cfClient, effective, input.ConfigurationFingerprint); err != nil {
		return nil, err
	}
	latest, err := r.currentPromotionExposure(ctx, current)
	if err != nil {
		return nil, err
	}
	if profiledExposure(latest) {
		latest, err = r.profiledGeographicDecisionRoute(ctx, latest, tunnel, route, promotion.pathPublicationPending)
		if err != nil {
			return nil, err
		}
	}
	input.HealthState, promotion.geoHealthExpiry = geographicHealth(latest, route, r.promotionTime(latest))
	return latest, nil
}

func (r *CloudflareExposureReconciler) verifyGeographicDecisionRoute(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, route string, pending bool) error {
	if !pending {
		return verifyExpectedPromotionRoute(ctx, r.APIReader, r.GatewayAPI, exposure, tunnel, route)
	}
	_, err := r.resolveProtectedPathDecisionRoute(ctx, exposure, tunnel, route)
	return err
}

func (r *CloudflareExposureReconciler) profiledGeographicDecisionRoute(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, route string, pending bool) (*cfztv1alpha1.CloudflareExposure, error) {
	if !pending {
		return r.currentPromotionRoute(ctx, exposure, tunnel, route)
	}
	current, currentTunnel, err := r.geographicInputs(ctx, exposure, tunnel)
	if err != nil {
		return nil, err
	}
	return r.resolveProtectedPathDecisionRoute(ctx, current, currentTunnel, route)
}

func (r *CloudflareExposureReconciler) resolveProtectedPathDecisionRoute(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, route string) (*cfztv1alpha1.CloudflareExposure, error) {
	if !acceptedProtectedPathRoute(tunnel, exposure, route) {
		return nil, errPromotionInputsChanged
	}
	return resolveAcceptedPromotionRoute(ctx, r.APIReader, r.GatewayAPI, exposure, tunnel, route)
}

func validGeographicDecision(state *cloudflare.FailoverState) bool {
	switch state.Action {
	case cloudflare.FailoverAcquire:
		return state.HealthDecision == cloudflare.HealthDecisionServing && state.MatchRequired && state.CutoverPending
	case cloudflare.FailoverRenew, cloudflare.FailoverHold:
		switch state.HealthDecision {
		case cloudflare.HealthDecisionServing:
			return state.MatchRequired
		case cloudflare.HealthDecisionUnknown, cloudflare.HealthDecisionConfigurationBlocked:
			return true
		case cloudflare.HealthDecisionIneligible:
			return state.CutoverPending
		}
	case cloudflare.FailoverDrain:
		return state.HealthDecision == cloudflare.HealthDecisionDraining
	case cloudflare.FailoverWait:
		return state.HealthDecision == cloudflare.HealthDecisionWaiting
	case cloudflare.FailoverBlocked:
		switch state.HealthDecision {
		case cloudflare.HealthDecisionIneligible, cloudflare.HealthDecisionCooldown, cloudflare.HealthDecisionElecting, cloudflare.HealthDecisionConfigurationBlocked:
			return true
		}
	}
	return false
}

func geographicStandbyPublication(exposure *cfztv1alpha1.CloudflareExposure, siteID string, state *cloudflare.FailoverState, promotion *promotionEvaluation, now time.Time) (bool, string, string) {
	if !promotion.routeReady {
		reason, message := geographicRouteWait(promotion)
		return false, reason, message
	}
	if state.HealthDecision == cloudflare.HealthDecisionConfigurationBlocked {
		reason, message := blockedPromotionReason(exposure, promotion, now)
		return false, reason, message
	}
	if state.Owner != "" && state.Owner != siteID && time.Unix(state.ExpiresAt, 0).After(now) {
		return true, ReasonStandby, "Another site holds the failover lease"
	}
	return false, ReasonAwaitingPromotion, "Waiting for the coordinator to authorize promotion"
}

func (r *CloudflareExposureReconciler) suspendGeographicPublication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureFailoverStatus, promotion *promotionEvaluation) error {
	reason, message := ReasonFailoverHealthUnknown, messageGeographicHealthUnknown
	switch {
	case status.HealthDecision == cloudflare.HealthDecisionDraining:
		reason, message = ReasonFailoverDraining, "Sustained unhealthy evidence stopped lease renewal and shared publication"
		if exposure.Status.Failover.HealthDecision != cloudflare.HealthDecisionDraining {
			r.Recorder.Eventf(exposure, corev1.EventTypeWarning, ReasonFailoverDraining, "%s", message)
		}
	case !promotion.routeReady:
		reason, message = geographicRouteWait(promotion)
	case status.HealthDecision == cloudflare.HealthDecisionConfigurationBlocked:
		reason = promotion.status.ConfigurationReason
		message = configurationMessage(reason)
	case status.HealthDecision == cloudflare.HealthDecisionIneligible:
		reason, message = ReasonFailoverCutoverBlocked, messageGeographicCutoverBlocked
	}
	return r.setFailoverStatusAndReady(ctx, exposure, status, false, reason, message, promotion)
}

func geographicRouteWait(promotion *promotionEvaluation) (string, string) {
	if promotion.geoRouteFailure != "" {
		return promotion.geoRouteFailure, promotion.geoRouteMessage
	}
	return ReasonTunnelNotReady, waitingForIngressRoute
}

// A temporarily unavailable source or CA can leave the previous accepted
// route in service. Use V3 Unknown only for a verified incumbent binding.
func (r *CloudflareExposureReconciler) renewGeographicOriginUnavailable(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, message string) (ctrl.Result, bool, error) {
	if profiledExposure(exposure) {
		return ctrl.Result{}, false, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, geographicPollInterval)
	defer cancel()
	tunnel := r.geographicPreviouslyAcceptedTunnel(readCtx, exposure)
	if tunnel == nil {
		return ctrl.Result{}, false, nil
	}
	cfClient, err := r.CloudflareClient(readCtx, credentialsRefFromTunnel(tunnel))
	if err != nil {
		return ctrl.Result{}, false, nil
	}
	promotion := promotionEvaluation{
		geoRouteFailure: ReasonOriginInvalid, geoRouteMessage: message,
		status: cfztv1alpha1.PromotionStatus{ObservedGeneration: exposure.Generation},
	}
	scopeCtx := cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
	_, result, err := r.reconcileFailoverRole(scopeCtx, exposure, tunnel, cfClient, &promotion)
	if err != nil {
		statusErr := r.setExposureStatus(ctx, exposure, exposure.Status.Cloudflare, false, ReasonOriginInvalid, message)
		return result, true, errors.Join(err, statusErr)
	}
	return result, true, nil
}

func (r *CloudflareExposureReconciler) geographicPreviouslyAcceptedTunnel(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) *cfztv1alpha1.CloudflareTunnel {
	prior := exposure.Status.Failover
	route := exposure.Status.Cloudflare.PublicHostnameRouteHash
	if r.APIReader == nil || r.SiteID == "" || prior.Role != rolePrimary || prior.LeaseOwner != r.SiteID || prior.SiteID != r.SiteID ||
		prior.ObservedPrimaryTunnelID == "" || route == "" || exposure.Spec.Hostname == "" || !controllerutil.ContainsFinalizer(exposure, naming.Finalizer) {
		return nil
	}
	current, err := r.currentPromotionExposure(ctx, exposure)
	if err != nil || !r.geographicUniqueBinding(ctx, current) {
		return nil
	}
	var tunnel cfztv1alpha1.CloudflareTunnel
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: current.Spec.TunnelRef.Name}, &tunnel); err != nil ||
		!tunnel.DeletionTimestamp.IsZero() || !tunnel.Spec.Dns.Manage || tunnel.Status.TunnelId != prior.ObservedPrimaryTunnelID ||
		tunnel.Status.IngressDocHash == "" || routeHashForExposure(&tunnel, current) != route {
		return nil
	}
	return &tunnel
}

func (r *CloudflareExposureReconciler) geographicUniqueBinding(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) bool {
	for _, check := range [...]func(context.Context, *cfztv1alpha1.CloudflareExposure) (bool, error){r.hasDuplicateHostname, r.hasAccessWildcardOverlap, r.hasFailoverGroupConflict} {
		if conflict, err := check(ctx, exposure); conflict || err != nil {
			return false
		}
	}
	return true
}

func (r *CloudflareExposureReconciler) verifyGeographicPublication(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, promotion *promotionEvaluation, cutoverPending bool) error {
	ctx, cancel := context.WithTimeout(ctx, geographicPollInterval)
	defer cancel()
	current, currentTunnel, err := r.geographicInputs(ctx, exposure, tunnel)
	if err != nil {
		return err
	}
	route := exposure.Status.Cloudflare.PublicHostnameRouteHash
	resolved, err := resolveExpectedPromotionRoute(ctx, r.APIReader, r.GatewayAPI, current, currentTunnel, route)
	if err != nil {
		return err
	}
	if profiledExposure(current) {
		current = resolved
	}
	if err := r.verifyPromotionFingerprint(ctx, cfClient, current, promotion.status.ConfigurationFingerprint); err != nil {
		return err
	}
	if cutoverPending {
		gates := current.Spec.Failover.ReadinessGates
		observations := r.GateEvaluator.Evaluate(ctx, current.Namespace, gates, r.promotionTime(current))
		promotion.status.ReadinessGates = observations
		passing, _, deadline := summarizeReadinessGates(gates, observations, r.promotionTime(current))
		if current.Spec.Failover.Maintenance || passing != metav1.ConditionTrue ||
			(!deadline.IsZero() && (promotion.geoGateExpiry == 0 || deadline.UnixMilli() < promotion.geoGateExpiry)) {
			return errGeographicCutoverBlocked
		}
	}
	current, err = r.currentPromotionExposure(ctx, current)
	if err != nil {
		return err
	}
	if profiledExposure(current) {
		current, err = r.currentPromotionRoute(ctx, current, currentTunnel, route)
		if err != nil {
			return err
		}
	}
	now := r.promotionTime(current)
	if cutoverPending && promotion.geoGateExpiry != 0 && promotion.geoGateExpiry <= now.UnixMilli() {
		return errGeographicCutoverBlocked
	}
	health, deadline := geographicHealth(current, route, now)
	if health != cloudflare.FailoverHealthHealthy || deadline.Before(promotion.geoHealthExpiry) || !promotion.geoHealthExpiry.After(now) {
		return errGeographicHealthChanged
	}
	return nil
}

func (r *CloudflareExposureReconciler) verifyPromotionConfirmation(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, promotion *promotionEvaluation, state *cloudflare.FailoverState) error {
	if healthAware(exposure) {
		return r.verifyGeographicPublication(ctx, cfClient, exposure, tunnel, promotion, geographicCutoverPending(state))
	}
	return r.verifyPromotionInputs(ctx, cfClient, exposure, tunnel, promotion.status.ConfigurationFingerprint)
}

func geographicCutoverPending(state *cloudflare.FailoverState) bool {
	return state.Action == cloudflare.FailoverAcquire || state.CutoverPending
}

func (r *CloudflareExposureReconciler) geographicPublicationPreflight(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, state *cloudflare.FailoverState, promotion *promotionEvaluation, requeue ctrl.Result, previousRoute string) (bool, ctrl.Result, error) {
	if geographicPublicationCurrent(exposure, state, promotion, previousRoute) {
		return false, requeue, nil
	}
	err := r.verifyGeographicPublication(ctx, cfClient, exposure, tunnel, promotion, geographicCutoverPending(state))
	if err == nil {
		return true, requeue, nil
	}
	if boundExposureSource(exposure) && errors.Is(err, origin.ErrInvalidOrigin) {
		result, statusErr := r.rejectGatewaySource(ctx, exposure, err)
		return false, result, statusErr
	}
	reason, message := geographicPreflightReason(err)
	statusErr := r.updateExposurePublication(ctx, exposure, false, reason, message, promotion.apply)
	if errors.Is(err, errPromotionInputsChanged) {
		return false, ctrl.Result{RequeueAfter: immediateRequeueDelay}, statusErr
	}
	if errors.Is(err, errGeographicHealthChanged) || errors.Is(err, errGeographicCutoverBlocked) {
		return false, requeue, statusErr
	}
	return false, ctrl.Result{}, errors.Join(err, statusErr)
}

func geographicPreflightReason(err error) (string, string) {
	switch {
	case errors.Is(err, errGeographicHealthChanged):
		return ReasonFailoverHealthUnknown, messageGeographicHealthUnknown
	case errors.Is(err, errGeographicCutoverBlocked):
		return ReasonFailoverCutoverBlocked, messageGeographicCutoverBlocked
	default:
		return ReasonConfigurationUnknown, "Publication configuration could not be verified"
	}
}

// Use the lease renewal to resync a previously confirmed publication. Acquire,
// recovery and incomplete reconciles still go through the full publication.
func geographicPublicationCurrent(exposure *cfztv1alpha1.CloudflareExposure, state *cloudflare.FailoverState, promotion *promotionEvaluation, previousRoute string) bool {
	if state.Action != cloudflare.FailoverHold || state.CutoverPending || state.ConfigurationResult != cloudflare.ConfigurationMatch ||
		exposure.Status.Failover.Role != rolePrimary || exposure.Status.Failover.HealthDecision != cloudflare.HealthDecisionServing ||
		exposure.Status.Failover.ObservedPrimaryTunnelID != state.TunnelID ||
		previousRoute != exposure.Status.Cloudflare.PublicHostnameRouteHash || !state.DNSClaimed ||
		(exposure.Spec.Access.Enabled && !state.AccessClaimed) ||
		(!exposure.Spec.Access.Enabled && len(exposure.Status.Cloudflare.AccessApplications) > 0) ||
		(protectedPathExposure(exposure) && exposure.Status.Cloudflare.RoutesAccessLeaseGeneration != routedLeaseAcquisition(state)) {
		return false
	}
	previous := exposure.Status.Promotion
	publication := meta.FindStatusCondition(exposure.Status.Conditions, ConditionPublicationReady)
	return previous != nil && previous.ObservedGeneration == exposure.Generation && previous.ConfigurationMatch == metav1.ConditionTrue &&
		previous.ConfigurationFingerprint == promotion.status.ConfigurationFingerprint && exposure.Status.Cloudflare.DnsRecordId != "" &&
		exposureAccessReady(exposure, exposure.Status.Cloudflare) && publication != nil &&
		publication.ObservedGeneration == exposure.Generation && publication.Status == metav1.ConditionTrue && publication.Reason == ReasonReconciled
}
