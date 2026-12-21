package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/health"
)

const testHealthyRouteHash = "accepted-route-hash"

func TestHealthStatusThresholds(t *testing.T) {
	exposure := publishedHealthExposure()
	now := time.Now().Truncate(time.Second)
	first := successfulOriginProbe(now.Add(24 * time.Hour))
	second := successfulOriginProbe(now.Add(12 * time.Hour))
	round := healthObservation{Now: now, RouteHash: testHealthyRouteHash, TunnelReady: true, DNSManaged: true, ReadyConnectors: 2, Results: []health.Result{first, second}}
	applyHealthObservation(exposure, round)

	requireHealthCondition(t, exposure, ConditionOriginHealthy, metav1.ConditionUnknown, health.ReasonExpectedStatusCode)
	requireHealthCondition(t, exposure, ConditionReady, metav1.ConditionFalse, "OriginHealthUnknown")
	requireHealthCondition(t, exposure, ConditionOriginTLSValid, metav1.ConditionTrue, "ProbeStagePassed")
	if status := exposure.Status.HealthCheck; status.ConsecutiveSuccesses != 1 || status.HealthyConnectors != 2 ||
		status.TLSExpiryTime == nil || !status.TLSExpiryTime.Equal(&metav1.Time{Time: second.TLSExpiry}) {
		t.Fatalf("first round did not count once and record the earliest certificate expiry: %+v", status)
	}

	applyHealthObservation(exposure, round)
	if exposure.Status.HealthCheck.ConsecutiveSuccesses != 1 {
		t.Fatal("the same round advanced the success streak")
	}
	round.Now = round.Now.Add(15 * time.Second)
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionReady, metav1.ConditionTrue, ReasonReconciled)
	requireHealthCondition(t, exposure, ConditionProgressing, metav1.ConditionFalse, ReasonReconciled)
	requireHealthCondition(t, exposure, ConditionServing, metav1.ConditionTrue, "LocalServingEvidence")

	failure := first
	failure.Healthy = metav1.ConditionFalse
	failure.Reason = health.ReasonUnexpectedStatusCode
	failure.StatusCode = 500
	round.Results = []health.Result{failure, failure}
	round.Now = round.Now.Add(15 * time.Second)
	applyHealthObservation(exposure, round)
	condition := requireHealthCondition(t, exposure, ConditionOriginHealthy, metav1.ConditionTrue, health.ReasonUnexpectedStatusCode)
	if !strings.Contains(condition.Message, "500") || !strings.Contains(condition.Message, "threshold") {
		t.Fatalf("pending failure message lacks probe context: %q", condition.Message)
	}
	round.Now = round.Now.Add(15 * time.Second)
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionOriginHealthy, metav1.ConditionFalse, health.ReasonUnexpectedStatusCode)
	requireHealthCondition(t, exposure, ConditionReady, metav1.ConditionFalse, "OriginUnhealthy")

	round.Now = round.Now.Add(15 * time.Second)
	round.Results = []health.Result{first, failure}
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionOriginHealthy, metav1.ConditionUnknown, "ProbeOutcomesDiffer")
	requireHealthCondition(t, exposure, ConditionOriginReachable, metav1.ConditionTrue, "ProbeStagePassed")
	if status := exposure.Status.HealthCheck; status.ConsecutiveSuccesses != 0 || status.ConsecutiveFailures != 0 {
		t.Fatalf("mixed evidence did not clear streaks: %+v", status)
	}
}

func TestHealthStatusInvalidatesEvidence(t *testing.T) {
	const missingCredentials = "missing credentials"
	for _, name := range []string{"stale round", "new route hash", "new generation", missingCredentials, "partial evidence"} {
		t.Run(name, func(t *testing.T) {
			exposure := publishedHealthExposure()
			exposure.Spec.HealthCheck.SuccessThreshold = 1
			now := time.Now().Truncate(time.Second)
			success := successfulOriginProbe(now.Add(24 * time.Hour))
			round := healthObservation{Now: now, RouteHash: testHealthyRouteHash, TunnelReady: true, DNSManaged: true, ReadyConnectors: 1, Results: []health.Result{success}}
			applyHealthObservation(exposure, round)
			requireHealthCondition(t, exposure, ConditionReady, metav1.ConditionTrue, ReasonReconciled)
			exposure.Spec.HealthCheck.SuccessThreshold = 2
			round.Now = now.Add(15 * time.Second)
			wantReason := health.ReasonExpectedStatusCode
			switch name {
			case "stale round":
				round.Now = now.Add(36 * time.Second)
			case "new route hash":
				round.RouteHash = "new-route-hash"
			case "new generation":
				exposure.Generation++
			case missingCredentials:
				round.Results = nil
				round.UnknownReason = healthProbeUnavailable
				wantReason = healthProbeUnavailable
			case "partial evidence":
				round.ReadyConnectors = 2
				wantReason = "ProbeEvidenceIncomplete"
			}
			applyHealthObservation(exposure, round)
			requireHealthCondition(t, exposure, ConditionOriginHealthy, metav1.ConditionUnknown, wantReason)
			if generationConditionStatus(exposure, ConditionReady) != metav1.ConditionFalse {
				t.Fatal("obsolete health evidence made the exposure Ready")
			}
			if name == missingCredentials && !exposure.Status.HealthCheck.LastProbeTime.Time.Equal(now) {
				t.Fatalf("missing prerequisites consumed the next probe interval: %+v", exposure.Status.HealthCheck)
			}
		})
	}
}

