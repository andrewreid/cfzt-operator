package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/ownership"
)

const (
	exposureScopeKind      = "Exposure"
	annotationForcePromote = "cfzt.reid.ee/force-promote"
	roleUnknown            = "Unknown"
	roleStandby            = "Standby"
	rolePrimary            = "Primary"

	immediateRequeueDelay = 5 * time.Millisecond
)

func exposureScope(exposure *cfztv1alpha1.CloudflareExposure, tunnelID string) cloudflare.Scope {
	scope := cloudflare.Scope{
		Kind:     exposureScopeKind,
		UID:      string(exposure.UID),
		Hostname: exposure.Spec.Hostname,
		TunnelID: tunnelID,
	}
	if exposure.Spec.Failover != nil {
		scope.Group = exposure.Spec.Failover.Group
	}
	return scope
}

func exposureOwner(exposure *cfztv1alpha1.CloudflareExposure) ownership.Owner {
	if exposure.Spec.Failover != nil {
		return ownership.FromFailoverGroup(exposure.Spec.Failover.Group)
	}
	return ownership.From(exposure.UID)
}

func (r *CloudflareExposureReconciler) reconcileFailoverRole(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, promotion *promotionEvaluation) (*cloudflare.FailoverState, ctrl.Result, error) {
	if r.SiteID == "" {
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second},
			r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, roleUnknown, nil), false, ReasonFailoverRequiresDistinctSiteID,
				"spec.failover requires a distinct --site-id", promotion)
	}
	if !tunnel.Spec.Dns.Manage {
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second},
			r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, roleUnknown, nil), false, ReasonFailoverRequiresManagedDNS,
				"spec.failover requires the referenced CloudflareTunnel to set dns.manage: true", promotion)
	}
	if tunnel.Status.TunnelId == "" {
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, roleUnknown, nil), false,
			ReasonTunnelNotReady, "referenced CloudflareTunnel has no tunnel ID", promotion)
	}

	input, err := r.failoverDecisionInput(ctx, cfClient, exposure, tunnel, promotion)
	if err != nil {
		if protectedPathExposure(exposure) && errors.Is(err, errIdentityProviderLookup) {
			result, lookupErr := r.retryRoutedIdentityProviderLookup(ctx, exposure, tunnel, cfClient, err)
			return nil, result, lookupErr
		}
		if boundExposureSource(exposure) && errors.Is(err, origin.ErrInvalidOrigin) {
			result, statusErr := r.rejectGatewaySource(ctx, exposure, err)
			return nil, result, statusErr
		}
		if errors.Is(err, errPromotionInputsChanged) {
			return nil, ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
		}
		if healthAware(exposure) {
			promotion.observeConfiguration(cloudflare.ConfigurationUnknown)
			statusErr := r.updateExposurePublication(ctx, exposure, false, ReasonFailoverInputsUnavailable, "Unable to verify current Kubernetes failover inputs", promotion.apply)
			return nil, ctrl.Result{}, errors.Join(fmt.Errorf("verify current failover inputs: %w", err), statusErr)
		}
		return nil, ctrl.Result{}, r.failoverDecisionError(ctx, exposure, promotion, fmt.Errorf("verify current failover inputs: %w", err))
	}
	work := scheduledExposureWork(ctx)
	now := r.promotionTime()
	if work.canDeferDecision(exposure, tunnel, input, now) {
		cloudflare.RecordCoordinatorCacheHit(cloudflare.CoordinatorCacheFailoverDecision, exposureScopeKind, r.SiteID)
		last := work.schedule.decision
		delay := localDecisionRequeue(exposure, promotion, last.retryAt, now)
		if last.needsPublication {
			delay = exposureRequeue(delay, work.refreshAfter())
			cloudflare.RecordCoordinatorCacheHit(cloudflare.CoordinatorCacheExposurePublication, exposureScopeKind, r.SiteID)
		}
		promotion.observeConfiguration(last.configuration)
		if len(exposure.Spec.Failover.ReadinessGates) > 0 {
			err := r.updateExposureStatus(ctx, exposure, true, func(latest *cfztv1alpha1.CloudflareExposure) {
				promotion.apply(latest)
				setPromotionConditions(latest, now)
			})
			return nil, delay, err
		}
		return nil, delay, nil
	}
	if err := requireFreshIdentityLookups(ctx); err != nil {
		return nil, ctrl.Result{}, err
	}
	cloudflare.RecordCoordinatorCacheMiss(cloudflare.CoordinatorCacheFailoverDecision, exposureScopeKind, r.SiteID)
	state, err := cfClient.Failover().Decide(ctx, input)
	if err != nil {
		if errors.Is(err, cloudflare.ErrConflict) {
			delete(r.schedules, client.ObjectKeyFromObject(exposure))
			r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventLeaseConflict, "Coordinator rejected the failover group or hostname binding for %s", exposure.Spec.Hostname)
			return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, roleUnknown, nil), false, ReasonLeaseConflict, "coordinator rejected the failover group or hostname binding", promotion)
		}
		return nil, ctrl.Result{}, r.failoverDecisionError(ctx, exposure, promotion, fmt.Errorf("decide failover role: %w", err))
	}
	if state == nil || !promotion.observeConfiguration(state.ConfigurationResult) {
		return nil, ctrl.Result{}, r.failoverDecisionError(ctx, exposure, promotion, errors.New("coordinator returned no configuration decision"))
	}
	if healthAware(exposure) && !validGeographicDecision(state) {
		return nil, ctrl.Result{}, r.failoverDecisionError(ctx, exposure, promotion, errors.New("coordinator returned an invalid HealthAware decision"))
	}
	now = r.promotionTime()
	retryAt := decisionDeadline(state, input, promotion, now)
	requeue := localDecisionRequeue(exposure, promotion, retryAt, now)
	switch state.Action {
	case cloudflare.FailoverWait, cloudflare.FailoverAwaitingPromotion, cloudflare.FailoverBlocked:
		err := r.reportStandby(ctx, exposure, state, promotion)
		if err == nil && work != nil {
			work.recordDecision(exposure, state, input, roleStandby, retryAt, false)
			work.schedule.publication = publicationSchedule{}
		}
		return nil, requeue, err
	case cloudflare.FailoverAcquire, cloudflare.FailoverRenew, cloudflare.FailoverHold, cloudflare.FailoverDrain:
		primary, result, err := r.reportPrimaryDecision(ctx, exposure, tunnel, state, promotion, input, requeue)
		if err == nil && work != nil {
			work.recordDecision(exposure, state, input, rolePrimary, retryAt, primary != nil)
			if primary == nil {
				work.schedule.publication = publicationSchedule{}
			}
		}
		return primary, result, err
	default:
		return nil, ctrl.Result{}, r.failoverDecisionError(ctx, exposure, promotion, fmt.Errorf("coordinator returned unexpected failover action %q", state.Action))
	}
}

