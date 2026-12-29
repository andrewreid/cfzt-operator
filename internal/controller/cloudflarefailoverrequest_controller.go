package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const (
	switchoverPollInterval      = 5 * time.Second
	switchoverFinalPollWindow   = 10 * time.Second
	switchoverFinalPollInterval = time.Second
	reasonSourceNotServing      = "SourceNotServing"
	reasonSourceChanged         = "SourceChanged"
	reasonDeadlineExceeded      = "DeadlineExceeded"
	reasonSwitchoverDenied      = "SwitchoverForbidden"
)

// CloudflareFailoverRequestReconciler initiates and tracks planned switchovers.
type CloudflareFailoverRequestReconciler struct {
	Base
	APIReader  client.Reader
	GatewayAPI GatewayAPIAvailability
	SiteID     string
	clock      func() time.Time
}

// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflarefailoverrequests,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflarefailoverrequests/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflarefailoverrequests/finalizers,verbs=update

func (r *CloudflareFailoverRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var request cfztv1alpha1.CloudflareFailoverRequest
	if err := r.reader().Get(ctx, req.NamespacedName, &request); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if switchoverComplete(request.Status.Phase) {
		return ctrl.Result{}, r.removeSwitchoverFinalizer(ctx, &request)
	}
	if request.Status.SourceGeneration == 0 {
		return r.bindSwitchover(ctx, &request)
	}
	return r.reconcileBoundSwitchover(ctx, &request, false)
}

func (r *CloudflareFailoverRequestReconciler) bindSwitchover(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest) (ctrl.Result, error) {
	if !request.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.removeSwitchoverFinalizer(ctx, request)
	}
	deadline := metav1.NewTime(request.CreationTimestamp.Add(request.Spec.EffectiveTimeout()).UTC())
	if !r.now().Before(deadline.Time) {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestTimedOut, reasonDeadlineExceeded, nil)
	}
	if r.SiteID == "" || request.Spec.TargetSite == "" || request.Spec.TargetSite == r.SiteID ||
		request.Spec.Operation != cfztv1alpha1.FailoverOperationSwitchover {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestFailed, "InvalidSwitchover", nil)
	}
	exposure, err := r.sourceExposure(ctx, request)
	if err != nil {
		return ctrl.Result{}, err
	}
	if uid := request.Status.ExposureUID; uid != "" && (exposure == nil || string(exposure.UID) != uid) {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestCancelled, reasonSourceChanged, nil)
	}
	if exposure == nil {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestFailed, "SourceExposureNotFound", nil)
	}
	tunnel, err := r.sourceTunnel(ctx, exposure.Spec.TunnelRef.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	serving, err := r.sourceServing(ctx, exposure, tunnel)
	if err != nil {
		return r.retrySwitchoverInspection(ctx, request, exposure, deadline)
	}
	if !serving {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestFailed, reasonSourceNotServing, nil)
	}
	return r.bindSwitchoverLease(ctx, request, exposure, tunnel, deadline)
}

