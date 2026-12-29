package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

func TestGeographicDecisionReadsCurrentExposure(t *testing.T) {
	const forceToken = "fresh-bootstrap"
	for _, tc := range []struct {
		name            string
		changeCurrent   func(*cfztv1alpha1.CloudflareExposure, *cfztv1alpha1.CloudflareTunnel)
		wantHealth      string
		wantForce       string
		wantBlocked     bool
		wantInputsError bool
	}{
		{name: "latest probe and fresh force", wantHealth: cloudflare.FailoverHealthHealthy, wantForce: forceToken},
		{
			name: "consumed token", wantHealth: cloudflare.FailoverHealthHealthy,
			changeCurrent: func(current *cfztv1alpha1.CloudflareExposure, _ *cfztv1alpha1.CloudflareTunnel) {
				current.Status.Failover.LastForcePromoteToken = forceToken
			},
		},
		{
			name: "removed token", wantInputsError: true,
			changeCurrent: func(current *cfztv1alpha1.CloudflareExposure, _ *cfztv1alpha1.CloudflareTunnel) {
				delete(current.Annotations, annotationForcePromote)
			},
		},
		{
			name: "deleting exposure", wantInputsError: true,
			changeCurrent: func(current *cfztv1alpha1.CloudflareExposure, _ *cfztv1alpha1.CloudflareTunnel) {
				current.DeletionTimestamp = new(metav1.Now())
			},
		},
		{
			name: "no current probe", wantHealth: cloudflare.FailoverHealthUnknown, wantForce: forceToken,
			changeCurrent: func(current *cfztv1alpha1.CloudflareExposure, _ *cfztv1alpha1.CloudflareTunnel) {
				current.Status.HealthCheck = nil
			},
		},
		{
			name: "stale accepted route", wantHealth: cloudflare.FailoverHealthUnknown, wantBlocked: true,
			changeCurrent: func(_ *cfztv1alpha1.CloudflareExposure, current *cfztv1alpha1.CloudflareTunnel) {
				current.Status.PendingIngressDocHash = "replacement"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			current, tunnel := geographicTestInputs(t, now)
			current.Annotations = map[string]string{annotationForcePromote: forceToken}
			current.Finalizers = []string{"test.example/finalizer"}
			snapshot := current.DeepCopy()
			snapshot.Status.HealthCheck = nil
			cachedTunnel := tunnel.DeepCopy()
			if tc.changeCurrent != nil {
				tc.changeCurrent(current, tunnel)
			}
			r := &CloudflareExposureReconciler{SiteID: "home", APIReader: geographicTestReader(t, current, tunnel), geoClock: func() time.Time { return now }}
			promotion := r.evaluatePromotion(t.Context(), nil, snapshot, cachedTunnel, true, nil)
			input, err := r.failoverDecisionInput(t.Context(), nil, snapshot, cachedTunnel, &promotion)
			if tc.wantInputsError {
				if !errors.Is(err, errPromotionInputsChanged) {
					t.Fatalf("expected stale inputs error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !input.Evidence || !input.RequireMatch || input.Policy != string(cfztv1alpha1.PromotionHealthAware) || input.CooldownSeconds != 600 || input.Priority != 100 {
				t.Errorf("incorrect HealthAware decision options: %+v", input)
			}
			if input.HealthState != tc.wantHealth || input.ForceToken != tc.wantForce || input.BlockAcquisition != tc.wantBlocked {
				t.Errorf("incorrect evidence or force token in decision: %+v", input)
			}
			if got := input.HealthExpiresAtMillis; (tc.wantHealth == cloudflare.FailoverHealthHealthy && got <= now.UnixMilli()) ||
				(tc.wantHealth == cloudflare.FailoverHealthUnknown && got != 0) {
				t.Errorf("incorrect evidence deadline: %d", got)
			}
		})
	}
}

func TestGeographicPublicationRechecksPendingCutover(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	exposure, tunnel := geographicTestInputs(t, now)
	exposure.Spec.Failover.ReadinessGates = []cfztv1alpha1.ReadinessGate{{Name: "require-current-replication"}}
	r := &CloudflareExposureReconciler{APIReader: geographicTestReader(t, exposure, tunnel), geoClock: func() time.Time { return now }}
	promotion := r.evaluatePromotion(t.Context(), nil, exposure, tunnel, true, nil)
	promotion.geoHealthExpiry = now.Add(time.Second)
	state := &cloudflare.FailoverState{Action: cloudflare.FailoverHold, CutoverPending: true}
	if err := r.verifyPromotionConfirmation(t.Context(), nil, exposure, tunnel, &promotion, state); !errors.Is(err, errGeographicCutoverBlocked) {
		t.Errorf("pending cutover with unresolved gate returned %v", err)
	}
	state.CutoverPending = false
	if err := r.verifyPromotionConfirmation(t.Context(), nil, exposure, tunnel, &promotion, state); err != nil {
		t.Errorf("existing publication was blocked by acquisition gates: %v", err)
	}
	now = promotion.geoHealthExpiry
	if err := r.verifyPromotionConfirmation(t.Context(), nil, exposure, tunnel, &promotion, state); !errors.Is(err, errGeographicHealthChanged) {
		t.Errorf("expired coordinator health deadline returned %v", err)
	}
}

func TestGeographicDecisionRequiresV3Response(t *testing.T) {
	state := &cloudflare.FailoverState{Action: cloudflare.FailoverHold, MatchRequired: true, ConfigurationResult: cloudflare.ConfigurationMatch}
	if validGeographicDecision(state) {
		t.Error("accepted a V2 response")
	}
	state.HealthDecision = cloudflare.HealthDecisionIneligible
	if validGeographicDecision(state) {
		t.Error("accepted ineligible incumbent without a pending cutover")
	}
	state.CutoverPending = true
	if !validGeographicDecision(state) {
		t.Error("rejected suspended cutover")
	}
}

func TestGeographicUnavailableSourceSuspendsIncumbent(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	exposure, tunnel := geographicTestInputs(t, now)
	exposure.Finalizers = []string{naming.Finalizer}
	exposure.Spec.SourceRef = &cfztv1alpha1.SourceRef{Kind: "Service", ApiVersion: "v1", Name: "missing-origin"}
	site := "test-site"
	exposure.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{
		SiteID: site, LeaseOwner: site, Role: rolePrimary, ObservedPrimaryTunnelID: tunnel.Status.TunnelId,
	}
	kube := geographicTestReader(t, exposure, tunnel)
	lease := &geographicDecisionRecorder{state: cloudflare.FailoverState{
		Action: cloudflare.FailoverRenew, HealthDecision: cloudflare.HealthDecisionUnknown, ConfigurationResult: cloudflare.ConfigurationUnknown,
		Owner: site, Generation: 2, TunnelID: tunnel.Status.TunnelId, ExpiresAt: now.Add(time.Minute).Unix(),
	}}
	r := &CloudflareExposureReconciler{
		Client: kube, Recorder: record.NewFakeRecorder(4), NewCloudflareClient: func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return geographicCoordinator{lease: lease}, nil
		},
		APIReader: kube, SiteID: site, geoClock: func() time.Time { return now },
	}
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)})
	if err != nil {
		t.Fatal(err)
	}
	if input := lease.input; lease.calls != 1 || input.Policy != string(cfztv1alpha1.PromotionHealthAware) || !input.BlockAcquisition ||
		input.ConfigurationFingerprint != "" || input.HealthState != cloudflare.FailoverHealthUnknown || input.ForceToken != "" {
		t.Fatalf("expected a single V3 Unknown renewal, got %d calls and input %+v", lease.calls, input)
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter > geographicPollInterval {
		t.Errorf("unexpected retry delay: %v", result.RequeueAfter)
	}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(exposure), exposure); err != nil {
		t.Fatal(err)
	}
	requireHealthCondition(t, exposure, ConditionPublicationReady, metav1.ConditionFalse, ReasonOriginInvalid)
	if exposure.Status.Failover.Role != rolePrimary || exposure.Status.Failover.HealthDecision != cloudflare.HealthDecisionUnknown {
		t.Errorf("incumbent renewal was not recorded: %+v", exposure.Status.Failover)
	}
}

