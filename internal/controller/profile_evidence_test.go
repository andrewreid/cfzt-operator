package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
)

const evidenceTestSite = "profile-site"

func TestProfileRevisionRevalidatesEveryPromotionPolicy(t *testing.T) {
	for _, policy := range []cfztv1alpha1.PromotionPolicy{cfztv1alpha1.PromotionAutomatic, cfztv1alpha1.PromotionManual, cfztv1alpha1.PromotionHealthAware} {
		t.Run(string(policy), func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			raw, effective, tunnel, profile := profiledEvidenceInputs(t, now)
			raw.Spec.Failover.PromotionPolicy = policy
			effective.Spec.Failover.PromotionPolicy = policy
			if policy == cfztv1alpha1.PromotionManual {
				raw.Annotations = map[string]string{annotationForcePromote: "one-time"}
				effective.Annotations = raw.Annotations
			}
			kube := geographicTestReader(t, raw, tunnel, profile)
			r := &CloudflareExposureReconciler{Client: kube, APIReader: kube, SiteID: evidenceTestSite, geoClock: func() time.Time { return now }}
			promotion := r.evaluatePromotion(t.Context(), nil, effective, tunnel, true, nil)
			input, err := r.failoverDecisionInput(t.Context(), nil, effective, tunnel, &promotion)
			if err != nil {
				t.Fatal(err)
			}
			if input.BlockAcquisition || (policy == cfztv1alpha1.PromotionHealthAware && input.HealthState != cloudflare.FailoverHealthHealthy) {
				t.Fatalf("accepted profiled route blocked acquisition: %+v", input)
			}

			updateEvidenceProfile(t, kube, profile)
			promotion = r.evaluatePromotion(t.Context(), nil, effective, tunnel, true, nil)
			if _, err := r.failoverDecisionInput(t.Context(), nil, effective, tunnel, &promotion); !errors.Is(err, errPromotionInputsChanged) {
				t.Fatalf("old profile revision authorized a lease decision: %v", err)
			}
			if err := kube.Delete(t.Context(), profile); err != nil {
				t.Fatal(err)
			}
			promotion = r.evaluatePromotion(t.Context(), nil, effective, tunnel, true, nil)
			if _, err := r.failoverDecisionInput(t.Context(), nil, effective, tunnel, &promotion); !errors.Is(err, errInvalidProfile) {
				t.Fatalf("missing profile authorized a lease decision: %v", err)
			}
		})
	}
}

func TestProfileHealthStatusRevalidatesBeforeWrite(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	raw, _, tunnel, profile := profiledEvidenceInputs(t, now)
	kube := geographicTestReader(t, raw, tunnel, profile)
	r := &HealthReconciler{Client: kube, APIReader: kube}
	obs := &healthObservation{
		Now: now.Add(time.Second), RouteHash: raw.Status.Cloudflare.PublicHostnameRouteHash, ReadyConnectors: 1,
		TunnelReady: true, Attempted: true, Results: []health.Result{successfulOriginProbe(now.Add(time.Minute))},
	}
	if discarded, err := r.updateHealthStatus(t.Context(), raw, obs); discarded || err != nil {
		t.Fatalf("current profile observation was rejected: discarded=%v, error=%v", discarded, err)
	}
	key := client.ObjectKeyFromObject(raw)
	if err := kube.Get(t.Context(), key, raw); err != nil {
		t.Fatal(err)
	}
	if raw.Spec.HealthCheck != nil || raw.Status.HealthCheck.LastProbeTime == nil || !raw.Status.HealthCheck.LastProbeTime.Time.Equal(obs.Now) {
		t.Fatalf("profile observation did not preserve the raw spec and record health: spec=%+v status=%+v", raw.Spec, raw.Status.HealthCheck)
	}

	updateEvidenceProfile(t, kube, profile)
	obs.Now = obs.Now.Add(time.Second)
	if discarded, err := r.updateHealthStatus(t.Context(), raw, obs); !discarded || err != nil {
		t.Fatalf("stale observation survived the profile edit: discarded=%v, error=%v", discarded, err)
	}
	if err := kube.Get(t.Context(), key, raw); err != nil {
		t.Fatal(err)
	}
	if raw.Status.HealthCheck == nil || raw.Status.HealthCheck.RouteHash != "" || raw.Status.HealthCheck.RespondingConnectors != 0 {
		t.Fatalf("stale evidence remained after the profile edit: %+v", raw.Status.HealthCheck)
	}
}

