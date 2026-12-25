package controller

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	reasonPublicationPending = "PublicationPending"
	reasonDNSUnmanaged       = "DNSUnmanaged"
)

// updateExposurePublication records publication independently of connector probe
// results. Both writers use status updates with optimistic concurrency.
func (r *CloudflareExposureReconciler) updateExposurePublication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, ready bool, reason, message string, mutate func(*cfztv1alpha1.CloudflareExposure)) error {
	return r.updateExposureStatus(ctx, exposure, false, func(latest *cfztv1alpha1.CloudflareExposure) {
		beforeRoute := latest.Status.Cloudflare.PublicHostnameRouteHash
		mutate(latest)
		now := r.promotionTime(latest)
		if profiledExposure(latest) && (reason == ReasonProfileInvalid || (reason == ReasonOriginInvalid && latest.Status.Cloudflare.PublicHostnameRouteHash == "")) {
			publication := meta.FindStatusCondition(latest.Status.Conditions, ConditionPublicationReady).DeepCopy()
			removeHealthStatus(latest)
			if publication != nil {
				meta.SetStatusCondition(&latest.Status.Conditions, *publication)
			}
			setPromotionConditions(latest, now)
			setReadinessConditions(&latest.Status.Conditions, latest.Generation, false, reason, message)
			setExposureCondition(latest, ConditionPublicationReady, metav1.ConditionFalse, reason, message)
			if latest.Spec.Failover != nil {
				setExposureCondition(latest, ConditionTunnelReady, metav1.ConditionFalse, reason, message)
				setExposureCondition(latest, ConditionFailoverEligible, metav1.ConditionFalse, reason, message)
			}
			return
		}
		if !hasPublicationHealthChecks(latest) || !latest.DeletionTimestamp.IsZero() {
			setPromotionConditions(latest, now)
			removeHealthStatus(latest)
			setReadinessConditions(&latest.Status.Conditions, latest.Generation, ready, reason, message)
			setUnprobedFailoverEligibility(latest, now)
			return
		}
		status := metav1.ConditionFalse
		if ready {
			status = metav1.ConditionTrue
		}
		setExposureCondition(latest, ConditionPublicationReady, status, reason, message)
		retainedRoute, _ := ctx.Value(preservePathHealthKey{}).(string)
		waitingForChangedRoute := reason == ReasonTunnelNotReady && (retainedRoute == "" || retainedRoute != latest.Status.Cloudflare.PublicHostnameRouteHash)
		if len(latest.Spec.Routes) != 0 && (waitingForChangedRoute || reason == ReasonHostnameConflict) {
			latest.Status.RouteHealth = nil
		}
		// A previous accepted hash may remain in status during an ingress
		// transition. Invalidate observations explicitly on that path.
		if observed := latest.Status.HealthCheck; observed != nil && observed.RouteHash != "" &&
			(reason == ReasonOriginInvalid || waitingForChangedRoute ||
				(observed.RouteHash != latest.Status.Cloudflare.PublicHostnameRouteHash && beforeRoute != latest.Status.Cloudflare.PublicHostnameRouteHash)) {
			latest.Status.HealthCheck = nil
		}
		dnsManaged := latest.Status.Cloudflare.DnsRecordId != ""
		setHealthDNSCondition(latest, dnsManaged, ready && reason == ReasonReconciled)
		discardStaleHealthObservation(latest, now)
		setHealthReadiness(latest, now)
	})
}

func invalidatesPromotionEvidence(reason string) bool {
	switch reason {
	case ReasonHostnameConflict, ReasonOriginInvalid, ReasonProfileInvalid, ReasonTunnelNotReady, ReasonCredentialsMissing, ReasonFailoverGroupConflict, ReasonLeaseConflict:
		return true
	default:
		return false
	}
}

