package controller

import (
	"context"
	"errors"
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
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

const (
	pathAccessZone = "path-access-zone"
	publicPathName = "public-page"
	publicPath     = "/api/public"
)

var _ = Describe("Protected native path publication", func() {
	var (
		ctx       context.Context
		fakeCF    *cloudflare.FakeClient
		tunnels   *CloudflareTunnelReconciler
		exposures *CloudflareExposureReconciler
		policies  *CloudflareAccessPolicyReconciler
	)

	BeforeEach(func() {
		ctx = context.Background()
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, exposureTestNamespace)
		fakeCF = cloudflare.NewFake()
		fakeCF.AddZone(pathAccessZone, testZoneName)
		base := Base{Client: indexedClient, Scheme: indexedClient.Scheme(), Recorder: newTestRecorder(),
			NewCloudflareClient: newFakeCloudflareClient(indexedClient, fakeCF)}
		tunnels = &CloudflareTunnelReconciler{Base: base, APIReader: k8sClient}
		exposures = &CloudflareExposureReconciler{Base: base, APIReader: k8sClient, SiteID: "path-site"}
		policies = &CloudflareAccessPolicyReconciler{Base: base, APIReader: k8sClient}
	})

	newExposure := func(name string, tunnel *cfztv1alpha1.CloudflareTunnel) *cfztv1alpha1.CloudflareExposure {
		exposure := nativePathExposure(name, tunnel.Name)
		exposure.Spec.Access = cfztv1alpha1.AccessSpec{Enabled: true, Policies: pathBindings(testUUID1)}
		exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Policies: pathBindings(testUUID2)}
		return exposure
	}
	fetchRoute := func(tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure) *cfztv1alpha1.RouteStatus {
		route := tunnelRouteForExposure(fetchTunnel(ctx, tunnel.Name), exposure)
		Expect(route).NotTo(BeNil())
		return route
	}
	expectBlocked := func(tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure) {
		document, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(document.Ingress).To(Equal([]cloudflare.IngressRule{
			{Hostname: exposure.Spec.Hostname, Service: cloudflare.UnavailableService},
			{Service: tunnelconfig.CatchAllService},
		}))
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeTrue())
	}
	confirm := func(tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure) *cfztv1alpha1.CloudflareExposure {
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, fetchExposure(ctx, exposure.Name))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		return fetchExposure(ctx, exposure.Name)
	}

	It("blocks routed ingress until the profile and prefix identity providers are verified", func() {
		const name = "path-access-identity-providers"
		now := time.Now()
		exposures.geoClock = func() time.Time { return now }
		tunnels.tunnelClock = func() time.Time { return now }
		tunnel := readyTunnel(ctx, tunnels, name, name)
		fakeCF.AddIdentityProvider(testUUID1, testKanidmName)
		fakeCF.AddIdentityProvider(testUUID2, testOtherIDP)
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: name,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
				Access: &cfztv1alpha1.ExposureProfileAccess{
					Authentication: testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, true),
				},
			},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		exposure := newExposure(name, tunnel)
		exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
		exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{
			Authentication: testAuthentication(cfztv1alpha1.IdentityProviderRef{UUID: testUUID2}, false),
		}
		exposure.Spec.Routes = append(exposure.Spec.Routes, pathAdmissionRoute(publicPathName, cfztv1alpha1.RouteMatch{PathPrefix: publicPath}))
		exposure.Spec.Routes[len(exposure.Spec.Routes)-1].Access = &cfztv1alpha1.RouteAccessSpec{Public: true}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())

		exposure = confirm(tunnel, exposure)
		Expect(exposure.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		firstHash := exposure.Status.Cloudflare.RoutesAccessHash
		published, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(published).To(HaveLen(3))
		Expect(published).To(ContainElement(And(
			HaveField("Domain", exposure.Spec.Hostname),
			HaveField("Authentication", &cloudflare.AccessAuthentication{AllowedIdPs: []string{testUUID1}, InstantAuth: true}),
		)))
		Expect(published).To(ContainElement(And(
			HaveField("Domain", exposure.Spec.Hostname+testNativePathAPIMatch),
			HaveField("Authentication", &cloudflare.AccessAuthentication{AllowedIdPs: []string{testUUID2}}),
			HaveField("PolicyUUIDs", []string{testUUID1}),
		)))
		Expect(published).To(ContainElement(And(
			HaveField("Domain", exposure.Spec.Hostname+publicPath),
			HaveField("Authentication", BeNil()),
			HaveField("Public", true),
		)))

		By("preserving the accepted route when the provider API is throttled")
		factory := exposures.NewCloudflareClient
		exposures.NewCloudflareClient = func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return failingIdentityProviderClient{Client: cfClient, err: cloudflare.ErrRateLimited}, err
		}
		_, err = exposures.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)})
		Expect(errors.Is(err, cloudflare.ErrRateLimited)).To(BeTrue())
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		exposures.NewCloudflareClient = factory

		By("blocking an unresolved provider and re-verifying when it returns with a different ID")
		writes := fakeCF.DNSWriteCalls()
		fakeCF.RemoveIdentityProvider(testUUID1)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		Expect(meta.FindStatusCondition(fetchExposure(ctx, exposure.Name).Status.Conditions, ConditionReady).Reason).To(Equal(ReasonIdentityProvidersUnresolved))

		fakeCF.AddIdentityProvider(testRouteAuthID, testKanidmName)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		approved := fetchExposure(ctx, exposure.Name)
		Expect(approved.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(approved.Status.Cloudflare.RoutesAccessHash).NotTo(Equal(firstHash))
		Expect(fakeCF.DNSWriteCalls()).To(Equal(writes))

		By("refusing to open with drift after approval")
		var rootID string
		for _, app := range approved.Status.Cloudflare.AccessApplications {
			if app.Name == fallbackHealthName {
				rootID = app.AppID
			}
		}
		Expect(rootID).NotTo(BeEmpty())
		Expect(fakeCF.SetAccessApplicationAuthentication(rootID, nil)).To(Succeed())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		reconcileExposure(ctx, exposures, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
	})

	It("verifies the named regional Bypass in a mixed policy list and blocks on confirmed live drift", func() {
		const name = "path-access-conditional-bypass"
		now := time.Now()
		exposures.geoClock = func() time.Time { return now }
		tunnel := readyTunnel(ctx, tunnels, name, name)
		regional := createAccessPolicy(ctx, name, "")
		regional.Spec.Decision = cloudflare.AccessDecisionBypass
		regional.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{GeoCountryCode: "AU"}}
		Expect(k8sClient.Update(ctx, regional)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, regional.Name)
		regional = fetchAccessPolicy(ctx, regional.Name)
		allow := createAccessPolicy(ctx, name+"-allow", "")
		reconcileAccessPolicy(ctx, policies, allow.Name)
		allow = fetchAccessPolicy(ctx, allow.Name)
		allowID := allow.Status.PolicyId
		serviceAuth, err := fakeCF.AccessPolicies().Create(ctx, cloudflare.AccessPolicyInput{Decision: "non_identity"})
		Expect(err).NotTo(HaveOccurred())
		deny, err := fakeCF.AccessPolicies().Create(ctx, cloudflare.AccessPolicyInput{Decision: "deny"})
		Expect(err).NotTo(HaveOccurred())

		exposure := newExposure(name, tunnel)
		exposure.Spec.Access.Policies = pathBindings(deny.ID)
		exposure.Spec.Origin = exposure.Spec.Routes[0].Origin.DeepCopy()
		exposure.Spec.Routes[0].Access.Policies = []cfztv1alpha1.AccessApplicationPolicyBinding{
			{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: allowID}},
			{PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: regional.Name}, Bypass: true},
			{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: serviceAuth.ID}},
		}
		sibling := exposure.Spec.Routes[0].DeepCopy()
		sibling.Name, sibling.Match.PathPrefix = "sibling", "/other"
		sibling.Access = nil
		exposure.Spec.Routes = append(exposure.Spec.Routes, *sibling)
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())

		verification := &pendingRoutedAccess{AccessApplications: fakeCF.AccessApplications()}
		factory := exposures.NewCloudflareClient
		exposures.NewCloudflareClient = func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return routedAccessTestClient{Client: cfClient, applications: verification}, err
		}
		exposure = confirm(tunnel, exposure)
		Expect(exposure.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(verification.last.RecheckBypass).To(BeTrue())
		Expect(verification.last.Applications).To(ContainElement(And(
			HaveField("Domains", []string{exposure.Spec.Hostname + testNativePathAPIMatch}),
			HaveField("PolicyUUIDs", []string{allowID, regional.Status.PolicyId, serviceAuth.ID}),
			HaveField("BypassPolicyUUIDs", []string{regional.Status.PolicyId}),
		)))
		route := fetchRoute(tunnel, exposure)
		Expect(route.AccessBypass).To(BeFalse())
		Expect(route.AccessAppID).NotTo(BeEmpty())
		Expect(route.PathOrigins).To(ConsistOf(
			And(HaveField("Name", testNativePathAPIName), HaveField("AccessBypass", true), HaveField("AccessAppID", Not(BeEmpty()))),
			And(HaveField("Name", "ready"), HaveField("AccessBypass", true), HaveField("AccessAppID", Not(BeEmpty()))),
			And(HaveField("Name", sibling.Name), HaveField("AccessBypass", false), HaveField("AccessAppID", route.AccessAppID)),
		))
		Expect(pathApplicationAssignmentsMatch(route, exposure)).To(BeTrue())
		for i := range route.PathOrigins {
			if route.PathOrigins[i].Name == testNativePathAPIName {
				route.PathOrigins[i].AccessBypass = false
			}
		}
		Expect(pathApplicationAssignmentsMatch(route, exposure)).To(BeFalse())

		By("retaining the approved ingress when the live verification request is unavailable")
		verification.err = cloudflare.ErrUnavailable
		now = now.Add(30 * time.Second)
		_, err = exposures.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)})
		Expect(err).To(MatchError(cloudflare.ErrUnavailable))
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare).To(Equal(exposure.Status.Cloudflare))
		verification.err = nil

		By("withdrawing approval if the live Bypass starts matching Everyone")
		policyID := regional.Status.PolicyId
		input := buildAccessPolicyInput(regional, desiredPolicyName(regional))
		input.Include = []cloudflare.AccessRule{{Everyone: true}}
		_, err = fakeCF.AccessPolicies().Update(ctx, policyID, input)
		Expect(err).NotTo(HaveOccurred())
		dnsWrites := fakeCF.DNSWriteCalls()
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		Expect(verification.last.RecheckBypass).To(BeFalse())

		By("requiring a new full verification after valid rules return")
		input.Include = []cloudflare.AccessRule{{GeoCountryCode: "AU"}}
		_, err = fakeCF.AccessPolicies().Update(ctx, policyID, input)
		Expect(err).NotTo(HaveOccurred())
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(verification.last.RecheckBypass).To(BeFalse())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		Expect(fakeCF.DNSWriteCalls()).To(Equal(dnsWrites))

		By("requiring an explicit marker before changing an attached Allow policy to conditional Bypass")
		allow.Spec.Decision = cloudflare.AccessDecisionBypass
		allow.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{GeoCountryCode: "NZ"}}
		Expect(k8sClient.Update(ctx, allow)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, allow.Name)
		Expect(meta.FindStatusCondition(fetchAccessPolicy(ctx, allow.Name).Status.Conditions, ConditionReady).Reason).To(Equal(reasonConditionalBypassReference))
		liveAllow, err := fakeCF.AccessPolicies().Get(ctx, allowID)
		Expect(err).NotTo(HaveOccurred())
		Expect(liveAllow.Decision).To(Equal(testDecisionAllow))

		exposure = fetchExposure(ctx, exposure.Name)
		priorHash := exposure.Status.Cloudflare.RoutesAccessHash
		exposure.Spec.Routes[0].Access.Policies[0].Bypass = true
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		reconcileAccessPolicy(ctx, policies, allow.Name)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessHash).NotTo(Equal(priorHash))
		Expect(verification.last.RecheckBypass).To(BeFalse())
		Expect(verification.last.Applications).To(ContainElement(HaveField("BypassPolicyUUIDs", []string{allowID, policyID})))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())

		By("refusing a managed update that would change the attached policy to Everyone")
		regional.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{Everyone: true}}
		Expect(k8sClient.Update(ctx, regional)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, regional.Name)
		currentPolicy := fetchAccessPolicy(ctx, regional.Name)
		Expect(meta.FindStatusCondition(currentPolicy.Status.Conditions, ConditionReady).Reason).To(Equal(reasonConditionalBypassReference))
		live, err := fakeCF.AccessPolicies().Get(ctx, policyID)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Include).To(Equal([]cloudflare.AccessRule{{GeoCountryCode: "AU"}}))
	})

	DescribeTable("rejects conditional Bypass under a requireAccess profile", func(name string, hostnameDefault bool) {
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: name, Spec: cfztv1alpha1.CloudflareExposureProfileSpec{RequireAccess: true},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: name}
		if hostnameDefault {
			exposure.Spec.Access.Policies[0].Bypass = true
		} else {
			exposure.Spec.Routes[0].Access.Policies[0].Bypass = true
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		reconcileExposure(ctx, exposures, exposure)
		current := fetchExposure(ctx, exposure.Name)
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonProfileInvalid))
		Expect(current.Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(BeEmpty())
	},
		Entry("at a hostname default", "conditional-bypass-profile-default", true),
		Entry("at a prefix", "conditional-bypass-profile-prefix", false),
	)

	DescribeTable("holds a widening policy update until the previous Bypass ingress is blocked", func(name string, pendingOpen bool) {
		tunnel := readyTunnel(ctx, tunnels, name, name)
		regional := createAccessPolicy(ctx, name, "")
		regional.Spec.Decision = cloudflare.AccessDecisionBypass
		regional.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{GeoCountryCode: "AU"}}
		Expect(k8sClient.Update(ctx, regional)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, regional.Name)
		regional = fetchAccessPolicy(ctx, regional.Name)
		exposure := newExposure(name, tunnel)
		exposure.Spec.Routes[0].Access.Policies = []cfztv1alpha1.AccessApplicationPolicyBinding{
			{PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: regional.Name}, Bypass: true},
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())

		factory := tunnels.NewCloudflareClient
		if pendingOpen {
			tunnels.NewCloudflareClient = publicationTestCloudflareClient(fakeCF, func(scope context.Context, id string, config cloudflare.TunnelConfiguration) error {
				Expect(fakeCF.Configurations().Update(scope, id, config)).To(Succeed())
				return cloudflare.ErrUnavailable
			})
			_, err := tunnels.Reconcile(ctx, ctrl.Request{Name: tunnel.Name})
			Expect(errors.Is(err, cloudflare.ErrUnavailable)).To(BeTrue(), "%v", err)
			Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeTrue())
		} else {
			reconcileTunnel(ctx, tunnels, tunnel.Name)
			Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		}

		exposure = fetchExposure(ctx, exposure.Name)
		exposure.Spec.Routes[0].Access.Policies = pathBindings(testUUID2)
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure)
		// The approval may already be gone before the tunnel confirms the 503.
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		regional.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{Everyone: true}}
		Expect(k8sClient.Update(ctx, regional)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, regional.Name)
		Expect(meta.FindStatusCondition(fetchAccessPolicy(ctx, regional.Name).Status.Conditions, ConditionReady).Reason).To(Equal(reasonConditionalBypassReference))
		live, err := fakeCF.AccessPolicies().Get(ctx, regional.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Include).To(Equal([]cloudflare.AccessRule{{GeoCountryCode: "AU"}}))

		By("allowing the policy edit once closed ingress is confirmed, even while the old app exists")
		tunnels.NewCloudflareClient = factory
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileAccessPolicy(ctx, policies, regional.Name)
		Expect(meta.FindStatusCondition(fetchAccessPolicy(ctx, regional.Name).Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		live, err = fakeCF.AccessPolicies().Get(ctx, regional.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Include).To(Equal([]cloudflare.AccessRule{{Everyone: true}}))
	},
		Entry("with accepted ingress", "bypass-removal-accepted", false),
		Entry("after an ambiguous opening write", "bypass-removal-pending", true),
	)

	It("holds an unrestricted Bypass edit on the standby until the primary detaches the shared policy", func() {
		const name = "bypass-shared-policy"
		const peerSite = "peer-bypass-site"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		regional := createAccessPolicy(ctx, name, "")
		regional.Spec.Decision = cloudflare.AccessDecisionBypass
		regional.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{GeoCountryCode: "AU"}}
		Expect(k8sClient.Update(ctx, regional)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, regional.Name)
		regional = fetchAccessPolicy(ctx, regional.Name)
		allow := createAccessPolicy(ctx, name+"-allow", "")
		reconcileAccessPolicy(ctx, policies, allow.Name)
		allow = fetchAccessPolicy(ctx, allow.Name)
		exposure := newExposure(name, tunnel)
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: name, LeaseSeconds: 60}
		exposure.Spec.Routes[0].Access.Policies = []cfztv1alpha1.AccessApplicationPolicyBinding{
			{PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: regional.Name}, Bypass: true},
			{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: allow.Status.PolicyId}},
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())

		// The peer reconciles against a separate API server. Only its Cloudflare
		// state is visible to the Kubernetes controller under test.
		peer, err := fakeCF.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: peerSite})
		Expect(err).NotTo(HaveOccurred())
		peerScope := exposureScope(exposure, peer.ID)
		peerScope.UID = "peer-exposure-uid"
		peerCtx := cloudflare.WithScope(ctx, peerScope)
		lease, err := fakeCF.Failover().Decide(peerCtx, cloudflare.FailoverInput{
			SiteID: peerSite, Policy: string(cfztv1alpha1.PromotionAutomatic), LeaseSeconds: 60,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(lease.Action).To(Equal(cloudflare.FailoverAcquire))
		peerScope.Generation = lease.Generation
		peerCtx = cloudflare.WithScope(ctx, peerScope)
		owner := exposureOwner(exposure)
		appInput := cloudflare.AccessApplicationInput{
			Name: "peer-api-cfzt", Domains: []string{exposure.Spec.Hostname + testNativePathAPIMatch},
			PolicyUUIDs: []string{regional.Status.PolicyId, allow.Status.PolicyId}, Tags: owner.Tags(),
		}
		app, err := fakeCF.AccessApplications().Create(peerCtx, appInput)
		Expect(err).NotTo(HaveOccurred())
		_, err = fakeCF.DNSRecords().Create(peerCtx, cloudflare.DNSRecordInput{
			ZoneID: pathAccessZone, Name: exposure.Spec.Hostname, Type: testCNAMERecordType,
			Content: peer.ID + ".cfargotunnel.com", Proxied: true, Comment: owner.Comment(),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeCF.AccessApplications().Verify(peerCtx, cloudflare.AccessApplicationVerification{
			Applications: []cloudflare.AccessApplicationExpectation{{ID: app.ID, Domains: appInput.Domains,
				PolicyUUIDs: appInput.PolicyUUIDs, BypassPolicyUUIDs: []string{regional.Status.PolicyId}}},
		})).To(Succeed())
		Expect(fakeCF.Configurations().Update(ctx, peer.ID, cloudflare.TunnelConfiguration{Ingress: []cloudflare.IngressRule{
			{Hostname: exposure.Spec.Hostname, Path: cloudflare.IngressPath(testNativePathAPIMatch, false), Service: "http://api.svc:80", AccessAppID: app.ID, AccessBypass: true},
			{Hostname: exposure.Spec.Hostname, Service: tunnelconfig.CatchAllService},
			{Service: tunnelconfig.CatchAllService},
		}})).To(Succeed())

		exposure = confirm(tunnel, exposure)
		expectBlocked(tunnel, exposure)
		Expect(exposure.Status.Failover.LeaseOwner).To(Equal(peerSite))
		Expect(exposure.Status.Cloudflare.AccessApplications).To(BeEmpty())

		By("requiring detachment before converting an unmarked Allow binding to Bypass")
		allow.Spec.Decision = cloudflare.AccessDecisionBypass
		allow.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{GeoCountryCode: "NZ"}}
		Expect(k8sClient.Update(ctx, allow)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, allow.Name)
		Expect(meta.FindStatusCondition(fetchAccessPolicy(ctx, allow.Name).Status.Conditions, ConditionReady)).To(And(
			HaveField("Reason", reasonConditionalBypassReference), HaveField("Message", ContainSubstring("wait for the primary to detach the policy")),
		))

		By("restoring the marked conditional policy while the shared app stays attached")
		regional.Spec.Decision = testDecisionAllow
		Expect(k8sClient.Update(ctx, regional)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, regional.Name)
		live, err := fakeCF.AccessPolicies().Get(ctx, regional.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Decision).To(Equal(testDecisionAllow))
		regional = fetchAccessPolicy(ctx, regional.Name)
		regional.Spec.Decision = cloudflare.AccessDecisionBypass
		Expect(k8sClient.Update(ctx, regional)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, regional.Name)
		regional = fetchAccessPolicy(ctx, regional.Name)
		Expect(meta.FindStatusCondition(regional.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		live, err = fakeCF.AccessPolicies().Get(ctx, regional.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Decision).To(Equal(cloudflare.AccessDecisionBypass))

		exposure.Spec.Routes[0].Access.Policies = pathBindings(testUUID2)
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		regional.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{Everyone: true}}
		Expect(k8sClient.Update(ctx, regional)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, regional.Name)
		Expect(meta.FindStatusCondition(fetchAccessPolicy(ctx, regional.Name).Status.Conditions, ConditionReady)).To(And(
			HaveField("Reason", reasonConditionalBypassReference), HaveField("Message", ContainSubstring("shared Access applications")),
		))
		live, err = fakeCF.AccessPolicies().Get(ctx, regional.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Include).To(Equal([]cloudflare.AccessRule{{GeoCountryCode: "AU"}}))

		Expect(fakeCF.Configurations().Update(ctx, peer.ID, cloudflare.TunnelConfiguration{Ingress: []cloudflare.IngressRule{
			{Hostname: exposure.Spec.Hostname, Service: cloudflare.UnavailableService},
			{Service: tunnelconfig.CatchAllService},
		}})).To(Succeed())
		appInput.PolicyUUIDs = []string{testUUID2}
		_, err = fakeCF.AccessApplications().Update(peerCtx, app.ID, appInput)
		Expect(err).NotTo(HaveOccurred())
		reconcileAccessPolicy(ctx, policies, regional.Name)
		Expect(meta.FindStatusCondition(fetchAccessPolicy(ctx, regional.Name).Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		live, err = fakeCF.AccessPolicies().Get(ctx, regional.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Include).To(Equal([]cloudflare.AccessRule{{Everyone: true}}))
	})

	It("waits for current blocked ingress and edge verification before approving path application assignments", func() {
		const name = "path-access-verified"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		policy := createAccessPolicy(ctx, name, "")
		reconcileAccessPolicy(ctx, policies, policy.Name)
		policy = fetchAccessPolicy(ctx, policy.Name)
		exposure := newExposure(name, tunnel)
		exposure.Spec.Routes[0].Access.Policies = []cfztv1alpha1.AccessApplicationPolicyBinding{
			{PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: policy.Name}},
		}
		publicRoute := exposure.Spec.Routes[0].DeepCopy()
		publicRoute.Name = publicPathName
		publicRoute.Match.PathPrefix = publicPath
		publicRoute.Access = &cfztv1alpha1.RouteAccessSpec{Public: true}
		exposure.Spec.Routes = append(exposure.Spec.Routes, *publicRoute)
		exposure.Spec.Origin = exposure.Spec.Routes[0].Origin.DeepCopy()
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		reconcileExposure(ctx, exposures, exposure)
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(BeEmpty())
		Expect(fakeCF.DNSRecords().List(ctx, pathAccessZone, exposure.Spec.Hostname, testCNAMERecordType)).To(BeEmpty())

		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, fetchExposure(ctx, exposure.Name))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		blocked := fetchTunnel(ctx, tunnel.Name)
		blocked.Status.PendingIngressDocHash = blocked.Status.IngressDocHash
		Expect(k8sClient.Status().Update(ctx, blocked)).To(Succeed())
		reconcileExposure(ctx, exposures, exposure)
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(BeEmpty())
		reconcileTunnel(ctx, tunnels, tunnel.Name)

		verification := &pendingRoutedAccess{AccessApplications: fakeCF.AccessApplications(), pending: true}
		factory := exposures.NewCloudflareClient
		exposures.NewCloudflareClient = func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return routedAccessTestClient{Client: cfClient, applications: verification}, err
		}
		reconcileExposure(ctx, exposures, exposure)
		current := fetchExposure(ctx, exposure.Name)
		Expect(current.Spec.Access.Applications).To(BeEmpty())
		Expect(current.Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		Expect(current.Status.Cloudflare.AccessApplications).To(HaveLen(3))
		recordID := current.Status.Cloudflare.DnsRecordId
		Expect(recordID).NotTo(BeEmpty())
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonAccessPending))
		appIDs := make(map[string]string)
		for _, app := range current.Status.Cloudflare.AccessApplications {
			appIDs[app.Name] = app.AppID
		}
		Expect(verification.last.Applications).To(ConsistOf(
			cloudflare.AccessApplicationExpectation{ID: appIDs[fallbackHealthName], Domains: []string{exposure.Spec.Hostname}, PolicyUUIDs: []string{testUUID1}},
			cloudflare.AccessApplicationExpectation{ID: appIDs[testNativePathAPIName], Domains: []string{exposure.Spec.Hostname + testNativePathAPIMatch}, PolicyUUIDs: []string{policy.Status.PolicyId}},
			cloudflare.AccessApplicationExpectation{ID: appIDs[publicPathName], Domains: []string{exposure.Spec.Hostname + publicPath}, Public: true},
		))
		expectBlocked(tunnel, exposure)

		verification.pending = false
		reconcileExposure(ctx, exposures, exposure)
		current = fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionFalse))
		expectBlocked(tunnel, exposure)

		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		current = fetchExposure(ctx, exposure.Name)
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		route := fetchRoute(tunnel, exposure)
		Expect(route.AccessBlocked).To(BeFalse())
		Expect(route.RoutesAccessHash).To(Equal(current.Status.Cloudflare.RoutesAccessHash))
		Expect(route.AccessAppID).To(Equal(appIDs[fallbackHealthName]))
		Expect(route.PathOrigins).To(ConsistOf(
			And(HaveField("Name", testNativePathAPIName), HaveField("AccessAppID", appIDs[testNativePathAPIName])),
			And(HaveField("Name", "ready"), HaveField("AccessAppID", appIDs[testNativePathAPIName])),
			And(HaveField("Name", publicPathName), HaveField("AccessAppID", BeEmpty())),
		))
		Expect(current.Status.Cloudflare.DnsRecordId).To(Equal(recordID))

		Eventually(func() []cfztv1alpha1.CloudflareExposure {
			referenced, err := exposures.exposuresForPolicy(ctx, policy.Name)
			Expect(err).NotTo(HaveOccurred())
			return referenced
		}).Should(ContainElement(HaveField("Name", exposure.Name)))
		Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
		reconcileAccessPolicy(ctx, policies, policy.Name)
		Expect(fetchAccessPolicy(ctx, policy.Name).Status.ReferencedByCount).To(Equal(int32(1)))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		reconcileExposure(ctx, exposures, exposure)
		current = fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonPolicyNotReady))
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(HaveLen(3))
	})

	It("blocks changed matches before reconciling app names by coverage and leaves origin edits live", func() {
		const name = "path-access-edit"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		second := exposure.Spec.Routes[0].DeepCopy()
		second.Name = "archives"
		second.Match.PathPrefix = "/archives"
		second.Access.Policies = pathBindings(testUUID1)
		exposure.Spec.Routes = append(exposure.Spec.Routes, *second)
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		exposure = confirm(tunnel, exposure)
		beforeHash := exposure.Status.Cloudflare.RoutesAccessHash
		before, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())

		exposure.Spec.Routes[0].Origin.Port++
		exposure.Spec.Routes[0], exposure.Spec.Routes[1] = exposure.Spec.Routes[1], exposure.Spec.Routes[0]
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessHash).To(Equal(beforeHash))
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(Equal(before))

		exposure = fetchExposure(ctx, exposure.Name)
		exposure.Spec.Routes[1].Match.PathPrefix, exposure.Spec.Routes[2].Match.PathPrefix = exposure.Spec.Routes[2].Match.PathPrefix, exposure.Spec.Routes[1].Match.PathPrefix
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		reconcileExposure(ctx, exposures, exposure)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(Equal(before))
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)

		after, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(after).To(HaveLen(len(before)))
		idsByDomain := make(map[string]string)
		for _, app := range before {
			idsByDomain[app.Domain] = app.ID
		}
		for _, app := range after {
			Expect(app.ID).To(Equal(idsByDomain[app.Domain]))
			if app.Domain == exposure.Spec.Hostname+testNativePathAPIMatch {
				Expect(app.Name).To(Equal(name + "-archives-cfzt"))
				Expect(app.PolicyUUIDs).To(Equal([]string{testUUID1}))
			}
		}
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessHash).NotTo(Equal(beforeHash))
	})

	It("reblocks approved paths when a configured public policy reclassifies their applications", func() {
		const name = "path-access-bypass-rotation"
		const replacementPolicy = "replacement-bypass"
		now := time.Now()
		exposures.geoClock = func() time.Time { return now }
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		route := exposure.Spec.Routes[0].DeepCopy()
		route.Name = publicPathName
		route.Match.PathPrefix = publicPath
		route.Access = &cfztv1alpha1.RouteAccessSpec{Public: true}
		exposure.Spec.Routes = append(exposure.Spec.Routes, *route)
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		exposure = confirm(tunnel, exposure)
		Expect(exposure.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		var publicApp cloudflare.AccessApplication
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(ContainElement(HaveField("Public", true), &publicApp))

		fakeCF.SetPublicBypassPolicyID(replacementPolicy)
		now = now.Add(30 * time.Second)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		exposure = confirm(tunnel, exposure)
		Expect(exposure.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(ContainElement(And(
			HaveField("ID", publicApp.ID), HaveField("Public", true), HaveField("PolicyUUIDs", []string{replacementPolicy}),
		)))

		fakeCF.SetPublicBypassPolicyID(testUUID2)
		now = now.Add(30 * time.Second)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		expectBlocked(tunnel, exposure)
	})

	It("blocks drift before changing apps and withdraws ingress before deleting shared resources", func() {
		const name = "path-access-withdrawal"
		now := time.Now()
		exposures.geoClock = func() time.Time { return now }
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		exposure = confirm(tunnel, exposure)
		apps, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		app := apps[0]
		_, err = fakeCF.AccessApplications().Update(ctx, app.ID, cloudflare.AccessApplicationInput{
			Name: "drifted-cfzt", Domains: app.Domains, PolicyUUIDs: app.PolicyUUIDs, Tags: app.Tags,
		})
		Expect(err).NotTo(HaveOccurred())
		now = now.Add(publicationRefreshInterval)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(ContainElement(HaveField("Name", "drifted-cfzt")))
		exposure = confirm(tunnel, exposure)
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(Equal(apps))

		Expect(k8sClient.Delete(ctx, fetchTunnel(ctx, tunnel.Name))).To(Succeed())
		Expect(k8sClient.Delete(ctx, exposure)).To(Succeed())
		reconcileExposure(ctx, exposures, exposure)
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(Equal(apps))
		Expect(fakeCF.DNSRecords().List(ctx, pathAccessZone, exposure.Spec.Hostname, testCNAMERecordType)).To(HaveLen(1))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(BeEmpty())
		Expect(fetchTunnel(ctx, tunnel.Name).Status.PendingIngressDocHash).To(BeEmpty())
		reconcileExposure(ctx, exposures, exposure)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), exposure)).To(Satisfy(apierrors.IsNotFound))
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(BeEmpty())
		Expect(fakeCF.DNSRecords().List(ctx, pathAccessZone, exposure.Spec.Hostname, testCNAMERecordType)).To(BeEmpty())
	})

	It("keeps ingress blocked when intent changes during an Access verification", func() {
		const name = "path-access-stale-proof"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		verification := &pendingRoutedAccess{AccessApplications: fakeCF.AccessApplications()}
		verification.afterVerify = func() {
			current := fetchExposure(ctx, exposure.Name)
			current.Spec.Routes[0].Access.Policies = pathBindings(testUUID1)
			Expect(k8sClient.Update(ctx, current)).To(Succeed())
			verification.afterVerify = nil
		}
		factory := exposures.NewCloudflareClient
		exposures.NewCloudflareClient = func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return routedAccessTestClient{Client: cfClient, applications: verification}, err
		}
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(verification.last.Applications).To(ConsistOf(
			And(HaveField("Domains", []string{exposure.Spec.Hostname}), HaveField("PolicyUUIDs", []string{testUUID1})),
			And(HaveField("Domains", []string{exposure.Spec.Hostname + testNativePathAPIMatch}), HaveField("PolicyUUIDs", []string{testUUID1})),
		))
	})

	It("blocks ingress when a foreign app appears on a more specific path", func() {
		const name = "path-access-foreign"
		now := time.Now()
		exposures.geoClock = func() time.Time { return now }
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		exposure = confirm(tunnel, exposure)
		foreign, err := fakeCF.AccessApplications().Create(ctx, cloudflare.AccessApplicationInput{
			Name: "foreign-path", Domains: []string{exposure.Spec.Hostname + "/api/foreign"}, PolicyUUIDs: []string{testUUID2},
		})
		Expect(err).NotTo(HaveOccurred())
		now = now.Add(publicationRefreshInterval)
		reconcileExposure(ctx, exposures, exposure)
		current := fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonHostnameConflict))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(ContainElement(Equal(*foreign)))
	})

	It("never stages Access or DNS against an unmanaged tunnel", func() {
		const name = "path-access-unmanaged"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		tunnel.Spec.Dns.Manage = false
		Expect(k8sClient.Update(ctx, tunnel)).To(Succeed())
		exposure := newExposure(name, tunnel)
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, fetchExposure(ctx, exposure.Name))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		expectBlocked(tunnel, exposure)
		current := fetchExposure(ctx, exposure.Name)
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Reason).To(Equal(reasonRoutedAccessRequiresManagedDNS))
		Expect(fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)).To(BeEmpty())
		Expect(fakeCF.DNSRecords().List(ctx, pathAccessZone, exposure.Spec.Hostname, testCNAMERecordType)).To(BeEmpty())
	})

	DescribeTable("keeps current HealthAware evidence through pending ingress writes", func(name string, profiled bool) {
		now := time.Now().UTC().Truncate(time.Second)
		fakeCF.SetFailoverClock(func() time.Time { return now })
		exposures.geoClock = func() time.Time { return now }
		verification := &pendingRoutedAccess{AccessApplications: fakeCF.AccessApplications()}
		endpoint := &geoIntegrationClient{Client: routedAccessTestClient{Client: fakeCF, applications: verification}}
		exposures.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return endpoint, nil
		}
		tunnels.ProbeImage = "probe:path-access"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		exposure.Annotations = map[string]string{annotationForcePromote: "bootstrap-path-failover"}
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
			Group: name, PromotionPolicy: cfztv1alpha1.PromotionHealthAware, LeaseSeconds: 30,
			Health: &cfztv1alpha1.FailoverHealthSpec{
				HealthyFor: metav1.Duration{Duration: geoRoundGap}, UnhealthyFor: metav1.Duration{Duration: geoRoundGap},
			},
		}
		for i := range exposure.Spec.Routes {
			exposure.Spec.Routes[i].HealthCheck = &cfztv1alpha1.HealthCheckSpec{
				Interval: metav1.Duration{Duration: geoRoundGap}, Timeout: metav1.Duration{Duration: time.Second},
				SuccessThreshold: 1, FailureThreshold: 1,
			}
		}
		if profiled {
			profile := &cfztv1alpha1.CloudflareExposureProfile{
				Name: name, Spec: cfztv1alpha1.CloudflareExposureProfileSpec{RequireAccess: true},
			}
			Expect(k8sClient.Create(ctx, profile)).To(Succeed())
			exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)

		ds := fetchCATestDaemonSet(ctx, tunnels, tunnel)
		createHealthTestPod(ctx, ds, "path-ready", "10.0.0.11", true)
		probeHealthy := true
		probes := &HealthReconciler{
			Client: k8sClient, APIReader: k8sClient, clock: func() time.Time { return now },
			Query: func(context.Context, string, map[string][]byte, health.Request) (health.Result, error) {
				result := healthySchedulerResult()
				if !probeHealthy {
					result.Healthy, result.StatusCode, result.Reason = metav1.ConditionFalse, 503, health.ReasonUnexpectedStatusCode
				}
				return result, nil
			},
		}
		probe := func() {
			_, err := probes.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)})
			Expect(err).NotTo(HaveOccurred())
		}
		probe()
		now = now.Add(geoRoundGap)
		probe()
		reconcileExposure(ctx, exposures, exposure)
		before := fetchExposure(ctx, exposure.Name)
		expectGeoRole(before, rolePrimary, cloudflare.HealthDecisionServing)
		Expect(before.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(before.Status.Cloudflare.RoutesAccessLeaseGeneration).To(BeNumerically(">", 0))
		assertPromotionCondition(before, ConditionPublicationReady, metav1.ConditionFalse, ReasonAccessPending)

		leaseCtx := cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
		inspect := func() *cloudflare.FailoverState {
			lease, err := fakeCF.Failover().Inspect(leaseCtx, cloudflare.FailoverInput{SiteID: exposures.SiteID})
			Expect(err).NotTo(HaveOccurred())
			return lease
		}
		loseProbe := func() {
			probeHealthy = false
			now = now.Add(geoRoundGap)
			probe()
			reconcileExposure(ctx, exposures, exposure)
			expectGeoRole(fetchExposure(ctx, exposure.Name), rolePrimary, cloudflare.HealthDecisionUnknown)
		}
		recoverProbe := func() {
			probeHealthy = true
			for range 2 {
				now = now.Add(geoRoundGap)
				probe()
			}
			reconcileExposure(ctx, exposures, exposure)
			expectGeoRole(fetchExposure(ctx, exposure.Name), rolePrimary, cloudflare.HealthDecisionServing)
		}
		if profiled {
			By("refusing to open freshly approved ingress while the lease is suspended")
			calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
			loseProbe()
			Expect(inspect().PublicationAllowed).To(BeFalse())
			reconcileTunnel(ctx, tunnels, tunnel.Name)
			expectBlocked(tunnel, exposure)
			Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
			recoverProbe()
		}

		var pendingWrites int
		tunnels.NewCloudflareClient = publicationTestCloudflareClient(fakeCF, func(scope context.Context, id string, config cloudflare.TunnelConfiguration) error {
			pendingWrites++
			Expect(fetchTunnel(ctx, tunnel.Name).Status.PendingIngressDocHash).NotTo(BeEmpty())
			if pendingWrites == 2 {
				now = now.Add(geoRoundGap)
				probe()
			}
			now = now.Add(geoRoundGap)
			probe()
			reconcileExposure(ctx, exposures, exposure)
			during := fetchExposure(ctx, exposure.Name)
			expectGeoRole(during, rolePrimary, cloudflare.HealthDecisionServing)
			Expect(during.Status.Cloudflare.RoutesAccessLeaseGeneration).To(Equal(before.Status.Cloudflare.RoutesAccessLeaseGeneration))
			Expect(during.Status.RouteHealth).To(HaveLen(2))
			for _, entry := range during.Status.RouteHealth {
				Expect(entry.HealthCheck.LastProbeTime.Time).To(BeTemporally("==", now))
			}
			lease := inspect()
			Expect(lease.AcquisitionGeneration).To(Equal(before.Status.Cloudflare.RoutesAccessLeaseGeneration))
			Expect(endpoint.confirms).To(Equal(pendingWrites - 1))
			if pendingWrites == 2 {
				Expect(lease.ExpiresAt).To(BeNumerically(">", before.Status.Failover.LeaseExpiresAt.Unix()))
			}
			return fakeCF.Configurations().Update(scope, id, config)
		})
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		assertPromotionCondition(fetchExposure(ctx, exposure.Name), ConditionPublicationReady, metav1.ConditionTrue, ReasonReconciled)

		sibling := createExposure(ctx, name+"-sibling", tunnel.Name, name+"-sibling.example.com", false)
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, fetchExposure(ctx, exposure.Name), sibling)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		Expect(pendingWrites).To(Equal(2))
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		assertPromotionCondition(fetchExposure(ctx, exposure.Name), ConditionPublicationReady, metav1.ConditionTrue, ReasonReconciled)

		By("retaining already open ingress across suspension and recovery fences")
		tunnels.NewCloudflareClient = newFakeCloudflareClient(indexedClient, fakeCF)
		beforeHealthChange := inspect()
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
		verification.pending = true
		loseProbe()
		suspended := inspect()
		Expect(suspended.Generation).To(BeNumerically(">", beforeHealthChange.Generation))
		Expect(suspended.PublicationAllowed).To(BeFalse())
		Expect(suspended.AcquisitionGeneration).To(Equal(beforeHealthChange.AcquisitionGeneration))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		recoverProbe()
		recovered := inspect()
		Expect(recovered.Generation).To(BeNumerically(">", suspended.Generation))
		Expect(recovered.PublicationAllowed).To(BeTrue())
		Expect(recovered.AcquisitionGeneration).To(Equal(beforeHealthChange.AcquisitionGeneration))
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
		current := fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(current.Status.Cloudflare.RoutesAccessLeaseGeneration).To(Equal(recovered.AcquisitionGeneration))
		assertPromotionCondition(current, ConditionPublicationReady, metav1.ConditionTrue, ReasonReconciled)

	},
		Entry("without a profile", "path-access-geo-pending", false),
		Entry("with a profile", "path-access-geo-profile", true),
	)

	It("keeps confirmed Access and status on transient policy and profiled CA reads", func() {
		const name = "path-access-read-retry"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		policy := createAccessPolicy(ctx, name, "")
		reconcileAccessPolicy(ctx, policies, policy.Name)
		exposure := newExposure(name, tunnel)
		exposure.Spec.Access.Policies = []cfztv1alpha1.AccessApplicationPolicyBinding{{
			PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: name},
		}}
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: name,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
				Origin: &cfztv1alpha1.ExposureProfileOrigin{Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: time.Second}}},
			},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: name}
		exposure.Spec.Routes[1].Origin.Protocol = testHTTPSProtocol
		exposure.Spec.Routes[1].Origin.TLS = &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: name}}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		exposure = confirm(tunnel, exposure)
		Expect(exposure.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())

		retry := apierrors.NewTooManyRequests("temporary API throttling", 1)
		for _, obj := range []client.Object{&cfztv1alpha1.CloudflareAccessPolicy{}, &corev1.ConfigMap{}} {
			exposures.APIReader = pathReadFailure{Reader: k8sClient, failOn: obj, name: name, err: retry}
			_, err := exposures.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)})
			Expect(errors.Is(err, retry)).To(BeTrue(), "%v", err)
			Expect(fetchExposure(ctx, exposure.Name).Status).To(Equal(exposure.Status))
		}
	})

	DescribeTable("revokes the old approval when a tighter Access configuration cannot resolve its provider", func(name string, profiled bool) {
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: name,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
				Origin: &cfztv1alpha1.ExposureProfileOrigin{
					Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: time.Second}},
				},
			},
		}
		if profiled {
			Expect(k8sClient.Create(ctx, profile)).To(Succeed())
			exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
		} else {
			exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Public: true}
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		exposure = confirm(tunnel, exposure)
		approved := exposure.Status.Cloudflare
		Expect(approved.RoutesAccessReady).To(BeTrue())
		Expect(approved.RoutesAccessObservedGeneration).To(Equal(exposure.Generation))
		Expect(approved.RoutesAccessRouteHash).To(Equal(approved.PublicHostnameRouteHash))
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		dnsWrites := fakeCF.DNSWriteCalls()

		auth := testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, true)
		if profiled {
			profile.Spec.Access = &cfztv1alpha1.ExposureProfileAccess{Authentication: auth}
			Expect(k8sClient.Update(ctx, profile)).To(Succeed())
		} else {
			exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Policies: pathBindings(testUUID2), Authentication: auth}
			Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
			// A health status writer can observe the new generation without
			// observing that its Access configuration has been verified.
			setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionUnknown, reasonPublicationPending, "Waiting for current publication")
			Expect(k8sClient.Status().Update(ctx, exposure)).To(Succeed())
		}

		factory := exposures.NewCloudflareClient
		outage := func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return failingIdentityProviderClient{Client: cfClient, err: cloudflare.ErrForbidden}, err
		}
		exposures.NewCloudflareClient = outage
		tunnels.NewCloudflareClient = outage
		reconcileExposure(ctx, exposures, exposure)
		current := fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		Expect(current.Status.Cloudflare.RoutesAccessHash).To(BeEmpty())
		Expect(current.Status.Cloudflare.RoutesAccessRouteHash).To(BeEmpty())
		Expect(current.Status.Cloudflare.RoutesAccessObservedGeneration).To(BeZero())
		ready := meta.FindStatusCondition(current.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.ObservedGeneration).To(Equal(current.Generation))
		Expect(ready.Reason).To(Equal(ReasonIdentityProvidersUnresolved))
		Expect(fakeCF.DNSWriteCalls()).To(Equal(dnsWrites))
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, current)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, current)
	},
		Entry("after a public prefix becomes protected", "path-idp-tighten-prefix", false),
		Entry("after the applied profile gains an authentication requirement", "path-idp-tighten-profile", true),
	)

	DescribeTable("renews an approved routed lease through an identity provider outage", func(name string, policy cfztv1alpha1.PromotionPolicy) {
		now := time.Now().UTC().Truncate(time.Second)
		fakeCF.SetFailoverClock(func() time.Time { return now })
		fakeCF.AddIdentityProvider(testUUID1, testKanidmName)
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		exposure.Spec.Access.Authentication = testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, true)
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: name, PromotionPolicy: policy, LeaseSeconds: 30}
		if policy == cfztv1alpha1.PromotionManual {
			exposure.Annotations = map[string]string{annotationForcePromote: "initial"}
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)}
		leaseCtx := cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
		inspect := func() *cloudflare.FailoverState {
			state, err := fakeCF.Failover().Inspect(leaseCtx, cloudflare.FailoverInput{SiteID: exposures.SiteID})
			Expect(err).NotTo(HaveOccurred())
			return state
		}
		factory := exposures.NewCloudflareClient
		outage := func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return routedProviderOutageClient{
				Client: cfClient,
				lease:  cfClient.Failover(),
			}, err
		}
		reconcileOutage := func() {
			_, err := exposures.Reconcile(ctx, request)
			Expect(errors.Is(err, cloudflare.ErrUnavailable)).To(BeTrue(), "%v", err)
		}

		By("refusing to acquire a lease before authentication resolves")
		exposures.NewCloudflareClient = outage
		reconcileOutage()
		Expect(inspect().Owner).To(BeEmpty())
		Expect(fakeCF.DNSWriteCalls()).To(BeZero())

		exposures.NewCloudflareClient = factory
		exposure = confirm(tunnel, exposure)
		Expect(exposure.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(fetchRoute(tunnel, exposure).AccessBlocked).To(BeFalse())
		approved := exposure.DeepCopy()
		original := inspect()
		Expect(original.PublicationAllowed).To(BeTrue())
		dnsWrites := fakeCF.DNSWriteCalls()

		By("refusing to renew without the current confirmed fingerprint")
		exposures.NewCloudflareClient = outage
		now = now.Add(16 * time.Second)
		current := fetchExposure(ctx, exposure.Name)
		current.Status.Promotion = nil
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		reconcileOutage()
		Expect(inspect().ExpiresAt).To(Equal(original.ExpiresAt))
		current = fetchExposure(ctx, exposure.Name)
		current.Status.Promotion = approved.Status.Promotion.DeepCopy()
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())

		By("preserving the approved route when the last provider lookup fails during confirmation")
		promotion := exposures.evaluatePromotion(leaseCtx, fakeCF, current, tunnel, true, nil)
		lookupClient, err := outage(ctx, credentialsRefFromTunnel(tunnel))
		Expect(err).NotTo(HaveOccurred())
		_, err = exposures.confirmPromotion(leaseCtx, current, tunnel, lookupClient, current.Status.Cloudflare, original, &promotion, ctrl.Result{})
		Expect(errors.Is(err, cloudflare.ErrUnavailable)).To(BeTrue(), "%v", err)
		late := fetchExposure(ctx, exposure.Name)
		Expect(late.Status.Cloudflare).To(Equal(approved.Status.Cloudflare))
		Expect(late.Status.Promotion.ConfigurationMatch).To(Equal(metav1.ConditionUnknown))
		Expect(late.Status.Promotion.ConfigurationFingerprint).To(Equal(approved.Status.Promotion.ConfigurationFingerprint))
		Expect(inspect().ExpiresAt).To(Equal(now.Add(30 * time.Second).Unix()))

		By("renewing only the confirmed incumbent beyond the original lease expiration")
		for i := range 3 {
			if i > 0 {
				now = now.Add(16 * time.Second)
			}
			reconcileOutage()
			state := inspect()
			Expect(state.Owner).To(Equal(original.Owner))
			Expect(state.Generation).To(Equal(original.Generation))
			Expect(state.AcquisitionGeneration).To(Equal(original.AcquisitionGeneration))
			Expect(state.PublicationAllowed).To(BeTrue())
			Expect(state.ExpiresAt).To(Equal(now.Add(30 * time.Second).Unix()))
			current := fetchExposure(ctx, exposure.Name)
			Expect(current.Status.Cloudflare).To(Equal(approved.Status.Cloudflare))
			Expect(current.Status.Promotion).To(Equal(late.Status.Promotion))
			Expect(current.Status.Failover.LeaseExpiresAt.Unix()).To(Equal(state.ExpiresAt))
			Expect(current.Status.Failover.LastForcePromoteToken).To(Equal(approved.Status.Failover.LastForcePromoteToken))
		}
		Expect(now.Unix()).To(BeNumerically(">", original.ExpiresAt))
		Expect(fakeCF.DNSWriteCalls()).To(Equal(dnsWrites))

		By("resuming normal reconciliation without acquiring the lease again")
		exposures.NewCloudflareClient = factory
		reconcileExposure(ctx, exposures, exposure)
		Expect(inspect().AcquisitionGeneration).To(Equal(original.AcquisitionGeneration))
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())

		By("refusing to reacquire an expired lease while the lookup is unavailable, even with a new force token")
		current = fetchExposure(ctx, exposure.Name)
		if current.Annotations == nil {
			current.Annotations = make(map[string]string)
		}
		current.Annotations[annotationForcePromote] = "during-outage"
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		beforeExpiry := inspect()
		now = time.Unix(beforeExpiry.ExpiresAt+1, 0)
		exposures.NewCloudflareClient = outage
		reconcileOutage()
		afterExpiry := inspect()
		Expect(afterExpiry.PublicationAllowed).To(BeFalse())
		Expect(afterExpiry.AcquisitionGeneration).To(Equal(beforeExpiry.AcquisitionGeneration))
		Expect(afterExpiry.ExpiresAt).To(Equal(beforeExpiry.ExpiresAt))
		Expect(fakeCF.DNSWriteCalls()).To(Equal(dnsWrites))
	},
		Entry("Automatic", "path-idp-outage-auto", cfztv1alpha1.PromotionAutomatic),
		Entry("Manual", "path-idp-outage-manual", cfztv1alpha1.PromotionManual),
	)

	It("rejects a routed lease renewal when the owner changes after inspection", func() {
		const name = "path-idp-outage-lease-race"
		fakeCF.AddIdentityProvider(testUUID1, testKanidmName)
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		exposure.Spec.Access.Authentication = testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, true)
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: name, LeaseSeconds: 30}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		exposure = confirm(tunnel, exposure)
		Expect(exposure.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		dnsWrites := fakeCF.DNSWriteCalls()

		peerScope := exposureScope(exposure, "peer-tunnel")
		peerScope.UID = "peer-" + peerScope.UID
		peerCtx := cloudflare.WithScope(ctx, peerScope)
		const peerID = "path-peer"
		var acquired *cloudflare.FailoverState
		lease := routedOutageLeaseRace{Failover: fakeCF.Failover(), afterInspect: func() {
			var err error
			acquired, err = fakeCF.Failover().Decide(peerCtx, cloudflare.FailoverInput{
				SiteID: peerID, Policy: string(cfztv1alpha1.PromotionAutomatic), LeaseSeconds: 30, ForceToken: "takeover",
				Evidence: true, ConfigurationFingerprint: exposure.Status.Promotion.ConfigurationFingerprint,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(acquired.Action).To(Equal(cloudflare.FailoverAcquire))
		}}
		factory := exposures.NewCloudflareClient
		exposures.NewCloudflareClient = func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return routedProviderOutageClient{
				Client: cfClient,
				lease:  lease,
			}, err
		}
		_, err := exposures.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)})
		Expect(errors.Is(err, cloudflare.ErrUnavailable)).To(BeTrue(), "%v", err)
		Expect(errors.Is(err, cloudflare.ErrConflict)).To(BeTrue(), "%v", err)
		live, err := fakeCF.Failover().Inspect(peerCtx, cloudflare.FailoverInput{SiteID: peerID})
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Owner).To(Equal(peerID))
		Expect(live.Generation).To(Equal(acquired.Generation))
		Expect(live.ExpiresAt).To(Equal(acquired.ExpiresAt))
		Expect(fakeCF.DNSWriteCalls()).To(Equal(dnsWrites))
	})

	It("reverifies Access after a new acquisition even if the Acquire response is lost", func() {
		const name = "path-access-reacquire"
		now := time.Now()
		exposures.geoClock = func() time.Time { return now }
		fakeCF.SetFailoverClock(func() time.Time { return now })
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := newExposure(name, tunnel)
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: name, LeaseSeconds: 30}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		exposure = confirm(tunnel, exposure)
		old := exposure.Status.Cloudflare
		Expect(old.RoutesAccessLeaseGeneration).To(BeNumerically(">", 0))
		Expect(meta.FindStatusCondition(exposure.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))

		now = now.Add(time.Minute)
		// Acquire remotely without letting the reconciler see the response.
		leaseCtx := cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
		acquired, err := fakeCF.Failover().Decide(leaseCtx, cloudflare.FailoverInput{
			SiteID: exposures.SiteID, Policy: string(cfztv1alpha1.PromotionAutomatic), LeaseSeconds: 30,
			Evidence: true, ConfigurationFingerprint: exposure.Status.Promotion.ConfigurationFingerprint,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(acquired.Action).To(Equal(cloudflare.FailoverAcquire))
		Expect(acquired.AcquisitionGeneration).To(BeNumerically(">", old.RoutesAccessLeaseGeneration))
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		expectBlocked(tunnel, exposure)
		reconcileExposure(ctx, exposures, exposure)
		current := fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(current.Status.Cloudflare.RoutesAccessHash).To(Equal(old.RoutesAccessHash))
		Expect(current.Status.Cloudflare.RoutesAccessLeaseGeneration).To(Equal(acquired.AcquisitionGeneration))
	})
})

