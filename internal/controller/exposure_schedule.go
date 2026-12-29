package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

const (
	publicationRefreshInterval = 15 * time.Minute
	// A planned switchover can have a deadline as short as 30 seconds.
	geographicStandbyInterval = 24 * time.Second
	healthEvidenceLeadTime    = time.Second
	healthProbeOffset         = 250 * time.Millisecond
)

type coordinatorBinding struct {
	tunnelUID   types.UID
	tunnelID    string
	generation  int64
	credentials CredentialsRef
	clientID    string
}

func currentCoordinatorBinding(tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) coordinatorBinding {
	clientID := cloudflare.CoordinatorClientIdentity(cfClient)
	if clientID == "" {
		// The SDK and injected clients do not use coordinator credentials.
		clientID = fmt.Sprintf("%T", cfClient)
	}
	return coordinatorBinding{
		tunnelUID: tunnel.UID, tunnelID: tunnel.Status.TunnelId, generation: tunnel.Generation,
		credentials: credentialsRefFromTunnel(tunnel), clientID: clientID,
	}
}

// The controller reconciles one item at a time. This state schedules work for
// a Kubernetes object and never carries a lease or publication grant forward.
type exposureSchedule struct {
	uid         types.UID
	generation  int64
	binding     coordinatorBinding
	identity    identityLookupResults
	decision    decisionSchedule
	publication publicationSchedule
}

type exposureScheduleKey struct{}

type exposureWork struct {
	schedule *exposureSchedule
	now      func() time.Time
	intent   string
	refresh  time.Duration
}

type publicationSchedule struct {
	intent        string
	status        cfztv1alpha1.ExposureCloudflareStatus
	generation    int64
	acquired      int64
	accessClaimed bool
	refreshAt     time.Time
}

type decisionSchedule struct {
	input            cloudflare.FailoverInput
	expectedStatus   cfztv1alpha1.ExposureFailoverStatus
	annotationDigest [sha256.Size]byte
	configuration    string
	intent           string
	retryAt          time.Time
	needsPublication bool
}

func (r *CloudflareExposureReconciler) exposureReconcileWork(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) context.Context {
	key := types.NamespacedName{Namespace: exposure.Namespace, Name: exposure.Name}
	if r.schedules == nil {
		r.schedules = make(map[types.NamespacedName]*exposureSchedule)
	}
	binding := currentCoordinatorBinding(tunnel, cfClient)
	schedule := r.schedules[key]
	if schedule == nil || schedule.uid != exposure.UID || schedule.generation != exposure.Generation || schedule.binding != binding {
		schedule = &exposureSchedule{uid: exposure.UID, generation: exposure.Generation, binding: binding}
		r.schedules[key] = schedule
	}
	work := &exposureWork{schedule: schedule, now: r.promotionTime}
	ctx = context.WithValue(ctx, exposureScheduleKey{}, work)
	return withIdentityLookups(ctx, &schedule.identity, work.now, r.SiteID)
}

func scheduledExposureWork(ctx context.Context) *exposureWork {
	work, _ := ctx.Value(exposureScheduleKey{}).(*exposureWork)
	return work
}

func (w *exposureWork) setIntent(exposure *cfztv1alpha1.CloudflareExposure, desired []desiredAccessApplication, pathAccess *routedAccessPlan) {
	w.refresh = publicationRefreshInterval
	if slices.ContainsFunc(desired, func(app desiredAccessApplication) bool { return app.input.Public || len(app.bypassPolicyUUIDs) > 0 }) {
		// Public and conditional Bypass paths omit connector JWT validation.
		// Recheck their application classification and policy safety promptly.
		w.refresh = 30 * time.Second
	}
	inputs := make([]cloudflare.AccessApplicationInput, 0, len(desired))
	for _, app := range desired {
		inputs = append(inputs, app.input)
	}
	intent := struct {
		Route, PathAccess string
		AccessEnabled     bool
		Applications      []cloudflare.AccessApplicationInput
	}{
		Route:         exposure.Status.Cloudflare.PublicHostnameRouteHash,
		AccessEnabled: exposure.Spec.Access.Enabled, Applications: inputs,
	}
	if pathAccess != nil {
		intent.PathAccess = pathAccess.hash
	}
	encoded, _ := json.Marshal(intent)
	w.intent = string(encoded)
}