func (r *CloudflareFailoverRequestReconciler) bindSwitchoverLease(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest,
	exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, deadline metav1.Time) (ctrl.Result, error) {
	cfClient, err := r.CloudflareClient(ctx, credentialsRefFromTunnel(tunnel))
	if err != nil {
		return r.retrySwitchoverInspection(ctx, request, exposure, deadline)
	}
	scope := exposureScope(exposure, tunnel.Status.TunnelId)
	lease, err := cfClient.Failover().Inspect(cloudflare.WithScope(ctx, scope), cloudflare.FailoverInput{SiteID: r.SiteID})
	if errors.Is(err, cloudflare.ErrForbidden) {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestFailed, reasonSwitchoverDenied, nil)
	}
	if errors.Is(err, cloudflare.ErrConflict) {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestFailed, reasonSourceNotServing, nil)
	}
	if err != nil || lease == nil {
		return r.retrySwitchoverInspection(ctx, request, exposure, deadline)
	}
	if lease.Action != cloudflare.FailoverHold || !matchesFailoverLease(lease, r.SiteID, scope.TunnelID) ||
		!lease.DNSClaimed || !time.Unix(lease.ExpiresAt, 0).After(r.now()) {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestFailed, reasonSourceNotServing, nil)
	}
	if err := r.protectCoordinatorCleanup(ctx, request); err != nil {
		return ctrl.Result{}, err
	}
	status := request.Status
	status.SourceSite = r.SiteID
	status.ExposureUID = scope.UID
	status.Group = scope.Group
	status.Hostname = scope.Hostname
	status.SourceTunnelID = scope.TunnelID
	status.SourceTunnelName = tunnel.Name
	status.SourceGeneration = lease.Generation
	status.ConfigurationFingerprint = exposure.Status.Promotion.ConfigurationFingerprint
	// A crash after Start may leave this status unchanged. Persist the whole
	// binding separately so the next reconciliation can replay the same ID.
	if err := r.updateSwitchoverStatus(ctx, request, status, deadline, cfztv1alpha1.FailoverRequestPending, "SourceBound"); err != nil {
		return ctrl.Result{}, err
	}
	var latest cfztv1alpha1.CloudflareFailoverRequest
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(request), &latest); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if latest.UID != request.UID || switchoverComplete(latest.Status.Phase) {
		return ctrl.Result{}, nil
	}
	return r.reconcileBoundSwitchover(ctx, &latest, latest.ResourceVersion == request.ResourceVersion)
}

func (r *CloudflareFailoverRequestReconciler) retrySwitchoverInspection(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest,
	exposure *cfztv1alpha1.CloudflareExposure, deadline metav1.Time) (ctrl.Result, error) {
	if !r.now().Before(deadline.Time) {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestTimedOut, reasonDeadlineExceeded, nil)
	}
	status := request.Status
	// Remember the original Exposure even when the coordinator cannot supply
	// a lease generation yet. Its replacement requires a new request.
	status.ExposureUID = string(exposure.UID)
	return r.recordSwitchover(ctx, request, status, deadline, cfztv1alpha1.FailoverRequestPending, ReasonFailoverUnavailable)
}

func (r *CloudflareFailoverRequestReconciler) reconcileBoundSwitchover(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest,
	firstAttempt bool) (ctrl.Result, error) {
	status := &request.Status
	if status.Deadline.IsZero() {
		deadline := metav1.NewTime(request.CreationTimestamp.Add(request.Spec.EffectiveTimeout()).UTC())
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestUncertain, "SwitchoverBindingInvalid", nil)
	}
	tunnel, err := r.sourceTunnel(ctx, status.SourceTunnelName)
	if err != nil || tunnel == nil || r.SiteID != status.SourceSite {
		return r.switchoverUnavailable(ctx, request)
	}
	cfClient, err := r.CloudflareClient(ctx, credentialsRefFromTunnel(tunnel))
	if err != nil {
		return r.switchoverUnavailable(ctx, request)
	}
	action, err := r.switchoverAction(ctx, request, tunnel)
	if err != nil {
		return r.switchoverUnavailable(ctx, request)
	}
	if action == cloudflare.SwitchoverStart {
		if err := r.protectCoordinatorCleanup(ctx, request); err != nil {
			return ctrl.Result{}, err
		}
		// A Kubernetes read or finalizer update can consume the rest of the budget.
		if !r.now().Before(status.Deadline.Time) {
			action = cloudflare.SwitchoverPoll
		}
	}
	if firstAttempt && action == cloudflare.SwitchoverPoll && !r.now().Before(status.Deadline.Time) {
		return r.reportSwitchover(ctx, request, *status.Deadline, cfztv1alpha1.FailoverRequestTimedOut, reasonDeadlineExceeded, nil)
	}
	scope := cloudflare.Scope{
		Kind: "Exposure", UID: status.ExposureUID, Hostname: status.Hostname, Group: status.Group,
		TunnelID: status.SourceTunnelID, Generation: status.SourceGeneration, ConfigurationFingerprint: status.ConfigurationFingerprint,
	}
	result, err := cfClient.Failover().Switchover(cloudflare.WithScope(ctx, scope), cloudflare.SwitchoverInput{
		Action: action, RequestID: string(request.UID), TargetSite: request.Spec.TargetSite,
		DeadlineMillis: status.Deadline.UnixMilli(), SiteID: status.SourceSite,
	})
	if errors.Is(err, cloudflare.ErrForbidden) {
		return r.switchoverDenied(ctx, request, firstAttempt)
	}
	if action == cloudflare.SwitchoverPoll && status.Phase == cfztv1alpha1.FailoverRequestPending &&
		status.Reason != reasonSwitchoverDenied &&
		errors.Is(err, cloudflare.ErrNotFound) && r.now().Before(status.Deadline.Time) {
		return r.reportSwitchover(ctx, request, *status.Deadline, status.Phase, reasonSourceNotServing, nil)
	}
	if err != nil || result == nil {
		return r.switchoverUnavailable(ctx, request)
	}
	return r.reportSwitchover(ctx, request, *status.Deadline, result.Phase, result.Reason, result)
}

