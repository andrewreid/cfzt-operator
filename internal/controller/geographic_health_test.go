package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

const geographicHealthTestInterval = 15 * time.Second

func TestGeographicHealthRequiresObservedHoldAfterThreshold(t *testing.T) {
	exposure, round := geographicHealthFixture()
	applyHealthObservation(exposure, round)
	if exposure.Status.HealthCheck.HealthySince != nil {
		t.Fatal("healthy hold started before the success threshold")
	}
	round.Now = round.Now.Add(geographicHealthTestInterval)
	applyHealthObservation(exposure, round)
	if since := exposure.Status.HealthCheck.HealthySince; since == nil || !since.Time.Equal(round.Now) {
		t.Fatalf("healthy hold started at %v, want %s", since, round.Now)
	}
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthWindowPending)
	round.Now = round.Now.Add(geographicHealthTestInterval)
	requireGeographicHealth(t, exposure, round.RouteHash, round.Now, cloudflare.FailoverHealthUnknown, time.Time{})
	applyHealthObservation(exposure, round)
	requireGeographicHealth(t, exposure, round.RouteHash, round.Now, cloudflare.FailoverHealthHealthy, round.Now.Add(35*time.Second))
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionTrue, reasonHealthSustained)
	requireGeographicHealth(t, exposure, round.RouteHash, round.Now.Add(35*time.Second), cloudflare.FailoverHealthUnknown, time.Time{})
	for _, mutate := range []func(*cfztv1alpha1.CloudflareExposure){
		func(e *cfztv1alpha1.CloudflareExposure) { e.Status.HealthCheck.RespondingConnectors-- },
		func(e *cfztv1alpha1.CloudflareExposure) {
			e.Status.HealthCheck.ConsecutiveSuccesses = e.Spec.HealthCheck.SuccessThreshold - 1
		},
		func(e *cfztv1alpha1.CloudflareExposure) {
			setExposureCondition(e, ConditionOriginHealthy, metav1.ConditionUnknown, healthProbeUnavailable, "Probe unavailable")
		},
	} {
		incomplete := exposure.DeepCopy()
		mutate(incomplete)
		requireGeographicHealth(t, incomplete, round.RouteHash, round.Now, cloudflare.FailoverHealthUnknown, time.Time{})
	}
}

func TestGeographicHealthLatestFailureBlocksPromotion(t *testing.T) {
	exposure, round := geographicHealthFixture()
	exposure.Spec.HealthCheck.SuccessThreshold = 1
	applyHealthObservation(exposure, round)
	round.Now = round.Now.Add(geographicHealthTestInterval)
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionTrue, reasonHealthSustained)

	success := round.Results[0]
	failure := success
	failure.Healthy, failure.Reason, failure.StatusCode = metav1.ConditionFalse, health.ReasonUnexpectedStatusCode, 503
	round.Results = []health.Result{failure}
	round.Now = round.Now.Add(geographicHealthTestInterval)
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionOriginHealthy, metav1.ConditionTrue, health.ReasonUnexpectedStatusCode)
	requireGeographicHealth(t, exposure, round.RouteHash, round.Now, cloudflare.FailoverHealthUnknown, time.Time{})
	if status := exposure.Status.HealthCheck; status.HealthySince != nil || status.UnhealthySince != nil {
		t.Fatalf("first failed round retained a hold window: %+v", status)
	}
	round.Now = round.Now.Add(geographicHealthTestInterval)
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthWindowPending)
	round.Now = round.Now.Add(geographicHealthTestInterval)
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionFalse, reasonHealthFailureSustained)
	requireGeographicHealth(t, exposure, round.RouteHash, round.Now, cloudflare.FailoverHealthUnhealthy, round.Now.Add(35*time.Second))

	round.Now = round.Now.Add(geographicHealthTestInterval)
	round.ReadyConnectors = 2
	round.Results = []health.Result{success, failure}
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthEvidenceUnknown)
	if status := exposure.Status.HealthCheck; status.HealthySince != nil || status.UnhealthySince != nil {
		t.Fatalf("disagreeing connector evidence retained a hold window: %+v", status)
	}
}