func (r *CloudflareExposureReconciler) failoverDecisionInput(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, promotion *promotionEvaluation) (cloudflare.FailoverInput, error) {
	policy := exposure.Spec.Failover.PromotionPolicy
	if policy == "" {
		policy = cfztv1alpha1.PromotionAutomatic
	}
	input := cloudflare.FailoverInput{
		SiteID: r.SiteID, Policy: string(policy), LeaseSeconds: failoverLeaseSeconds(exposure), Evidence: true,
		ConfigurationFingerprint: promotion.status.ConfigurationFingerprint, RequireMatch: requiresConfigurationMatch(exposure),
	}
	if healthAware(exposure) {
		if err := r.prepareGeographicDecision(ctx, cfClient, exposure, tunnel, promotion, &input); err != nil {
			return input, err
		}
	} else {
		input.ForceToken = exposure.Annotations[annotationForcePromote]
		// Tokens recorded by the TXT-based controller predate coordinator history.
		if input.ForceToken == exposure.Status.Failover.LastForcePromoteToken {
			input.ForceToken = ""
		}
		if err := r.verifyPromotionAcquisition(ctx, cfClient, exposure, tunnel, input.ConfigurationFingerprint, input.ForceToken); err != nil {
			return input, err
		}
		if !requiresReadyPromotionRoute(exposure) && hasManagedApplicationAuthentication(promotion.apps, nil) {
			if err := r.verifyAccessAuthenticationInputs(ctx, cfClient, exposure, tunnel, promotion.apps); err != nil {
				return input, err
			}
		}
	}
	input.BlockAcquisition, input.EvidenceExpiresAtMillis = promotion.acquisitionEvidence(exposure, r.promotionTime())
	promotion.geoGateExpiry = input.EvidenceExpiresAtMillis
	return input, nil
}

