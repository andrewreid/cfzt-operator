package controller

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const reasonProfileValidationPending = "ProfileValidationPending"

// CloudflareExposureProfileReconciler reports whether a profile and its CA are usable.
// Exposure consumers validate their effective settings independently of profile status.
type CloudflareExposureProfileReconciler struct {
	Client    client.Client
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareexposureprofiles,verbs=get;list;watch
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareexposureprofiles/status,verbs=get;update;patch

func (r *CloudflareExposureProfileReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var profile cfztv1alpha1.CloudflareExposureProfile
	if err := reader.Get(ctx, req.NamespacedName, &profile); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !profile.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	validationErr := validateExposureProfile(&profile)
	if ref := profileCABundleRef(&profile); validationErr == nil && ref != nil {
		_, _, err := origin.ResolveCABundle(ctx, reader, profile.Namespace, ref)
		validationErr = classifyProfileCAError(err)
	}
	before := profile.Status.DeepCopy()
	switch {
	case validationErr == nil:
		setReadinessConditions(&profile.Status.Conditions, profile.Generation, true, ReasonReconciled, "profile is valid")
	case errors.Is(validationErr, errInvalidProfile):
		setReadinessConditions(&profile.Status.Conditions, profile.Generation, false, ReasonProfileInvalid, validationErr.Error())
	default:
		setReadinessConditions(&profile.Status.Conditions, profile.Generation, false, reasonProfileValidationPending, validationErr.Error())
	}
	if !equality.Semantic.DeepEqual(*before, profile.Status) {
		if err := r.Client.Status().Update(ctx, &profile); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	if errors.Is(validationErr, errInvalidProfile) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, validationErr
}

func (r *CloudflareExposureProfileReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Exposure setup registers the shared profile CA index for all consumers.
	return ctrl.NewControllerManagedBy(mgr).
		For(&cfztv1alpha1.CloudflareExposureProfile{}, builder.WithPredicates(profileDependencyChanges)).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.requestsForProfileCA)).
		Named("cloudflareexposureprofile").
		Complete(r)
}

func (r *CloudflareExposureProfileReconciler) requestsForProfileCA(ctx context.Context, obj client.Object) []ctrl.Request {
	profiles, err := listProfilesByCAConfigMap(ctx, r.Client, client.ObjectKeyFromObject(obj))
	if err != nil {
		logf.FromContext(ctx).Error(err, "List exposure profiles referencing origin CA", "configMap", client.ObjectKeyFromObject(obj))
		return nil
	}
	requests := make([]ctrl.Request, 0, len(profiles))
	for i := range profiles {
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&profiles[i])})
	}
	return requests
}
