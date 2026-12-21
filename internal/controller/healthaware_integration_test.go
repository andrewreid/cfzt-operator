package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/readiness"
)

const (
	geoHomeSite = "geo-site-home"
	geoPeerSite = "geo-site-peer"
	geoRoundGap = 5 * time.Second
	geoCooldown = 10 * time.Second
)

var _ = Describe("HealthAware geographic failover", func() {
	var (
		fake     *cloudflare.FakeClient
		endpoint *geoIntegrationClient
		now      time.Time
	)

	BeforeEach(func() {
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, geoHomeSite)
		ensureNamespace(ctx, geoPeerSite)
		fake = cloudflare.NewFake()
		fake.AddZone(promotionZoneID, promotionZoneName)
		now = time.Now().UTC().Truncate(time.Second)
		fake.SetFailoverClock(func() time.Time { return now })
		endpoint = &geoIntegrationClient{Client: fake}
	})

	It("drains without changing shared publication and elects the healthy peer before deliberate failback", func() {
		const group = "geo-sustained-failure"
		home := newGeoIntegrationSite(fake, endpoint, geoHomeSite, group, 100, &now)
		peer := newGeoIntegrationSite(fake, endpoint, geoPeerSite, group, 10, &now)
		home.force("bootstrap-geo")
		Expect(home.reconcile().Status.Failover.LastForcePromoteToken).To(BeEmpty())
		observeGeoRound(home, now, true)
		Expect(home.reconcile().Status.Failover.LastForcePromoteToken).To(BeEmpty())
		Expect(home.lease(fake).Owner).To(BeEmpty())
		Expect(fake.DNSWriteCalls()).To(BeZero())
		Expect(endpoint.accessWrites).To(BeZero())
		now = now.Add(geoRoundGap)
		observeGeoRound(home, now, true)
		expectGeoRole(home.reconcile(), rolePrimary, cloudflare.HealthDecisionServing)
		baseline := home.lease(fake)
		checkPromotionPublications(fake, home)
		dnsWrites, accessWrites := fake.DNSWriteCalls(), endpoint.accessWrites

		observeGeoRound(peer, now, false)
		now = now.Add(geoRoundGap)
		observeGeoRound(peer, now, false)
		const peerForce = "force-unhealthy-peer"
		peer.force(peerForce)
		blocked := peer.reconcile()
		expectGeoRole(blocked, roleStandby, cloudflare.HealthDecisionIneligible)
		Expect(blocked.Status.Failover.LastForcePromoteToken).To(BeEmpty())
		Expect(peer.lease(fake).Generation).To(Equal(baseline.Generation))

		observeGeoRound(home, now, false)
		expectGeoRole(home.reconcile(), rolePrimary, cloudflare.HealthDecisionUnknown)
		now = now.Add(geoRoundGap)
		observeGeoRound(home, now, false)
		draining := home.reconcile()
		expectGeoRole(draining, rolePrimary, cloudflare.HealthDecisionDraining)
		assertPromotionCondition(draining, ConditionHealthPromotionReady, metav1.ConditionFalse, reasonHealthFailureSustained)
		assertPromotionCondition(draining, ConditionPublicationReady, metav1.ConditionFalse, ReasonFailoverDraining)
		Expect(home.lease(fake).ExpiresAt).To(Equal(baseline.ExpiresAt))

		By("keeping the same expired lease and shared records when the standby's evidence is stale")
		for range 2 {
			now = now.Add(geoRoundGap)
			observeGeoRound(home, now, true)
			observeGeoRound(peer, now, true)
		}
		expectGeoRole(home.reconcile(), rolePrimary, cloudflare.HealthDecisionDraining)
		Expect(home.lease(fake).ExpiresAt).To(Equal(baseline.ExpiresAt))
		now = time.Unix(baseline.ExpiresAt+2, 0)
		blocked = peer.reconcile()
		expectGeoRole(blocked, roleStandby, cloudflare.HealthDecisionIneligible)
		Expect(blocked.Status.Failover.LastForcePromoteToken).To(BeEmpty())
		Expect(peer.lease(fake).Owner).To(Equal(geoHomeSite))
		expectGeoPublicationUnchanged(fake, endpoint, home, dnsWrites, accessWrites)

		By("publishing only after the healthy peer sees the vacancy and completes the election")
		peer.force("")
		observeGeoRound(peer, now, true)
		now = now.Add(geoRoundGap)
		observeGeoRound(peer, now, true)
		expectGeoRole(peer.reconcile(), roleStandby, cloudflare.HealthDecisionElecting)
		Expect(peer.lease(fake).Owner).To(Equal(geoHomeSite))
		expectGeoPublicationUnchanged(fake, endpoint, home, dnsWrites, accessWrites)
		now = now.Add(geoRoundGap - time.Second)
		expectGeoRole(peer.reconcile(), roleStandby, cloudflare.HealthDecisionElecting)
		expectGeoPublicationUnchanged(fake, endpoint, home, dnsWrites, accessWrites)
		now = now.Add(time.Second)
		expectGeoRole(peer.reconcile(), rolePrimary, cloudflare.HealthDecisionServing)
		peerLease := peer.lease(fake)
		Expect(peerLease.Generation).To(BeNumerically(">", baseline.Generation))
		Expect(peerLease.Owner).To(Equal(geoPeerSite))
		checkPromotionPublications(fake, peer)

		By("keeping the peer primary after the higher-priority home recovers and clears cooldown")
		observeGeoRound(home, now, true)
		now = now.Add(geoRoundGap)
		observeGeoRound(home, now, true)
		cooling := home.reconcile()
		expectGeoRole(cooling, roleStandby, cloudflare.HealthDecisionCooldown)
		Expect(cooling.Status.Failover.CooldownUntil).NotTo(BeNil())
		Expect(cooling.Status.Failover.CooldownUntil.Unix()).To(Equal(peerLease.RenewedAt + int64(geoCooldown/time.Second)))
		now = cooling.Status.Failover.CooldownUntil.Add(time.Second)
		observeGeoRound(home, now, true)
		expectGeoRole(home.reconcile(), roleStandby, cloudflare.HealthDecisionWaiting)
		Expect(home.lease(fake).Generation).To(Equal(peerLease.Generation))
		checkPromotionPublications(fake, peer)

		home.force("deliberate-geo-failback")
		expectGeoRole(home.reconcile(), rolePrimary, cloudflare.HealthDecisionServing)
		Expect(home.lease(fake).Generation).To(BeNumerically(">", peerLease.Generation))
		checkPromotionPublications(fake, home)
	})

	DescribeTable("rechecks uncached evidence after acquisition and on pending cutover retries", func(group string, failGate bool) {
		home := newGeoIntegrationSite(fake, endpoint, geoHomeSite, group, 100, &now)
		peer := newGeoIntegrationSite(fake, endpoint, geoPeerSite, group, 10, &now)
		blockedReason := ReasonFailoverHealthUnknown
		if failGate {
			configureGeoIntegrationGates(home, peer, now)
			blockedReason = ReasonFailoverCutoverBlocked
		}
		home.force("bootstrap-cutover")
		observeGeoRound(home, now, true)
		observeGeoRound(peer, now, true)
		now = now.Add(geoRoundGap)
		observeGeoRound(home, now, true)
		observeGeoRound(peer, now, true)
		current := home.reconcile()
		expectGeoRole(current, rolePrimary, cloudflare.HealthDecisionServing)
		assertPromotionCondition(current, ConditionPublicationReady, metav1.ConditionTrue, ReasonReconciled)
		dnsWrites, accessWrites, confirms := fake.DNSWriteCalls(), endpoint.accessWrites, endpoint.confirms

		peerGeneration := peer.current().Generation
		peer.force("force-while-healthy")
		Expect(peer.current().Generation).To(Equal(peerGeneration))
		endpoint.afterAcquire = func() {
			if failGate {
				peer.setSignal(now.Add(-time.Hour), now)
				return
			}
			latest := peer.current()
			latest.Status.HealthCheck = nil
			Expect(k8sClient.Status().Update(ctx, latest)).To(Succeed())
		}
		current = peer.reconcile()
		Expect(current.Generation).To(Equal(peerGeneration))
		Expect(peer.lease(fake).Owner).To(Equal(geoPeerSite),
			"peer failover=%+v promotion=%+v", current.Status.Failover, current.Status.Promotion)
		assertPromotionCondition(current, ConditionPublicationReady, metav1.ConditionFalse, blockedReason)
		expectGeoPublicationUnchanged(fake, endpoint, home, dnsWrites, accessWrites)
		Expect(endpoint.confirms).To(Equal(confirms))

		current = peer.reconcile()
		assertPromotionCondition(current, ConditionPublicationReady, metav1.ConditionFalse, blockedReason)
		if failGate {
			expectGeoRole(current, rolePrimary, cloudflare.HealthDecisionIneligible)
		} else {
			expectGeoRole(current, rolePrimary, cloudflare.HealthDecisionUnknown)
		}
		expectGeoPublicationUnchanged(fake, endpoint, home, dnsWrites, accessWrites)
		Expect(endpoint.confirms).To(Equal(confirms))

		now = now.Add(geoRoundGap)
		observeGeoRound(peer, now, true)
		now = now.Add(geoRoundGap)
		observeGeoRound(peer, now, true)
		if failGate {
			peer.setSignal(now, now)
		}
		expectGeoRole(peer.reconcile(), rolePrimary, cloudflare.HealthDecisionServing)
		Expect(endpoint.confirms).To(Equal(confirms + 1))
		checkPromotionPublications(fake, peer)
	},
		Entry("health lost mid-acquisition", "geo-unhealthy-cutover", false),
		Entry("gate invalidated mid-acquisition", "geo-gated-cutover", true),
	)
})