func TestProfilePublicationPreservesInheritedProbeEvidence(t *testing.T) {
	raw, _, tunnel, profile := profiledEvidenceInputs(t, time.Now().Truncate(time.Second))
	raw.Spec.Failover = nil
	raw.Status.Cloudflare.DnsRecordId = ""
	tunnel.Spec.Dns.Manage = false
	setExposureCondition(raw, ConditionPublicationReady, metav1.ConditionUnknown, reasonPublicationPending, "Waiting for publication")
	want := raw.Status.HealthCheck.DeepCopy()
	kube := geographicTestReader(t, raw, tunnel, profile)
	coordinator := cloudflare.NewFake()
	r := &CloudflareExposureReconciler{
		Client:    kube,
		APIReader: kube,
		NewCloudflareClient: func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return coordinator, nil
		},
	}
	t.Cleanup(func() { deletePromotionMetrics(raw.Namespace, raw.Name) })
	key := client.ObjectKeyFromObject(raw)
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := kube.Get(t.Context(), key, raw); err != nil {
		t.Fatal(err)
	}
	requireHealthCondition(t, raw, ConditionPublicationReady, metav1.ConditionTrue, ReasonReconciled)
	requireHealthCondition(t, raw, ConditionReady, metav1.ConditionTrue, ReasonReconciled)
	if raw.Spec.HealthCheck != nil || !equality.Semantic.DeepEqual(raw.Status.HealthCheck, want) {
		t.Fatalf("publication changed the inline check or inherited probe evidence: spec = %+v, status = %+v, want status %+v", raw.Spec.HealthCheck, raw.Status.HealthCheck, want)
	}
}

func TestProfilePendingRouteClearsPrimaryStatus(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	raw, effective, tunnel, profile := profiledEvidenceInputs(t, now)
	effective.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{
		Role: rolePrimary, SiteID: evidenceTestSite, LeaseOwner: evidenceTestSite,
		ObservedPrimaryTunnelID: tunnel.Status.TunnelId, HealthDecision: cloudflare.HealthDecisionServing,
		LeaseExpiresAt: new(metav1.NewTime(now.Add(time.Minute))), LastForcePromoteToken: "consumed-token",
	}
	raw.Status.Failover = effective.Status.Failover
	kube := geographicTestReader(t, raw, tunnel, profile)
	r := &CloudflareExposureReconciler{Client: kube, APIReader: kube, SiteID: evidenceTestSite, geoClock: func() time.Time { return now }}
	labels := []string{raw.Namespace, raw.Name, raw.Spec.Failover.Group, evidenceTestSite}
	t.Cleanup(func() {
		failoverRoleGauge.DeleteLabelValues(labels...)
		failoverPromotionPending.DeleteLabelValues(labels...)
		deletePromotionMetrics(raw.Namespace, raw.Name)
	})
	r.recordFailoverStatus(raw, raw.Status.Failover, false)
	// The waiting path only updates status, so it can reconcile without a coordinator.
	if _, err := r.waitForIngress(t.Context(), effective, tunnel, nil, "", waitingForIngressRoute); err != nil {
		t.Fatal(err)
	}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(raw), raw); err != nil {
		t.Fatal(err)
	}
	status := raw.Status.Failover
	if status.Role != roleUnknown || status.LeaseOwner != "" || status.LeaseExpiresAt != nil ||
		status.HealthDecision != "" || status.LastForcePromoteToken != effective.Status.Failover.LastForcePromoteToken {
		t.Fatalf("waiting for ingress left stale lease status or lost the consumed force token: %+v", status)
	}
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "cfzt_failover_role" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == failoverLabelSiteID && label.GetValue() == evidenceTestSite {
					if got := metric.GetGauge().GetValue(); got != failoverRoleValue(roleUnknown) {
						t.Fatalf("failover role metric remained stale: %v", got)
					}
					return
				}
			}
		}
	}
	t.Fatal("missing failover role metric for the waiting site")
}

