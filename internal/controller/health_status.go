package controller

import (
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/health"
)

var originHealthConditions = [...]string{
	ConditionOriginResolved, ConditionOriginReachable, ConditionOriginTLSValid, ConditionOriginHealthy,
}

func applyHealthObservation(exposure *cfztv1alpha1.CloudflareExposure, obs healthObservation) {
	if exposure.Spec.HealthCheck == nil || !exposure.DeletionTimestamp.IsZero() {
		clearHealthStatus(exposure)
		return
	}
	if applyProbeObservation(exposure, obs) {
		setHealthDNSCondition(exposure, obs.DNSManaged, obs.UnknownReason != healthTunnelUnavailable)
		setHealthReadiness(exposure, obs.Now)
	}
}

func applyProbeObservation(exposure *cfztv1alpha1.CloudflareExposure, obs healthObservation) bool {
	check := exposure.Spec.HealthCheck.Effective()
	previous := exposure.Status.HealthCheck
	sameRoute := previous != nil && previous.ObservedGeneration == exposure.Generation && previous.RouteHash == obs.RouteHash
	attempted := obs.Attempted || obs.ConnectorsDown || len(obs.Results) > 0
	if attempted && sameRoute && previous.LastProbeTime != nil && obs.Now.Truncate(time.Second).Equal(previous.LastProbeTime.Time) {
		return false
	}
	previousHealth := metav1.ConditionUnknown
	status := &cfztv1alpha1.HealthCheckStatus{
		ObservedGeneration: exposure.Generation,
		RouteHash:          obs.RouteHash,
		ReadyConnectors:    obs.ReadyConnectors,
		DurationMillis:     obs.Duration.Milliseconds(),
	}
	if attempted {
		probeTime := metav1.NewTime(obs.Now.Truncate(time.Second))
		status.LastProbeTime = &probeTime
	} else if sameRoute {
		status.LastProbeTime = previous.LastProbeTime
	}
	if sameRoute && obs.RouteHash != "" && healthObservationFresh(exposure, obs.Now) {
		status.ConsecutiveSuccesses = previous.ConsecutiveSuccesses
		status.ConsecutiveFailures = previous.ConsecutiveFailures
		previousHealth = generationConditionStatus(exposure, ConditionOriginHealthy)
	}
	for _, result := range obs.Results {
		status.RespondingConnectors++
		if result.Healthy == metav1.ConditionTrue {
			status.HealthyConnectors++
		}
		if !result.TLSExpiry.IsZero() && (status.TLSExpiryTime == nil || result.TLSExpiry.Before(status.TLSExpiryTime.Time)) {
			expiry := metav1.NewTime(result.TLSExpiry)
			status.TLSExpiryTime = &expiry
		}
	}
	exposure.Status.HealthCheck = status
	setObservedTunnelReadiness(exposure, obs)

	complete := obs.RouteHash != "" && obs.ReadyConnectors > 0 &&
		status.RespondingConnectors == obs.ReadyConnectors && obs.UnknownReason == ""
	switch {
	case complete:
		setOriginProbeConditions(exposure, obs.Results, check, previousHealth)
	case obs.ConnectorsDown:
		status.ConsecutiveSuccesses = 0
		status.ConsecutiveFailures = nextProbeStreak(status.ConsecutiveFailures)
		setUnknownOriginConditions(exposure, reasonConnectorsDown)
	default:
		status.ConsecutiveSuccesses = 0
		status.ConsecutiveFailures = 0
		setUnknownOriginConditions(exposure, unavailableProbeReason(obs.UnknownReason))
	}
	updateGeographicHealth(exposure, previous, check, obs.Now)
	return true
}

func setObservedTunnelReadiness(exposure *cfztv1alpha1.CloudflareExposure, obs healthObservation) {
	switch {
	case obs.TunnelReady:
		setExposureCondition(exposure, ConditionTunnelReady, metav1.ConditionTrue, ReasonReconciled, "Tunnel is ready and has a ready connector")
	case obs.ConnectorsDown:
		setExposureCondition(exposure, ConditionTunnelReady, metav1.ConditionFalse, reasonConnectorsDown, "No managed connector pods are ready")
	case obs.UnknownReason == healthTunnelUnavailable:
		setExposureCondition(exposure, ConditionTunnelReady, metav1.ConditionUnknown, healthTunnelUnavailable, "Tunnel readiness could not be confirmed")
	case geographicHealthEnabled(exposure) && !obs.ConnectorsKnown:
		setExposureCondition(exposure, ConditionTunnelReady, metav1.ConditionUnknown, healthConnectorUnavailable, "Connector readiness could not be confirmed")
	default:
		setExposureCondition(exposure, ConditionTunnelReady, metav1.ConditionFalse, ReasonTunnelNotReady, "Tunnel or its connectors are not ready")
	}
}