func publicationStatusCurrent(exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) bool {
	status := exposure.Status.Cloudflare
	conditionType := ConditionReady
	if hasPublicationHealthChecks(exposure) {
		conditionType = ConditionPublicationReady
	}
	ready := meta.FindStatusCondition(exposure.Status.Conditions, conditionType)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.ObservedGeneration != exposure.Generation ||
		ready.Reason != ReasonReconciled || status.PublicHostnameRouteHash == "" ||
		tunnel.Spec.Dns.Manage != (status.DnsRecordId != "") || !exposureAccessReady(exposure, status) ||
		(!exposure.Spec.Access.Enabled && len(status.AccessApplications) != 0) {
		return false
	}
	if !protectedPathExposure(exposure) {
		return true
	}
	route := tunnelRouteForExposure(tunnel, exposure)
	return route != nil && !route.AccessBlocked && route.RoutesAccessHash == status.RoutesAccessHash &&
		routedAccessApprovalMatches(exposure, tunnel, status.PublicHostnameRouteHash) &&
		pathApplicationAssignmentsMatch(route, exposure)
}

func (w *exposureWork) publicationCurrent(exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) bool {
	publication := &w.schedule.publication
	return w.intent != "" && publication.intent == w.intent && w.now().Before(publication.refreshAt) &&
		publicationStatusCurrent(exposure, tunnel) && equality.Semantic.DeepEqual(publication.status, exposure.Status.Cloudflare)
}

func (w *exposureWork) recordPublication(status cfztv1alpha1.ExposureCloudflareStatus, epoch *cloudflare.FailoverState) {
	publication := publicationSchedule{
		intent: w.intent, status: *status.DeepCopy(), refreshAt: w.now().Add(w.refresh),
	}
	if epoch != nil {
		publication.generation = epoch.Generation
		publication.acquired = routedLeaseAcquisition(epoch)
		publication.accessClaimed = epoch.AccessClaimed
	}
	w.schedule.publication = publication
}

func (w *exposureWork) refreshAfter() ctrl.Result {
	return ctrl.Result{RequeueAfter: max(immediateRequeueDelay, w.schedule.publication.refreshAt.Sub(w.now()))}
}

func currentFailoverPublication(w *exposureWork, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, state *cloudflare.FailoverState, promotion *promotionEvaluation) bool {
	if w == nil || !w.publicationCurrent(exposure, tunnel) || state.Action == cloudflare.FailoverAcquire ||
		state.CutoverPending || state.ConfigurationResult != cloudflare.ConfigurationMatch ||
		!state.DNSClaimed || (exposure.Spec.Access.Enabled && !state.AccessClaimed) {
		return false
	}
	publication := w.schedule.publication
	previous := exposure.Status.Promotion
	return exposure.Status.Failover.Role == rolePrimary &&
		exposure.Status.Failover.ObservedPrimaryTunnelID == state.TunnelID &&
		publication.generation == state.Generation && publication.acquired == routedLeaseAcquisition(state) &&
		publication.accessClaimed == state.AccessClaimed && previous != nil && previous.ConfigurationMatch == metav1.ConditionTrue &&
		previous.ObservedGeneration == exposure.Generation && previous.ConfigurationFingerprint == promotion.status.ConfigurationFingerprint
}