func TestHealthStatusUndeterminedOriginAndTLS(t *testing.T) {
	exposure := publishedHealthExposure()
	exposure.Spec.Origin = nil
	round := healthObservation{Now: time.Now(), UnknownReason: healthOriginUnavailable}
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionOriginTLSValid, metav1.ConditionUnknown, healthOriginUnavailable)
	if exposure.Status.HealthCheck.LastProbeTime != nil {
		t.Fatal("the missing origin caused a probe timestamp to be recorded")
	}
	exposure.Spec.Origin = &cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP}
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionOriginTLSValid, metav1.ConditionUnknown, "TLSVerificationSkipped")
}

func TestHealthStatusTLSHandshakeTimeout(t *testing.T) {
	exposure, round := geographicHealthFixture()
	exposure.Spec.HealthCheck.SuccessThreshold = 1
	exposure.Spec.HealthCheck.FailureThreshold = 1
	applyHealthObservation(exposure, round)
	round.Now = round.Now.Add(geographicHealthTestInterval)
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionTrue, reasonHealthSustained)

	timeout := health.Result{
		Resolved: metav1.ConditionTrue, Reachable: metav1.ConditionTrue, TLSValid: metav1.ConditionUnknown,
		Healthy: metav1.ConditionFalse, Reason: health.ReasonOriginProbeTimeout,
	}
	round.Now = round.Now.Add(geographicHealthTestInterval)
	round.ReadyConnectors = 2
	round.Results = []health.Result{timeout, timeout}
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionOriginReachable, metav1.ConditionTrue, "ProbeStagePassed")
	requireHealthCondition(t, exposure, ConditionOriginTLSValid, metav1.ConditionUnknown, "ProbeStageInconclusive")
	requireHealthCondition(t, exposure, ConditionOriginHealthy, metav1.ConditionFalse, health.ReasonOriginProbeTimeout)
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthWindowPending)
	if status := exposure.Status.HealthCheck; status.TLSExpiryTime != nil || status.HealthySince != nil || status.ConsecutiveFailures != 1 {
		t.Fatalf("handshake timeouts did not replace the prior healthy evidence: %+v", status)
	}

	round.Now = round.Now.Add(geographicHealthTestInterval)
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionFalse, reasonHealthFailureSustained)
}

func TestHealthStatusStandbyAndCleanup(t *testing.T) {
	exposure := publishedHealthExposure()
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: "group", PromotionPolicy: cfztv1alpha1.PromotionManual}
	exposure.Spec.HealthCheck.SuccessThreshold = 1
	now := time.Now().Truncate(time.Second)
	expires := metav1.NewTime(now.Add(time.Minute))
	exposure.Status.Promotion = &cfztv1alpha1.PromotionStatus{
		ObservedGeneration: exposure.Generation, ConfigurationMatch: metav1.ConditionTrue, ConfigurationReason: ReasonConfigurationMatch,
	}
	exposure.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{
		Role: roleStandby, SiteID: "here", LeaseOwner: "peer", LeaseExpiresAt: &expires,
	}
	const standbyMessage = "standby awaiting failover, lease owner peer"
	setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionTrue, ReasonStandby, standbyMessage)
	round := healthObservation{Now: now, RouteHash: testHealthyRouteHash, TunnelReady: true, DNSManaged: true, ReadyConnectors: 1, Results: []health.Result{successfulOriginProbe(now.Add(time.Hour))}}
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionReady, metav1.ConditionTrue, ReasonStandby)
	requireHealthCondition(t, exposure, ConditionDNSReady, metav1.ConditionUnknown, "DNSUnconfirmed")
	requireHealthCondition(t, exposure, ConditionServing, metav1.ConditionFalse, ReasonStandby)
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionTrue, "LocalFailoverEvidence")

	exposure.Status.Failover.LeaseExpiresAt = nil
	setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionFalse, ReasonAwaitingPromotion, "operator must promote")
	setHealthReadiness(exposure, now)
	requireHealthCondition(t, exposure, ConditionReady, metav1.ConditionFalse, ReasonAwaitingPromotion)
	requireHealthCondition(t, exposure, ConditionServing, metav1.ConditionUnknown, "RoutingAssignmentUnconfirmed")
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionTrue, "LocalFailoverEvidence")

	setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionTrue, ReasonStandby, standbyMessage)
	exposure.Spec.HealthCheck = nil
	clearHealthStatus(exposure)
	condition := requireHealthCondition(t, exposure, ConditionReady, metav1.ConditionTrue, ReasonStandby)
	requireHealthCondition(t, exposure, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch)
	if exposure.Status.HealthCheck != nil || meta.FindStatusCondition(exposure.Status.Conditions, ConditionOriginHealthy) != nil || condition.Message != standbyMessage {
		t.Fatalf("disabling health did not preserve failover and remove probe status: %+v", exposure.Status)
	}
}

