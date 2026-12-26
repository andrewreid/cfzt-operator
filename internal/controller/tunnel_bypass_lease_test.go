package controller

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

var _ = Describe("Conditional Bypass lease recovery", func() {
	const accessBlockedField = "AccessBlocked"
	var (
		ctx         context.Context
		fakeCF      *cloudflare.FakeClient
		coordinator *bypassLeaseTestClient
		tunnels     *CloudflareTunnelReconciler
		exposures   *CloudflareExposureReconciler
	)

	BeforeEach(func() {
		ctx = context.Background()
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, exposureTestNamespace)
		fakeCF = cloudflare.NewFake()
		fakeCF.AddZone(pathAccessZone, testZoneName)
		coordinator = &bypassLeaseTestClient{Client: fakeCF}
		factory := newFakeCloudflareClient(indexedClient, fakeCF)
		base := Base{Client: indexedClient, Scheme: indexedClient.Scheme(), Recorder: newTestRecorder(),
			NewCloudflareClient: func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
				_, err := factory(ctx, ref)
				return coordinator, err
			},
		}
		tunnels = &CloudflareTunnelReconciler{Base: base, APIReader: k8sClient}
		exposures = &CloudflareExposureReconciler{Base: base, APIReader: k8sClient, SiteID: "bypass-home"}
	})

	startPrimary := func(name string, profiled bool) (*cfztv1alpha1.CloudflareTunnel, *cfztv1alpha1.CloudflareExposure) {
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := nativePathExposure(name, tunnel.Name)
		policy, err := fakeCF.AccessPolicies().Create(ctx, cloudflare.AccessPolicyInput{
			Decision: cloudflare.AccessDecisionBypass, Include: []cloudflare.AccessRule{{GeoCountryCode: "AU"}},
		})
		Expect(err).NotTo(HaveOccurred())
		exposure.Spec.Access = cfztv1alpha1.AccessSpec{Enabled: true, Policies: pathBindings(policy.ID)}
		exposure.Spec.Access.Policies[0].Bypass = true
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: name, LeaseSeconds: 30}
		if profiled {
			profile := &cfztv1alpha1.CloudflareExposureProfile{
				Name: name, Namespace: exposure.Namespace,
				Spec: cfztv1alpha1.CloudflareExposureProfileSpec{Origin: &cfztv1alpha1.ExposureProfileOrigin{
					Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: time.Second}},
				}},
			}
			Expect(k8sClient.Create(ctx, profile)).To(Succeed())
			exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		exposure = fetchExposure(ctx, name)
		Expect(exposure.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(tunnelRouteForExposure(fetchTunnel(ctx, tunnel.Name), exposure)).To(HaveField(accessBlockedField, false))
		return tunnel, exposure
	}

	renameOnPeer := func(exposure *cfztv1alpha1.CloudflareExposure) {
		peer := readyTunnel(ctx, tunnels, exposure.Name+"-peer", exposure.Name+"-peer")
		fakeCF.SetFailoverClock(func() time.Time { return time.Now().Add(time.Minute) })
		scope := exposureScope(exposure, peer.Status.TunnelId)
		scope.UID = "peer-exposure"
		peerLease, err := fakeCF.Failover().Decide(cloudflare.WithScope(ctx, scope), cloudflare.FailoverInput{
			SiteID: "bypass-peer", LeaseSeconds: 30,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(peerLease.Action).To(Equal(cloudflare.FailoverAcquire))
		scope.Generation = peerLease.Generation
		apps, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(apps).To(HaveLen(1))
		app := apps[0]
		_, err = fakeCF.AccessApplications().Update(cloudflare.WithScope(ctx, scope), app.ID, cloudflare.AccessApplicationInput{
			Name: app.Name + " on peer", Domains: app.Domains, PolicyUUIDs: app.PolicyUUIDs, Tags: app.Tags,
		})
		Expect(err).NotTo(HaveOccurred())
		coordinator.revokedAppID = app.ID
	}

	expectRecovered := func(tunnel *cfztv1alpha1.CloudflareTunnel, exposure, sibling *cfztv1alpha1.CloudflareExposure) {
		latest := fetchTunnel(ctx, tunnel.Name)
		Expect(latest.Status.PendingIngressDocHash).To(BeEmpty())
		Expect(tunnelRouteForExposure(latest, exposure)).To(HaveField(accessBlockedField, true))
		Expect(tunnelRouteForExposure(latest, sibling)).NotTo(BeNil())
		document, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(document.Ingress).To(ContainElement(cloudflare.IngressRule{Hostname: exposure.Spec.Hostname, Service: cloudflare.UnavailableService}))
		Expect(document.Ingress).NotTo(ContainElement(HaveField("AccessBypass", true)))
	}

	DescribeTable("revokes the old approval while waiting for sibling ingress", func(name string, profiled bool) {
		tunnel, exposure := startPrimary(name, profiled)
		if !profiled {
			exposure.Status.Failover.LeaseOwner = ""
			Expect(k8sClient.Status().Update(ctx, exposure)).To(Succeed())
		}
		renameOnPeer(exposure)
		sibling := createExposure(ctx, name+"-sibling", tunnel.Name, name+"-sibling.example.com", false)
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure, sibling)

		By("keeping the accepted document during a transient lease read failure")
		coordinator.inspectErr = cloudflare.ErrUnavailable
		_, err := tunnels.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(errors.Is(err, cloudflare.ErrAccessPending)).To(BeTrue())
		Expect(errors.Is(err, cloudflare.ErrUnavailable)).To(BeTrue())
		latest := fetchTunnel(ctx, tunnel.Name)
		Expect(latest.Status.PendingIngressDocHash).NotTo(BeEmpty())
		Expect(tunnelRouteForExposure(latest, exposure)).To(HaveField(accessBlockedField, false))
		_, err = exposures.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(exposure)})
		Expect(errors.Is(err, cloudflare.ErrUnavailable)).To(BeTrue())
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())

		By("clearing stale approval before the usual ingress waiting branches")
		coordinator.inspectErr = nil
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, fetchExposure(ctx, exposure.Name), sibling)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectRecovered(tunnel, exposure, sibling)
	},
		Entry("with a non-HealthAware profile", "bypass-profile-lease", true),
		Entry("after the recorded lease owner was cleared", "bypass-unknown-lease", false),
	)

	It("recovers a rejected replay even when a duplicate hostname prevents a new path plan", func() {
		const name = "bypass-duplicate-lease"
		tunnel, exposure := startPrimary(name, false)
		renameOnPeer(exposure)
		duplicate := createExposure(ctx, name+"-duplicate", tunnel.Name, exposure.Spec.Hostname, false)
		sibling := createExposure(ctx, name+"-sibling", tunnel.Name, name+"-sibling.example.com", false)
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure, duplicate, sibling)

		result, err := tunnels.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(immediateRequeueDelay))
		Expect(coordinator.rejections).To(Equal(1))
		latest := fetchTunnel(ctx, tunnel.Name)
		Expect(latest.Status.PendingIngressDocHash).To(BeEmpty())
		Expect(tunnelRouteForExposure(latest, exposure)).To(HaveField(accessBlockedField, true))
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())

		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectRecovered(tunnel, exposure, sibling)
		Expect(k8sClient.Delete(ctx, duplicate)).To(Succeed())
		Eventually(func() []cfztv1alpha1.CloudflareExposure {
			all, err := tunnels.referencingExposures(ctx, tunnel.Name)
			Expect(err).NotTo(HaveOccurred())
			return all
		}).Should(HaveLen(2))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectRecovered(tunnel, exposure, sibling)
		Expect(coordinator.rejections).To(Equal(1))
	})
})

type bypassLeaseTestClient struct {
	cloudflare.Client
	revokedAppID string
	inspectErr   error
	rejections   int
}

func (c *bypassLeaseTestClient) Configurations() cloudflare.Configurations {
	return revokedBypassConfigurations{Configurations: c.Client.Configurations(), coordinator: c}
}

func (c *bypassLeaseTestClient) Failover() cloudflare.Failover {
	return bypassLeaseInspect{Failover: c.Client.Failover(), err: c.inspectErr}
}

type revokedBypassConfigurations struct {
	cloudflare.Configurations
	coordinator *bypassLeaseTestClient
}

func (c revokedBypassConfigurations) Update(ctx context.Context, tunnelID string, config cloudflare.TunnelConfiguration) error {
	for _, rule := range config.Ingress {
		if rule.AccessBypass && rule.AccessAppID == c.coordinator.revokedAppID {
			c.coordinator.rejections++
			return cloudflare.ErrAccessPending
		}
	}
	return c.Configurations.Update(ctx, tunnelID, config)
}

type bypassLeaseInspect struct {
	cloudflare.Failover
	err error
}

func (f bypassLeaseInspect) Inspect(ctx context.Context, in cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.Failover.Inspect(ctx, in)
}
