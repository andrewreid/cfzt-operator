package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/ownership"
)

const (
	annotationForcePromote = "cfzt.reid.ee/force-promote"
	roleUnknown            = "Unknown"
	roleStandby            = "Standby"
	rolePrimary            = "Primary"

	immediateRequeueDelay = 5 * time.Millisecond
)

func exposureScope(exposure *cfztv1alpha1.CloudflareExposure, tunnelID string) cloudflare.Scope {
	scope := cloudflare.Scope{
		Kind:     "Exposure",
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

func (r *CloudflareExposureReconciler) reconcileFailoverRole(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) (*cloudflare.FailoverState, ctrl.Result, error) {
	if r.SiteID == "" {
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second},
			r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, roleUnknown, nil), false, ReasonFailoverRequiresDistinctSiteID,
				"spec.failover requires a distinct --site-id")
	}
	if !tunnel.Spec.Dns.Manage {
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second},
			r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, roleUnknown, nil), false, ReasonFailoverRequiresManagedDNS,
				"spec.failover requires the referenced CloudflareTunnel to set dns.manage: true")
	}
	if tunnel.Status.TunnelId == "" {
		result, err := r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonTunnelNotReady, "referenced CloudflareTunnel has no tunnel ID")
		return nil, result, err
	}

	policy := exposure.Spec.Failover.PromotionPolicy
	if policy == "" {
		policy = cfztv1alpha1.PromotionAutomatic
	}
	leaseSeconds := exposure.Spec.Failover.LeaseSeconds
	if leaseSeconds == 0 {
		leaseSeconds = 60
	}
	forceToken := exposure.Annotations[annotationForcePromote]
	// Tokens recorded by the TXT-based controller predate coordinator history.
	if forceToken == exposure.Status.Failover.LastForcePromoteToken {
		forceToken = ""
	}
	state, err := cfClient.Failover().Decide(ctx, cloudflare.FailoverInput{
		SiteID:       r.SiteID,
		Policy:       string(policy),
		LeaseSeconds: leaseSeconds,
		ForceToken:   forceToken,
	})
	if err != nil {
		if errors.Is(err, cloudflare.ErrConflict) {
			r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventLeaseConflict, "Coordinator rejected the failover group or hostname binding for %s", exposure.Spec.Hostname)
			return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, roleUnknown, nil), false, ReasonLeaseConflict, "coordinator rejected the failover group or hostname binding")
		}
		statusErr := r.setFailoverStatusAndReady(ctx, exposure, r.failoverStatus(exposure, roleUnknown, nil), false, ReasonFailoverUnavailable, "unable to confirm failover role with the coordinator")
		return nil, ctrl.Result{}, errors.Join(fmt.Errorf("decide failover role: %w", err), statusErr)
	}
	if state == nil {
		return nil, ctrl.Result{}, errors.New("coordinator returned no failover decision")
	}
	requeue := ctrl.Result{RequeueAfter: failoverRequeueAfter(state, leaseSeconds)}
	switch state.Action {
	case cloudflare.FailoverWait, cloudflare.FailoverAwaitingPromotion:
		return nil, requeue, r.reportStandby(ctx, exposure, state)
	case cloudflare.FailoverAcquire, cloudflare.FailoverRenew, cloudflare.FailoverHold:
		if state.Owner != r.SiteID || state.TunnelID != tunnel.Status.TunnelId || state.Generation <= 0 {
			return nil, ctrl.Result{}, errors.New("coordinator returned an invalid primary binding")
		}
		status := r.failoverStatus(exposure, rolePrimary, state)
		if state.Action == cloudflare.FailoverAcquire {
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventLeaseAcquired, "Acquired failover lease for %s", exposure.Spec.Hostname)
			if forceToken != "" && forceToken != status.LastForcePromoteToken {
				status.LastForcePromoteToken = forceToken
				r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventForcePromoted, "Force-promoted to Primary for %s", exposure.Spec.Hostname)
			}
		}
		if exposure.Status.Failover.Role != rolePrimary {
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventPromotedToPrimary, "Promoted to Primary for %s", exposure.Spec.Hostname)
			failoverPromotionTotal.WithLabelValues(exposure.Namespace, exposure.Name, exposure.Spec.Failover.Group, r.SiteID).Inc()
		}
		if state.Action == cloudflare.FailoverRenew {
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventLeaseRenewed, "Renewed failover lease for %s", exposure.Spec.Hostname)
			failoverLeaseRenewTotal.WithLabelValues(exposure.Namespace, exposure.Name, exposure.Spec.Failover.Group, r.SiteID).Inc()
		}
		if err := r.setFailoverStatus(ctx, exposure, status); err != nil {
			return nil, ctrl.Result{}, err
		}
		return state, requeue, nil
	default:
		return nil, ctrl.Result{}, fmt.Errorf("coordinator returned unexpected failover action %q", state.Action)
	}
}

