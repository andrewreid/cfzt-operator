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
	return r.updateExposureStatus(ctx, exposure, func(latest *cfztv1alpha1.CloudflareExposure) {
		beforeRoute := latest.Status.Cloudflare.PublicHostnameRouteHash
		mutate(latest)
		if latest.Spec.HealthCheck == nil || !latest.DeletionTimestamp.IsZero() {
			removeHealthStatus(latest)
			setReadinessConditions(&latest.Status.Conditions, latest.Generation, ready, reason, message)
			return
		}
		status := metav1.ConditionFalse
		if ready {
			status = metav1.ConditionTrue
		}
		setExposureCondition(latest, ConditionPublicationReady, status, reason, message)
		// A previous accepted hash may remain in status during an ingress
		// transition. Invalidate observations explicitly on that path.
		if observed := latest.Status.HealthCheck; observed != nil && observed.RouteHash != "" &&
			(reason == ReasonOriginInvalid || reason == ReasonTunnelNotReady ||
				(observed.RouteHash != latest.Status.Cloudflare.PublicHostnameRouteHash && beforeRoute != latest.Status.Cloudflare.PublicHostnameRouteHash)) {
			latest.Status.HealthCheck = nil
		}
		dnsManaged := latest.Status.Cloudflare.DnsRecordId != ""
		setHealthDNSCondition(latest, dnsManaged, ready && reason == ReasonReconciled)
		now := time.Now()
		discardStaleHealthObservation(latest, now)
		setHealthReadiness(latest, now)
	})
}

func setHealthDNSCondition(exposure *cfztv1alpha1.CloudflareExposure, managed, managementKnown bool) {
	publication := meta.FindStatusCondition(exposure.Status.Conditions, ConditionPublicationReady)
	switch {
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
	tunnelReady := generationConditionStatus(exposure, ConditionTunnelReady)
	localStatus := localHealthStatus(tunnelReady, originHealth)
	setHealthServing(exposure, publication, localStatus, now)
	setFailoverEligibility(exposure, publication, localStatus, now)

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

func setFailoverEligibility(exposure *cfztv1alpha1.CloudflareExposure, publication *metav1.Condition, localStatus metav1.ConditionStatus, now time.Time) {
	role := exposure.Status.Failover
	switch {
	case exposure.Spec.Failover == nil:
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, "FailoverDisabled", "Failover is disabled")
	case role.Role == rolePrimary && role.LeaseOwner == role.SiteID && liveRoleLease(role, now):
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, "AlreadyPrimary", "This site already holds the primary lease")
	case publication.Reason == ReasonFailoverRequiresManagedDNS || publication.Reason == ReasonFailoverRequiresDistinctSiteID || publication.Reason == ReasonFailoverGroupConflict:
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, publication.Reason, "The failover configuration is invalid")
	case role.Role != roleStandby || role.SiteID == "" ||
		(publication.Reason != ReasonAwaitingPromotion && (publication.Reason != ReasonStandby || !liveRoleLease(role, now) || role.LeaseOwner == role.SiteID)):
		setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionUnknown, "StandbyUnconfirmed", "A current standby role is unconfirmed")
	case localStatus == metav1.ConditionTrue:
		setExposureCondition(exposure, ConditionFailoverEligible, localStatus, "LocalFailoverEvidence", "The standby has a ready tunnel and a healthy origin on its accepted route")
	case localStatus == metav1.ConditionFalse:
		setExposureCondition(exposure, ConditionFailoverEligible, localStatus, "LocalFailoverCheckFailed", "Local readiness checks failed for the standby")
	default:
		setExposureCondition(exposure, ConditionFailoverEligible, localStatus, "LocalFailoverEvidenceUnknown", "Waiting for current local readiness evidence for the standby")
	}
}

func liveRoleLease(role cfztv1alpha1.ExposureFailoverStatus, now time.Time) bool {
	return role.SiteID != "" && role.LeaseOwner != "" && role.LeaseExpiresAt != nil && role.LeaseExpiresAt.After(now)
}