func pathBindings(uuid string) []cfztv1alpha1.AccessApplicationPolicyBinding {
	return []cfztv1alpha1.AccessApplicationPolicyBinding{{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: uuid}}}
}

type routedProviderOutageClient struct {
	exposureClientWithoutPublicAPIs
	lease cloudflare.Failover
}

func (c routedProviderOutageClient) IdentityProviders() cloudflare.IdentityProviders {
	return failingIdentityProviderClient{err: cloudflare.ErrUnavailable}
}

func (c routedProviderOutageClient) DNSRecords() cloudflare.DNSRecords {
	panic("DNS API called during a provider lookup outage")
}

func (c routedProviderOutageClient) Failover() cloudflare.Failover {
	return routedOutageLease{Failover: c.lease}
}

type routedOutageLease struct{ cloudflare.Failover }

func (routedOutageLease) Decide(context.Context, cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	panic("failover election called during a provider lookup outage")
}

func (routedOutageLease) Confirm(context.Context, cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	panic("shared publication was confirmed during a provider lookup outage")
}

type routedOutageLeaseRace struct {
	cloudflare.Failover
	afterInspect func()
}

func (r routedOutageLeaseRace) Inspect(ctx context.Context, in cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	state, err := r.Failover.Inspect(ctx, in)
	if err == nil {
		r.afterInspect()
	}
	return state, err
}