func TestGeographicHealthResetsInterruptedWindow(t *testing.T) {
	for _, interruption := range []string{"route", "generation", "stale gap", "future observation", "expired certificate"} {
		t.Run(interruption, func(t *testing.T) {
			exposure, round := geographicHealthFixture()
			exposure.Spec.HealthCheck.SuccessThreshold = 1
			round.Results[0].TLSExpiry = round.Now.Add(20 * time.Second)
			applyHealthObservation(exposure, round)
			round.Now = round.Now.Add(geographicHealthTestInterval)
			applyHealthObservation(exposure, round)
			certExpiry := round.Results[0].TLSExpiry
			requireGeographicHealth(t, exposure, round.RouteHash, round.Now, cloudflare.FailoverHealthHealthy, certExpiry)
			requireGeographicHealth(t, exposure, round.RouteHash, certExpiry, cloudflare.FailoverHealthUnknown, time.Time{})

			round.Now = round.Now.Add(time.Second)
			switch interruption {
			case "route":
				round.RouteHash = "replacement-route"
				exposure.Status.Cloudflare.PublicHostnameRouteHash = round.RouteHash
			case "generation":
				exposure.Generation++
			case "stale gap":
				round.Now = round.Now.Add(36 * time.Second)
				exposure.Status.HealthCheck.TLSExpiryTime = new(metav1.NewTime(round.Now.Add(time.Hour)))
			case "future observation":
				future := new(metav1.NewTime(round.Now.Add(time.Second)))
				exposure.Status.HealthCheck.AssessmentTime = future
				exposure.Status.HealthCheck.LastProbeTime = future
				requireGeographicHealth(t, exposure, round.RouteHash, round.Now, cloudflare.FailoverHealthUnknown, time.Time{})
			case "expired certificate":
				round.Now = certExpiry.Add(time.Second)
			}
			round.Results[0].TLSExpiry = round.Now.Add(time.Hour)
			applyHealthObservation(exposure, round)
			if since := exposure.Status.HealthCheck.HealthySince; since == nil || !since.Time.Equal(round.Now) {
				t.Fatalf("new window started at %v, want %s", since, round.Now)
			}
			requireGeographicHealth(t, exposure, round.RouteHash, round.Now, cloudflare.FailoverHealthUnknown, time.Time{})
		})
	}
}

func TestGeographicHealthExclusionsAndDryRun(t *testing.T) {
	exposure, round := geographicHealthFixture()
	exposure.Spec.HealthCheck.SuccessThreshold = 1
	exposure.Status.Promotion = &cfztv1alpha1.PromotionStatus{
		ObservedGeneration: exposure.Generation, ConfigurationMatch: metav1.ConditionTrue, ConfigurationReason: ReasonConfigurationMatch,
	}
	exposure.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{Role: roleStandby, SiteID: "local"}
	setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionFalse, ReasonAwaitingPromotion, "Waiting for the coordinator")
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionUnknown, reasonHealthWindowPending)

	exposure.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionAutomatic
	setHealthReadiness(exposure, round.Now)
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionTrue, "LocalFailoverEvidence")
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthWindowPending)
	exposure.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionHealthAware
	round.Now = round.Now.Add(geographicHealthTestInterval)
	applyHealthObservation(exposure, round)
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionTrue, "LocalFailoverEvidence")

	exposure.Spec.Failover.Maintenance = true
	setHealthReadiness(exposure, round.Now)
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionFalse, reasonGeographicMaintenance)
	exposure.Spec.Failover.Maintenance = false
	exposure.Status.Failover.CooldownUntil = new(metav1.NewTime(round.Now.Add(time.Second)))
	setHealthReadiness(exposure, round.Now)
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionFalse, reasonGeographicCooldown)
	setHealthReadiness(exposure, round.Now.Add(time.Second))
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionTrue, "LocalFailoverEvidence")
	exposure.Status.Failover.HealthDecision = cloudflare.HealthDecisionDraining
	setHealthReadiness(exposure, round.Now.Add(time.Second))
	requireHealthCondition(t, exposure, ConditionFailoverEligible, metav1.ConditionFalse, ReasonFailoverDraining)
}