func (r *CloudflareExposureReconciler) reportPrimaryDecision(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, state *cloudflare.FailoverState, promotion *promotionEvaluation, input cloudflare.FailoverInput, requeue ctrl.Result) (*cloudflare.FailoverState, ctrl.Result, error) {
	if !matchesFailoverLease(state, r.SiteID, tunnel.Status.TunnelId) || (state.Action == cloudflare.FailoverAcquire && input.BlockAcquisition) ||
		(state.Action == cloudflare.FailoverDrain && !healthAware(exposure)) {
		return nil, ctrl.Result{}, r.failoverDecisionError(ctx, exposure, promotion, errors.New("coordinator returned an invalid primary decision"))
	}
	status := r.failoverStatus(exposure, rolePrimary, state)
	forced := state.Action == cloudflare.FailoverAcquire && input.ForceToken != "" && input.ForceToken != status.LastForcePromoteToken
	if forced {
		status.LastForcePromoteToken = input.ForceToken
	}
	if healthAware(exposure) {
		now := r.promotionTime()
		if status.LeaseExpiresAt == nil || !status.LeaseExpiresAt.After(now) {
			return nil, requeue, r.failoverDecisionError(ctx, exposure, promotion, errors.New("coordinator returned an expired primary lease"))
		}
		if state.Action == cloudflare.FailoverRenew {
			r.recordFailoverRenewal(exposure)
		}
		if state.HealthDecision != cloudflare.HealthDecisionServing || input.HealthState != cloudflare.FailoverHealthHealthy || !promotion.geoHealthExpiry.After(now) {
			return nil, requeue, r.suspendGeographicPublication(ctx, exposure, status, promotion)
		}
	}
	if err := r.setFailoverStatus(ctx, exposure, status, promotion); err != nil {
		if errors.Is(err, errPromotionInputsChanged) {
			return nil, ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
		}
		return nil, ctrl.Result{}, err
	}
	r.recordPrimaryDecision(exposure, state, forced)
	return state, requeue, nil
}

func (r *CloudflareExposureReconciler) recordPrimaryDecision(exposure *cfztv1alpha1.CloudflareExposure, state *cloudflare.FailoverState, forced bool) {
	if state.Action == cloudflare.FailoverAcquire {
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventLeaseAcquired, "Acquired failover lease for %s", exposure.Spec.Hostname)
		if forced {
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventForcePromoted, "Force-promoted to Primary for %s", exposure.Spec.Hostname)
		}
	}
	if exposure.Status.Failover.Role != rolePrimary {
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventPromotedToPrimary, "Promoted to Primary for %s", exposure.Spec.Hostname)
		failoverPromotionTotal.WithLabelValues(exposure.Namespace, exposure.Name, exposure.Spec.Failover.Group, r.SiteID).Inc()
	}
	if state.Action == cloudflare.FailoverRenew && !healthAware(exposure) {
		r.recordFailoverRenewal(exposure)
	}
}

