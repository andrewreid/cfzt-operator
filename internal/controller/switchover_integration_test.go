package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

var _ = Describe("CloudflareFailoverRequest switchover", func() {
	BeforeEach(func() {
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, geoHomeSite)
		ensureNamespace(ctx, geoPeerSite)
	})

	It("replays lost responses and switches both directions with a new request for failback", func() {
		f := newSwitchoverFixture("switch-both-directions", nil)
		original := f.home.lease(f.fake)
		sharedIDs := f.publications(f.home)
		request := f.newRequest(f.home, f.peer)
		request.endpoint.loseResponse = cloudflare.SwitchoverStart
		request.endpoint.beforeFirstStart = func(in cloudflare.SwitchoverInput) {
			persisted := request.current()
			Expect(persisted.Finalizers).NotTo(BeEmpty())
			Expect(persisted.Status.Phase).To(Equal(cfztv1alpha1.FailoverRequestPending))
			Expect(persisted.Status.SourceSite).To(Equal(geoHomeSite))
			Expect(persisted.Status.ExposureUID).To(Equal(string(f.home.exposure.UID)))
			Expect(persisted.Status.SourceTunnelID).To(Equal(f.home.tunnelID))
			Expect(persisted.Status.SourceGeneration).To(Equal(original.Generation))
			Expect(persisted.Status.Hostname).To(Equal(f.home.hostname()))
			Expect(persisted.Status.Group).To(Equal(f.home.exposure.Spec.Failover.Group))
			Expect(persisted.Status.ConfigurationFingerprint).To(Equal(f.home.current().Status.Promotion.ConfigurationFingerprint))
			Expect(persisted.Status.Deadline.Time).To(Equal(persisted.CreationTimestamp.Add(30 * time.Second)))
			Expect(in.RequestID).To(Equal(string(persisted.UID)))
			Expect(in.DeadlineMillis).To(Equal(persisted.Status.Deadline.UnixMilli()))
		}
		Eventually(func(g Gomega) {
			g.Expect(request.reconcile()).To(Succeed())
			g.Expect(request.endpoint.calls).To(HaveLen(1))
		}).Should(Succeed())
		Expect(request.current().Status.Phase).To(Equal(cfztv1alpha1.FailoverRequestPending))
		Expect(request.endpoint.lastState.Phase).To(Equal(cloudflare.SwitchoverAwaitingTarget))
		Expect(f.home.lease(f.fake).Generation).To(Equal(original.Generation))
		Expect(f.publications(f.home)).To(Equal(sharedIDs))

		f.fake.SetSwitchoverEndpointVerification(geoPeerSite, false)
		expectGeoRole(f.peer.reconcile(), rolePrimary, cloudflare.HealthDecisionServing)
		target := f.peer.lease(f.fake)
		Expect(target.Generation).To(Equal(original.Generation + 1))
		Expect(f.publications(f.peer)).To(Equal(sharedIDs))
		f.nextProbeRound()
		expectGeoRole(f.home.reconcile(), roleStandby, cloudflare.HealthDecisionCooldown)

		verifying := request.advanceTo(cfztv1alpha1.FailoverRequestVerifying)
		Expect(request.endpoint.calls).To(HaveLen(2))
		poll := request.endpoint.calls[0]
		poll.Action = cloudflare.SwitchoverPoll
		Expect(request.endpoint.calls[1]).To(Equal(poll))
		Expect(verifying.Status.TargetTunnelID).To(Equal(f.peer.tunnelID))
		Expect(verifying.Status.TargetGeneration).To(Equal(target.Generation))
		Expect(meta.IsStatusConditionTrue(verifying.Status.Conditions, ConditionReady)).To(BeFalse())
		Expect(verifying.Status.CompletedAt).To(BeNil())
		f.fake.SetSwitchoverEndpointVerification(geoPeerSite, true)
		request.endpoint.loseResponse = cloudflare.SwitchoverPoll
		Expect(request.reconcile()).To(Succeed())
		Expect(request.current().Status.Phase).To(Equal(cfztv1alpha1.FailoverRequestVerifying))
		Expect(request.endpoint.lastState.Phase).To(Equal(cloudflare.SwitchoverSucceeded))
		verified := request.advanceTo(cfztv1alpha1.FailoverRequestSucceeded)
		expectSwitchoverSuccess(verified, f.peer, target.Generation)
		Expect(f.peer.lease(f.fake).Generation).To(Equal(target.Generation))

		// The recovered higher-priority site remains a standby until a new
		// request from the current primary names it as the destination.
		expectGeoRole(f.home.reconcile(), roleStandby, cloudflare.HealthDecisionCooldown)
		reverse := f.newRequest(f.peer, f.home)
		Expect(reverse.key.Namespace).To(Equal(geoPeerSite))
		reverse.advanceTo(cfztv1alpha1.FailoverRequestAwaitingTarget)
		f.nextProbeRound()
		expectGeoRole(f.home.reconcile(), rolePrimary, cloudflare.HealthDecisionServing)
		target = f.home.lease(f.fake)
		Expect(target.Generation).To(Equal(verified.Status.TargetGeneration + 1))
		expectSwitchoverSuccess(reverse.advanceTo(cfztv1alpha1.FailoverRequestSucceeded), f.home, target.Generation)
		Expect(request.current().Status).To(Equal(verified.Status))
		Expect(f.publications(f.home)).To(Equal(sharedIDs))
	})

	It("verifies a target that learns about the switchover near the thirty-second deadline", func() {
		f := newSwitchoverFixture("switch-late-target", func(f *switchoverFixture) {
			for _, site := range []*promotionTestSite{f.home, f.peer} {
				current := site.current()
				current.Spec.Failover.LeaseSeconds = 60
				Expect(k8sClient.Update(ctx, current)).To(Succeed())
			}
		})
		expectGeoRole(f.peer.reconcile(), roleStandby, cloudflare.HealthDecisionWaiting)
		start := f.now
		sourceLease := f.home.lease(f.fake)
		request := f.newRequest(f.home, f.peer)
		request.advanceTo(cfztv1alpha1.FailoverRequestAwaitingTarget)

		// Run the primary at its lease and freshness deadlines as well as
		// on probe updates so its publication grant stays valid.
		probeAt, primaryAt := start.Add(geoRoundGap), start.Add(geographicPollInterval)
		pollAt := start.Add(4 * geoRoundGap)
		primaryRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.home.exposure)}
		for f.now.Before(pollAt) {
			f.now = probeAt
			if primaryAt.Before(f.now) {
				f.now = primaryAt
			}
			probeUpdated := f.now.Equal(probeAt)
			if probeUpdated {
				observeGeoRound(f.home, f.now, true)
				observeGeoRound(f.peer, f.now, true)
				expectGeoRole(f.peer.reconcile(), roleStandby, cloudflare.HealthDecisionWaiting)
				probeAt = probeAt.Add(geoRoundGap)
			}
			if probeUpdated || f.now.Equal(primaryAt) {
				result, err := f.home.reconciler.Reconcile(ctx, primaryRequest)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(BeNumerically(">", time.Duration(0)))
				next := f.now.Add(result.RequeueAfter)
				if f.now.Equal(primaryAt) || next.Before(primaryAt) {
					primaryAt = next
				}
			}
		}
		Expect(f.home.lease(f.fake).Generation).To(Equal(sourceLease.Generation))
		poll, err := request.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: request.key})
		Expect(err).NotTo(HaveOccurred())
		Expect(request.current().Status.Phase).To(Equal(cfztv1alpha1.FailoverRequestAwaitingTarget))
		Expect(poll.RequeueAfter).To(Equal(time.Second))

		f.now = start.Add(geographicStandbyInterval)
		Expect(f.now.Before(request.current().Status.Deadline.Time)).To(BeTrue())
		expectGeoRole(f.peer.reconcile(), rolePrimary, cloudflare.HealthDecisionServing)
		target := f.peer.lease(f.fake)
		expectSwitchoverSuccess(request.advanceTo(cfztv1alpha1.FailoverRequestSucceeded), f.peer, target.Generation)
	})

	It("keeps the original lease and publication when source endpoint verification fails", func() {
		f := newSwitchoverFixture("switch-source-proof", nil)
		before := f.home.lease(f.fake)
		sharedIDs := f.publications(f.home)
		f.fake.SetSwitchoverEndpointVerification(geoHomeSite, false)
		request := f.newRequest(f.home, f.peer)
		failed := request.advanceTo(cfztv1alpha1.FailoverRequestFailed)
		Expect(failed.Status.Reason).To(Equal("SourceVerificationFailed"))
		Expect(failed.Status.CompletedAt).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(failed.Status.Conditions, ConditionReady)).To(BeFalse())
		f.peer.reconcile()
		Expect(f.peer.lease(f.fake).Generation).To(Equal(before.Generation))
		Expect(f.peer.lease(f.fake).Owner).To(Equal(geoHomeSite))
		Expect(f.publications(f.home)).To(Equal(sharedIDs))
	})

	DescribeTable("times out before an ineligible target can acquire", func(group string, prepare, invalidate func(*switchoverFixture)) {
		f := newSwitchoverFixture(group, prepare)
		before := f.home.lease(f.fake)
		sharedIDs := f.publications(f.home)
		request := f.newRequest(f.home, f.peer)
		pending := request.advanceTo(cfztv1alpha1.FailoverRequestAwaitingTarget)
		if invalidate != nil {
			invalidate(f)
		}
		Expect(f.peer.reconcile().Status.Failover.Role).To(Equal(roleStandby))
		Expect(f.peer.lease(f.fake).Generation).To(Equal(before.Generation))
		f.now = pending.Status.Deadline.Add(time.Second)
		timedOut := request.advanceTo(cfztv1alpha1.FailoverRequestTimedOut)
		Expect(timedOut.Status.TargetGeneration).To(BeZero())
		Expect(timedOut.Status.CompletedAt).NotTo(BeNil())
		Expect(f.publications(f.home)).To(Equal(sharedIDs))
	},
		Entry("maintenance exclusion", "switch-maintenance", func(f *switchoverFixture) {
			peer := f.peer.current()
			peer.Spec.Failover.Maintenance = true
			Expect(k8sClient.Update(ctx, peer)).To(Succeed())
		}, nil),
		Entry("stale readiness evidence", "switch-stale-gate", func(f *switchoverFixture) {
			configureGeoIntegrationGates(f.home, f.peer, f.now)
		}, func(f *switchoverFixture) {
			f.peer.setSignal(f.now.Add(-time.Hour), f.now)
		}),
		Entry("different Access policy", "switch-different-access", func(f *switchoverFixture) {
			peer := f.peer.current()
			peer.Spec.Access.Applications[0].Policies[0].PolicyRef.UUID = testUUID2
			Expect(k8sClient.Update(ctx, peer)).To(Succeed())
		}, nil),
	)

	It("records uncertainty when the destination cannot be verified before the deadline", func() {
		f := newSwitchoverFixture("switch-unverified-target", nil)
		sharedIDs := f.publications(f.home)
		request := f.newRequest(f.home, f.peer)
		request.advanceTo(cfztv1alpha1.FailoverRequestAwaitingTarget)
		f.fake.SetSwitchoverEndpointVerification(geoPeerSite, false)
		expectGeoRole(f.peer.reconcile(), rolePrimary, cloudflare.HealthDecisionServing)
		verifying := request.advanceTo(cfztv1alpha1.FailoverRequestVerifying)
		f.now = verifying.Status.Deadline.Add(time.Second)
		uncertain := request.advanceTo(cfztv1alpha1.FailoverRequestUncertain)
		Expect(uncertain.Status.TargetGeneration).To(Equal(verifying.Status.TargetGeneration))
		Expect(uncertain.Status.CompletedAt).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(uncertain.Status.Conditions, ConditionReady)).To(BeFalse())
		Expect(f.home.lease(f.fake).Owner).To(Equal(geoPeerSite))
		Expect(f.publications(f.peer)).To(Equal(sharedIDs))
	})

	It("cancels an awaiting request on deletion before releasing its finalizer", func() {
		f := newSwitchoverFixture("switch-cancel-waiting", nil)
		before := f.home.lease(f.fake)
		sharedIDs := f.publications(f.home)
		request := f.newRequest(f.home, f.peer)
		pending := request.advanceTo(cfztv1alpha1.FailoverRequestAwaitingTarget)
		Expect(k8sClient.Delete(ctx, pending)).To(Succeed())
		deleted := request.current()
		Expect(deleted.DeletionTimestamp.IsZero()).To(BeFalse())
		Expect(deleted.Finalizers).NotTo(BeEmpty())
		Eventually(func(g Gomega) {
			g.Expect(request.reconcile()).To(Succeed())
			err := k8sClient.Get(ctx, request.key, &cfztv1alpha1.CloudflareFailoverRequest{})
			g.Expect(err).To(MatchError(apierrors.IsNotFound, "request deleted"))
		}).Should(Succeed())
		Expect(request.endpoint.calls).NotTo(BeEmpty())
		Expect(request.endpoint.calls[len(request.endpoint.calls)-1].Action).To(Equal(cloudflare.SwitchoverCancel))
		Expect(request.endpoint.lastState.Phase).To(Equal(cloudflare.SwitchoverCancelled))
		expectGeoRole(f.peer.reconcile(), roleStandby, cloudflare.HealthDecisionWaiting)
		Expect(f.peer.lease(f.fake).Generation).To(Equal(before.Generation))
		Expect(f.publications(f.home)).To(Equal(sharedIDs))
	})
})

