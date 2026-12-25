package controller

import (
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

const (
	ConditionHealthPromotionReady = "HealthPromotionReady"

	reasonConnectorsDown         = "NoReadyConnectors"
	reasonHealthSustained        = "HealthSustained"
	reasonHealthFailureSustained = "HealthFailureSustained"
	reasonHealthWindowPending    = "HealthWindowPending"
	reasonHealthEvidenceUnknown  = "HealthEvidenceUnknown"
	reasonGeographicMaintenance  = "FailoverMaintenance"
	reasonGeographicCooldown     = "FailoverCooldown"
)

func healthAware(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return exposure.Spec.Failover != nil && exposure.Spec.Failover.PromotionPolicy == cfztv1alpha1.PromotionHealthAware
}

func geographicHealthEnabled(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return hasPublicationHealthChecks(exposure) && geographicHealthConfigured(exposure)
}

func geographicHealthConfigured(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return exposure.Spec.Failover != nil && (healthAware(exposure) || exposure.Spec.Failover.Health != nil)
}

// geographicHealth returns only completed, fresh geographic health windows.
// The last observation must cover the hold time, even if enough time has
// elapsed since the first qualifying observation.
func geographicHealth(exposure *cfztv1alpha1.CloudflareExposure, routeHash string, now time.Time) (string, time.Time) {
	state, expiry, _ := assessGeographicHealth(exposure, routeHash, now)
	return state, expiry
}

func assessGeographicHealth(exposure *cfztv1alpha1.CloudflareExposure, routeHash string, now time.Time) (state string, expiry time.Time, pending bool) {
	if len(exposure.Spec.Routes) != 0 {
		return assessRoutedGeographicHealth(exposure, routeHash, now)
	}
	state, deadline := geographicRound(exposure, routeHash, now)
	status := exposure.Status.HealthCheck
	switch state {
	case cloudflare.FailoverHealthHealthy:
		if windowCoversHold(status.HealthySince, status.AssessmentTime, exposure.Spec.Failover.EffectiveHealthyFor()) {
			return state, deadline, false
		}
	case cloudflare.FailoverHealthUnhealthy:
		if windowCoversHold(status.UnhealthySince, status.AssessmentTime, exposure.Spec.Failover.EffectiveUnhealthyFor()) {
			return state, deadline, false
		}
	}
	return cloudflare.FailoverHealthUnknown, time.Time{}, !deadline.IsZero()
}

func windowCoversHold(start, assessment *metav1.Time, hold time.Duration) bool {
	return !start.IsZero() && assessment.Sub(start.Time) >= hold
}

func geographicRound(exposure *cfztv1alpha1.CloudflareExposure, routeHash string, now time.Time) (string, time.Time) {
	status := exposure.Status.HealthCheck
	if !geographicHealthEnabled(exposure) || routeHash == "" || status == nil || status.RouteHash != routeHash ||
		status.ObservedGeneration != exposure.Generation || !status.AssessmentTime.Equal(status.LastProbeTime) {
		return cloudflare.FailoverHealthUnknown, time.Time{}
	}
	check := exposure.Spec.HealthCheck.Effective()
	deadline := geographicAssessmentDeadline(status.AssessmentTime, check, now)
	if deadline.IsZero() {
		return cloudflare.FailoverHealthUnknown, time.Time{}
	}
	allResponded := status.ReadyConnectors > 0 && status.RespondingConnectors == status.ReadyConnectors
	switch {
	case status.ConsecutiveFailures > 0 && status.ConsecutiveSuccesses == 0 && status.HealthyConnectors == 0:
		connectorsDown := confirmedConnectorsDown(exposure, status)
		if status.ConsecutiveFailures >= check.FailureThreshold && (connectorsDown ||
			(allResponded && generationConditionStatus(exposure, ConditionOriginHealthy) == metav1.ConditionFalse)) {
			return cloudflare.FailoverHealthUnhealthy, deadline
		}
		if connectorsDown || allResponded {
			return cloudflare.FailoverHealthUnknown, deadline
		}
	case status.ConsecutiveSuccesses > 0 && status.ConsecutiveFailures == 0 && allResponded && status.HealthyConnectors == status.ReadyConnectors &&
		generationConditionStatus(exposure, ConditionTunnelReady) == metav1.ConditionTrue:
		deadline = healthyGeographicDeadline(exposure, status, deadline, now)
		if !deadline.IsZero() && status.ConsecutiveSuccesses >= check.SuccessThreshold &&
			generationConditionStatus(exposure, ConditionOriginHealthy) == metav1.ConditionTrue {
			return cloudflare.FailoverHealthHealthy, deadline
		}
		return cloudflare.FailoverHealthUnknown, deadline
	}
	return cloudflare.FailoverHealthUnknown, time.Time{}
}

func confirmedConnectorsDown(exposure *cfztv1alpha1.CloudflareExposure, status *cfztv1alpha1.HealthCheckStatus) bool {
	condition := meta.FindStatusCondition(exposure.Status.Conditions, ConditionTunnelReady)
	return status.ReadyConnectors == 0 && status.RespondingConnectors == 0 && condition != nil &&
		condition.ObservedGeneration == exposure.Generation && condition.Status == metav1.ConditionFalse && condition.Reason == reasonConnectorsDown
}

func geographicAssessmentDeadline(assessment *metav1.Time, check cfztv1alpha1.HealthCheckSpec, now time.Time) time.Time {
	if assessment.IsZero() || assessment.After(now) {
		return time.Time{}
	}
	deadline := assessment.Add(2*check.Interval.Duration + check.Timeout.Duration)
	if !deadline.After(now) {
		return time.Time{}
	}
	return deadline
}

func healthyGeographicDeadline(exposure *cfztv1alpha1.CloudflareExposure, status *cfztv1alpha1.HealthCheckStatus, deadline, now time.Time) time.Time {
	if skipsOriginTLS(exposure) {
		return deadline
	}
	if generationConditionStatus(exposure, ConditionOriginTLSValid) != metav1.ConditionTrue || !positiveTLSFresh(exposure, status, now) {
		return time.Time{}
	}
	if status.TLSExpiryTime.Time.Before(deadline) {
		return status.TLSExpiryTime.Time
	}
	return deadline
}

func setGeographicFailoverExclusion(exposure *cfztv1alpha1.CloudflareExposure, now time.Time) bool {
	role := exposure.Status.Failover
	switch {
	case exposure.Spec.Failover.Maintenance:
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, reasonGeographicMaintenance, "Maintenance excludes this site from acquiring ownership")
	case role.HealthDecision == cloudflare.HealthDecisionDraining:
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, ReasonFailoverDraining, "The coordinator is allowing the current lease to expire")
	case role.CooldownUntil != nil && role.CooldownUntil.After(now):
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, reasonGeographicCooldown, "The coordinator is cooling down this site before automatic acquisition")
	default:
		return false
	}
	return true
}

