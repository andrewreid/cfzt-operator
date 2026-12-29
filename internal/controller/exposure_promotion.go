package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

type promotionEvaluation struct {
	status           cfztv1alpha1.PromotionStatus
	apps             []desiredAccessApplication
	accessErr        error
	routeReady       bool
	tunnel           metav1.ConditionStatus
	geoHealthExpiry  time.Time
	geoProbeTime     time.Time
	geoProbeInterval time.Duration
	geoGateExpiry    int64
	geoRouteFailure  string
	geoRouteMessage  string
	// For decisions only, direct origin probes can use a current logical
	// path plan while a public ingress write awaits its acknowledgement.
	pathPublicationPending bool
}

func (r *CloudflareExposureReconciler) evaluatePromotion(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, routeReady bool, pathAccess *routedAccessPlan) promotionEvaluation {
	result := promotionEvaluation{routeReady: routeReady, tunnel: metav1.ConditionUnknown}
	if ready := meta.FindStatusCondition(tunnel.Status.Conditions, ConditionReady); ready != nil && ready.ObservedGeneration == tunnel.Generation {
		result.tunnel = ready.Status
	}
	if pathAccess != nil {
		result.apps = pathAccess.apps
	} else {
		result.apps, result.accessErr = r.desiredAccessApplications(ctx, cfClient, exposure)
	}
	now := r.promotionTime()
	evaluated := metav1.NewTime(now.UTC().Truncate(time.Second))
	result.status = cfztv1alpha1.PromotionStatus{
		ObservedGeneration:  exposure.Generation,
		EvaluatedAt:         &evaluated,
		ConfigurationMatch:  metav1.ConditionUnknown,
		ConfigurationReason: ReasonConfigurationUnresolved,
		ReadinessGates:      r.GateEvaluator.Evaluate(ctx, exposure.Namespace, exposure.Spec.Failover.ReadinessGates, now),
	}
	if result.accessErr == nil {
		if fingerprint, err := configurationFingerprintFor(exposure, result.apps); err == nil {
			result.status.ConfigurationFingerprint = fingerprint
			result.status.ConfigurationReason = ReasonConfigurationUnknown
		}
	}
	return result
}

func requiresConfigurationMatch(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return exposure.Spec.Failover.EffectiveConfigurationPolicy() == cfztv1alpha1.ConfigurationRequireMatch
}

func requiresReadyPromotionRoute(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return exposure.Spec.Failover != nil && (boundExposureSource(exposure) || len(exposure.Spec.Failover.ReadinessGates) > 0 || requiresConfigurationMatch(exposure))
}

func (p *promotionEvaluation) acquisitionEvidence(exposure *cfztv1alpha1.CloudflareExposure, now time.Time) (blocked bool, expiresAtMillis int64) {
	gates := exposure.Spec.Failover.ReadinessGates
	status, _, expiresAt := summarizeReadinessGates(gates, p.status.ReadinessGates, now)
	if p.status.ConfigurationFingerprint == "" || status != metav1.ConditionTrue || (!p.routeReady && requiresReadyPromotionRoute(exposure)) {
		return true, 0
	}
	if expiresAt.IsZero() {
		return false, 0
	}
	return false, expiresAt.UnixMilli()
}

// observeConfiguration requires an explicit V2 result before the caller can
// trust the decision for publication. Unknown is a valid V2 comparison result.
func (p *promotionEvaluation) observeConfiguration(result string) bool {
	switch result {
	case cloudflare.ConfigurationMatch:
		p.status.ConfigurationMatch, p.status.ConfigurationReason = metav1.ConditionTrue, ReasonConfigurationMatch
	case cloudflare.ConfigurationMismatch:
		p.status.ConfigurationMatch, p.status.ConfigurationReason = metav1.ConditionFalse, ReasonConfigurationMismatch
	case cloudflare.ConfigurationPending:
		p.status.ConfigurationMatch, p.status.ConfigurationReason = metav1.ConditionUnknown, ReasonConfigurationPending
	case cloudflare.ConfigurationBootstrapRequired:
		p.status.ConfigurationMatch, p.status.ConfigurationReason = metav1.ConditionUnknown, ReasonConfigurationBootstrapRequired
	case cloudflare.ConfigurationUnknown:
		p.status.ConfigurationMatch, p.status.ConfigurationReason = metav1.ConditionUnknown, ReasonConfigurationUnknown
		if p.status.ConfigurationFingerprint == "" {
			p.status.ConfigurationReason = ReasonConfigurationUnresolved
		}
	default:
		p.status.ConfigurationMatch, p.status.ConfigurationReason = metav1.ConditionUnknown, ReasonConfigurationUnknown
		return false
	}
	return true
}