func newGeoIntegrationSite(
	fake *cloudflare.FakeClient, endpoint *geoIntegrationClient, name, group string, priority int32, now *time.Time,
) *promotionTestSite {
	GinkgoHelper()
	site := newPromotionSite(fake, nil, name, group, testUUID1, "")
	site.reconciler.geoClock = func() time.Time { return *now }
	site.reconciler.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) {
		return endpoint, nil
	}
	current := site.current()
	current.Spec.Failover = &cfztv1alpha1.FailoverSpec{
		Group: group, PromotionPolicy: cfztv1alpha1.PromotionHealthAware, LeaseSeconds: 30,
		Priority: priority, Cooldown: metav1.Duration{Duration: geoCooldown},
		Health: &cfztv1alpha1.FailoverHealthSpec{
			HealthyFor: metav1.Duration{Duration: geoRoundGap}, UnhealthyFor: metav1.Duration{Duration: geoRoundGap},
		},
	}
	current.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{
		HTTPGet:  cfztv1alpha1.HTTPGetHealthCheck{Path: "/readyz"},
		Interval: metav1.Duration{Duration: geoRoundGap}, Timeout: metav1.Duration{Duration: time.Second},
		SuccessThreshold: 1, FailureThreshold: 1,
	}
	Expect(k8sClient.Update(ctx, current)).To(Succeed())
	return site
}