func positiveTLSFresh(exposure *cfztv1alpha1.CloudflareExposure, status *cfztv1alpha1.HealthCheckStatus, now time.Time) bool {
	return skipsOriginTLS(exposure) || (status.TLSExpiryTime != nil && status.TLSExpiryTime.After(now))
}

func updateGeographicHealth(exposure *cfztv1alpha1.CloudflareExposure, previous *cfztv1alpha1.HealthCheckStatus, check cfztv1alpha1.HealthCheckSpec, now time.Time) {
	if !geographicHealthEnabled(exposure) {
		return
	}
	status := exposure.Status.HealthCheck
	status.AssessmentTime = new(metav1.NewTime(now.UTC().Truncate(time.Second)))
	state, _ := geographicRound(exposure, status.RouteHash, now)
	continuous := previous != nil && previous.ObservedGeneration == exposure.Generation && previous.RouteHash == status.RouteHash &&
		previous.AssessmentTime.Equal(previous.LastProbeTime) && !geographicAssessmentDeadline(previous.AssessmentTime, check, now).IsZero()
	switch state {
	case cloudflare.FailoverHealthHealthy:
		status.HealthySince = status.AssessmentTime
		if continuous && positiveTLSFresh(exposure, previous, now) && validPriorWindow(previous.HealthySince, previous.AssessmentTime) {
			status.HealthySince = previous.HealthySince
		}
	case cloudflare.FailoverHealthUnhealthy:
		status.UnhealthySince = status.AssessmentTime
		if continuous && validPriorWindow(previous.UnhealthySince, previous.AssessmentTime) {
			status.UnhealthySince = previous.UnhealthySince
		}
	}
}

func validPriorWindow(start, assessment *metav1.Time) bool {
	return !start.IsZero() && !start.After(assessment.Time)
}

func setHealthPromotionReadiness(exposure *cfztv1alpha1.CloudflareExposure, now time.Time) {
	if !geographicHealthEnabled(exposure) {
		meta.RemoveStatusCondition(&exposure.Status.Conditions, ConditionHealthPromotionReady)
		return
	}
	state, _, pending := assessGeographicHealth(exposure, exposure.Status.Cloudflare.PublicHostnameRouteHash, now)
	switch {
	case state == cloudflare.FailoverHealthHealthy:
		setExposureCondition(exposure, ConditionHealthPromotionReady, metav1.ConditionTrue,
			reasonHealthSustained, "Fresh connector probes confirm sustained origin health")
	case state == cloudflare.FailoverHealthUnhealthy:
		setExposureCondition(exposure, ConditionHealthPromotionReady, metav1.ConditionFalse,
			reasonHealthFailureSustained, "Fresh observations confirm sustained failure of the origin or its connectors")
	case pending:
		setExposureCondition(exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown,
			reasonHealthWindowPending, "Waiting for the probe threshold and a sustained health window")
	default:
		setExposureCondition(exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown,
			reasonHealthEvidenceUnknown, "Current geographic health evidence is unavailable")
	}
}