func configurationMessage(reason string) string {
	switch reason {
	case ReasonConfigurationMatch:
		return "The effective configuration matches the last confirmed primary configuration"
	case ReasonConfigurationMismatch:
		return "The effective configuration differs from the confirmed or required group configuration"
	case ReasonConfigurationPending:
		return "The coordinator is waiting for the primary to confirm publication"
	case ReasonConfigurationBootstrapRequired:
		return "The group requires an authorized bootstrap before automatic acquisition"
	case ReasonConfigurationUnresolved:
		return "Current exposure settings or Access references could not be resolved"
	default:
		return "A current configuration comparison is unavailable"
	}
}

func (p *promotionEvaluation) apply(exposure *cfztv1alpha1.CloudflareExposure) {
	exposure.Status.Promotion = p.status.DeepCopy()
	if !hasPublicationHealthChecks(exposure) {
		status, reason, message := p.tunnel, ReasonTunnelNotReady, "Waiting for a ready tunnel and its accepted route"
		if !p.routeReady {
			status = metav1.ConditionFalse
		}
		if status == metav1.ConditionTrue {
			reason, message = ReasonReconciled, "Tunnel is ready and its route is accepted"
		}
		setExposureCondition(exposure, ConditionTunnelReady, status, reason, message)
	}
}

func setPromotionConditions(exposure *cfztv1alpha1.CloudflareExposure, now time.Time) {
	if exposure.Spec.Failover == nil || !exposure.DeletionTimestamp.IsZero() {
		exposure.Status.Promotion = nil
		meta.RemoveStatusCondition(&exposure.Status.Conditions, ConditionReadinessGatesReady)
		meta.RemoveStatusCondition(&exposure.Status.Conditions, ConditionConfigurationMatch)
		return
	}
	status := exposure.Status.Promotion
	var observations []cfztv1alpha1.ReadinessGateStatus
	configuration, reason := metav1.ConditionUnknown, ReasonConfigurationUnknown
	if status != nil && status.ObservedGeneration == exposure.Generation {
		observations = status.ReadinessGates
		if status.ConfigurationMatch != "" && status.ConfigurationReason != "" {
			configuration, reason = status.ConfigurationMatch, status.ConfigurationReason
		}
	}
	gates, gateReason, _ := summarizeReadinessGates(exposure.Spec.Failover.ReadinessGates, observations, now)
	setExposureCondition(exposure, ConditionReadinessGatesReady, gates, gateReason, readinessGateMessage(gateReason))
	setExposureCondition(exposure, ConditionConfigurationMatch, configuration, reason, configurationMessage(reason))
}

func invalidatePromotionConfiguration(exposure *cfztv1alpha1.CloudflareExposure) {
	if status := exposure.Status.Promotion; status != nil {
		status.ConfigurationMatch = metav1.ConditionUnknown
		status.ConfigurationReason = ReasonConfigurationUnknown
	}
}

func summarizeReadinessGates(gates []cfztv1alpha1.ReadinessGate, observations []cfztv1alpha1.ReadinessGateStatus, now time.Time) (metav1.ConditionStatus, string, time.Time) {
	var expiresAt time.Time
	if len(gates) == 0 {
		return metav1.ConditionTrue, "NoReadinessGates", expiresAt
	}
	if len(gates) != len(observations) {
		return metav1.ConditionUnknown, ReasonReadinessGatesUnknown, expiresAt
	}
	var found [8]bool
	status, reason := metav1.ConditionTrue, ReasonReadinessGatesReady
	for _, observed := range observations {
		index := int(observed.Index)
		// The API stores the results as a map keyed by index. Treat duplicate,
		// missing and out-of-range observations as inconclusive.
		if index < 0 || index >= len(gates) || index >= len(found) || found[index] {
			return metav1.ConditionUnknown, ReasonReadinessGatesUnknown, time.Time{}
		}
		found[index] = true
		deadline := gateObservationDeadline(gates[index], observed, now)
		if deadline.IsZero() {
			if status != metav1.ConditionFalse {
				status, reason = metav1.ConditionUnknown, ReasonReadinessGatesUnknown
			}
			continue
		}
		if observed.Status == metav1.ConditionFalse {
			status, reason = metav1.ConditionFalse, ReasonReadinessGatesNotReady
		}
		if expiresAt.IsZero() || deadline.Before(expiresAt) {
			expiresAt = deadline
		}
	}
	if status != metav1.ConditionTrue {
		expiresAt = time.Time{}
	}
	return status, reason, expiresAt
}

