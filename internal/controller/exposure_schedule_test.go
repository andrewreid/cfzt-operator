package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

const scheduleTestPrimary = "scheduling-primary"

func TestHealthyRenewalAlignmentRespectsDeadlines(t *testing.T) {
	start := time.Unix(1000, 0)
	now := start.Add(24*time.Second + 750*time.Millisecond)
	promotion := &promotionEvaluation{
		geoProbeTime: start.Add(22 * time.Second), geoProbeInterval: 15 * time.Second,
	}
	state := &cloudflare.FailoverState{
		Action: cloudflare.FailoverHold, HealthDecision: cloudflare.HealthDecisionServing,
		ExpiresAt: start.Add(60 * time.Second).Unix(), RetryAfterSeconds: 6,
	}
	input := cloudflare.FailoverInput{
		Policy: string(cfztv1alpha1.PromotionHealthAware), HealthState: cloudflare.FailoverHealthHealthy,
		LeaseSeconds: 60, HealthExpiresAtMillis: start.Add(55 * time.Second).UnixMilli(),
	}
	want := start.Add(37*time.Second + healthProbeOffset)
	if got := decisionDeadline(state, input, promotion, now); !got.Equal(want) {
		t.Fatalf("decision deadline = %s, want %s after the next observed probe", got, want)
	}

	input.HealthExpiresAtMillis = now.Add(4 * time.Second).UnixMilli()
	want = now.Add(4*time.Second - healthEvidenceLeadTime)
	if got := decisionDeadline(state, input, promotion, now); !got.Equal(want) {
		t.Fatalf("decision deadline = %s, want %s before health evidence expires", got, want)
	}
	if evidenceExpiry := time.UnixMilli(input.HealthExpiresAtMillis); !want.Add(900 * time.Millisecond).Before(evidenceExpiry) {
		t.Fatal("the scheduler did not reserve time for reconciliation and transport")
	}

	// With less than the normal lead left, recheck at expiry rather than
	// repeatedly waking just before the same evidence expires.
	want = now.Add(400 * time.Millisecond)
	input.HealthExpiresAtMillis = want.UnixMilli()
	if got := decisionDeadline(state, input, promotion, now); !got.Equal(want) {
		t.Fatalf("near-expiry decision deadline = %s, want %s at evidence expiry", got, want)
	}
}

func TestDecisionScheduleNoticesHealthAndGateChanges(t *testing.T) {
	now := time.Unix(1000, 0)
	leaseUntil := metav1.NewTime(now.Add(time.Minute))
	status := cfztv1alpha1.ExposureFailoverStatus{
		Role: roleStandby, SiteID: "scheduling-standby", LeaseOwner: scheduleTestPrimary, LeaseExpiresAt: &leaseUntil,
	}
	exposure := &cfztv1alpha1.CloudflareExposure{Status: cfztv1alpha1.CloudflareExposureStatus{Failover: status}}
	input := cloudflare.FailoverInput{
		Policy: string(cfztv1alpha1.PromotionHealthAware), HealthState: cloudflare.FailoverHealthHealthy,
		LeaseSeconds: 60, HealthExpiresAtMillis: now.Add(20 * time.Second).UnixMilli(),
		EvidenceExpiresAtMillis: now.Add(time.Minute).UnixMilli(),
	}
	work := &exposureWork{
		intent: "accepted-route",
		schedule: &exposureSchedule{decision: decisionSchedule{
			input: input, expectedStatus: status, intent: "accepted-route", retryAt: now.Add(25 * time.Second),
		}},
	}
	tunnel := &cfztv1alpha1.CloudflareTunnel{}
	fresh := input
	fresh.HealthExpiresAtMillis += 15_000
	if !work.canDeferDecision(exposure, tunnel, fresh, now) {
		t.Fatal("a later sampling deadline with unchanged inputs should retain the schedule")
	}
	for name, changed := range map[string]cloudflare.FailoverInput{
		"unhealthy":        withHealth(input, cloudflare.FailoverHealthUnhealthy),
		"missing evidence": withHealth(input, cloudflare.FailoverHealthUnknown),
		"blocked gates":    {Policy: input.Policy, LeaseSeconds: input.LeaseSeconds, HealthState: input.HealthState, HealthExpiresAtMillis: input.HealthExpiresAtMillis, BlockAcquisition: true},
	} {
		t.Run(name, func(t *testing.T) {
			if work.canDeferDecision(exposure, tunnel, changed, now) {
				t.Fatal("a changed input deferred coordination")
			}
		})
	}
	if work.canDeferDecision(exposure, tunnel, fresh, work.schedule.decision.retryAt) {
		t.Fatal("expired decision schedule was reused")
	}
}

