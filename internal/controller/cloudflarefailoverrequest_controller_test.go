package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

const (
	switchTestSource   = "source"
	switchTestTunnelID = "source-tunnel-id"
)

func TestSwitchoverControllerForbidden(t *testing.T) {
	t.Run("first dispatch stops after a clean rejection", func(t *testing.T) {
		f := newSwitchoverControllerFixture(t)
		f.endpoint.err = cloudflare.ErrForbidden
		request := f.reconcile(t)
		if request.Status.Phase != cfztv1alpha1.FailoverRequestFailed || request.Status.Reason != reasonSwitchoverDenied ||
			request.Status.CompletedAt == nil || len(request.Finalizers) != 0 {
			t.Fatalf("unexpected denied result: %+v", request.Status)
		}
		f.endpoint.err = nil
		f.reconcile(t)
		if len(f.endpoint.actions) != 1 || f.endpoint.actions[0] != cloudflare.SwitchoverStart {
			t.Fatalf("denied request retried: %v", f.endpoint.actions)
		}
	})

	t.Run("ambiguous dispatch retains finalizer and disables Start", func(t *testing.T) {
		f := newSwitchoverControllerFixture(t)
		f.endpoint.err = cloudflare.ErrUnavailable
		f.reconcile(t)

		f.endpoint.err = cloudflare.ErrForbidden
		request := f.reconcile(t)
		if request.Status.Phase != cfztv1alpha1.FailoverRequestPending || request.Status.Reason != reasonSwitchoverDenied ||
			len(request.Finalizers) == 0 {
			t.Fatalf("request should retain its binding while the outcome is uncertain: %+v", request.Status)
		}
		if meta.IsStatusConditionTrue(request.Status.Conditions, ConditionReady) {
			t.Fatal("a denied request was marked Ready")
		}
		f.endpoint.err = cloudflare.ErrNotFound
		request = f.reconcile(t)
		if f.endpoint.actions[len(f.endpoint.actions)-1] != cloudflare.SwitchoverPoll || request.Status.Reason != reasonSwitchoverDenied {
			t.Fatalf("denied replay should poll without losing its reason, actions=%v status=%+v", f.endpoint.actions, request.Status)
		}
		f.now = request.Status.Deadline.Time
		request = f.reconcile(t)
		if request.Status.Phase != cfztv1alpha1.FailoverRequestUncertain || request.Status.CompletedAt == nil || len(request.Finalizers) != 0 {
			t.Fatalf("unresolved outcome should be uncertain at expiry: %+v", request.Status)
		}
	})
}

func TestSwitchoverControllerCancelsWhenSourceIsReplaced(t *testing.T) {
	f := newSwitchoverControllerFixture(t)
	pending := f.reconcile(t)
	if pending.Status.Phase != cfztv1alpha1.FailoverRequestAwaitingTarget {
		t.Fatalf("unexpected phase after Start: %+v", pending.Status)
	}
	f.endpoint.err = cloudflare.ErrForbidden
	denied := f.reconcile(t)
	if denied.Status.Reason != reasonSwitchoverDenied || len(denied.Finalizers) == 0 {
		t.Fatalf("denied request should retain its finalizer while credentials are unavailable: %+v", denied.Status)
	}

	var exposure cfztv1alpha1.CloudflareExposure
	key := client.ObjectKey{Namespace: pending.Namespace, Name: pending.Spec.ExposureRef.Name}
	if err := f.reconciler.Get(t.Context(), key, &exposure); err != nil {
		t.Fatal(err)
	}
	if err := f.reconciler.Delete(t.Context(), &exposure); err != nil {
		t.Fatal(err)
	}
	exposure.UID, exposure.ResourceVersion = "replacement-exposure-uid", ""
	if err := f.reconciler.Create(t.Context(), &exposure); err != nil {
		t.Fatal(err)
	}

	f.endpoint.err = nil
	cancelled := f.reconcile(t)
	if cancelled.Status.Phase != cfztv1alpha1.FailoverRequestCancelled || cancelled.Status.ExposureUID != pending.Status.ExposureUID ||
		len(cancelled.Finalizers) != 0 {
		t.Fatalf("replaced source must cancel the original binding: %+v", cancelled.Status)
	}
	if len(f.endpoint.actions) != 3 || f.endpoint.actions[2] != cloudflare.SwitchoverCancel {
		t.Fatalf("replaced source did not cancel: %v", f.endpoint.actions)
	}
}

func TestSwitchoverControllerCancelsWhenTunnelIDChanges(t *testing.T) {
	f := newSwitchoverControllerFixture(t)
	pending := f.reconcile(t)
	var tunnel cfztv1alpha1.CloudflareTunnel
	if err := f.reconciler.Get(t.Context(), client.ObjectKey{Name: pending.Status.SourceTunnelName}, &tunnel); err != nil {
		t.Fatal(err)
	}
	tunnel.Status.TunnelId = "replacement-tunnel-id"
	if err := f.reconciler.Update(t.Context(), &tunnel); err != nil {
		t.Fatal(err)
	}

	cancelled := f.reconcile(t)
	if cancelled.Status.Phase != cfztv1alpha1.FailoverRequestCancelled || cancelled.Status.SourceTunnelID != switchTestTunnelID {
		t.Fatalf("tunnel ID change must cancel the original binding: %+v", cancelled.Status)
	}
	if len(f.endpoint.actions) != 2 || f.endpoint.actions[1] != cloudflare.SwitchoverCancel {
		t.Fatalf("tunnel ID change did not cancel: %v", f.endpoint.actions)
	}
}