func (w *exposureWork) canDeferDecision(exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, input cloudflare.FailoverInput, now time.Time) bool {
	if w == nil || w.intent == "" {
		return false
	}
	last := w.schedule.decision
	if w.intent != last.intent || !now.Before(last.retryAt) || !matchingDecisionStatus(last.expectedStatus, exposure.Status.Failover) ||
		(last.needsPublication && !w.publicationCurrent(exposure, tunnel)) {
		return false
	}
	// An annotation update can explicitly request a fresh lease decision.
	if last.annotationDigest != failoverAnnotationDigest(exposure.Annotations) {
		return false
	}
	// A fresh sample can extend evidence without changing the decision. Shorter
	// evidence, including a cutoff or expired gate, must be submitted promptly.
	if input.HealthExpiresAtMillis < last.input.HealthExpiresAtMillis ||
		input.EvidenceExpiresAtMillis < last.input.EvidenceExpiresAtMillis {
		return false
	}
	input.HealthExpiresAtMillis = last.input.HealthExpiresAtMillis
	input.EvidenceExpiresAtMillis = last.input.EvidenceExpiresAtMillis
	return input == last.input
}

func matchingDecisionStatus(previous, current cfztv1alpha1.ExposureFailoverStatus) bool {
	current.LastRoleTransitionAt = previous.LastRoleTransitionAt
	current.LastForcePromoteToken = previous.LastForcePromoteToken
	return equality.Semantic.DeepEqual(previous, current)
}

func failoverAnnotationDigest(annotations map[string]string) [sha256.Size]byte {
	if len(annotations) == 0 {
		return [sha256.Size]byte{}
	}
	// JSON sorts string map keys and delimits values, including embedded newlines.
	encoded, _ := json.Marshal(annotations)
	return sha256.Sum256(encoded)
}

func (w *exposureWork) recordDecision(exposure *cfztv1alpha1.CloudflareExposure, state *cloudflare.FailoverState, input cloudflare.FailoverInput, role string, retryAt time.Time, needsPublication bool) {
	expected := cfztv1alpha1.ExposureFailoverStatus{
		Role: role, SiteID: input.SiteID, LeaseOwner: state.Owner, ObservedPrimaryTunnelID: state.TunnelID,
		HealthDecision: state.HealthDecision, LeaseExpiresAt: failoverTimestamp(state.ExpiresAt), CooldownUntil: failoverTimestamp(state.CooldownUntil),
	}
	if role == rolePrimary {
		expected.LeaseRenewedAt = failoverTimestamp(state.RenewedAt)
	}
	w.schedule.decision = decisionSchedule{
		expectedStatus: expected, configuration: state.ConfigurationResult, retryAt: retryAt,
		intent: w.intent, input: input, needsPublication: needsPublication,
		annotationDigest: failoverAnnotationDigest(exposure.Annotations),
	}
}

func decisionDeadline(state *cloudflare.FailoverState, input cloudflare.FailoverInput, promotion *promotionEvaluation, now time.Time) time.Time {
	delay := failoverRequeueAfter(state, input.LeaseSeconds)
	if input.Policy == string(cfztv1alpha1.PromotionHealthAware) {
		if state.CutoverPending {
			delay = min(delay, geographicPollInterval)
		}
		switch state.HealthDecision {
		case cloudflare.HealthDecisionWaiting, cloudflare.HealthDecisionConfigurationBlocked:
			delay = min(delay, geographicStandbyInterval)
		case cloudflare.HealthDecisionElecting, cloudflare.HealthDecisionCooldown:
			delay = min(delay, geographicPollInterval)
		case cloudflare.HealthDecisionServing:
			delay = alignHealthyRenewal(state, input, promotion, now, delay)
			if remaining := time.UnixMilli(input.HealthExpiresAtMillis).Sub(now); remaining > 0 {
				if remaining > healthEvidenceLeadTime {
					remaining -= healthEvidenceLeadTime
				}
				delay = min(delay, remaining)
			}
			if state.CutoverPending && input.EvidenceExpiresAtMillis > 0 {
				delay = min(delay, max(immediateRequeueDelay, time.UnixMilli(input.EvidenceExpiresAtMillis).Sub(now)))
			}
		}
	}
	if expires := time.Unix(state.ExpiresAt, 0); expires.After(now) {
		delay = min(delay, expires.Sub(now))
	}
	return now.Add(max(immediateRequeueDelay, delay))
}