func withHealth(input cloudflare.FailoverInput, healthState string) cloudflare.FailoverInput {
	input.HealthState = healthState
	return input
}

func TestFreshIdentityLookupRevalidatesNamedProviderWithinReconcile(t *testing.T) {
	now := time.Unix(1000, 0)
	timeSource := func() time.Time { return now }
	var prior identityLookupResults
	backend := cloudflare.NewFake()
	exposure := &cfztv1alpha1.CloudflareExposure{}
	exposure.UID = "exposure"
	refs := []cloudflare.IdentityProviderRef{{Name: testKanidmName}}
	backend.AddIdentityProvider(testUUID1, testKanidmName)
	initial := withIdentityLookups(t.Context(), &prior, timeSource, scheduleTestPrimary)
	if ids, err := resolveIdentityReferences(initial, backend, exposure, refs); err != nil || len(ids) != 1 || ids[0] != testUUID1 {
		t.Fatalf("initial identity lookup = %v, %v", ids, err)
	}

	backend.AddIdentityProvider(testUUID1, "previous-name")
	backend.AddIdentityProvider(testUUID2, testKanidmName)
	next := withIdentityLookups(t.Context(), &prior, timeSource, scheduleTestPrimary)
	if ids, err := resolveIdentityReferences(next, backend, exposure, refs); err != nil || len(ids) != 1 || ids[0] != testUUID1 {
		t.Fatalf("steady-state identity lookup = %v, %v", ids, err)
	}
	if err := requireFreshIdentityLookups(next); err != errRefreshIdentityProviders {
		t.Fatalf("requireFreshIdentityLookups = %v, want freshness recheck", err)
	}
	if ids, err := resolveIdentityReferences(withFreshIdentityLookups(next), backend, exposure, refs); err != nil || len(ids) != 1 || ids[0] != testUUID2 {
		t.Fatalf("fresh identity lookup = %v, %v", ids, err)
	}
}

func TestPublicationScheduleRequiresCurrentTunnelAccessAssignments(t *testing.T) {
	exposure, tunnel := approvedScheduledPath()
	if !publicationStatusCurrent(exposure, tunnel) {
		t.Fatal("the approved serving route should be current")
	}
	tunnel.Status.Routes[0].AccessBlocked = true
	if publicationStatusCurrent(exposure, tunnel) {
		t.Fatal("blocked Tunnel ingress reused a successful publication")
	}
	tunnel.Status.Routes[0].AccessBlocked = false
	tunnel.Status.Routes[0].AccessAppID = "different"
	if publicationStatusCurrent(exposure, tunnel) {
		t.Fatal("changed Tunnel Access assignments reused a successful publication")
	}
}