func unavailableProbeReason(reason string) string {
	switch reason {
	case healthTunnelUnavailable, healthOriginUnavailable, healthWaitingForRoute, healthConnectorUnavailable, healthProbeUnavailable:
		return reason
	default:
		return "ProbeEvidenceIncomplete"
	}
}

func setUnknownOriginConditions(exposure *cfztv1alpha1.CloudflareExposure, reason string) {
	for _, condition := range originHealthConditions {
		setExposureCondition(exposure, condition, metav1.ConditionUnknown, reason, "Current connector probe evidence is unavailable or incomplete")
	}
	if skipsOriginTLS(exposure) {
		setTLSVerificationSkipped(exposure)
	}
}

func setOriginProbeConditions(exposure *cfztv1alpha1.CloudflareExposure, results []health.Result, check cfztv1alpha1.HealthCheckSpec, previousHealth metav1.ConditionStatus) {
	setProbeStageCondition(exposure, ConditionOriginResolved, probeConsensus(results, func(result health.Result) metav1.ConditionStatus { return result.Resolved }))
	setProbeStageCondition(exposure, ConditionOriginReachable, probeConsensus(results, func(result health.Result) metav1.ConditionStatus { return result.Reachable }))
	if skipsOriginTLS(exposure) {
		setTLSVerificationSkipped(exposure)
	} else {
		setProbeStageCondition(exposure, ConditionOriginTLSValid, probeConsensus(results, func(result health.Result) metav1.ConditionStatus { return result.TLSValid }))
	}
	healthStatus := exposure.Status.HealthCheck
	reason, message := classifyProbeDetails(results)
	switch probeConsensus(results, func(result health.Result) metav1.ConditionStatus { return result.Healthy }) {
	case metav1.ConditionTrue:
		healthStatus.ConsecutiveFailures = 0
		healthStatus.ConsecutiveSuccesses = nextProbeStreak(healthStatus.ConsecutiveSuccesses)
		if healthStatus.ConsecutiveSuccesses >= check.SuccessThreshold || previousHealth == metav1.ConditionTrue {
			setExposureCondition(exposure, ConditionOriginHealthy, metav1.ConditionTrue, reason, message)
			return
		}
	case metav1.ConditionFalse:
		healthStatus.ConsecutiveSuccesses = 0
		healthStatus.ConsecutiveFailures = nextProbeStreak(healthStatus.ConsecutiveFailures)
		if healthStatus.ConsecutiveFailures >= check.FailureThreshold || previousHealth == metav1.ConditionFalse {
			setExposureCondition(exposure, ConditionOriginHealthy, metav1.ConditionFalse, reason, message)
			return
		}
	default:
		healthStatus.ConsecutiveSuccesses = 0
		healthStatus.ConsecutiveFailures = 0
		setExposureCondition(exposure, ConditionOriginHealthy, metav1.ConditionUnknown, reason, message)
		return
	}
	setExposureCondition(exposure, ConditionOriginHealthy, previousHealth, reason, message+". Waiting for consecutive probe rounds to reach the health threshold")
}

func classifyProbeDetails(results []health.Result) (reason, message string) {
	first := results[0]
	statusCode := first.StatusCode
	for _, result := range results[1:] {
		if result.Reason != first.Reason {
			return "ProbeOutcomesDiffer", "Connector probes reported different outcomes"
		}
		if result.StatusCode != statusCode {
			statusCode = 0
		}
	}
	switch first.Reason {
	case health.ReasonExpectedStatusCode:
		return first.Reason, "The origin returned an expected HTTP status code to all ready connectors"
	case health.ReasonUnexpectedStatusCode:
		if statusCode >= 100 && statusCode <= 599 {
			return first.Reason, fmt.Sprintf("The origin returned unexpected HTTP status code %d to all ready connectors", statusCode)
		}
		return first.Reason, "The origin returned unexpected HTTP status codes"
	case health.ReasonOriginConfigUnavailable:
		return first.Reason, "The connectors could not use the origin probe configuration"
	case health.ReasonOriginCAUnavailable:
		return first.Reason, "The connectors could not load the origin CA bundle"
	case health.ReasonWildcardHostUnavailable:
		return first.Reason, "The wildcard origin probe needs a concrete HTTP Host header"
	case health.ReasonOriginResolutionFailed:
		return first.Reason, "The connectors could not resolve the origin"
	case health.ReasonOriginAddressBlocked:
		return first.Reason, "The origin resolved to an address that connectors cannot probe"
	case health.ReasonOriginConnectionFailed:
		return first.Reason, "The connectors could not connect to the origin"
	case health.ReasonOriginTLSFailed:
		return first.Reason, "The connectors could not complete the origin TLS handshake"
	case health.ReasonOriginResponseFailed:
		return first.Reason, "The connectors could not read the origin HTTP response"
	case health.ReasonOriginProbeTimeout:
		return first.Reason, "The connector probes timed out"
	default:
		return "ProbeEvidenceInconclusive", "Connector probes did not provide a specific origin outcome"
	}
}