func configureGeoIntegrationGates(home, peer *promotionTestSite, now time.Time) {
	GinkgoHelper()
	_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
		CRDs: []*apiextensionsv1.CustomResourceDefinition{promotionSignalCRD()},
	})
	Expect(err).NotTo(HaveOccurred())
	evaluator, err := readiness.NewEvaluator(k8sClient, k8sClient.RESTMapper(), []readiness.AllowedResource{{
		APIVersion: promotionSignalAPIVersion, Kind: promotionSignalKind, Resource: promotionSignalResource,
		Namespaces: []string{geoHomeSite, geoPeerSite},
	}})
	Expect(err).NotTo(HaveOccurred())
	for _, site := range []*promotionTestSite{home, peer} {
		site.gateName = "geo-recovery-database"
		site.reconciler.GateEvaluator = evaluator
		current := site.current()
		current.Spec.Failover.ReadinessGates = []cfztv1alpha1.ReadinessGate{{
			APIVersion: promotionSignalAPIVersion, Kind: promotionSignalKind, Name: site.gateName,
			Condition: ConditionReady, MaxAge: metav1.Duration{Duration: 5 * time.Minute},
			MaxDataAge: &metav1.Duration{Duration: 5 * time.Minute},
		}}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		site.setSignal(now, now)
	}
}