func TestWithdrawalRechecksProviderBeforeKeepingProtectedPathsOpen(t *testing.T) {
	now := time.Unix(1000, 0)
	timeSource := func() time.Time { return now }
	var prior identityLookupResults
	endpoint := cloudflare.NewFake()
	endpoint.AddIdentityProvider(testUUID1, testKanidmName)
	exposure, tunnel := approvedScheduledPath()
	exposure.Spec.Access.Authentication = testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, false)
	exposure.Spec.Access.Policies = pathBindings(testUUID2)
	scope := runtime.NewScheme()
	if err := cfztv1alpha1.AddToScheme(scope); err != nil {
		t.Fatal(err)
	}
	lookups := withIdentityLookups(t.Context(), &prior, timeSource, scheduleTestPrimary)
	_, hash, err := routedAccessIntent(lookups, nil, endpoint, exposure)
	if err != nil {
		t.Fatal(err)
	}
	exposure.Status.Cloudflare.RoutesAccessHash = hash
	tunnel.Status.Routes[0].RoutesAccessHash = hash
	kube := fake.NewClientBuilder().WithScheme(scope).WithObjects(exposure).Build()
	reconciler := &CloudflareTunnelReconciler{APIReader: kube}
	access, err := currentPathAccess(lookups, kube, endpoint, exposure, tunnel, false)
	if err != nil || access.Blocked {
		t.Fatalf("initial path Access = %+v, %v", access, err)
	}
	plan, err := tunnelconfig.PathPlan(exposure, tunnelconfig.PathOriginResult{}, map[string]tunnelconfig.PathOriginResult{
		testNativePathAPIName: {Reason: tunnelconfig.InvalidPathCA},
	})
	if err != nil {
		t.Fatal(err)
	}
	options := tunnelconfig.PlanOptions{
		PathPlans:  map[types.UID]tunnelconfig.ExposurePlan{exposure.UID: plan},
		PathAccess: map[types.UID]tunnelconfig.PathAccess{exposure.UID: access},
	}
	endpoint.RemoveIdentityProvider(testUUID1)
	lookups = withIdentityLookups(t.Context(), &prior, timeSource, scheduleTestPrimary)
	fallback, err := reconciler.planVerifiedRouteWithdrawals(lookups, tunnel, endpoint, []cfztv1alpha1.CloudflareExposure{*exposure}, options)
	if err != nil || len(fallback.Routes) != 1 || !fallback.Routes[0].AccessBlocked {
		t.Fatalf("withdrawal was not blocked after the provider disappeared: %+v, %v", fallback, err)
	}
}

func approvedScheduledPath() (*cfztv1alpha1.CloudflareExposure, *cfztv1alpha1.CloudflareTunnel) {
	const routeHash = "schedule-test-route-hash"
	const appID = "schedule-test-application-id"
	exposure := &cfztv1alpha1.CloudflareExposure{
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname: "api.example.com", TunnelRef: cfztv1alpha1.TunnelRef{Name: "test-tunnel"},
			Origin: &cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "api.local", Port: 80},
			Routes: []cfztv1alpha1.ExposureRoute{{
				Name: testNativePathAPIName, Match: cfztv1alpha1.RouteMatch{PathPrefix: testNativePathAPIMatch},
				Origin: cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "backend.local", Port: 80},
			}},
		},
		Status: cfztv1alpha1.CloudflareExposureStatus{
			Conditions: []metav1.Condition{{Type: ConditionReady, Status: metav1.ConditionTrue, Reason: ReasonReconciled, ObservedGeneration: 1}},
			Cloudflare: cfztv1alpha1.ExposureCloudflareStatus{
				DnsRecordId: "dns-id", PublicHostnameRouteHash: routeHash, RoutesAccessHash: "access-hash",
				RoutesAccessReady: true, RoutesAccessTunnelID: "tunnel-id",
				RoutesAccessObservedGeneration: 1, RoutesAccessRouteHash: routeHash,
				AccessApplications: []cfztv1alpha1.ExposureAccessApplicationStatus{{
					Name: fallbackHealthName, AppID: appID, CanonicalDomainHash: "domain-hash", PolicyHash: "policy-hash",
				}},
			},
		},
	}
	exposure.ObjectMeta = metav1.ObjectMeta{Name: "schedule-test-exposure", Namespace: "media", UID: "api-uid", Generation: 1}
	exposure.Spec.Access.Enabled = true
	tunnel := &cfztv1alpha1.CloudflareTunnel{}
	tunnel.Name = exposure.Spec.TunnelRef.Name
	tunnel.Spec.Dns.Manage = true
	tunnel.Status.TunnelId = exposure.Status.Cloudflare.RoutesAccessTunnelID
	tunnel.Status.Routes = []cfztv1alpha1.RouteStatus{{
		ExposureUid: exposure.UID, Name: exposure.Name, Namespace: exposure.Namespace, Hostname: exposure.Spec.Hostname,
		Hash: routeHash, RoutesAccessHash: "access-hash", LastAppliedOrigin: exposure.Spec.Origin, AccessAppID: appID,
	}}
	return exposure, tunnel
}
