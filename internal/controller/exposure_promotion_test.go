package controller

import (
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/health"
)

func TestPromotionAcquisitionDeadlineUsesEarliestGateExpiration(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	observedAt := metav1.NewTime(now.Add(-15 * time.Second))
	verifiedAt := metav1.NewTime(now.Add(-59 * time.Second))
	gates := []cfztv1alpha1.ReadinessGate{
		{MaxAge: metav1.Duration{Duration: 20 * time.Second}},
		{MaxAge: metav1.Duration{Duration: time.Minute}, MaxDataAge: &metav1.Duration{Duration: time.Minute}},
	}
	exposure := publishedHealthExposure()
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{ReadinessGates: gates}
	promotion := promotionEvaluation{routeReady: true, status: cfztv1alpha1.PromotionStatus{
		ConfigurationFingerprint: "resolved",
		ReadinessGates: []cfztv1alpha1.ReadinessGateStatus{
			{Index: 1, Status: metav1.ConditionTrue, ObservedAt: &observedAt, LastVerifiedTime: &verifiedAt},
			{Index: 0, Status: metav1.ConditionTrue, ObservedAt: &observedAt},
		},
	}}
	deadline := now.Add(time.Second)
	if blocked, got := promotion.acquisitionEvidence(exposure, now); blocked || got != deadline.UnixMilli() {
		t.Errorf("blocking = %t, deadline = %d, want allow until %d", blocked, got, deadline.UnixMilli())
	}
	if blocked, got := promotion.acquisitionEvidence(exposure, deadline); !blocked || got != 0 {
		t.Errorf("blocking with expired sync window = %t, deadline = %d", blocked, got)
	}
	exposure.Spec.Failover.ReadinessGates = nil
	if blocked, got := promotion.acquisitionEvidence(exposure, now); blocked || got != 0 {
		t.Errorf("ungated blocking = %t, deadline = %d", blocked, got)
	}
}

func TestReadinessGateDefaultExpiration(t *testing.T) {
	observedAt := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	observed := cfztv1alpha1.ReadinessGateStatus{Status: metav1.ConditionTrue, ObservedAt: &observedAt}
	want := observedAt.Add(5 * time.Minute)
	for _, age := range []time.Duration{0, 5 * time.Minute} {
		gate := cfztv1alpha1.ReadinessGate{MaxAge: metav1.Duration{Duration: age}}
		if got := gateObservationDeadline(gate, observed, want.Add(-time.Second)); !got.Equal(want) {
			t.Errorf("observation deadline with maxAge %s = %s, want %s", age, got, want)
		}
		if got := gateObservationDeadline(gate, observed, want); !got.IsZero() {
			t.Errorf("expired observation with maxAge %s still has a deadline of %s", age, got)
		}
	}
}

func TestPromotionRejectsSupersededSnapshots(t *testing.T) {
	const changedToken = "replaced-force-token"
	for _, tc := range []struct {
		name   string
		mutate func(*cfztv1alpha1.CloudflareExposure)
	}{
		{name: "updated spec", mutate: func(current *cfztv1alpha1.CloudflareExposure) { current.Generation++ }},
		{name: "updated force token", mutate: func(current *cfztv1alpha1.CloudflareExposure) {
			current.Annotations[annotationForcePromote] = changedToken
		}},
		{name: "recreated exposure", mutate: func(current *cfztv1alpha1.CloudflareExposure) { current.UID += "-new" }},
		{name: "deleting exposure", mutate: func(current *cfztv1alpha1.CloudflareExposure) { current.DeletionTimestamp = new(metav1.Now()) }},
		{name: "missing exposure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := publishedHealthExposure()
			snapshot.Annotations = map[string]string{annotationForcePromote: "original-force-token"}
			snapshot.Finalizers = []string{"test.example/finalizer"}
			snapshot.Spec.Failover = &cfztv1alpha1.FailoverSpec{}
			scheme := runtime.NewScheme()
			if err := cfztv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tc.mutate != nil {
				current := snapshot.DeepCopy()
				tc.mutate(current)
				builder.WithObjects(current)
			}
			r := &CloudflareExposureReconciler{APIReader: builder.Build()}
			if err := r.verifyPromotionAcquisition(t.Context(), nil, snapshot, nil, "resolved", snapshot.Annotations[annotationForcePromote]); !errors.Is(err, errPromotionInputsChanged) {
				t.Errorf("acquisition accepted a superseded snapshot, error = %v", err)
			}
			if err := r.updateExposureStatus(t.Context(), snapshot, true, func(*cfztv1alpha1.CloudflareExposure) {
				t.Fatal("started primary status update for a superseded snapshot")
			}); !errors.Is(err, errPromotionInputsChanged) {
				t.Errorf("primary status update accepted a superseded snapshot, error = %v", err)
			}
		})
	}
}