func (r *CloudflareFailoverRequestReconciler) switchoverAction(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest,
	tunnel *cfztv1alpha1.CloudflareTunnel) (string, error) {
	if !request.DeletionTimestamp.IsZero() {
		return cloudflare.SwitchoverCancel, nil
	}
	exposure, err := r.sourceExposure(ctx, request)
	if err != nil {
		return "", err
	}
	status := &request.Status
	if exposure == nil || string(exposure.UID) != status.ExposureUID ||
		!healthAware(exposure) || exposure.Spec.Hostname != status.Hostname ||
		exposure.Spec.Failover.Group != status.Group || exposure.Spec.TunnelRef.Name != status.SourceTunnelName {
		return cloudflare.SwitchoverCancel, nil
	}
	if status.TargetGeneration > 0 {
		return cloudflare.SwitchoverPoll, nil
	}
	if tunnel.Status.TunnelId != status.SourceTunnelID || !tunnel.Spec.Dns.Manage || !tunnel.DeletionTimestamp.IsZero() {
		return cloudflare.SwitchoverCancel, nil
	}
	if status.Phase != cfztv1alpha1.FailoverRequestPending || status.Reason == reasonSwitchoverDenied || !r.now().Before(status.Deadline.Time) {
		return cloudflare.SwitchoverPoll, nil
	}
	promotion := exposure.Status.Promotion
	if promotion != nil && promotion.ObservedGeneration == exposure.Generation && promotion.ConfigurationFingerprint != "" &&
		promotion.ConfigurationFingerprint != status.ConfigurationFingerprint {
		return cloudflare.SwitchoverCancel, nil
	}
	serving, err := r.sourceServing(ctx, exposure, tunnel)
	if err != nil {
		return "", err
	}
	if serving {
		return cloudflare.SwitchoverStart, nil
	}
	// An earlier Start may have reached the coordinator and moved the lease.
	// Poll its receipt before interpreting the source's current role.
	return cloudflare.SwitchoverPoll, nil
}

func (r *CloudflareFailoverRequestReconciler) sourceServing(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) (bool, error) {
	if tunnel == nil || !tunnel.DeletionTimestamp.IsZero() || !tunnel.Spec.Dns.Manage || tunnel.Status.TunnelId == "" ||
		!healthAware(exposure) || (!profiledExposure(exposure) && !hasExposureHealthCheck(exposure)) ||
		exposure.Spec.Hostname == "" || strings.Contains(exposure.Spec.Hostname, "*") {
		return false, nil
	}
	status := exposure.Status.Failover
	promotion := exposure.Status.Promotion
	serving := status.Role == rolePrimary && status.SiteID == r.SiteID && status.LeaseOwner == r.SiteID &&
		status.ObservedPrimaryTunnelID == tunnel.Status.TunnelId && status.HealthDecision == cloudflare.HealthDecisionServing &&
		promotion != nil && promotion.ObservedGeneration == exposure.Generation && promotion.ConfigurationFingerprint != "" &&
		generationConditionStatus(exposure, ConditionConfigurationMatch) == metav1.ConditionTrue &&
		generationConditionStatus(exposure, ConditionPublicationReady) == metav1.ConditionTrue
	routed := len(exposure.Spec.Routes) != 0
	if !serving || (!boundExposureSource(exposure) && !routed) {
		return serving, nil
	}
	ctx, cancel := context.WithTimeout(ctx, switchoverPollInterval)
	defer cancel()
	route := exposure.Status.Cloudflare.PublicHostnameRouteHash
	effective, err := resolveExpectedPromotionRoute(ctx, r.reader(), r.GatewayAPI, exposure, tunnel, route)
	if errors.Is(err, origin.ErrInvalidOrigin) || errors.Is(err, errPromotionInputsChanged) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if profiledExposure(exposure) || routed {
		state, _ := geographicHealth(effective, route, r.now())
		return state == cloudflare.FailoverHealthHealthy, nil
	}
	return true, nil
}