type geographicCoordinator struct {
	cloudflare.Client
	lease cloudflare.Failover
}

func (c geographicCoordinator) Failover() cloudflare.Failover { return c.lease }

type geographicDecisionRecorder struct {
	cloudflare.Failover
	state cloudflare.FailoverState
	input cloudflare.FailoverInput
	calls int
}

func (r *geographicDecisionRecorder) Decide(_ context.Context, input cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	r.input = input
	r.calls++
	return &r.state, nil
}

func geographicTestInputs(t *testing.T, now time.Time) (*cfztv1alpha1.CloudflareExposure, *cfztv1alpha1.CloudflareTunnel) {
	t.Helper()
	exposure := publishedHealthExposure()
	exposure.Spec.Hostname = "app.example.test"
	exposure.Spec.Origin = &cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "app.example.internal", Port: 80}
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
		Group: "app", PromotionPolicy: cfztv1alpha1.PromotionHealthAware, Priority: 100,
		Health: &cfztv1alpha1.FailoverHealthSpec{HealthyFor: metav1.Duration{Duration: time.Second}},
	}
	exposure.Spec.HealthCheck.SuccessThreshold = 1
	rule, err := tunnelconfig.Rule(exposure.Spec.Hostname, exposure.Spec.Origin, "")
	if err != nil {
		t.Fatal(err)
	}
	route := tunnelconfig.HashRule(rule)
	exposure.Status.Cloudflare.PublicHostnameRouteHash = route
	tunnel := &cfztv1alpha1.CloudflareTunnel{Name: "test-tunnel", UID: "geo-tunnel-uid"}
	exposure.Spec.TunnelRef.Name = tunnel.Name
	tunnel.Spec.Dns.Manage = true
	tunnel.Status.TunnelId = "geo-tunnel-id"
	tunnel.Status.IngressDocHash = "ingress"
	tunnel.Status.Routes = []cfztv1alpha1.RouteStatus{{
		ExposureUid: exposure.UID, Namespace: exposure.Namespace, Name: exposure.Name, Hostname: exposure.Spec.Hostname, Hash: route,
	}}
	obs := healthObservation{Now: now.Add(-time.Second), RouteHash: route, ReadyConnectors: 1, TunnelReady: true,
		Results: []health.Result{successfulOriginProbe(now.Add(time.Minute))}}
	applyHealthObservation(exposure, obs)
	obs.Now = now
	applyHealthObservation(exposure, obs)
	return exposure, tunnel
}

func geographicTestReader(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := cfztv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&cfztv1alpha1.CloudflareExposure{}).
		WithIndex(&cfztv1alpha1.CloudflareExposure{}, exposureIndexHostname, func(obj client.Object) []string {
			return []string{obj.(*cfztv1alpha1.CloudflareExposure).Spec.Hostname}
		}).WithIndex(&cfztv1alpha1.CloudflareExposure{}, exposureIndexFailoverGroup, func(obj client.Object) []string {
		return []string{obj.(*cfztv1alpha1.CloudflareExposure).Spec.Failover.Group}
	}).Build()
}