type switchoverFixture struct {
	fake       *cloudflare.FakeClient
	home, peer *promotionTestSite
	now        time.Time
}

func newSwitchoverFixture(group string, prepare func(*switchoverFixture)) *switchoverFixture {
	GinkgoHelper()
	f := &switchoverFixture{fake: cloudflare.NewFake(), now: time.Now().UTC().Truncate(time.Second)}
	f.fake.AddZone(promotionZoneID, promotionZoneName)
	f.fake.SetFailoverClock(func() time.Time { return f.now })
	endpoint := &geoIntegrationClient{Client: f.fake}
	f.home = newGeoIntegrationSite(f.fake, endpoint, geoHomeSite, group, 100, &f.now)
	f.peer = newGeoIntegrationSite(f.fake, endpoint, geoPeerSite, group, 10, &f.now)
	if prepare != nil {
		prepare(f)
	}
	f.home.force("switchover-test-bootstrap")
	for _, now := range []time.Time{f.now, f.now.Add(geoRoundGap)} {
		f.now = now
		observeGeoRound(f.home, f.now, true)
		observeGeoRound(f.peer, f.now, true)
	}
	expectGeoRole(f.home.reconcile(), rolePrimary, cloudflare.HealthDecisionServing)
	return f
}

func (f *switchoverFixture) nextProbeRound() {
	f.now = f.now.Add(geoRoundGap)
	observeGeoRound(f.home, f.now, true)
	observeGeoRound(f.peer, f.now, true)
}