func TestProfileSwitchoverRevalidatesAcceptedRoute(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	raw, effective, tunnel, profile := profiledEvidenceInputs(t, now)
	fingerprint, err := configurationFingerprintFor(effective, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw.Status.Promotion = &cfztv1alpha1.PromotionStatus{ObservedGeneration: raw.Generation, ConfigurationFingerprint: fingerprint}
	raw.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{
		Role: rolePrimary, SiteID: evidenceTestSite, LeaseOwner: evidenceTestSite,
		ObservedPrimaryTunnelID: tunnel.Status.TunnelId, HealthDecision: cloudflare.HealthDecisionServing,
	}
	setExposureCondition(raw, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch, "Matching configuration")
	request := &cfztv1alpha1.CloudflareFailoverRequest{
		Namespace: raw.Namespace,
		Spec:      cfztv1alpha1.CloudflareFailoverRequestSpec{ExposureRef: corev1.LocalObjectReference{Name: raw.Name}},
		Status: cfztv1alpha1.CloudflareFailoverRequestStatus{
			Phase: cfztv1alpha1.FailoverRequestPending, ExposureUID: string(raw.UID), Group: raw.Spec.Failover.Group,
			Hostname: raw.Spec.Hostname, SourceTunnelName: tunnel.Name, SourceTunnelID: tunnel.Status.TunnelId,
			ConfigurationFingerprint: fingerprint, Deadline: new(metav1.NewTime(now.Add(time.Minute))),
		},
	}
	kube := geographicTestReader(t, raw, tunnel, profile)
	r := &CloudflareFailoverRequestReconciler{Client: kube, APIReader: kube, SiteID: evidenceTestSite, clock: func() time.Time { return now }}
	if action, err := r.switchoverAction(t.Context(), request, tunnel); action != cloudflare.SwitchoverStart || err != nil {
		t.Fatalf("can start from a serving profile-backed source, got %q, %v", action, err)
	}
	updateEvidenceProfile(t, kube, profile)
	if action, err := r.switchoverAction(t.Context(), request, tunnel); action != cloudflare.SwitchoverPoll || err != nil {
		t.Fatalf("stale source must poll without starting a handoff, got %q, %v", action, err)
	}
}

func TestProfileFingerprintMatchesEquivalentInlineSettings(t *testing.T) {
	raw, _, _, profile := profiledEvidenceInputs(t, time.Now().Truncate(time.Second))
	raw.Spec.Origin.Protocol = testHTTPSProtocol
	raw.Spec.Origin.Port = 443
	ca := &cfztv1alpha1.CABundleRef{Name: "profile-ca"}
	profile.Spec.Origin = &cfztv1alpha1.ExposureProfileOrigin{TLS: &cfztv1alpha1.ExposureProfileTLS{CABundleRef: ca}}
	kube := geographicTestReader(t, profile)
	profiled, _, err := currentExposureOrigin(t.Context(), kube, GatewayAPIAvailability{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	profileFingerprint, err := configurationFingerprintFor(profiled, nil)
	if err != nil {
		t.Fatal(err)
	}

	inline := raw.DeepCopy()
	inline.Spec.ProfileRef = nil
	inline.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{Verify: new(true), CABundleRef: &cfztv1alpha1.CABundleRef{Name: "site-ca"}}
	inline.Spec.HealthCheck = new(cfztv1alpha1.HealthCheckSpec(*profile.Spec.HealthCheck))
	fingerprint, err := configurationFingerprintFor(inline, nil)
	if err != nil || fingerprint != profileFingerprint {
		t.Fatalf("equivalent cross-site settings produced different fingerprints: %q and %q, %v", profileFingerprint, fingerprint, err)
	}
	inline.Spec.HealthCheck.HTTPGet.Path = "/different"
	if fingerprint, err := configurationFingerprintFor(inline, nil); err != nil || fingerprint == profileFingerprint {
		t.Fatalf("different HealthAware check matched profile fingerprint: %q, %v", fingerprint, err)
	}
}

func profiledEvidenceInputs(t *testing.T, now time.Time) (*cfztv1alpha1.CloudflareExposure, *cfztv1alpha1.CloudflareExposure, *cfztv1alpha1.CloudflareTunnel, *cfztv1alpha1.CloudflareExposureProfile) {
	t.Helper()
	raw, tunnel := geographicTestInputs(t, now)
	profile := &cfztv1alpha1.CloudflareExposureProfile{
		Name: "probe-defaults", Namespace: raw.Namespace, UID: "profile-uid", Generation: 1,
		Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
			HealthCheck: new(cfztv1alpha1.ExposureProfileHealthCheck(*raw.Spec.HealthCheck)),
		},
	}
	raw.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
	raw.Spec.HealthCheck = nil
	kube := geographicTestReader(t, profile)
	effective, sourceHash, err := currentExposureOrigin(t.Context(), kube, GatewayAPIAvailability{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := exposureRouteHash(effective, sourceHash, "")
	if err != nil {
		t.Fatal(err)
	}
	raw.Status.Cloudflare.PublicHostnameRouteHash = hash
	raw.Status.HealthCheck.RouteHash = hash
	tunnel.Status.Routes[0].Hash = hash
	effective.Status = *raw.Status.DeepCopy()
	return raw, effective, tunnel, profile
}

func updateEvidenceProfile(t *testing.T, kube client.Client, profile *cfztv1alpha1.CloudflareExposureProfile) {
	t.Helper()
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(profile), profile); err != nil {
		t.Fatal(err)
	}
	profile.Spec.HealthCheck.HTTPGet.Path = "/new"
	profile.Generation++
	if err := kube.Update(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
}