func setHealthDNSCondition(exposure *cfztv1alpha1.CloudflareExposure, managed, managementKnown bool) {
	publication := meta.FindStatusCondition(exposure.Status.Conditions, ConditionPublicationReady)
	switch {
	case publication != nil && publication.ObservedGeneration == exposure.Generation && publication.Reason == ReasonAccessPending:
		setExposureCondition(exposure, ConditionDNSReady, metav1.ConditionFalse, ReasonAccessPending, publication.Message)
	case publication != nil && publication.ObservedGeneration == exposure.Generation && publication.Reason == ReasonDNSWriteFailed:
		setExposureCondition(exposure, ConditionDNSReady, metav1.ConditionFalse, ReasonDNSWriteFailed, "Managed DNS reconciliation failed")
	case managementKnown && !managed:
		setExposureCondition(exposure, ConditionDNSReady, metav1.ConditionUnknown, reasonDNSUnmanaged, "This tunnel does not manage the public DNS record")
	case managed && publication != nil && publication.ObservedGeneration == exposure.Generation &&
		publication.Status == metav1.ConditionTrue && publication.Reason == ReasonReconciled &&
		exposure.Status.Cloudflare.DnsRecordId != "" && (exposure.Spec.Failover == nil || exposure.Status.Failover.Role == rolePrimary):
		setExposureCondition(exposure, ConditionDNSReady, metav1.ConditionTrue, "ManagedRecordConfirmed", "Publication confirmed the managed DNS record for this site")
	default:
		setExposureCondition(exposure, ConditionDNSReady, metav1.ConditionUnknown, "DNSUnconfirmed", "A managed DNS record for this site has not been confirmed")
	}
}

func setHealthReadiness(exposure *cfztv1alpha1.CloudflareExposure, now time.Time) {
	publication := meta.FindStatusCondition(exposure.Status.Conditions, ConditionPublicationReady)
	if publication == nil || publication.ObservedGeneration != exposure.Generation {
		setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionUnknown, reasonPublicationPending, "Waiting for current publication status")
		publication = meta.FindStatusCondition(exposure.Status.Conditions, ConditionPublicationReady)
	}
	originHealth := generationConditionStatus(exposure, ConditionOriginHealthy)
	bound := healthObservationFresh(exposure, now) && exposure.Status.HealthCheck.RouteHash != "" &&
		exposure.Status.HealthCheck.RouteHash == exposure.Status.Cloudflare.PublicHostnameRouteHash
	if !bound {
		originHealth = metav1.ConditionUnknown
	}
	eligibleOriginHealth := originHealth
	if len(exposure.Spec.Routes) != 0 {
		originHealth = routedOriginHealth(exposure, now, false)
		eligibleOriginHealth = routedOriginHealth(exposure, now, true)
		switch originHealth {
		case metav1.ConditionTrue:
			setExposureCondition(exposure, ConditionOriginHealthy, originHealth, "RoutesHealthy", "Connector probes confirm all monitored routes are healthy")
		case metav1.ConditionFalse:
			setExposureCondition(exposure, ConditionOriginHealthy, originHealth, "RouteUnhealthy", "Connector probes report an unhealthy route")
		default:
			setExposureCondition(exposure, ConditionOriginHealthy, originHealth, "RouteHealthUnknown", "Waiting for current connector probes for all monitored routes")
		}
	}
	tunnelReady := generationConditionStatus(exposure, ConditionTunnelReady)
	localStatus := localHealthStatus(tunnelReady, originHealth)
	setHealthServing(exposure, publication, localStatus, now)
	setPromotionConditions(exposure, now)
	setHealthPromotionReadiness(exposure, now)
	setFailoverEligibility(exposure, publication, localHealthStatus(tunnelReady, eligibleOriginHealth), now)

	switch {
	case publication.Status != metav1.ConditionTrue:
		setReadinessConditions(&exposure.Status.Conditions, exposure.Generation, false, publication.Reason, publication.Message)
	case localStatus == metav1.ConditionTrue:
		setReadinessConditions(&exposure.Status.Conditions, exposure.Generation, true, publication.Reason, publication.Message)
	case tunnelReady != metav1.ConditionTrue:
		setReadinessConditions(&exposure.Status.Conditions, exposure.Generation, false, ReasonTunnelNotReady, "Waiting for current tunnel readiness")
	case originHealth == metav1.ConditionFalse:
		setReadinessConditions(&exposure.Status.Conditions, exposure.Generation, false, "OriginUnhealthy", "Connector probes report an unhealthy origin")
	default:
		setReadinessConditions(&exposure.Status.Conditions, exposure.Generation, false, "OriginHealthUnknown", "Waiting for conclusive origin health on the published route")
	}
}