// Persist the same health status the probe reconciler would write after a
// successful round or after observing that every managed connector is down.
func observeGeoRound(site *promotionTestSite, now time.Time, healthy bool) {
	GinkgoHelper()
	exposure := site.current()
	tunnel := fetchTunnel(ctx, exposure.Spec.TunnelRef.Name)
	route := routeHashForExposure(tunnel, exposure)
	Expect(route).NotTo(BeEmpty())
	obs := healthObservation{
		Now: now, RouteHash: route, DNSManaged: true, ConnectorsKnown: true, Attempted: true,
	}
	if healthy {
		obs.TunnelReady = true
		obs.ReadyConnectors = 1
		obs.Results = []health.Result{healthySchedulerResult()}
	} else {
		obs.ConnectorsDown = true
		obs.UnknownReason = healthConnectorUnavailable
	}
	applyHealthObservation(exposure, obs)
	Expect(k8sClient.Status().Update(ctx, exposure)).To(Succeed())
}

func expectGeoRole(exposure *cfztv1alpha1.CloudflareExposure, role, decision string) {
	GinkgoHelper()
	Expect(exposure.Status.Failover.Role).To(Equal(role))
	Expect(exposure.Status.Failover.HealthDecision).To(Equal(decision))
}

func expectGeoPublicationUnchanged(
	fake *cloudflare.FakeClient, endpoint *geoIntegrationClient, owner *promotionTestSite, dnsWrites, accessWrites int,
) {
	GinkgoHelper()
	Expect(fake.DNSWriteCalls()).To(Equal(dnsWrites))
	Expect(endpoint.accessWrites).To(Equal(accessWrites))
	checkPromotionPublications(fake, owner)
}

type geoIntegrationClient struct {
	cloudflare.Client
	afterAcquire func()
	accessWrites int
	confirms     int
}

func (c *geoIntegrationClient) Failover() cloudflare.Failover {
	return geoIntegrationFailover{Failover: c.Client.Failover(), client: c}
}

func (c *geoIntegrationClient) AccessApplications() cloudflare.AccessApplications {
	return geoIntegrationAccess{AccessApplications: c.Client.AccessApplications(), client: c}
}

type geoIntegrationFailover struct {
	cloudflare.Failover
	client *geoIntegrationClient
}

func (f geoIntegrationFailover) Decide(ctx context.Context, in cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	state, err := f.Failover.Decide(ctx, in)
	if err == nil && state.Action == cloudflare.FailoverAcquire && f.client.afterAcquire != nil {
		afterAcquire := f.client.afterAcquire
		f.client.afterAcquire = nil
		afterAcquire()
	}
	return state, err
}

func (f geoIntegrationFailover) Confirm(ctx context.Context, in cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	f.client.confirms++
	return f.Failover.Confirm(ctx, in)
}

type geoIntegrationAccess struct {
	cloudflare.AccessApplications
	client *geoIntegrationClient
}

func (a geoIntegrationAccess) Create(
	ctx context.Context, input cloudflare.AccessApplicationInput,
) (*cloudflare.AccessApplication, error) {
	a.client.accessWrites++
	return a.AccessApplications.Create(ctx, input)
}

func (a geoIntegrationAccess) Update(
	ctx context.Context, id string, input cloudflare.AccessApplicationInput,
) (*cloudflare.AccessApplication, error) {
	a.client.accessWrites++
	return a.AccessApplications.Update(ctx, id, input)
}

func (a geoIntegrationAccess) Delete(ctx context.Context, id string) error {
	a.client.accessWrites++
	return a.AccessApplications.Delete(ctx, id)
}