func TestReadinessGateStatusUsesBothFreshnessWindows(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	gate := cfztv1alpha1.ReadinessGate{
		MaxAge: metav1.Duration{Duration: time.Minute}, MaxDataAge: &metav1.Duration{Duration: time.Hour},
	}
	freshProbe, staleProbe := metav1.NewTime(now.Add(-30*time.Second)), metav1.NewTime(now.Add(-2*time.Minute))
	freshData, staleData := metav1.NewTime(now.Add(-30*time.Minute)), metav1.NewTime(now.Add(-2*time.Hour))
	pass := cfztv1alpha1.ReadinessGateStatus{Status: metav1.ConditionTrue, ObservedAt: &freshProbe, LastVerifiedTime: &freshData}
	fail := pass
	fail.Status = metav1.ConditionFalse
	oldProbe := pass
	oldProbe.ObservedAt = &staleProbe
	oldData := pass
	oldData.LastVerifiedTime = &staleData
	for _, tc := range []struct {
		name    string
		results []cfztv1alpha1.ReadinessGateStatus
		want    metav1.ConditionStatus
	}{
		{name: "both timestamps current", results: []cfztv1alpha1.ReadinessGateStatus{pass}, want: metav1.ConditionTrue},
		{name: "current failed condition", results: []cfztv1alpha1.ReadinessGateStatus{fail}, want: metav1.ConditionFalse},
		{name: "old assessment", results: []cfztv1alpha1.ReadinessGateStatus{oldProbe}, want: metav1.ConditionUnknown},
		{name: "old verification", results: []cfztv1alpha1.ReadinessGateStatus{oldData}, want: metav1.ConditionUnknown},
		{name: "no evidence", want: metav1.ConditionUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason, _ := summarizeReadinessGates([]cfztv1alpha1.ReadinessGate{gate}, tc.results, now)
			if got != tc.want {
				t.Errorf("gate status = %s (%s), want %s", got, reason, tc.want)
			}
		})
	}
	if got, _, _ := summarizeReadinessGates([]cfztv1alpha1.ReadinessGate{gate, gate}, []cfztv1alpha1.ReadinessGateStatus{pass, pass}, now); got != metav1.ConditionUnknown {
		t.Errorf("duplicate gate evidence = %s, want Unknown", got)
	}
}

func TestHealthTickPreservesPromotionEvidence(t *testing.T) {
	exposure := publishedHealthExposure()
	exposure.Spec.HealthCheck.SuccessThreshold = 1
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
		ReadinessGates: []cfztv1alpha1.ReadinessGate{{MaxAge: metav1.Duration{Duration: 5 * time.Second}}},
	}
	now := time.Now().Truncate(time.Second)
	observedAt := metav1.NewTime(now)
	expires := metav1.NewTime(now.Add(time.Minute))
	exposure.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{
		Role: roleStandby, SiteID: "here", LeaseOwner: promotionSitePrimary, LeaseExpiresAt: &expires,
	}
	exposure.Status.Promotion = &cfztv1alpha1.PromotionStatus{
		ObservedGeneration: exposure.Generation,
		ConfigurationMatch: metav1.ConditionTrue, ConfigurationReason: ReasonConfigurationMatch,
		ReadinessGates: []cfztv1alpha1.ReadinessGateStatus{{Status: metav1.ConditionTrue, ObservedAt: &observedAt}},
	}
	setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionTrue, ReasonStandby, "Standby route is accepted")
	observation := healthObservation{
		Now: now, RouteHash: testHealthyRouteHash, TunnelReady: true, ReadyConnectors: 1,
		Results: []health.Result{successfulOriginProbe(now.Add(time.Hour))},
	}
	applyHealthObservation(exposure, observation)
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionTrue, "LocalFailoverEvidence")

	observation.Now = now.Add(6 * time.Second)
	applyHealthObservation(exposure, observation)
	requireHealthCondition(t, exposure, ConditionReadinessGatesReady, metav1.ConditionUnknown, ReasonReadinessGatesUnknown)
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionUnknown, ReasonReadinessGatesUnknown)
	requireHealthCondition(t, exposure, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch)
	requireHealthCondition(t, exposure, ConditionReady, metav1.ConditionTrue, ReasonStandby)
	if got := exposure.Status.Promotion.ReadinessGates[0]; got.Status != metav1.ConditionTrue || !got.ObservedAt.Equal(&observedAt) {
		t.Errorf("health updated gate evaluation %+v", got)
	}
}