func TestPublicationRetriesStatusConflict(t *testing.T) {
	ctx := t.Context()
	exposure := publishedHealthExposure()
	exposure.Spec.HealthCheck.SuccessThreshold = 1
	scheme := runtime.NewScheme()
	if err := cfztv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	writes := 0
	intercept := interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, direct client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		writes++
		if writes == 1 {
			var current cfztv1alpha1.CloudflareExposure
			if err := direct.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
				return err
			}
			now := time.Now().Truncate(time.Second)
			applyHealthObservation(&current, healthObservation{Now: now, RouteHash: testHealthyRouteHash, TunnelReady: true, ReadyConnectors: 1, Results: []health.Result{successfulOriginProbe(now.Add(time.Hour))}})
			if err := direct.Status().Update(ctx, &current); err != nil {
				return err
			}
		}
		return direct.SubResource(subresource).Update(ctx, obj, opts...)
	}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(exposure).WithObjects(exposure).WithInterceptorFuncs(intercept).Build()
	reconciler := &CloudflareExposureReconciler{Client: kube, APIReader: kube}
	status := exposure.Status.Cloudflare
	status.DnsRecordId = "managed-record"
	if err := reconciler.setExposureStatus(ctx, exposure, status, true, ReasonReconciled, "publication reconciled"); err != nil {
		t.Fatal(err)
	}
	if writes != 2 {
		t.Fatalf("expected one conflicting write and one retry, got %d writes", writes)
	}
	var final cfztv1alpha1.CloudflareExposure
	if err := kube.Get(ctx, client.ObjectKeyFromObject(exposure), &final); err != nil {
		t.Fatal(err)
	}
	if final.Status.HealthCheck == nil || final.Status.HealthCheck.ConsecutiveSuccesses != 1 || final.Status.Cloudflare.DnsRecordId != status.DnsRecordId {
		t.Fatalf("status retry lost publication or probe evidence: %+v", final.Status)
	}
	requireHealthCondition(t, &final, ConditionReady, metav1.ConditionTrue, ReasonReconciled)
	requireHealthCondition(t, &final, ConditionDNSReady, metav1.ConditionTrue, "ManagedRecordConfirmed")
}

func publishedHealthExposure() *cfztv1alpha1.CloudflareExposure {
	exposure := &cfztv1alpha1.CloudflareExposure{
		Namespace:  "health-test",
		Name:       "exposure",
		UID:        "health-test-uid",
		Generation: 1,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Origin:      &cfztv1alpha1.OriginSpec{Protocol: testHTTPSProtocol},
			HealthCheck: &cfztv1alpha1.HealthCheckSpec{SuccessThreshold: 2, FailureThreshold: 2},
		},
	}
	exposure.Status.Cloudflare.PublicHostnameRouteHash = testHealthyRouteHash
	exposure.Status.Cloudflare.DnsRecordId = "record-id"
	setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionTrue, ReasonReconciled, "Exposure reconciled")
	return exposure
}

func successfulOriginProbe(expiry time.Time) health.Result {
	return health.Result{
		Healthy: metav1.ConditionTrue, Resolved: metav1.ConditionTrue, Reachable: metav1.ConditionTrue,
		TLSValid: metav1.ConditionTrue, TLSExpiry: expiry, Reason: health.ReasonExpectedStatusCode, StatusCode: 200,
	}
}

func requireHealthCondition(t *testing.T, exposure *cfztv1alpha1.CloudflareExposure, condition string, status metav1.ConditionStatus, reason string) *metav1.Condition {
	t.Helper()
	got := meta.FindStatusCondition(exposure.Status.Conditions, condition)
	if got == nil || got.Status != status || got.Reason != reason || got.ObservedGeneration != exposure.Generation {
		t.Fatalf("expected %s to be %s with reason %q at generation %d, got %+v", condition, status, reason, exposure.Generation, got)
	}
	return got
}