func gateObservationDeadline(gate cfztv1alpha1.ReadinessGate, observed cfztv1alpha1.ReadinessGateStatus, now time.Time) time.Time {
	if (observed.Status != metav1.ConditionTrue && observed.Status != metav1.ConditionFalse) || observed.ObservedAt == nil || observed.ObservedAt.After(now) {
		return time.Time{}
	}
	deadline := observed.ObservedAt.Add(gate.EffectiveMaxAge())
	if gate.MaxDataAge != nil {
		verified := observed.LastVerifiedTime
		if verified == nil || verified.After(now) {
			return time.Time{}
		}
		if syncDeadline := verified.Add(gate.MaxDataAge.Duration); syncDeadline.Before(deadline) {
			deadline = syncDeadline
		}
	}
	if !deadline.After(now) {
		return time.Time{}
	}
	return deadline
}

func readinessGateMessage(reason string) string {
	switch reason {
	case "NoReadinessGates":
		return "No readiness gates are configured"
	case ReasonReadinessGatesReady:
		return "All configured readiness gates have current passing evidence"
	case ReasonReadinessGatesNotReady:
		return "A readiness gate does not have the required condition status"
	default:
		return "Current readiness gate evidence is unavailable or stale"
	}
}

func (p *promotionEvaluation) gateRequeue(exposure *cfztv1alpha1.CloudflareExposure, delay time.Duration, now time.Time) time.Duration {
	for i, gate := range exposure.Spec.Failover.ReadinessGates {
		// Poll boundedly even when the producer is missing or no timestamp is
		// current. Poll earlier when a passing observation will age out.
		gateDelay := min(30*time.Second, gate.EffectiveMaxAge())
		if i < len(p.status.ReadinessGates) {
			if deadline := gateObservationDeadline(gate, p.status.ReadinessGates[i], now); !deadline.IsZero() {
				gateDelay = min(gateDelay, deadline.Sub(now))
			}
		}
		delay = min(delay, max(time.Second, gateDelay))
	}
	return delay
}

var errPromotionInputsChanged = errors.New("exposure, tunnel route or Access policy bindings changed during reconciliation")

func samePromotionSnapshot(expected, current *cfztv1alpha1.CloudflareExposure) bool {
	return current.UID == expected.UID && current.Generation == expected.Generation && current.DeletionTimestamp.IsZero() &&
		current.Annotations[annotationForcePromote] == expected.Annotations[annotationForcePromote]
}

