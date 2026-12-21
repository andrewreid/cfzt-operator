package controller

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
)

const coordinatorCleanupFinalizer = "cfzt.reid.ee/coordinator-cleanup"

type CredentialsRef = cloudflare.CredentialsRef

type EventRecorder interface {
	Eventf(obj runtime.Object, eventtype, reason, message string, args ...any)
}

type eventRecorderAdapter struct {
	recorder events.EventRecorder
}

func NewEventRecorder(recorder events.EventRecorder) EventRecorder {
	return eventRecorderAdapter{recorder: recorder}
}

func (r eventRecorderAdapter) Eventf(obj runtime.Object, eventtype, reason, message string, args ...any) {
	r.recorder.Eventf(obj, nil, eventtype, reason, reason, message, args...)
}

// Base holds common reconciler dependencies.
type Base struct {
	client.Client
	Scheme              *runtime.Scheme
	Recorder            EventRecorder
	NewCloudflareClient func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error)
}

func (b *Base) CloudflareClient(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
	if b.NewCloudflareClient == nil {
		return nil, errors.New("coordinator client factory is required")
	}
	return b.NewCloudflareClient(ctx, ref)
}

// protectCoordinatorCleanup records that the CR may own remote state even if
// a successful create never returned an ID. Legacy finalizers alone do not
// imply that the coordinator was called.
func (b *Base) protectCoordinatorCleanup(ctx context.Context, obj client.Object) error {
	if !controllerutil.AddFinalizer(obj, coordinatorCleanupFinalizer) {
		return nil
	}
	return b.Update(ctx, obj)
}

func hasCloudflareFinalizer(obj client.Object) bool {
	return controllerutil.ContainsFinalizer(obj, naming.Finalizer) || controllerutil.ContainsFinalizer(obj, coordinatorCleanupFinalizer)
}

func (b *Base) removeCloudflareFinalizers(ctx context.Context, obj client.Object) error {
	controllerutil.RemoveFinalizer(obj, coordinatorCleanupFinalizer)
	controllerutil.RemoveFinalizer(obj, naming.Finalizer)
	return b.Update(ctx, obj)
}

func (b *Base) SetReady(ctx context.Context, obj client.Object, conditions *[]metav1.Condition, generation int64, ready bool, reason, message string) error {
	return b.setReady(ctx, obj, conditions, generation, ready, reason, message, nil)
}

func (b *Base) setReady(ctx context.Context, obj client.Object, conditions *[]metav1.Condition, generation int64, ready bool, reason, message string, mutate func()) error {
	before := obj.DeepCopyObject().(client.Object)
	if mutate != nil {
		mutate()
	}
	if ready {
		setCondition(conditions, ConditionReady, metav1.ConditionTrue, reason, message, generation)
		setCondition(conditions, ConditionProgressing, metav1.ConditionFalse, reason, message, generation)
	} else {
		setCondition(conditions, ConditionReady, metav1.ConditionFalse, reason, message, generation)
		setCondition(conditions, ConditionProgressing, metav1.ConditionTrue, reason, message, generation)
	}
	if equality.Semantic.DeepEqual(before, obj) {
		return nil
	}
	return b.Status().Update(ctx, obj)
}

func credentialsRefFromTunnel(tunnel *cfztv1alpha1.CloudflareTunnel) CredentialsRef {
	return CredentialsRef{
		Namespace:           tunnel.Spec.Cloudflared.Namespace,
		Name:                tunnel.Spec.CredentialsSecretRef.Name,
		AccountIDKey:        tunnel.Spec.CredentialsSecretRef.Keys.AccountId,
		CoordinatorTokenKey: tunnel.Spec.CredentialsSecretRef.Keys.CoordinatorToken,
	}
}

func credentialsRefFromAccessPolicy(policy *cfztv1alpha1.CloudflareAccessPolicy) CredentialsRef {
	return CredentialsRef{
		Namespace:           policy.Spec.CredentialsSecretRef.Namespace,
		Name:                policy.Spec.CredentialsSecretRef.Name,
		AccountIDKey:        policy.Spec.CredentialsSecretRef.Keys.AccountId,
		CoordinatorTokenKey: policy.Spec.CredentialsSecretRef.Keys.CoordinatorToken,
	}
}