func (r *CloudflareFailoverRequestReconciler) sourceExposure(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest) (*cfztv1alpha1.CloudflareExposure, error) {
	var exposure cfztv1alpha1.CloudflareExposure
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.ExposureRef.Name}, &exposure)
	if apierrors.IsNotFound(err) || !exposure.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return &exposure, err
}

func (r *CloudflareFailoverRequestReconciler) sourceTunnel(ctx context.Context, name string) (*cfztv1alpha1.CloudflareTunnel, error) {
	var tunnel cfztv1alpha1.CloudflareTunnel
	err := r.reader().Get(ctx, client.ObjectKey{Name: name}, &tunnel)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return &tunnel, err
}

func (r *CloudflareFailoverRequestReconciler) switchoverUnavailable(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest) (ctrl.Result, error) {
	deadline := *request.Status.Deadline
	if request.Status.Reason == reasonSwitchoverDenied {
		return r.switchoverDenied(ctx, request, false)
	}
	if !r.now().Before(deadline.Time) {
		return r.reportSwitchover(ctx, request, deadline, cfztv1alpha1.FailoverRequestUncertain, "SwitchoverOutcomeUnknown", nil)
	}
	return r.reportSwitchover(ctx, request, deadline, request.Status.Phase, ReasonFailoverUnavailable, nil)
}

func (r *CloudflareFailoverRequestReconciler) switchoverDenied(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest,
	firstAttempt bool) (ctrl.Result, error) {
	deadline := *request.Status.Deadline
	phase := request.Status.Phase
	if firstAttempt {
		phase = cfztv1alpha1.FailoverRequestFailed
	} else if !r.now().Before(deadline.Time) {
		phase = cfztv1alpha1.FailoverRequestUncertain
	}
	// A denied replay can follow a lost response to an authorized Start.
	// Continue polling or cancelling, while preventing another Start.
	return r.reportSwitchover(ctx, request, deadline, phase, reasonSwitchoverDenied, nil)
}

func (r *CloudflareFailoverRequestReconciler) reportSwitchover(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest,
	deadline metav1.Time, phase, reason string, result *cloudflare.SwitchoverState) (ctrl.Result, error) {
	status := request.Status
	if result != nil && result.TargetGeneration > 0 {
		status.TargetTunnelID = result.TargetTunnelID
		status.TargetGeneration = result.TargetGeneration
	}
	return r.recordSwitchover(ctx, request, status, deadline, phase, reason)
}

func (r *CloudflareFailoverRequestReconciler) recordSwitchover(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest,
	status cfztv1alpha1.CloudflareFailoverRequestStatus, deadline metav1.Time, phase, reason string) (ctrl.Result, error) {
	if err := r.updateSwitchoverStatus(ctx, request, status, deadline, phase, reason); err != nil {
		return ctrl.Result{}, err
	}
	if switchoverComplete(phase) {
		return ctrl.Result{}, r.removeSwitchoverFinalizer(ctx, request)
	}
	remaining := deadline.Sub(r.now())
	// The coordinator's clock decides expiry. After the local deadline, keep
	// the normal interval if it still reports an in-progress operation.
	delay := switchoverPollInterval
	if remaining > switchoverFinalPollWindow {
		delay = min(delay, remaining-switchoverFinalPollWindow)
	} else if remaining > 0 {
		delay = min(switchoverFinalPollInterval, remaining)
	}
	return ctrl.Result{RequeueAfter: delay}, nil
}