type routedAccessTestClient struct {
	cloudflare.Client
	applications cloudflare.AccessApplications
}

func (c routedAccessTestClient) AccessApplications() cloudflare.AccessApplications {
	return c.applications
}

type pendingRoutedAccess struct {
	cloudflare.AccessApplications
	pending     bool
	err         error
	last        cloudflare.AccessApplicationVerification
	afterVerify func()
}

func (a *pendingRoutedAccess) Verify(ctx context.Context, expected cloudflare.AccessApplicationVerification) error {
	a.last = expected
	if a.err != nil {
		return a.err
	}
	if a.pending {
		return cloudflare.ErrAccessPending
	}
	if err := a.AccessApplications.Verify(ctx, expected); err != nil {
		return err
	}
	if a.afterVerify != nil {
		a.afterVerify()
	}
	return nil
}

type pathReadFailure struct {
	client.Reader
	failOn client.Object
	name   string
	err    error
}

func (r pathReadFailure) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key.Name == r.name {
		switch obj.(type) {
		case *cfztv1alpha1.CloudflareAccessPolicy:
			if _, ok := r.failOn.(*cfztv1alpha1.CloudflareAccessPolicy); ok {
				return r.err
			}
		case *corev1.ConfigMap:
			if _, ok := r.failOn.(*corev1.ConfigMap); ok {
				return r.err
			}
		}
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}
