package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/api/equality"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

// CloudflareExposureProfileReconciler validates the profile spec. Each Exposure
// validates its effective settings and resolves any CA bundle in its own namespace.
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

	before := profile.Status.DeepCopy()
	if err := validateExposureProfile(&profile); err != nil {
		setReadinessConditions(&profile.Status.Conditions, profile.Generation, false, ReasonProfileInvalid, err.Error())
	} else {
		setReadinessConditions(&profile.Status.Conditions, profile.Generation, true, ReasonReconciled, "profile is valid")
	}
	if !equality.Semantic.DeepEqual(*before, profile.Status) {
		if err := r.Client.Status().Update(ctx, &profile); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{}, nil
}

func (r *CloudflareExposureProfileReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cfztv1alpha1.CloudflareExposureProfile{}, builder.WithPredicates(profileDependencyChanges)).
		Named("cloudflareexposureprofile").
		Complete(r)
}
