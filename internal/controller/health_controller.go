package controller

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const (
	healthReconcileWorkers  = 4
	healthPrerequisiteDelay = 5 * time.Second
)

type healthObservation struct {
	Now             time.Time
	RouteHash       string
	TunnelReady     bool
	ConnectorsDown  bool
	ConnectorsKnown bool
	ReadyConnectors int32
	Results         []health.Result
	Duration        time.Duration
	UnknownReason   string
	DNSManaged      bool
	Attempted       bool
}

// HealthReconciler observes opted-in origins through their connector pods.
type HealthReconciler struct {
	Client     client.Client
	APIReader  client.Reader
	GatewayAPI GatewayAPIAvailability
	Query      func(context.Context, string, map[string][]byte, health.Request) (health.Result, error)
	clock      func() time.Time
}

func (r *HealthReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *HealthReconciler) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

func (r *HealthReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var exposure cfztv1alpha1.CloudflareExposure
	readCtx, cancel := context.WithTimeout(ctx, healthReadTimeout)
	err := r.reader().Get(readCtx, req.NamespacedName, &exposure)
	cancel()
	if err != nil {
		if apierrors.IsNotFound(err) {
			deleteHealthMetrics(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if len(exposure.Spec.Routes) != 0 {
		return r.reconcileRoutedHealth(ctx, &exposure)
	}
	if !exposure.DeletionTimestamp.IsZero() {
		deleteHealthMetrics(req.Namespace, req.Name)
		_, err := r.updateHealthStatus(ctx, &exposure, nil)
		return ctrl.Result{}, err
	}

	readCtx, cancel = context.WithTimeout(ctx, healthReadTimeout)
	checkSpec, err := effectiveProfileHealth(readCtx, r.reader(), &exposure)
	cancel()
	if err != nil {
		if errors.Is(err, errInvalidProfile) {
			deleteHealthMetrics(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if checkSpec == nil {
		deleteHealthMetrics(req.Namespace, req.Name)
		if profiledExposure(&exposure) {
			// Publication clears health status when it accepts the new route.
			return ctrl.Result{}, nil
		}
		_, err := r.updateHealthStatus(ctx, &exposure, nil)
		return ctrl.Result{}, err
	}

	check := checkSpec.Effective()
	var connectorReader client.Reader = r.Client
	if geographicHealthConfigured(&exposure) {
		connectorReader = r.reader()
	}
	inputs := r.readHealthInputs(ctx, &exposure, check, connectorReader)
	if inputs.observation.RouteHash != "" {
		check = inputs.request.Check
	}
	now := r.now()
	inputs.observation.Now = now.UTC().Truncate(time.Second)
	if inputs.observation.UnknownReason == "" || inputs.observation.ConnectorsDown {
		if delay := nextHealthProbeDelay(&exposure, inputs.observation.RouteHash, now, check.Interval.Duration); delay > 0 {
			metricsExposure := exposure
			metricsExposure.Spec.HealthCheck = &check
			recordHealthMetrics(&metricsExposure)
			recordPromotionMetrics(&metricsExposure)
			return ctrl.Result{RequeueAfter: delay}, nil
		}
	}

	obs := r.observeHealth(ctx, &exposure, check, inputs)
	discarded, err := r.updateHealthStatus(ctx, &exposure, &obs)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !obs.Attempted || discarded {
		return ctrl.Result{RequeueAfter: min(check.Interval.Duration, healthPrerequisiteDelay)}, nil
	}
	return ctrl.Result{RequeueAfter: max(time.Millisecond, now.Add(check.Interval.Duration).Sub(r.now()))}, nil
}

func nextHealthProbeDelay(exposure *cfztv1alpha1.CloudflareExposure, routeHash string, now time.Time, interval time.Duration) time.Duration {
	last := exposure.Status.HealthCheck
	if last == nil || last.ObservedGeneration != exposure.Generation || last.RouteHash != routeHash || last.LastProbeTime == nil {
		return 0
	}
	lastAt := last.LastProbeTime.Time
	if lastAt.After(now) {
		return 0
	}
	return lastAt.Add(interval).Sub(now)
}

// The publication reconciler owns much of Exposure status. Merge evidence
// into its latest write and use the resource version to arbitrate conflicts.
func (r *HealthReconciler) updateHealthStatus(ctx context.Context, snapshot *cfztv1alpha1.CloudflareExposure, obs *healthObservation) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, healthReadTimeout)
	defer cancel()
	discarded := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current cfztv1alpha1.CloudflareExposure
		key := client.ObjectKeyFromObject(snapshot)
		if err := r.reader().Get(ctx, key, &current); err != nil {
			if apierrors.IsNotFound(err) {
				deleteHealthMetrics(key.Namespace, key.Name)
				return nil
			}
			return err
		}
		if current.UID != snapshot.UID || current.Generation != snapshot.Generation {
			discarded = true
			return nil
		}

		before := current.DeepCopy()
		effective := &current
		routeChanged := false
		if profiledExposure(&current) && current.DeletionTimestamp.IsZero() {
			if obs == nil {
				discarded = true
				return nil
			}
			var err error
			effective, routeChanged, err = r.verifyProfiledObservation(ctx, &current, obs.RouteHash)
			if err != nil {
				discarded = true
				if errors.Is(err, origin.ErrInvalidOrigin) || errors.Is(err, errExposureSourceDefaultsPending) {
					deleteHealthMetrics(key.Namespace, key.Name)
					return nil
				}
				return err
			}
			if effective.Spec.HealthCheck == nil {
				discarded = true
				deleteHealthMetrics(key.Namespace, key.Name)
				return nil
			}
		}
		switch {
		case effective.Spec.HealthCheck == nil || !current.DeletionTimestamp.IsZero():
			clearHealthStatus(effective)
			deleteHealthMetrics(key.Namespace, key.Name)
		case obs != nil && equality.Semantic.DeepEqual(current.Status.HealthCheck, snapshot.Status.HealthCheck):
			observation := *obs
			if observation.RouteHash != "" && (routeChanged || healthPublicationChanged(snapshot, &current, observation.RouteHash)) {
				discarded = true
				observation = healthObservation{
					Now: obs.Now, TunnelReady: obs.TunnelReady, ReadyConnectors: obs.ReadyConnectors,
					DNSManaged: obs.DNSManaged, UnknownReason: healthWaitingForRoute,
				}
			}
			applyHealthObservation(effective, observation)
		default:
			discarded = true
			return nil
		}
		current.Status = effective.Status
		if !equality.Semantic.DeepEqual(current.Status, before.Status) {
			patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
			if err := r.Client.Status().Patch(ctx, &current, patch); err != nil {
				return err
			}
		}
		if effective.Spec.HealthCheck != nil && current.DeletionTimestamp.IsZero() {
			recordHealthMetrics(effective)
		}
		recordPromotionMetrics(effective)
		return nil
	})
	return discarded, err
}

func (r *HealthReconciler) verifyProfiledObservation(ctx context.Context, current *cfztv1alpha1.CloudflareExposure, observedRoute string) (*cfztv1alpha1.CloudflareExposure, bool, error) {
	reader := r.reader()
	effective, sourceHash, err := currentExposureOrigin(ctx, reader, r.GatewayAPI, current)
	if err != nil || observedRoute == "" {
		return effective, false, err
	}
	var tunnel cfztv1alpha1.CloudflareTunnel
	err = reader.Get(ctx, client.ObjectKey{Name: current.Spec.TunnelRef.Name}, &tunnel)
	if apierrors.IsNotFound(err) {
		return effective, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !tunnel.DeletionTimestamp.IsZero() || tunnel.Status.TunnelId == "" || tunnel.Status.IngressDocHash == "" ||
		tunnel.Status.PendingIngressDocHash != "" || routeHashForExposure(&tunnel, effective) != observedRoute {
		return effective, true, nil
	}
	hash, err := resolvedExposureRouteHash(ctx, reader, effective, sourceHash)
	return effective, hash != observedRoute, err
}

func healthPublicationChanged(snapshot, current *cfztv1alpha1.CloudflareExposure, acceptedHash string) bool {
	hash := current.Status.Cloudflare.PublicHostnameRouteHash
	if hash != snapshot.Status.Cloudflare.PublicHostnameRouteHash && hash != acceptedHash {
		return true
	}
	publication := meta.FindStatusCondition(current.Status.Conditions, ConditionPublicationReady)
	if publication == nil || publication.ObservedGeneration != current.Generation {
		return false
	}
	switch publication.Reason {
	case ReasonOriginInvalid, ReasonProfileInvalid, ReasonTunnelNotReady, ReasonHostnameConflict:
		previous := meta.FindStatusCondition(snapshot.Status.Conditions, ConditionPublicationReady)
		return previous == nil || previous.Reason != publication.Reason || previous.ObservedGeneration != publication.ObservedGeneration
	default:
		return false
	}
}

// SetupWithManager schedules health checks without subscribing to status updates.
func (r *HealthReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cfztv1alpha1.CloudflareExposure{}, builder.WithPredicates(exposureDependencyChanges)).
		Watches(&cfztv1alpha1.CloudflareTunnel{}, handler.EnqueueRequestsFromMapFunc(r.requestsForHealthTunnel), builder.WithPredicates(healthTunnelChanges)).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.requestsForHealthCA)).
		Watches(&cfztv1alpha1.CloudflareExposureProfile{}, handler.EnqueueRequestsFromMapFunc(r.requestsForHealthProfile), builder.WithPredicates(profileDependencyChanges)).
		Named("cloudflareexposure-health").
		WithOptions(controller.Options{MaxConcurrentReconciles: healthReconcileWorkers, NeedLeaderElection: new(true)}).
		Complete(r)
}