func (r *CloudflareExposureReconciler) failoverDecisionError(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, promotion *promotionEvaluation, err error) error {
	promotion.observeConfiguration(cloudflare.ConfigurationUnknown)
	statusErr := r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, roleUnknown, nil), false, ReasonFailoverUnavailable, "unable to confirm failover role with the coordinator", promotion)
	return errors.Join(err, statusErr)
}

// A failed lookup cannot justify a publication or an election. Renew only the
// exact live owner of a previously approved route.
func (r *CloudflareExposureReconciler) renewRoutedLeaseWhileAccessUnavailable(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) error {
	if exposure.Spec.Failover == nil || r.SiteID == "" || !exposure.Status.Cloudflare.RoutesAccessReady {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, geographicPollInterval)
	defer cancel()
	current, healthExpiry, err := r.routedLeaseRenewalInputs(ctx, exposure, tunnel)
	if current == nil || err != nil {
		return err
	}
	acquisition := current.Status.Cloudflare.RoutesAccessLeaseGeneration
	scope := exposureScope(current, tunnel.Status.TunnelId)
	lease := cfClient.Failover()
	state, err := lease.Inspect(cloudflare.WithScope(ctx, scope), cloudflare.FailoverInput{SiteID: r.SiteID})
	if err := failoverStateError(state, err); err != nil {
		return fmt.Errorf("inspect failover lease while Access is unavailable: %w", err)
	}
	now := r.promotionTime()
	if state.Action != cloudflare.FailoverHold || !state.PublicationAllowed || !matchesFailoverLease(state, r.SiteID, scope.TunnelID) ||
		state.ExpiresAt <= now.Unix() || routedLeaseAcquisition(state) != acquisition ||
		(!healthExpiry.IsZero() && !healthExpiry.After(now)) {
		return nil
	}
	scope.Generation = state.Generation
	renewed, err := lease.Renew(cloudflare.WithScope(ctx, scope), cloudflare.FailoverRenewalInput{
		SiteID: r.SiteID, LeaseSeconds: failoverLeaseSeconds(current), ConfigurationFingerprint: current.Status.Promotion.ConfigurationFingerprint,
	})
	if err := failoverStateError(renewed, err); err != nil {
		return fmt.Errorf("renew failover lease while Access is unavailable: %w", err)
	}
	if (renewed.Action != cloudflare.FailoverHold && renewed.Action != cloudflare.FailoverRenew) ||
		!matchesFailoverLease(renewed, r.SiteID, scope.TunnelID) || renewed.Generation != state.Generation ||
		routedLeaseAcquisition(renewed) != acquisition || renewed.RenewedAt <= 0 ||
		renewed.RenewedAt < state.RenewedAt || renewed.ExpiresAt < state.ExpiresAt || renewed.ExpiresAt <= renewed.RenewedAt {
		return errors.New("coordinator returned an invalid Access outage renewal")
	}
	if renewed.Action == cloudflare.FailoverRenew {
		r.recordFailoverRenewal(current)
	}
	return r.updateExposureStatus(ctx, current, true, func(latest *cfztv1alpha1.CloudflareExposure) {
		latest.Status.Failover.LeaseRenewedAt = failoverTimestamp(renewed.RenewedAt)
		latest.Status.Failover.LeaseExpiresAt = failoverTimestamp(renewed.ExpiresAt)
	})
}