type switchoverControllerFixture struct {
	reconciler *CloudflareFailoverRequestReconciler
	endpoint   *switchoverControllerEndpoint
	key        client.ObjectKey
	now        time.Time
}

func newSwitchoverControllerFixture(t *testing.T) *switchoverControllerFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := cfztv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	const namespace = "app"
	request := &cfztv1alpha1.CloudflareFailoverRequest{
		Namespace: namespace, Name: "transfer", UID: "transfer-uid", Generation: 1, CreationTimestamp: metav1.NewTime(now),
		Spec: cfztv1alpha1.CloudflareFailoverRequestSpec{
			ExposureRef: corev1.LocalObjectReference{Name: "public"},
			Operation:   cfztv1alpha1.FailoverOperationSwitchover,
			TargetSite:  "destination",
		},
	}
	exposure := &cfztv1alpha1.CloudflareExposure{
		Namespace: namespace, Name: request.Spec.ExposureRef.Name, UID: "exposure-uid", Generation: 1,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname:    "app.example.net",
			TunnelRef:   cfztv1alpha1.TunnelRef{Name: "tunnel"},
			Failover:    &cfztv1alpha1.FailoverSpec{Group: "app-group", PromotionPolicy: cfztv1alpha1.PromotionHealthAware},
			HealthCheck: &cfztv1alpha1.HealthCheckSpec{},
		},
		Status: cfztv1alpha1.CloudflareExposureStatus{
			Failover: cfztv1alpha1.ExposureFailoverStatus{
				Role: rolePrimary, SiteID: switchTestSource, LeaseOwner: switchTestSource,
				ObservedPrimaryTunnelID: switchTestTunnelID, HealthDecision: cloudflare.HealthDecisionServing,
			},
			Promotion: &cfztv1alpha1.PromotionStatus{ObservedGeneration: 1, ConfigurationFingerprint: "fingerprint"},
		},
	}
	setExposureCondition(exposure, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch, "Matching configuration")
	setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionTrue, ReasonReconciled, "Published")
	tunnel := &cfztv1alpha1.CloudflareTunnel{
		Name:   exposure.Spec.TunnelRef.Name,
		Status: cfztv1alpha1.CloudflareTunnelStatus{TunnelId: switchTestTunnelID},
	}
	tunnel.Spec.Dns.Manage = true
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(request).WithObjects(request, exposure, tunnel).Build()
	f := &switchoverControllerFixture{
		now: now, key: client.ObjectKeyFromObject(request), endpoint: &switchoverControllerEndpoint{now: now},
	}
	f.reconciler = &CloudflareFailoverRequestReconciler{
		Client: kube,
		NewCloudflareClient: func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return switchoverControllerClient{failover: f.endpoint}, nil
		},
		SiteID: switchTestSource,
		clock:  func() time.Time { return f.now },
	}
	return f
}

func (f *switchoverControllerFixture) reconcile(t *testing.T) *cfztv1alpha1.CloudflareFailoverRequest {
	t.Helper()
	if _, err := f.reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: f.key}); err != nil {
		t.Fatal(err)
	}
	var request cfztv1alpha1.CloudflareFailoverRequest
	if err := f.reconciler.Get(t.Context(), f.key, &request); err != nil {
		t.Fatal(err)
	}
	return &request
}

type switchoverControllerClient struct {
	cloudflare.Client
	failover cloudflare.Failover
}

func (c switchoverControllerClient) Failover() cloudflare.Failover { return c.failover }

type switchoverControllerEndpoint struct {
	cloudflare.Failover
	now     time.Time
	err     error
	actions []string
}

func (e *switchoverControllerEndpoint) Inspect(context.Context, cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	return &cloudflare.FailoverState{
		Action: cloudflare.FailoverHold, Owner: switchTestSource, TunnelID: switchTestTunnelID, Generation: 1,
		DNSClaimed: true, ExpiresAt: e.now.Add(time.Minute).Unix(),
	}, nil
}

func (e *switchoverControllerEndpoint) Switchover(_ context.Context, in cloudflare.SwitchoverInput) (*cloudflare.SwitchoverState, error) {
	e.actions = append(e.actions, in.Action)
	if e.err != nil {
		return nil, e.err
	}
	if in.Action == cloudflare.SwitchoverCancel {
		return &cloudflare.SwitchoverState{Phase: cloudflare.SwitchoverCancelled, Reason: cloudflare.SwitchoverCancelled}, nil
	}
	return &cloudflare.SwitchoverState{Phase: cloudflare.SwitchoverAwaitingTarget, Reason: "WaitingForTarget"}, nil
}