func discardStaleHealthObservation(exposure *cfztv1alpha1.CloudflareExposure, now time.Time) {
	if len(exposure.Spec.Routes) != 0 {
		return
	}
	observed := exposure.Status.HealthCheck
	if observed != nil && observed.ObservedGeneration == exposure.Generation &&
		(observed.LastProbeTime == nil || healthObservationFresh(exposure, now)) {
		return
	}
	exposure.Status.HealthCheck = nil
	setUnknownOriginConditions(exposure, "ProbeEvidenceUnavailable")
	setExposureCondition(exposure, ConditionTunnelReady, metav1.ConditionUnknown, "TunnelEvidenceUnavailable", "Waiting for current tunnel readiness evidence")
}

func localHealthStatus(tunnel, origin metav1.ConditionStatus) metav1.ConditionStatus {
	switch {
	case tunnel == metav1.ConditionFalse || origin == metav1.ConditionFalse:
		return metav1.ConditionFalse
	case tunnel == metav1.ConditionTrue && origin == metav1.ConditionTrue:
		return metav1.ConditionTrue
	default:
		return metav1.ConditionUnknown
	}
}

func setHealthServing(exposure *cfztv1alpha1.CloudflareExposure, publication *metav1.Condition, localStatus metav1.ConditionStatus, now time.Time) {
	if publication.Reason == ReasonAccessPending {
		setExposureCondition(exposure, ConditionServing, metav1.ConditionFalse, ReasonAccessPending, publication.Message)
		return
	}
	role := exposure.Status.Failover
	if exposure.Spec.Failover != nil {
		switch {
		case publication.Reason == ReasonStandby && role.Role == roleStandby && liveRoleLease(role, now) && role.LeaseOwner != role.SiteID:
			setExposureCondition(exposure, ConditionServing, metav1.ConditionFalse, ReasonStandby, "The confirmed failover lease assigns routing to another site")
			return
		case role.Role != rolePrimary || !liveRoleLease(role, now) || role.LeaseOwner != role.SiteID:
			setExposureCondition(exposure, ConditionServing, metav1.ConditionUnknown, "RoutingAssignmentUnconfirmed", "A live primary lease for this site is unconfirmed")
			return
		}
	}
	if publication.Status != metav1.ConditionTrue || generationConditionStatus(exposure, ConditionDNSReady) != metav1.ConditionTrue {
		setExposureCondition(exposure, ConditionServing, metav1.ConditionUnknown, "RoutingAssignmentUnconfirmed", "Publication has not confirmed the managed routing assignment for this site")
		return
	}
	switch localStatus {
	case metav1.ConditionTrue:
		setExposureCondition(exposure, ConditionServing, localStatus, "LocalServingEvidence", "Managed routing and connector-side origin checks are ready for this site")
	case metav1.ConditionFalse:
		setExposureCondition(exposure, ConditionServing, localStatus, "LocalServingCheckFailed", "Local readiness checks failed for the assigned site")
	default:
		setExposureCondition(exposure, ConditionServing, localStatus, "LocalServingEvidenceUnknown", "Waiting for current connector-side readiness at the assigned site")
	}
}

func setUnprobedFailoverEligibility(exposure *cfztv1alpha1.CloudflareExposure, now time.Time) {
	if exposure.Spec.Failover == nil || !exposure.DeletionTimestamp.IsZero() {
		meta.RemoveStatusCondition(&exposure.Status.Conditions, ConditionFailoverEligible)
		return
	}
	publication := meta.FindStatusCondition(exposure.Status.Conditions, ConditionReady)
	setFailoverEligibility(exposure, publication, generationConditionStatus(exposure, ConditionTunnelReady), now)
}