func (r *CloudflareExposureReconciler) routedLeaseRenewalInputs(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) (*cfztv1alpha1.CloudflareExposure, time.Time, error) {
	current, err := r.currentPromotionExposure(ctx, exposure)
	if err != nil {
		return nil, time.Time{}, err
	}
	prior := current.Status.Failover
	approved := current.Status.Cloudflare
	if prior.Role != rolePrimary || prior.SiteID != r.SiteID || prior.LeaseOwner != r.SiteID ||
		prior.ObservedPrimaryTunnelID != tunnel.Status.TunnelId || !approved.RoutesAccessReady ||
		approved.RoutesAccessTunnelID != tunnel.Status.TunnelId || approved.RoutesAccessLeaseGeneration <= 0 {
		return nil, time.Time{}, nil
	}

	reader := r.exposureReader()
	var currentTunnel cfztv1alpha1.CloudflareTunnel
	if err := reader.Get(ctx, client.ObjectKeyFromObject(tunnel), &currentTunnel); err != nil {
		return nil, time.Time{}, err
	}
	route := approved.PublicHostnameRouteHash
	if !samePromotionTunnel(tunnel, &currentTunnel) || currentTunnel.Generation != tunnel.Generation ||
		credentialsRefFromTunnel(tunnel) != credentialsRefFromTunnel(&currentTunnel) || !acceptedProtectedPathRoute(&currentTunnel, current, route) ||
		!routedAccessApprovalMatches(current, &currentTunnel, route) {
		return nil, time.Time{}, nil
	}
	accepted := tunnelRouteForExposure(&currentTunnel, current)
	if accepted == nil || accepted.AccessBlocked || approved.RoutesAccessHash == "" ||
		accepted.RoutesAccessHash != approved.RoutesAccessHash || !pathApplicationAssignmentsMatch(accepted, current) {
		return nil, time.Time{}, nil
	}
	effective, err := resolveAcceptedPromotionRoute(ctx, reader, r.GatewayAPI, current, &currentTunnel, route)
	if err != nil {
		return nil, time.Time{}, err
	}
	now := r.promotionTime()
	confirmed := current.Status.Promotion
	// The coordinator compares this fingerprint with its durable confirmation.
	// A failed local recheck can leave ConfigurationMatch unknown.
	if confirmed == nil || confirmed.ObservedGeneration != current.Generation || confirmed.ConfigurationFingerprint == "" {
		return nil, time.Time{}, nil
	}
	var healthExpiry time.Time
	if healthAware(current) {
		health, expiry := geographicHealth(effective, route, now)
		if health != cloudflare.FailoverHealthHealthy {
			return nil, time.Time{}, nil
		}
		healthExpiry = expiry
	}

	return current, healthExpiry, nil
}