func TestGeographicHealthConfirmsConnectorLossAndRecovery(t *testing.T) {
	exposure, round := geographicHealthFixture()
	exposure.Spec.HealthCheck.SuccessThreshold = 1
	tunnel, ds := geographicConnectorFixture(t, exposure)
	now := round.Now
	clock := func() time.Time { return now }
	readFailed := false
	queryFailed := false
	publicationChanged := false
	kube := fake.NewClientBuilder().WithScheme(geographicTestScheme(t)).WithStatusSubresource(exposure).
		WithObjects(exposure, tunnel, ds).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, kube client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, pods := list.(*corev1.PodList); pods && readFailed {
				return errors.New("connector list unavailable")
			}
			return kube.List(ctx, list, opts...)
		},
		SubResourcePatch: func(ctx context.Context, kube client.Client, name string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if !publicationChanged {
				publicationChanged = true
				var current cfztv1alpha1.CloudflareExposure
				if err := kube.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
					return err
				}
				current.Status.Cloudflare.DnsRecordId = "updated-dns-record"
				if err := kube.Status().Update(ctx, &current); err != nil {
					return err
				}
			}
			return kube.SubResource(name).Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	var calls int
	probe := &HealthReconciler{Client: kube, APIReader: kube, clock: clock,
		Query: func(context.Context, string, map[string][]byte, health.Request) (health.Result, error) {
			calls++
			if queryFailed {
				return health.Result{}, errors.New("probe transport unavailable")
			}
			return healthySchedulerResult(), nil
		},
	}
	publication := &CloudflareExposureReconciler{Client: kube, APIReader: kube, geoClock: clock}
	key := client.ObjectKeyFromObject(exposure)
	reconcile := func() {
		t.Helper()
		if _, err := probe.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		if err := kube.Get(t.Context(), key, exposure); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		reconcile()
		requireHealthCondition(t, exposure, ConditionTunnelReady, metav1.ConditionFalse, reasonConnectorsDown)
		if status := exposure.Status.HealthCheck; status.ConsecutiveFailures != int32(i+1) || status.RespondingConnectors != 0 {
			t.Fatalf("connector loss round %d did not persist correctly: %+v", i+1, status)
		}
		if err := publication.updateExposurePublication(t.Context(), exposure, true, ReasonReconciled, "Published", func(*cfztv1alpha1.CloudflareExposure) {}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(geographicHealthTestInterval)
	}
	if calls != 0 || exposure.Status.Cloudflare.DnsRecordId != "updated-dns-record" {
		t.Fatalf("connector loss caused %d HTTP probes or replaced the concurrent DNS update", calls)
	}
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionFalse, reasonHealthFailureSustained)

	readFailed = true
	reconcile()
	requireHealthCondition(t, exposure, ConditionTunnelReady, metav1.ConditionUnknown, healthConnectorUnavailable)
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthEvidenceUnknown)
	readFailed = false
	pod := createGeographicConnector(t, kube, tunnel, ds)
	reconcile()
	requireHealthCondition(t, exposure, ConditionTunnelReady, metav1.ConditionTrue, ReasonReconciled)
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthEvidenceUnknown)

	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	if err := kube.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	reconcile()
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthWindowPending)
	now = now.Add(geographicHealthTestInterval)
	reconcile()
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionTrue, reasonHealthSustained)
	if calls != 2 {
		t.Fatalf("expected two probes against the recovered connector, got %d", calls)
	}
	missingProbe := pod.DeepCopy()
	missingProbe.Name += "-sidecar-unready"
	missingProbe.ResourceVersion = ""
	missingProbe.Status.PodIP = "10.0.0.31"
	missingProbe.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := kube.Create(t.Context(), missingProbe); err != nil {
		t.Fatal(err)
	}
	now = now.Add(geographicHealthTestInterval)
	reconcile()
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthEvidenceUnknown)
	if status := exposure.Status.HealthCheck; status.ReadyConnectors != 2 || status.RespondingConnectors != 1 {
		t.Fatalf("the connector without a ready probe was omitted: %+v", status)
	}
	queryFailed = true
	now = now.Add(geographicHealthTestInterval)
	reconcile()
	requireHealthCondition(t, exposure, ConditionHealthPromotionReady, metav1.ConditionUnknown, reasonHealthEvidenceUnknown)
	if exposure.Status.HealthCheck.ConsecutiveFailures != 0 {
		t.Fatal("probe transport error counted toward a sustained failure")
	}
}