func (r *CloudflareExposureReconciler) verifyPromotionAcquisition(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, fingerprint, forceToken string) error {
	requireRoute := requiresReadyPromotionRoute(exposure)
	if forceToken == "" && !requireRoute {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	current, err := r.currentPromotionExposure(ctx, exposure)
	if err != nil || !requireRoute || (fingerprint == "" && !profiledExposure(exposure)) {
		return err
	}
	route := exposure.Status.Cloudflare.PublicHostnameRouteHash
	if fingerprint == "" {
		_, err := r.currentPromotionRoute(ctx, current, tunnel, route)
		return err
	}
	return r.verifyPromotionPublications(ctx, cfClient, current, tunnel, route, fingerprint)
}

func (r *CloudflareExposureReconciler) confirmPromotion(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, status cfztv1alpha1.ExposureCloudflareStatus, state *cloudflare.FailoverState, promotion *promotionEvaluation, requeue ctrl.Result) (ctrl.Result, error) {
	setPublication := func(ready bool, reason, message string) error {
		return r.updateExposurePublication(ctx, exposure, ready, reason, message, func(latest *cfztv1alpha1.CloudflareExposure) {
			latest.Status.Cloudflare = status
			promotion.apply(latest)
		})
	}
	fingerprint := promotion.status.ConfigurationFingerprint
	verifyErr := r.verifyPromotionConfirmation(withFreshIdentityLookups(ctx), cfClient, exposure, tunnel, promotion, state)
	if verifyErr == nil && protectedPathExposure(exposure) {
		verifyErr = r.verifyPathPublication(ctx, cfClient, exposure, tunnel, status.RoutesAccessHash, false)
	}
	if err := verifyErr; err != nil {
		if boundExposureSource(exposure) && errors.Is(err, origin.ErrInvalidOrigin) {
			return r.rejectGatewaySource(ctx, exposure, err)
		}
		reason, message := geographicPreflightReason(err)
		if errors.Is(err, errGeographicHealthChanged) || errors.Is(err, errGeographicCutoverBlocked) {
			return requeue, setPublication(false, reason, message)
		}
		promotion.observeConfiguration(cloudflare.ConfigurationUnknown)
		statusErr := setPublication(false, reason, message)
		if protectedPathExposure(exposure) && errors.Is(err, errIdentityProviderLookup) {
			result, lookupErr := r.retryRoutedIdentityProviderLookup(ctx, exposure, tunnel, cfClient, err)
			return exposureRequeue(result, requeue), errors.Join(lookupErr, statusErr)
		}
		if errors.Is(err, errPromotionInputsChanged) {
			return ctrl.Result{RequeueAfter: immediateRequeueDelay}, statusErr
		}
		return ctrl.Result{}, errors.Join(err, statusErr)
	}
	confirmed, err := cfClient.Failover().Confirm(ctx, cloudflare.FailoverInput{SiteID: r.SiteID, ConfigurationFingerprint: fingerprint})
	if err == nil && (confirmed == nil || confirmed.Action != cloudflare.FailoverHold || confirmed.Generation != state.Generation || confirmed.CutoverPending ||
		!matchesFailoverLease(confirmed, r.SiteID, tunnel.Status.TunnelId) || confirmed.ConfigurationResult != cloudflare.ConfigurationMatch) {
		err = errors.New("coordinator returned an invalid publication confirmation")
	}
	if err != nil {
		promotion.observeConfiguration(cloudflare.ConfigurationUnknown)
		statusErr := setPublication(false, ReasonFailoverUnavailable, "The coordinator could not confirm publication")
		return ctrl.Result{}, errors.Join(fmt.Errorf("confirm failover configuration: %w", err), statusErr)
	}
	promotion.observeConfiguration(confirmed.ConfigurationResult)
	if protectedPathExposure(exposure) {
		recordRoutedAccessApproval(&status, exposure)
	}
	if message := unavailablePathOrigins(tunnel, exposure); message != "" {
		return requeue, setPublication(false, ReasonOriginInvalid, message)
	}
	return recordExposurePublication(ctx, status, confirmed, requeue, setPublication(true, ReasonReconciled, "Exposure reconciled"))
}

// Recheck the accepted route and effective settings from the API after
// applying shared publications, including named policy references that can
// change without incrementing the Exposure generation.
func (r *CloudflareExposureReconciler) verifyPromotionInputs(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, fingerprint string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	current, err := r.currentPromotionExposure(ctx, exposure)
	if err != nil {
		return err
	}
	return r.verifyPromotionPublications(ctx, cfClient, current, tunnel, exposure.Status.Cloudflare.PublicHostnameRouteHash, fingerprint)
}

func (r *CloudflareExposureReconciler) currentPromotionExposure(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (*cfztv1alpha1.CloudflareExposure, error) {
	var current cfztv1alpha1.CloudflareExposure
	if err := r.exposureReader().Get(ctx, client.ObjectKeyFromObject(exposure), &current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errPromotionInputsChanged
		}
		return nil, err
	}
	if !samePromotionSnapshot(exposure, &current) {
		return nil, errPromotionInputsChanged
	}
	return &current, nil
}

func (r *CloudflareExposureReconciler) verifyPromotionPublications(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, publishedRoute, fingerprint string) error {
	resolved, err := r.currentPromotionRoute(ctx, exposure, tunnel, publishedRoute)
	if err != nil {
		return err
	}
	if profiledExposure(exposure) {
		if err := r.verifyPromotionFingerprint(ctx, cfClient, resolved, fingerprint); err != nil {
			return err
		}
		_, err = r.currentPromotionRoute(ctx, exposure, tunnel, publishedRoute)
		return err
	}
	return r.verifyPromotionFingerprint(ctx, cfClient, exposure, fingerprint)
}

func (r *CloudflareExposureReconciler) currentPromotionRoute(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, publishedRoute string) (*cfztv1alpha1.CloudflareExposure, error) {
	reader := r.exposureReader()
	var currentTunnel cfztv1alpha1.CloudflareTunnel
	if err := reader.Get(ctx, client.ObjectKeyFromObject(tunnel), &currentTunnel); err != nil {
		return nil, err
	}
	if !samePromotionTunnel(tunnel, &currentTunnel) {
		return nil, errPromotionInputsChanged
	}
	return resolveExpectedPromotionRoute(ctx, reader, r.GatewayAPI, exposure, &currentTunnel, publishedRoute)
}

func (r *CloudflareExposureReconciler) verifyGatewayPublicationRoute(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	current, err := r.currentPromotionExposure(ctx, exposure)
	if err != nil {
		return err
	}
	reader := r.exposureReader()
	var currentTunnel cfztv1alpha1.CloudflareTunnel
	if err := reader.Get(ctx, client.ObjectKeyFromObject(tunnel), &currentTunnel); err != nil {
		return err
	}
	if currentTunnel.UID != tunnel.UID || currentTunnel.Generation != tunnel.Generation ||
		currentTunnel.Status.TunnelId != tunnel.Status.TunnelId || !currentTunnel.DeletionTimestamp.IsZero() {
		return errPromotionInputsChanged
	}
	return verifyExpectedPromotionRoute(ctx, reader, r.GatewayAPI, current, &currentTunnel, exposure.Status.Cloudflare.PublicHostnameRouteHash)
}

func samePromotionTunnel(expected, current *cfztv1alpha1.CloudflareTunnel) bool {
	return current.UID == expected.UID && current.Status.TunnelId == expected.Status.TunnelId &&
		current.DeletionTimestamp.IsZero() && current.Spec.Dns.Manage
}

// acceptedExposureRouteHash binds publication and health evidence to both the
// ingress rule and the source and profile revisions accepted by the tunnel.
func acceptedExposureRouteHash(ruleHash, sourceHash string) string {
	if ruleHash == "" || sourceHash == "" {
		return ruleHash
	}
	sum := sha256.Sum256([]byte(ruleHash + "\n" + sourceHash))
	return fmt.Sprintf("sha256:%x", sum)
}

func verifyExpectedPromotionRoute(ctx context.Context, reader client.Reader, available GatewayAPIAvailability, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, publishedRoute string) error {
	_, err := resolveExpectedPromotionRoute(ctx, reader, available, exposure, tunnel, publishedRoute)
	return err
}

func resolveExpectedPromotionRoute(ctx context.Context, reader client.Reader, available GatewayAPIAvailability, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, publishedRoute string) (*cfztv1alpha1.CloudflareExposure, error) {
	if tunnel.Status.PendingIngressDocHash != "" {
		return nil, errPromotionInputsChanged
	}
	return resolveAcceptedPromotionRoute(ctx, reader, available, exposure, tunnel, publishedRoute)
}

func resolveAcceptedPromotionRoute(ctx context.Context, reader client.Reader, available GatewayAPIAvailability, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, publishedRoute string) (*cfztv1alpha1.CloudflareExposure, error) {
	if tunnel.Status.IngressDocHash == "" {
		return nil, errPromotionInputsChanged
	}
	resolved, sourceHash, err := currentExposureOrigin(ctx, reader, available, exposure)
	if err != nil {
		if !boundExposureSource(exposure) || errors.Is(err, errExposureSourceDefaultsPending) {
			return nil, errPromotionInputsChanged
		}
		return nil, fmt.Errorf("verify current exposure source: %w", err)
	}
	hash, err := resolvedExposureRouteHash(ctx, reader, resolved, sourceHash)
	if err != nil {
		return nil, err
	}
	if hash != publishedRoute || hash != routeHashForExposure(tunnel, resolved) {
		return nil, errPromotionInputsChanged
	}
	return resolved, nil
}

func resolvedExposureRouteHash(ctx context.Context, reader client.Reader, resolved *cfztv1alpha1.CloudflareExposure, sourceHash string) (string, error) {
	if len(resolved.Spec.Routes) > 0 {
		plan, _, err := resolveExposurePathPlan(ctx, reader, resolved)
		return acceptedExposureRouteHash(plan.Hash, sourceHash), err
	}
	caHash, _, err := resolveExposureCA(ctx, reader, resolved)
	if err != nil {
		return "", fmt.Errorf("verify current origin CA: %w", err)
	}
	return exposureRouteHash(resolved, sourceHash, caHash)
}

func exposureRouteHash(resolved *cfztv1alpha1.CloudflareExposure, sourceHash, caHash string) (string, error) {
	rule, err := tunnelconfig.Rule(resolved.Spec.Hostname, resolved.Spec.Origin, caHash)
	if err != nil {
		return "", fmt.Errorf("verify current origin route: %w", err)
	}
	return acceptedExposureRouteHash(tunnelconfig.HashRule(rule), sourceHash), nil
}

func (r *CloudflareExposureReconciler) verifyPromotionFingerprint(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure, fingerprint string) error {
	currentFingerprint, err := r.configurationFingerprint(ctx, cfClient, exposure)
	if err != nil {
		return fmt.Errorf("verify current effective configuration: %w", err)
	}
	if currentFingerprint != fingerprint {
		return errPromotionInputsChanged
	}
	return nil
}