func (r *CloudflareExposureReconciler) waitForIngress(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, publishedRoute, message string) (ctrl.Result, error) {
	if exposure.Spec.Failover == nil {
		return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonTunnelNotReady, message)
	}
	if err := r.verifyPendingPathBypassLease(ctx, exposure, tunnel, cfClient); errors.Is(err, errPromotionInputsChanged) {
		return r.blockRoutedAccess(ctx, exposure, exposure.Status.Cloudflare, "The lease no longer authorizes conditional Bypass. Waiting for blocked ingress before verifying Access again")
	} else if err != nil {
		return ctrl.Result{}, fmt.Errorf("inspect conditional Bypass lease while waiting for ingress: %w", err)
	}
	ctx = cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
	promotion := r.evaluatePromotion(ctx, cfClient, exposure, tunnel, false, nil)
	if protectedPathExposure(exposure) && errors.Is(promotion.accessErr, errIdentityProviderLookup) {
		return r.retryRoutedIdentityProviderLookup(ctx, exposure, tunnel, cfClient, promotion.accessErr)
	}
	if profiledExposure(exposure) {
		status := r.failoverStatus(exposure, roleUnknown, nil)
		return ctrl.Result{RequeueAfter: geographicPollInterval},
			r.setFailoverStatusAndReady(ctx, exposure, status, false, ReasonTunnelNotReady, message, &promotion)
	}
	if healthAware(exposure) {
		promotion.geoRouteFailure, promotion.geoRouteMessage = ReasonTunnelNotReady, message
		ctx = cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
		_, requeue, err := r.reconcileFailoverRole(ctx, exposure, tunnel, cfClient, &promotion)
		return requeue, err
	}
	requeue := ctrl.Result{RequeueAfter: promotion.gateRequeue(exposure, 30*time.Second, time.Now())}
	markWaiting := func() error {
		return r.updateExposurePublication(ctx, exposure, false, ReasonTunnelNotReady, message, promotion.apply)
	}
	previous := exposure.Status.Failover
	if !tunnel.Spec.Dns.Manage || publishedRoute == "" || r.SiteID == "" ||
		previous.SiteID != r.SiteID || previous.LeaseOwner != r.SiteID || previous.ObservedPrimaryTunnelID != tunnel.Status.TunnelId {
		return requeue, markWaiting()
	}

	scope := exposureScope(exposure, tunnel.Status.TunnelId)
	ctx = cloudflare.WithScope(ctx, scope)
	lease := cfClient.Failover()
	state, err := lease.Inspect(ctx, cloudflare.FailoverInput{SiteID: r.SiteID})
	if err := failoverStateError(state, err); err != nil {
		return ctrl.Result{}, errors.Join(fmt.Errorf("inspect failover lease while waiting for ingress: %w", err), markWaiting())
	}

	role := roleUnknown
	if previous.Role == rolePrimary && state.Action == cloudflare.FailoverHold && matchesFailoverLease(state, r.SiteID, scope.TunnelID) {
		// Manual with an empty force token atomically limits the decision to
		// renewing a live lease. An expired lease can only wait for promotion.
		leaseSeconds := failoverLeaseSeconds(exposure)
		state, err = lease.Decide(ctx, cloudflare.FailoverInput{
			SiteID: r.SiteID, Policy: string(cfztv1alpha1.PromotionManual), LeaseSeconds: leaseSeconds,
		})
		if err := failoverStateError(state, err); err != nil {
			return ctrl.Result{}, errors.Join(fmt.Errorf("renew failover lease while waiting for ingress: %w", err), markWaiting())
		}
		if (state.Action == cloudflare.FailoverHold || state.Action == cloudflare.FailoverRenew) && matchesFailoverLease(state, r.SiteID, scope.TunnelID) {
			role = rolePrimary
			if state.Action == cloudflare.FailoverRenew {
				r.recordFailoverRenewal(exposure)
			}
		}
		requeue.RequeueAfter = min(requeue.RequeueAfter, failoverRequeueAfter(state, leaseSeconds))
	}
	if state.Owner != "" && state.Owner != r.SiteID || protectedPathExposure(exposure) && state.Action == cloudflare.FailoverAwaitingPromotion {
		role = roleStandby
		r.recordStandbyTransition(exposure)
	}
	return requeue, r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, role, state), false, ReasonTunnelNotReady, message, &promotion)
}

func (r *CloudflareExposureReconciler) verifyPendingPathBypassLease(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) error {
	if r.SiteID == "" || !exposure.Status.Cloudflare.RoutesAccessReady || len(pathOriginAccessBypass(exposure)) == 0 {
		return nil
	}
	return inspectBypassLease(ctx, cfClient, tunnel, exposure, r.SiteID)
}

func failoverStateError(state *cloudflare.FailoverState, err error) error {
	if state == nil && err == nil {
		return errors.New("coordinator returned no failover state")
	}
	return err
}

func matchesFailoverLease(state *cloudflare.FailoverState, siteID, tunnelID string) bool {
	return state.Owner == siteID && state.TunnelID == tunnelID && state.Generation > 0
}

func failoverLeaseSeconds(exposure *cfztv1alpha1.CloudflareExposure) int32 {
	if exposure.Spec.Failover.LeaseSeconds == 0 {
		return 60
	}
	return exposure.Spec.Failover.LeaseSeconds
}

func (r *CloudflareExposureReconciler) recordFailoverRenewal(exposure *cfztv1alpha1.CloudflareExposure) {
	r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventLeaseRenewed, "Renewed failover lease for %s", exposure.Spec.Hostname)
	failoverLeaseRenewTotal.WithLabelValues(exposure.Namespace, exposure.Name, exposure.Spec.Failover.Group, r.SiteID).Inc()
}