type switchoverPublicationIDs struct {
	dns, access string
}

func (f *switchoverFixture) publications(owner *promotionTestSite) switchoverPublicationIDs {
	GinkgoHelper()
	dns, err := f.fake.DNSRecords().List(ctx, promotionZoneID, owner.hostname(), testCNAMERecordType)
	Expect(err).NotTo(HaveOccurred())
	Expect(dns).To(HaveLen(1))
	Expect(dns[0].Content).To(Equal(owner.tunnelID + ".cfargotunnel.com"))
	apps, err := f.fake.AccessApplications().List(ctx, owner.hostname())
	Expect(err).NotTo(HaveOccurred())
	Expect(apps).To(HaveLen(1))
	Expect(apps[0].PolicyUUIDs).To(Equal([]string{testUUID1}))
	return switchoverPublicationIDs{dns: dns[0].ID, access: apps[0].ID}
}

func (f *switchoverFixture) newRequest(source, destination *promotionTestSite) *switchoverTestRequest {
	GinkgoHelper()
	request := &cfztv1alpha1.CloudflareFailoverRequest{
		Name:      source.exposure.Name,
		Namespace: source.exposure.Namespace,
		Spec: cfztv1alpha1.CloudflareFailoverRequestSpec{
			ExposureRef: corev1.LocalObjectReference{Name: source.exposure.Name},
			Operation:   cfztv1alpha1.FailoverOperationSwitchover,
			TargetSite:  destination.reconciler.SiteID,
			Timeout:     metav1.Duration{Duration: 30 * time.Second},
		},
	}
	Expect(k8sClient.Create(ctx, request)).To(Succeed())
	endpoint := &switchoverTestEndpoint{Client: f.fake}
	base := source.reconciler.Base
	base.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) { return endpoint, nil }
	return &switchoverTestRequest{
		key: client.ObjectKeyFromObject(request), endpoint: endpoint,
		reconciler: &CloudflareFailoverRequestReconciler{
			Base: base, APIReader: k8sClient, SiteID: source.reconciler.SiteID,
			clock: func() time.Time { return f.now },
		},
	}
}

