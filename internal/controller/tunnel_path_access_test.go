package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

var _ = Describe("Routed tunnel Access recovery", func() {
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
		exposures = &CloudflareExposureReconciler{Base: base, APIReader: k8sClient, SiteID: "tunnel-access-site"}
		policies = &CloudflareAccessPolicyReconciler{Base: base}
	})

	It("keeps accepted blocked ingress when the approving manual lease expires", func() {
		const name = "tunnel-stale-path-lease"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := nativePathExposure(name, tunnel.Name)
		exposure.Spec.Access = cfztv1alpha1.AccessSpec{Enabled: true, Policies: pathBindings(testUUID1)}
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: name, PromotionPolicy: cfztv1alpha1.PromotionManual, LeaseSeconds: 30}
		exposure.Annotations = map[string]string{annotationForcePromote: name}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		approved := fetchExposure(ctx, exposure.Name)
		Expect(approved.Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		Expect(tunnelRouteForExposure(fetchTunnel(ctx, tunnel.Name), approved)).To(HaveField("AccessBlocked", true))

		fakeCF.SetFailoverClock(func() time.Time { return time.Now().Add(time.Minute) })
		factory := tunnels.NewCloudflareClient
		tunnels.NewCloudflareClient = func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return expiredPathLeaseClient{Client: cfClient}, err
		}
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
		for range 2 {
			result, err := tunnels.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", immediateRequeueDelay))
			Expect(fetchTunnel(ctx, tunnel.Name).Status.PendingIngressDocHash).To(BeEmpty())
			Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
		}
		reconcileExposure(ctx, exposures, approved)
		last := fetchExposure(ctx, exposure.Name)
		Expect(last.Status.Failover.LeaseOwner).To(Equal(exposures.SiteID))
		Expect(meta.FindStatusCondition(last.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonAwaitingPromotion))
		Expect(last.Status.Cloudflare.RoutesAccessReady).To(BeFalse())
		Expect(last.Status.Cloudflare.RoutesAccessLeaseGeneration).To(BeZero())
	})

	It("preserves accepted protected ingress on a transient policy error and blocks the host whose policy disappeared", func() {
		const name = "tunnel-path-policy-recovery"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		createProtected := func(suffix string) *cfztv1alpha1.CloudflareExposure {
			state := nativePathExposure(name+suffix, tunnel.Name)
			policy := createAccessPolicy(ctx, state.Name, "")
			reconcileAccessPolicy(ctx, policies, policy.Name)
			state.Spec.Access = cfztv1alpha1.AccessSpec{Enabled: true, Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{
				{PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: policy.Name}},
			}}
			Expect(k8sClient.Create(ctx, state)).To(Succeed())
			return state
		}
		transient := createProtected("-timeout")
		missing := createProtected("-missing")
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, transient, missing)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, transient)
		reconcileExposure(ctx, exposures, missing)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		accepted := tunnelRouteForExposure(fetchTunnel(ctx, tunnel.Name), transient)
		Expect(accepted).To(HaveField("AccessBlocked", false))
		Expect(tunnelRouteForExposure(fetchTunnel(ctx, tunnel.Name), missing)).To(HaveField("AccessBlocked", false))

		timeout := apierrors.NewTimeoutError("injected routed policy lookup timeout", 0)
		missingPolicy := apierrors.NewNotFound(cfztv1alpha1.GroupVersion.WithResource("cloudflareaccesspolicies").GroupResource(), missing.Name)
		tunnels.APIReader = pathPolicyReadHook{Reader: k8sClient, err: func(name string) error {
			switch name {
			case transient.Name:
				return timeout
			case missing.Name:
				return missingPolicy
			default:
				return nil
			}
		}}
		_, err := tunnels.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).To(MatchError(ContainSubstring(timeout.Error())))
		latest := fetchTunnel(ctx, tunnel.Name)
		Expect(tunnelRouteForExposure(latest, transient)).To(Equal(accepted))
		Expect(tunnelRouteForExposure(latest, missing)).To(HaveField("AccessBlocked", true))
		Expect(latest.Status.PendingIngressDocHash).To(BeEmpty())
		document, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(document.Ingress).To(ContainElement(cloudflare.IngressRule{Hostname: missing.Spec.Hostname, Service: cloudflare.UnavailableService}))

		reads := 0
		tunnels.APIReader = pathPolicyReadHook{Reader: k8sClient, err: func(name string) error {
			if name == missing.Name {
				return missingPolicy
			}
			if name == transient.Name {
				reads++
				if reads > 1 {
					return timeout
				}
			}
			return nil
		}}
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
		_, err = tunnels.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).To(MatchError(ContainSubstring(timeout.Error())))
		Expect(tunnelRouteForExposure(fetchTunnel(ctx, tunnel.Name), transient)).To(Equal(accepted))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
	})

	It("publishes sibling changes while approved path applications cannot be read", func() {
		const name = "tunnel-path-app-read"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		exposure := nativePathExposure(name, tunnel.Name)
		exposure.Spec.Access = cfztv1alpha1.AccessSpec{
			Enabled: true, Policies: pathBindings(testUUID1),
			Authentication: testAuthentication(cfztv1alpha1.IdentityProviderRef{UUID: testUUID1}, true),
		}
		fakeCF.AddIdentityProvider(testUUID1, testKanidmName)
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, exposure)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		reconcileExposure(ctx, exposures, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		accepted := tunnelRouteForExposure(fetchTunnel(ctx, tunnel.Name), exposure)
		Expect(accepted).To(HaveField("AccessBlocked", true))

		sibling := createExposure(ctx, name+"-sibling", tunnel.Name, "path-app-read-sibling.example.com", false)
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, sibling)
		factory := tunnels.NewCloudflareClient
		failAtPublicationOnly := false
		tunnels.NewCloudflareClient = func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return pathApplicationReadHook{Client: cfClient, err: func(hostname string) error {
				if hostname == exposure.Spec.Hostname && (!failAtPublicationOnly || fetchTunnel(ctx, tunnel.Name).Status.PendingIngressDocHash != "") {
					return cloudflare.ErrUnavailable
				}
				return nil
			}}, err
		}
		reconcileDuringOutage := func(expectedUpdates int) {
			calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
			result, err := tunnels.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
			Expect(err).To(MatchError(cloudflare.ErrUnavailable))
			Expect(result.RequeueAfter).To(BeZero())
			latest := fetchTunnel(ctx, tunnel.Name)
			Expect(latest.Status.PendingIngressDocHash).To(BeEmpty())
			Expect(tunnelRouteForExposure(latest, exposure)).To(Equal(accepted))
			Expect(tunnelRouteForExposure(latest, sibling)).To(HaveField("LastAppliedOrigin", sibling.Spec.Origin))
			Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + expectedUpdates))
			document, err := fakeCF.Configuration(tunnel.Status.TunnelId)
			Expect(err).NotTo(HaveOccurred())
			Expect(document.Ingress).To(ContainElement(cloudflare.IngressRule{Hostname: exposure.Spec.Hostname, Service: cloudflare.UnavailableService}))
		}
		reconcileDuringOutage(1)
		reconcileDuringOutage(0)

		failAtPublicationOnly = true
		sibling.Spec.Origin.Port++
		Expect(k8sClient.Update(ctx, sibling)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, sibling)
		reconcileDuringOutage(1)
		reconcileDuringOutage(0)

		tunnels.NewCloudflareClient = factory
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		Expect(tunnelRouteForExposure(fetchTunnel(ctx, tunnel.Name), exposure)).To(HaveField("AccessBlocked", false))
	})

	It("blocks revoked and stale approvals while identity provider lookups are denied", func() {
		const name = "tunnel-path-approval-outage"
		tunnel := readyTunnel(ctx, tunnels, name, name)
		fakeCF.AddIdentityProvider(testUUID1, testKanidmName)
		auth := testAuthentication(cfztv1alpha1.IdentityProviderRef{UUID: testUUID1}, false)
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: name, Namespace: exposureTestNamespace,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{Access: &cfztv1alpha1.ExposureProfileAccess{Authentication: auth.DeepCopy()}},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		createProtected := func(suffix string, ref *cfztv1alpha1.ExposureProfileRef) *cfztv1alpha1.CloudflareExposure {
			exposure := nativePathExposure(name+suffix, tunnel.Name)
			exposure.Spec.Access = cfztv1alpha1.AccessSpec{Enabled: true, Policies: pathBindings(testUUID1)}
			if ref == nil {
				exposure.Spec.Access.Authentication = auth.DeepCopy()
			}
			exposure.Spec.ProfileRef = ref
			exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Public: true}
			Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
			return exposure
		}
		revoked := createProtected("-revoked", nil)
		tightened := createProtected("-tightened", nil)
		profiled := createProtected("-profiled", &cfztv1alpha1.ExposureProfileRef{Name: profile.Name})
		unchanged := createProtected("-unchanged", nil)
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, revoked, tightened, profiled, unchanged)
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		for _, exposure := range []*cfztv1alpha1.CloudflareExposure{revoked, tightened, profiled, unchanged} {
			reconcileExposure(ctx, exposures, exposure)
			Expect(fetchExposure(ctx, exposure.Name).Status.Cloudflare.RoutesAccessReady).To(BeTrue())
		}
		reconcileTunnel(ctx, tunnels, tunnel.Name)
		latest := fetchTunnel(ctx, tunnel.Name)
		for _, exposure := range []*cfztv1alpha1.CloudflareExposure{revoked, tightened, profiled, unchanged} {
			Expect(tunnelRouteForExposure(latest, exposure)).To(HaveField("AccessBlocked", false))
		}
		accepted := tunnelRouteForExposure(latest, unchanged)

		revoked = fetchExposure(ctx, revoked.Name)
		invalidateRoutedAccess(&revoked.Status.Cloudflare)
		Expect(k8sClient.Status().Update(ctx, revoked)).To(Succeed())
		tightened = fetchExposure(ctx, tightened.Name)
		tightened.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Policies: pathBindings(testUUID1)}
		Expect(k8sClient.Update(ctx, tightened)).To(Succeed())
		profile.Spec.Access.Authentication.InstantAuth = true
		Expect(k8sClient.Update(ctx, profile)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, tunnels, tunnel.Name, revoked, tightened)

		factory := tunnels.NewCloudflareClient
		tunnels.NewCloudflareClient = func(ctx context.Context, ref CredentialsRef) (cloudflare.Client, error) {
			cfClient, err := factory(ctx, ref)
			return failingIdentityProviderClient{Client: cfClient, err: cloudflare.ErrForbidden}, err
		}
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
		for range 2 {
			_, err := tunnels.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
			Expect(err).To(MatchError(cloudflare.ErrForbidden))
			latest = fetchTunnel(ctx, tunnel.Name)
			Expect(latest.Status.PendingIngressDocHash).To(BeEmpty())
			Expect(tunnelRouteForExposure(latest, unchanged)).To(Equal(accepted))
			document, err := fakeCF.Configuration(tunnel.Status.TunnelId)
			Expect(err).NotTo(HaveOccurred())
			for _, exposure := range []*cfztv1alpha1.CloudflareExposure{revoked, tightened, profiled} {
				Expect(tunnelRouteForExposure(latest, exposure)).To(HaveField("AccessBlocked", true))
				Expect(document.Ingress).To(ContainElement(cloudflare.IngressRule{Hostname: exposure.Spec.Hostname, Service: cloudflare.UnavailableService}))
			}
			Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + 1))
		}
	})
})