// An early Hold can happen when publication evidence expires just before the
// regular renewal. Align that renewal with the next probe if both the lease
// and submitted evidence have enough time left. Otherwise each renewal can
// keep landing on an older sample and force another early Hold.
func alignHealthyRenewal(state *cloudflare.FailoverState, input cloudflare.FailoverInput, promotion *promotionEvaluation, now time.Time, delay time.Duration) time.Duration {
	if state.Action != cloudflare.FailoverHold || state.CutoverPending || promotion.geoProbeInterval <= 0 ||
		promotion.geoProbeTime.IsZero() {
		return delay
	}
	halfLease := time.Duration(input.LeaseSeconds) * time.Second / 2
	due := now.Add(delay)
	sampleAge := due.Sub(promotion.geoProbeTime) % promotion.geoProbeInterval
	healthLifetime := time.UnixMilli(input.HealthExpiresAtMillis).Sub(promotion.geoProbeTime)
	if healthLifetime < halfLease+healthEvidenceLeadTime+healthProbeOffset ||
		sampleAge+halfLease+healthEvidenceLeadTime < healthLifetime {
		return delay
	}
	nextSample := due.Add(promotion.geoProbeInterval - sampleAge + healthProbeOffset)
	maxDelay := min(halfLease/3, 10*time.Second)
	if nextSample.Sub(due) <= maxDelay && nextSample.Add(healthEvidenceLeadTime).Before(time.UnixMilli(input.HealthExpiresAtMillis)) &&
		nextSample.Add(halfLease/2).Before(time.Unix(state.ExpiresAt, 0)) {
		return nextSample.Sub(now)
	}
	return delay
}

type exposureRetryLimiter struct {
	workqueue.TypedRateLimiter[ctrl.Request]
}

func (limiter exposureRetryLimiter) When(req ctrl.Request) time.Duration {
	delay := limiter.TypedRateLimiter.When(req)
	// Add bounded jitter without exceeding the retry ceiling for short leases.
	return delay - time.Duration(rand.Int64N(max(1, int64(delay/5))))
}

func (r *CloudflareExposureReconciler) completeExposurePublication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureCloudflareStatus, requeue ctrl.Result) (ctrl.Result, error) {
	err := r.setExposureStatus(ctx, exposure, status, true, ReasonReconciled, "Exposure reconciled")
	return recordExposurePublication(ctx, status, nil, requeue, err)
}

func recordExposurePublication(ctx context.Context, status cfztv1alpha1.ExposureCloudflareStatus, state *cloudflare.FailoverState, requeue ctrl.Result, err error) (ctrl.Result, error) {
	if work := scheduledExposureWork(ctx); err == nil && work != nil && work.intent != "" {
		work.recordPublication(status, state)
		requeue = exposureRequeue(requeue, work.refreshAfter())
	}
	return requeue, err
}

func exposureHealthDecisionChanged(previous, current *cfztv1alpha1.CloudflareExposure) bool {
	if !healthAware(current) {
		return false
	}
	if !equality.Semantic.DeepEqual(previous.Status.HealthCheck, current.Status.HealthCheck) ||
		!equality.Semantic.DeepEqual(previous.Status.RouteHealth, current.Status.RouteHealth) {
		return true
	}
	for _, condition := range [...]string{ConditionTunnelReady, ConditionOriginHealthy, ConditionOriginTLSValid, ConditionHealthPromotionReady} {
		before := meta.FindStatusCondition(previous.Status.Conditions, condition)
		after := meta.FindStatusCondition(current.Status.Conditions, condition)
		if !equality.Semantic.DeepEqual(before, after) {
			return true
		}
	}
	return false
}