func setFailoverEligibility(exposure *cfztv1alpha1.CloudflareExposure, publication *metav1.Condition, localStatus metav1.ConditionStatus, now time.Time) {
	if healthAware(exposure) && setGeographicFailoverExclusion(exposure, now) {
		return
	}
	role := exposure.Status.Failover
	configuration := generationConditionStatus(exposure, ConditionConfigurationMatch)
	gates := generationConditionStatus(exposure, ConditionReadinessGatesReady)
	publicationReason := ""
	if publication != nil && publication.ObservedGeneration == exposure.Generation {
		publicationReason = publication.Reason
	}
	switch {
	case exposure.Spec.Failover == nil:
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, "FailoverDisabled", "Failover is disabled")
	case configuration == metav1.ConditionFalse:
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, ReasonConfigurationMismatch, configurationMessage(ReasonConfigurationMismatch))
	case role.Role == rolePrimary && role.LeaseOwner == role.SiteID && liveRoleLease(role, now):
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, "AlreadyPrimary", "This site already holds the primary lease")
	case publicationReason == ReasonFailoverRequiresManagedDNS || publicationReason == ReasonFailoverRequiresDistinctSiteID || publicationReason == ReasonFailoverGroupConflict:
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, publicationReason, "The failover configuration is invalid")
	case gates != metav1.ConditionTrue:
		reason := ReasonReadinessGatesUnknown
		if gates == metav1.ConditionFalse {
			reason = ReasonReadinessGatesNotReady
		}
		setExposureCondition(exposure, ConditionFailoverEligible, gates, reason, readinessGateMessage(reason))
	case configuration != metav1.ConditionTrue:
		reason := ReasonConfigurationUnknown
		if condition := meta.FindStatusCondition(exposure.Status.Conditions, ConditionConfigurationMatch); condition != nil && condition.ObservedGeneration == exposure.Generation {
			reason = condition.Reason
		}
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionUnknown, reason, configurationMessage(reason))
	case role.Role != roleStandby || role.SiteID == "" ||
		(publicationReason != ReasonAwaitingPromotion && (publicationReason != ReasonStandby || !liveRoleLease(role, now) || role.LeaseOwner == role.SiteID)):
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionUnknown, "StandbyUnconfirmed", "A current standby role is unconfirmed")
	default:
		setLocalFailoverEligibility(exposure, localStatus)
	}
}

func setLocalFailoverEligibility(exposure *cfztv1alpha1.CloudflareExposure, localStatus metav1.ConditionStatus) {
	if healthAware(exposure) {
		if health := meta.FindStatusCondition(exposure.Status.Conditions, ConditionHealthPromotionReady); health != nil &&
			health.ObservedGeneration == exposure.Generation && health.Status != metav1.ConditionTrue {
			setExposureCondition(exposure, ConditionFailoverEligible, health.Status, health.Reason, health.Message)
			return
		}
		if generationConditionStatus(exposure, ConditionHealthPromotionReady) != metav1.ConditionTrue {
			setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionUnknown, reasonHealthEvidenceUnknown,
				"Current geographic health evidence is unavailable")
			return
		}
	}
	switch localStatus {
	case metav1.ConditionTrue:
		setExposureCondition(exposure, ConditionFailoverEligible, localStatus, "LocalFailoverEvidence", "The standby has an accepted route, matching configuration and passing readiness checks")
	case metav1.ConditionFalse:
		setExposureCondition(exposure, ConditionFailoverEligible, localStatus, "LocalFailoverCheckFailed", "Local readiness checks failed for the standby")
	default:
		setExposureCondition(exposure, ConditionFailoverEligible, localStatus, "LocalFailoverEvidenceUnknown", "Waiting for current local readiness evidence for the standby")
	}
}

func liveRoleLease(role cfztv1alpha1.ExposureFailoverStatus, now time.Time) bool {
	return role.SiteID != "" && role.LeaseOwner != "" && role.LeaseExpiresAt != nil && role.LeaseExpiresAt.After(now)
}