func failoverRequeueAfter(state *cloudflare.FailoverState, leaseSeconds int32) time.Duration {
	// The coordinator schedules relative to its own clock. Poll conservatively
	// if a response omits its scheduling hint.
	if state.RetryAfterSeconds <= 0 {
		return min(5*time.Second, time.Duration(leaseSeconds)*time.Second/2)
	}
	return time.Duration(min(state.RetryAfterSeconds, 600)) * time.Second
}

func localDecisionRequeue(exposure *cfztv1alpha1.CloudflareExposure, promotion *promotionEvaluation, retryAt, now time.Time) ctrl.Result {
	delay := promotion.gateRequeue(exposure, max(immediateRequeueDelay, retryAt.Sub(now)), now)
	if promotion.geoHealthExpiry.After(now) {
		delay = min(delay, promotion.geoHealthExpiry.Sub(now))
	}
	return ctrl.Result{RequeueAfter: delay}
}

func (r *CloudflareExposureReconciler) reportStandby(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, state *cloudflare.FailoverState, promotion *promotionEvaluation) error {
	r.recordStandbyTransition(exposure)
	status := r.failoverStatus(exposure, roleStandby, state)
	if identityProviderLookupDenied(promotion.accessErr) {
		return r.setFailoverStatusAndReady(ctx, exposure, status, false, ReasonIdentityProvidersUnresolved, messageIdentityProviderLookupDenied, promotion)
	}
	if errors.Is(promotion.accessErr, errIdentityProvidersUnresolved) {
		return r.setFailoverStatusAndReady(ctx, exposure, status, false, ReasonIdentityProvidersUnresolved, promotion.accessErr.Error(), promotion)
	}
	if healthAware(exposure) {
		ready, reason, message := geographicStandbyPublication(exposure, r.SiteID, state, promotion, r.promotionTime())
		return r.setFailoverStatusAndReady(ctx, exposure, status, ready, reason, message, promotion)
	}
	if state.Action == cloudflare.FailoverAwaitingPromotion {
		message := fmt.Sprintf("no live primary lease, awaiting force-promote (%s)", annotationForcePromote)
		r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventAwaitingManualPromotion, "No live primary lease for %s. Set annotation %s to promote this site", exposure.Spec.Hostname, annotationForcePromote)
		return r.setFailoverStatusAndReady(ctx, exposure, status, false, ReasonAwaitingPromotion, message, promotion)
	}
	if state.Action == cloudflare.FailoverBlocked {
		reason, message := blockedPromotionReason(exposure, promotion, time.Now())
		return r.setFailoverStatusAndReady(ctx, exposure, status, false, reason, message, promotion)
	}
	if !promotion.routeReady {
		return r.setFailoverStatusAndReady(ctx, exposure, status, false, ReasonTunnelNotReady, waitingForIngressRoute, promotion)
	}
	return r.setFailoverStatusAndReady(ctx, exposure, status, true, ReasonStandby, fmt.Sprintf("standby awaiting failover, lease owner %s", state.Owner), promotion)
}

func blockedPromotionReason(exposure *cfztv1alpha1.CloudflareExposure, promotion *promotionEvaluation, now time.Time) (string, string) {
	reason := promotion.status.ConfigurationReason
	if reason == ReasonConfigurationMismatch {
		return reason, configurationMessage(reason)
	}
	if status, gateReason, _ := summarizeReadinessGates(exposure.Spec.Failover.ReadinessGates, promotion.status.ReadinessGates, now); status != metav1.ConditionTrue {
		return gateReason, readinessGateMessage(gateReason)
	}
	if !promotion.routeReady {
		return ReasonTunnelNotReady, waitingForIngressRoute
	}
	if reason == ReasonConfigurationMatch && len(exposure.Spec.Failover.ReadinessGates) > 0 {
		return ReasonReadinessGatesUnknown, "The coordinator could not authorize acquisition with the current gate evidence"
	}
	return reason, configurationMessage(reason)
}