type switchoverTestRequest struct {
	key        client.ObjectKey
	endpoint   *switchoverTestEndpoint
	reconciler *CloudflareFailoverRequestReconciler
}

func (r *switchoverTestRequest) current() *cfztv1alpha1.CloudflareFailoverRequest {
	GinkgoHelper()
	request := &cfztv1alpha1.CloudflareFailoverRequest{}
	Expect(k8sClient.Get(ctx, r.key, request)).To(Succeed())
	return request
}

func (r *switchoverTestRequest) advanceTo(phase string) *cfztv1alpha1.CloudflareFailoverRequest {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(r.reconcile()).To(Succeed())
		g.Expect(r.current().Status.Phase).To(Equal(phase))
	}).Should(Succeed())
	return r.current()
}

func (r *switchoverTestRequest) reconcile() error {
	_, err := r.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: r.key})
	return err
}

func expectSwitchoverSuccess(request *cfztv1alpha1.CloudflareFailoverRequest, target *promotionTestSite, generation int64) {
	GinkgoHelper()
	Expect(request.Status.ObservedGeneration).To(Equal(request.Generation))
	Expect(request.Status.TargetGeneration).To(Equal(generation))
	Expect(request.Status.TargetTunnelID).To(Equal(target.tunnelID))
	Expect(request.Status.CompletedAt).NotTo(BeNil())
	Expect(meta.IsStatusConditionTrue(request.Status.Conditions, ConditionReady)).To(BeTrue())
}

type switchoverTestEndpoint struct {
	cloudflare.Client
	beforeFirstStart func(cloudflare.SwitchoverInput)
	loseResponse     string
	calls            []cloudflare.SwitchoverInput
	lastState        *cloudflare.SwitchoverState
}

func (c *switchoverTestEndpoint) Failover() cloudflare.Failover {
	return switchoverTestFailover{Failover: c.Client.Failover(), endpoint: c}
}

type switchoverTestFailover struct {
	cloudflare.Failover
	endpoint *switchoverTestEndpoint
}

func (f switchoverTestFailover) Switchover(ctx context.Context, in cloudflare.SwitchoverInput) (*cloudflare.SwitchoverState, error) {
	c := f.endpoint
	if c.beforeFirstStart != nil && in.Action == cloudflare.SwitchoverStart {
		c.beforeFirstStart(in)
		c.beforeFirstStart = nil
	}
	c.calls = append(c.calls, in)
	state, err := f.Failover.Switchover(ctx, in)
	c.lastState = state
	if err == nil && in.Action == c.loseResponse {
		c.loseResponse = ""
		return nil, cloudflare.ErrUnavailable
	}
	return state, err
}