func geographicConnectorFixture(t *testing.T, exposure *cfztv1alpha1.CloudflareExposure) (*cfztv1alpha1.CloudflareTunnel, *appsv1.DaemonSet) {
	t.Helper()
	tunnel := &cfztv1alpha1.CloudflareTunnel{Name: "geo-health", UID: "geo-health-uid"}
	tunnel.Spec.Cloudflared.Namespace = exposure.Namespace
	tunnel.Spec.Dns.Manage = true
	tunnel.Status.TunnelId, tunnel.Status.IngressDocHash = testUUID1, "accepted"
	exposure.Spec.TunnelRef.Name = tunnel.Name
	exposure.Spec.Hostname = "geo-health.example.com"
	exposure.Spec.Origin = &cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "geo-health-origin.example.com", Port: 80}
	rule, err := tunnelconfig.Rule(exposure.Spec.Hostname, exposure.Spec.Origin, "")
	if err != nil {
		t.Fatal(err)
	}
	hash := tunnelconfig.HashRule(rule)
	exposure.Status.Cloudflare.PublicHostnameRouteHash = hash
	tunnel.Status.Routes = []cfztv1alpha1.RouteStatus{{
		ExposureUid: exposure.UID, Namespace: exposure.Namespace, Name: exposure.Name, Hostname: exposure.Spec.Hostname, Hash: hash,
	}}
	ds := workload.DaemonSet(tunnel, "fake-token")
	ds.UID = "geo-health-daemonset"
	ds.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(tunnel, cfztv1alpha1.GroupVersion.WithKind("CloudflareTunnel"))}
	workload.ApplyOriginProbe(ds, &workload.OriginProbe{Image: "probe:geo-test", SecretName: probeSecretName(tunnel.Name), Checksum: "geo-health-credentials"})
	return tunnel, ds
}

func createGeographicConnector(t *testing.T, kube client.Client, tunnel *cfztv1alpha1.CloudflareTunnel, ds *appsv1.DaemonSet) *corev1.Pod {
	t.Helper()
	secret := &corev1.Secret{Name: probeSecretName(tunnel.Name), Namespace: ds.Namespace, OwnerReferences: ds.OwnerReferences}
	if err := kube.Create(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
	template := ds.Spec.Template
	pod := &corev1.Pod{
		Name: ds.Name + "-ready", Namespace: ds.Namespace, Labels: template.Labels, Annotations: template.Annotations,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))}, Spec: template.Spec,
		Status: corev1.PodStatus{
			PodIP:             "10.0.0.30",
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: workload.CloudflaredContainerName, Ready: true}},
		},
	}
	if err := kube.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

func geographicTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{appsv1.AddToScheme, corev1.AddToScheme, cfztv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func geographicHealthFixture() (*cfztv1alpha1.CloudflareExposure, healthObservation) {
	exposure := publishedHealthExposure()
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
		PromotionPolicy: cfztv1alpha1.PromotionHealthAware,
		Health: &cfztv1alpha1.FailoverHealthSpec{
			HealthyFor:   metav1.Duration{Duration: geographicHealthTestInterval},
			UnhealthyFor: metav1.Duration{Duration: geographicHealthTestInterval},
		},
	}
	now := time.Now().UTC().Truncate(time.Second)
	return exposure, healthObservation{
		Now: now, RouteHash: testHealthyRouteHash, TunnelReady: true, ConnectorsKnown: true, DNSManaged: true,
		ReadyConnectors: 1, Results: []health.Result{successfulOriginProbe(now.Add(time.Hour))},
	}
}

func requireGeographicHealth(t *testing.T, exposure *cfztv1alpha1.CloudflareExposure, routeHash string, now time.Time, expected string, deadline time.Time) {
	t.Helper()
	if state, expiry := geographicHealth(exposure, routeHash, now); state != expected || !expiry.Equal(deadline) {
		t.Fatalf("geographic health at %s is %s until %s, want %s until %s", now, state, expiry, expected, deadline)
	}
}