func (r *CloudflareFailoverRequestReconciler) updateSwitchoverStatus(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest,
	status cfztv1alpha1.CloudflareFailoverRequestStatus, deadline metav1.Time, phase, reason string) error {
	status.Conditions = slices.Clone(request.Status.Conditions)
	status.ObservedGeneration = request.Generation
	status.Deadline = &deadline
	status.Phase = phase
	status.Reason = reason
	ready := metav1.ConditionFalse
	if phase == cfztv1alpha1.FailoverRequestSucceeded {
		ready = metav1.ConditionTrue
	}
	if switchoverComplete(phase) && status.CompletedAt == nil {
		completedAt := metav1.NewTime(r.now().UTC())
		status.CompletedAt = &completedAt
	}
	setCondition(&status.Conditions, ConditionReady, ready, reason, switchoverMessage(phase, reason), request.Generation)
	if equality.Semantic.DeepEqual(request.Status, status) {
		return nil
	}
	request.Status = status
	return r.Status().Update(ctx, request)
}

func switchoverMessage(phase, reason string) string {
	switch reason {
	case ReasonFailoverUnavailable:
		return "Waiting for the coordinator to confirm the switchover state"
	case "InvalidSwitchover":
		return "Switchover requires a configured local site and a distinct target site"
	case "SourceExposureNotFound":
		return "The referenced source exposure is unavailable in this namespace"
	case reasonSourceNotServing:
		return "The source must be a current serving HealthAware primary with matching configuration and managed DNS"
	case "SourceVerificationFailed":
		return "The coordinator could not verify the source DNS and site endpoint"
	case reasonSourceChanged:
		return "The source changed before the planned handoff could finish"
	case reasonSwitchoverDenied:
		const verifyPermissions = "Check the source switchover permission and the source and target authorizations in SITES_JSON"
		if phase == cfztv1alpha1.FailoverRequestUncertain {
			return "The coordinator denied access before the outcome could be verified. " + verifyPermissions
		}
		return "The coordinator denied switchover access. " + verifyPermissions
	case "SwitchoverBindingInvalid":
		return "The stored switchover binding is invalid and the coordinator outcome could not be verified"
	}
	switch phase {
	case cfztv1alpha1.FailoverRequestPending:
		return "The source is bound and the switchover is pending"
	case cfztv1alpha1.FailoverRequestAwaitingTarget:
		return "Waiting for the target site to provide current promotion evidence"
	case cfztv1alpha1.FailoverRequestVerifying:
		return "Waiting for the target to confirm publication and pass verification"
	case cfztv1alpha1.FailoverRequestSucceeded:
		return "The coordinator verified the target lease, managed DNS and site endpoint"
	case cfztv1alpha1.FailoverRequestTimedOut:
		return "The switchover deadline elapsed before the lease transferred"
	case cfztv1alpha1.FailoverRequestUncertain:
		return "The coordinator could not verify the traffic assignment for this switchover"
	case cfztv1alpha1.FailoverRequestCancelled:
		return "The switchover was cancelled before transfer"
	default:
		return "The coordinator could not initiate the planned handoff"
	}
}

func switchoverComplete(phase string) bool {
	switch phase {
	case cfztv1alpha1.FailoverRequestSucceeded, cfztv1alpha1.FailoverRequestFailed, cfztv1alpha1.FailoverRequestTimedOut,
		cfztv1alpha1.FailoverRequestUncertain, cfztv1alpha1.FailoverRequestCancelled:
		return true
	default:
		return false
	}
}

func (r *CloudflareFailoverRequestReconciler) removeSwitchoverFinalizer(ctx context.Context, request *cfztv1alpha1.CloudflareFailoverRequest) error {
	if !controllerutil.RemoveFinalizer(request, coordinatorCleanupFinalizer) {
		return nil
	}
	return client.IgnoreNotFound(r.Update(ctx, request))
}

func (r *CloudflareFailoverRequestReconciler) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

func (r *CloudflareFailoverRequestReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *CloudflareFailoverRequestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cfztv1alpha1.CloudflareFailoverRequest{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp())
				},
			},
		))).
		Complete(r)
}