type pathApplicationReadHook struct {
	cloudflare.Client
	err func(string) error
}

func (c pathApplicationReadHook) AccessApplications() cloudflare.AccessApplications {
	return pathApplicationReader{AccessApplications: c.Client.AccessApplications(), err: c.err}
}

type pathApplicationReader struct {
	cloudflare.AccessApplications
	err func(string) error
}

func (r pathApplicationReader) List(ctx context.Context, hostname string) ([]cloudflare.AccessApplication, error) {
	if err := r.err(hostname); err != nil {
		return nil, err
	}
	return r.AccessApplications.List(ctx, hostname)
}

type pathPolicyReadHook struct {
	client.Reader
	err func(string) error
}

type expiredPathLeaseClient struct{ cloudflare.Client }

func (c expiredPathLeaseClient) Failover() cloudflare.Failover {
	return expiredPathLease{Failover: c.Client.Failover()}
}

type expiredPathLease struct{ cloudflare.Failover }

func (f expiredPathLease) Inspect(ctx context.Context, in cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	state, err := f.Failover.Inspect(ctx, in)
	if state != nil {
		state.ExpiresAt = time.Now().Add(-time.Second).Unix()
	}
	return state, err
}

func (r pathPolicyReadHook) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, policy := obj.(*cfztv1alpha1.CloudflareAccessPolicy); policy {
		if err := r.err(key.Name); err != nil {
			return err
		}
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}