func nextProbeStreak(streak int32) int32 {
	const maxStreak = 1<<31 - 1
	return min(streak, maxStreak-1) + 1
}

func probeConsensus(results []health.Result, status func(health.Result) metav1.ConditionStatus) metav1.ConditionStatus {
	first := status(results[0])
	if first != metav1.ConditionTrue && first != metav1.ConditionFalse {
		return metav1.ConditionUnknown
	}
	for _, result := range results[1:] {
		if status(result) != first {
			return metav1.ConditionUnknown
		}
	}
	return first
}

func setProbeStageCondition(exposure *cfztv1alpha1.CloudflareExposure, condition string, status metav1.ConditionStatus) {
	switch status {
	case metav1.ConditionTrue:
		setExposureCondition(exposure, condition, status, "ProbeStagePassed", "All ready connectors passed this probe stage")
	case metav1.ConditionFalse:
		setExposureCondition(exposure, condition, status, "ProbeStageFailed", "All ready connectors failed this probe stage")
	default:
		setExposureCondition(exposure, condition, status, "ProbeStageInconclusive", "Connector probes did not establish one outcome for this stage")
	}
}

func skipsOriginTLS(exposure *cfztv1alpha1.CloudflareExposure) bool {
	origin := exposure.Spec.Origin
	return origin != nil && (origin.Protocol == "http" || (origin.TLS != nil && origin.TLS.Verify != nil && !*origin.TLS.Verify))
}

func setTLSVerificationSkipped(exposure *cfztv1alpha1.CloudflareExposure) {
	setExposureCondition(exposure, ConditionOriginTLSValid, metav1.ConditionUnknown, "TLSVerificationSkipped", "The origin route does not use verified TLS")
}

func healthObservationFresh(exposure *cfztv1alpha1.CloudflareExposure, now time.Time) bool {
	status := exposure.Status.HealthCheck
	if exposure.Spec.HealthCheck == nil || status == nil || status.ObservedGeneration != exposure.Generation ||
		status.LastProbeTime == nil {
		return false
	}
	check := exposure.Spec.HealthCheck.Effective()
	age := now.Sub(status.LastProbeTime.Time)
	return age >= 0 && age <= 2*check.Interval.Duration+check.Timeout.Duration
}

func clearHealthStatus(exposure *cfztv1alpha1.CloudflareExposure) {
	if publication := meta.FindStatusCondition(exposure.Status.Conditions, ConditionPublicationReady); publication != nil && exposure.DeletionTimestamp.IsZero() {
		setReadinessConditions(&exposure.Status.Conditions, publication.ObservedGeneration, publication.Status == metav1.ConditionTrue, publication.Reason, publication.Message)
	}
	removeHealthStatus(exposure)
	now := time.Now()
	setPromotionConditions(exposure, now)
	setUnprobedFailoverEligibility(exposure, now)
}

func removeHealthStatus(exposure *cfztv1alpha1.CloudflareExposure) {
	exposure.Status.HealthCheck = nil
	exposure.Status.RouteHealth = nil
	for _, condition := range originHealthConditions {
		meta.RemoveStatusCondition(&exposure.Status.Conditions, condition)
	}
	for _, condition := range [...]string{
		ConditionPublicationReady, ConditionDNSReady, ConditionServing, ConditionHealthPromotionReady,
	} {
		meta.RemoveStatusCondition(&exposure.Status.Conditions, condition)
	}
	if exposure.Spec.Failover == nil || !exposure.DeletionTimestamp.IsZero() {
		meta.RemoveStatusCondition(&exposure.Status.Conditions, ConditionFailoverEligible)
		meta.RemoveStatusCondition(&exposure.Status.Conditions, ConditionTunnelReady)
	}
}

func setExposureCondition(exposure *cfztv1alpha1.CloudflareExposure, condition string, status metav1.ConditionStatus, reason, message string) {
	setCondition(&exposure.Status.Conditions, condition, status, reason, message, exposure.Generation)
}

func generationConditionStatus(exposure *cfztv1alpha1.CloudflareExposure, condition string) metav1.ConditionStatus {
	observed := meta.FindStatusCondition(exposure.Status.Conditions, condition)
	if observed == nil || observed.ObservedGeneration != exposure.Generation {
		return metav1.ConditionUnknown
	}
	return observed.Status
}