func failoverRequeueAfter(state *cloudflare.FailoverState, leaseSeconds int32) time.Duration {
	// The coordinator schedules relative to its own clock. Poll conservatively
	// if a response omits its scheduling hint.
	if state.RetryAfterSeconds <= 0 {
		return min(5*time.Second, time.Duration(leaseSeconds)*time.Second/2)
	}
	return time.Duration(min(state.RetryAfterSeconds, 600)) * time.Second
}

func (r *CloudflareExposureReconciler) reportStandby(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, state *cloudflare.FailoverState) error {
	if exposure.Status.Failover.Role == rolePrimary {
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventDemotedToStandby, "Demoted to Standby for %s", exposure.Spec.Hostname)
	}
	status := r.failoverStatus(exposure, roleStandby, state)
	if state.Action == cloudflare.FailoverAwaitingPromotion {
		message := fmt.Sprintf("no live primary lease, awaiting force-promote (%s)", annotationForcePromote)
		r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventAwaitingManualPromotion, "No live primary lease for %s. Set annotation %s to promote this site", exposure.Spec.Hostname, annotationForcePromote)
		return r.setFailoverStatusAndReady(ctx, exposure, status, false, ReasonAwaitingPromotion, message)
	}
	return r.setFailoverStatusAndReady(ctx, exposure, status, true, ReasonStandby, fmt.Sprintf("standby awaiting failover, lease owner %s", state.Owner))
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
		now := metav1.Now()
		status.LastRoleTransitionAt = &now
	}
	if state != nil {
		status.LeaseOwner = state.Owner
		status.LeaseExpiresAt = failoverTimestamp(state.ExpiresAt)
		status.ObservedPrimaryTunnelID = state.TunnelID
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

func (r *CloudflareExposureReconciler) setFailoverStatus(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureFailoverStatus) error {
	latest := &cfztv1alpha1.CloudflareExposure{}
	key := types.NamespacedName{Namespace: exposure.Namespace, Name: exposure.Name}
	if err := r.Get(ctx, key, latest); err != nil {
		return err
	}
	r.recordFailoverStatus(exposure, status, false)
	if equality.Semantic.DeepEqual(latest.Status.Failover, status) {
		return nil
	}
	latest.Status.Failover = status
	return r.Status().Update(ctx, latest)
}

func (r *CloudflareExposureReconciler) setFailoverStatusAndReady(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureFailoverStatus, ready bool, reason, message string) error {
	latest := &cfztv1alpha1.CloudflareExposure{}
	key := types.NamespacedName{Namespace: exposure.Namespace, Name: exposure.Name}
	if err := r.Get(ctx, key, latest); err != nil {
		return err
	}
	r.recordFailoverStatus(exposure, status, reason == ReasonAwaitingPromotion)
	return r.setReady(ctx, latest, &latest.Status.Conditions, latest.Generation, ready, reason, message, func() {
		latest.Status.Failover = status
	})
}