func (r *CloudflareExposureReconciler) recordStandbyTransition(exposure *cfztv1alpha1.CloudflareExposure) {
	if exposure.Status.Failover.Role == rolePrimary {
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventDemotedToStandby, "Demoted to Standby for %s", exposure.Spec.Hostname)
	}
}

func (r *CloudflareExposureReconciler) failoverStatus(exposure *cfztv1alpha1.CloudflareExposure, role string, state *cloudflare.FailoverState) cfztv1alpha1.ExposureFailoverStatus {
	previous := exposure.Status.Failover
	status := cfztv1alpha1.ExposureFailoverStatus{
		Role:                  role,
		SiteID:                r.SiteID,
		LastRoleTransitionAt:  previous.LastRoleTransitionAt,
		LastForcePromoteToken: previous.LastForcePromoteToken,
	}
	if previous.Role != role {
		now := metav1.NewTime(r.promotionTime())
		status.LastRoleTransitionAt = &now
	}
	if state != nil {
		status.LeaseOwner = state.Owner
		status.LeaseExpiresAt = failoverTimestamp(state.ExpiresAt)
		status.ObservedPrimaryTunnelID = state.TunnelID
		status.HealthDecision = state.HealthDecision
		status.CooldownUntil = failoverTimestamp(state.CooldownUntil)
		if role == rolePrimary {
			status.LeaseRenewedAt = failoverTimestamp(state.RenewedAt)
		}
	}
	return status
}

func failoverTimestamp(seconds int64) *metav1.Time {
	if seconds == 0 {
		return nil
	}
	t := metav1.NewTime(time.Unix(seconds, 0).UTC())
	return &t
}

func (r *CloudflareExposureReconciler) recordFailoverStatus(exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureFailoverStatus, awaiting bool) {
	failoverRoleGauge.WithLabelValues(exposure.Namespace, exposure.Name, exposure.Spec.Failover.Group, r.SiteID).Set(failoverRoleValue(status.Role))
	pending := failoverPromotionPending.WithLabelValues(exposure.Namespace, exposure.Name, exposure.Spec.Failover.Group, r.SiteID)
	if awaiting {
		pending.Set(1)
	} else {
		pending.Set(0)
	}
}

func (r *CloudflareExposureReconciler) setFailoverStatus(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureFailoverStatus, promotion *promotionEvaluation) error {
	return r.updateExposureStatus(ctx, exposure, true, func(latest *cfztv1alpha1.CloudflareExposure) {
		r.recordFailoverStatus(latest, status, false)
		roleChanged := latest.Status.Failover.Role != status.Role
		latest.Status.Failover = status
		promotion.apply(latest)
		now := r.promotionTime()
		setPromotionConditions(latest, now)
		if !hasPublicationHealthChecks(latest) {
			setUnprobedFailoverEligibility(latest, now)
			return
		}
		if roleChanged && latest.DeletionTimestamp.IsZero() {
			setExposureCondition(latest, ConditionPublicationReady, metav1.ConditionUnknown, reasonPublicationPending, "Waiting for publication in the current failover role")
			setHealthDNSCondition(latest, false, false)
		}
		discardStaleHealthObservation(latest, now)
		setHealthReadiness(latest, now)
	})
}

func (r *CloudflareExposureReconciler) setFailoverStatusAndReady(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureFailoverStatus, ready bool, reason, message string, promotion *promotionEvaluation) error {
	protected := protectedPathExposure(exposure)
	if protected && status.Role == roleStandby {
		ready = false
	}
	return r.updateExposurePublication(ctx, exposure, ready, reason, message, func(latest *cfztv1alpha1.CloudflareExposure) {
		r.recordFailoverStatus(latest, status, reason == ReasonAwaitingPromotion)
		latest.Status.Failover = status
		if protected && status.Role == roleStandby {
			invalidateRoutedAccess(&latest.Status.Cloudflare)
		}
		latest.Status.Cloudflare.PublicHostnameRouteHash = exposure.Status.Cloudflare.PublicHostnameRouteHash
		promotion.apply(latest)
	})
}