var healthTunnelChanges = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		old, current := e.ObjectOld.(*cfztv1alpha1.CloudflareTunnel), e.ObjectNew.(*cfztv1alpha1.CloudflareTunnel)
		return old.Generation != current.Generation || old.UID != current.UID ||
			!old.DeletionTimestamp.Equal(current.DeletionTimestamp) || old.Status.TunnelId != current.Status.TunnelId ||
			old.Status.IngressDocHash != current.Status.IngressDocHash || old.Status.PendingIngressDocHash != current.Status.PendingIngressDocHash ||
			!equality.Semantic.DeepEqual(old.Status.Routes, current.Status.Routes)
	},
}

func (r *HealthReconciler) requestsForHealthTunnel(ctx context.Context, obj client.Object) []ctrl.Request {
	exposures, err := listExposuresByTunnel(ctx, r.Client, obj.GetName())
	if err != nil {
		return nil
	}
	return requestsForEnabledHealth(exposures)
}

func (r *HealthReconciler) requestsForHealthCA(ctx context.Context, obj client.Object) []ctrl.Request {
	return requestsForEnabledHealth(exposuresForCAConfigMap(ctx, r.Client, obj))
}

func (r *HealthReconciler) requestsForHealthProfile(ctx context.Context, obj client.Object) []ctrl.Request {
	return requestsForEnabledHealth(exposuresForProfile(ctx, r.Client, obj.GetName(), metav1.NamespaceAll))
}

func requestsForEnabledHealth(exposures []cfztv1alpha1.CloudflareExposure) []ctrl.Request {
	requests := make([]ctrl.Request, 0, len(exposures))
	for _, exposure := range exposures {
		if (hasExposureHealthCheck(&exposure) || exposure.Spec.ProfileRef != nil) && exposure.DeletionTimestamp.IsZero() {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&exposure)})
		}
	}
	return requests
}
