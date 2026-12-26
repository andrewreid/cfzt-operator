package controller

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

const testNativePathReadyName = "ready"

func TestRoutedOriginAccessApplications(t *testing.T) {
	const (
		apiAppID          = "api-app"
		defaultAppID      = "default-app"
		privateAppID      = "private-app"
		privatePrefixName = "private-prefix"
		publicPrefixName  = "public-prefix"
	)
	exposure := &cfztv1alpha1.CloudflareExposure{}
	exposure.Spec.Access = pathAdmissionAccess()
	exposure.Spec.Access.Policies[0].Bypass = true
	apiAccess := &cfztv1alpha1.RouteAccessSpec{Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{
		{PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: "australia"}, Bypass: true},
		{PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: "trusted-users"}},
	}}
	privateAccess := &cfztv1alpha1.RouteAccessSpec{Policies: pathAdmissionAccess().Policies}
	exposure.Spec.Routes = []cfztv1alpha1.ExposureRoute{
		{Name: testNativePathAPIName, Match: cfztv1alpha1.RouteMatch{PathPrefix: testNativePathAPIMatch}, Access: apiAccess},
		{Name: "asset", Match: cfztv1alpha1.RouteMatch{ExactPath: "/api/read.json"}},
		{Name: privatePrefixName, Match: cfztv1alpha1.RouteMatch{PathPrefix: "/api/private"}, Access: privateAccess},
		{Name: "private-index", Match: cfztv1alpha1.RouteMatch{ExactPath: "/api/private/index"}},
		{Name: publicPrefixName, Match: cfztv1alpha1.RouteMatch{PathPrefix: "/api/public"}, Access: &cfztv1alpha1.RouteAccessSpec{Public: true}},
		{Name: "public-index", Match: cfztv1alpha1.RouteMatch{ExactPath: "/api/public/index"}},
		{Name: "separate-prefix", Match: cfztv1alpha1.RouteMatch{PathPrefix: "/apis"}},
	}
	exposure.Status.Cloudflare.AccessApplications = []cfztv1alpha1.ExposureAccessApplicationStatus{
		{Name: fallbackHealthName, AppID: defaultAppID}, {Name: testNativePathAPIName, AppID: apiAppID},
		{Name: publicPrefixName, AppID: "public-app"}, {Name: privatePrefixName, AppID: privateAppID},
	}
	appIDs, err := pathOriginAccessAppIDs(exposure)
	if err != nil {
		t.Fatal(err)
	}
	bypass := pathOriginAccessBypass(exposure)
	for name, expected := range map[string]string{
		fallbackHealthName: defaultAppID, testNativePathAPIName: apiAppID, "asset": apiAppID,
		publicPrefixName: "", "public-index": "", "separate-prefix": defaultAppID,
		privatePrefixName: privateAppID, "private-index": privateAppID,
	} {
		if appIDs[name] != expected {
			t.Errorf("route %s app ID = %q, want %q", name, appIDs[name], expected)
		}
		if want := expected == defaultAppID || expected == apiAppID; bypass[name] != want {
			t.Errorf("route %s bypass = %t, want %t", name, bypass[name], want)
		}
	}
	exposure.Status.Cloudflare.AccessApplications = exposure.Status.Cloudflare.AccessApplications[:1]
	if _, err := pathOriginAccessAppIDs(exposure); err == nil {
		t.Fatal("expected an error when the inherited application is missing")
	}
}

func TestRoutedAccessBypassBindsPlanAndDocumentDigest(t *testing.T) {
	const appID = "api-app"
	exposure := nativePathExposure("native-path-bypass", testTunnelName)
	exposure.UID = "path-exposure"
	exposure.Spec.Access = pathAdmissionAccess()
	access := tunnelconfig.PathAccess{
		Hash:              "bypass-intent",
		ApplicationIDs:    map[string]string{testNativePathAPIName: appID, testNativePathReadyName: appID, fallbackHealthName: "default-app"},
		ApplicationBypass: map[string]bool{testNativePathAPIName: true, testNativePathReadyName: true, fallbackHealthName: true},
	}
	options := tunnelconfig.PlanOptions{PathAccess: map[types.UID]tunnelconfig.PathAccess{exposure.UID: access}}
	plan, err := tunnelconfig.Plan([]cfztv1alpha1.CloudflareExposure{*exposure}, nil, options)
	if err != nil {
		t.Fatal(err)
	}
	if !pathAccessPlanMatches(plan.Routes[0], access) {
		t.Fatal("planned Access application assignments do not match the current authorization")
	}
	if plan.Routes[0].AccessBypass || plan.Config.Ingress[2].AccessBypass {
		t.Fatal("the 404 fallback must not include the Bypass assignment")
	}
	plan.Routes[0].PathOrigins[0].AccessBypass = false
	if pathAccessPlanMatches(plan.Routes[0], access) {
		t.Fatal("prewrite validation accepted a path with a dropped Bypass assignment")
	}
	bypassDigest, err := tunnelConfigurationHash(plan.Config)
	if err != nil {
		t.Fatal(err)
	}
	plan.Config.Ingress[0].AccessBypass = false
	changedDigest, err := tunnelConfigurationHash(plan.Config)
	if err != nil {
		t.Fatal(err)
	}
	if bypassDigest == changedDigest {
		t.Fatal("the ingress acknowledgement digest must cover the Bypass assignment")
	}
}

var _ = Describe("Native path ingress", func() {
	var (
		ctx        context.Context
		fakeCF     *cloudflare.FakeClient
		reconciler *CloudflareTunnelReconciler
	)
	BeforeEach(func() {
		ctx = context.Background()
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, exposureTestNamespace)
		fakeCF = cloudflare.NewFake()
		reconciler = &CloudflareTunnelReconciler{
			Client: indexedClient, Scheme: indexedClient.Scheme(), Recorder: newTestRecorder(),
			NewCloudflareClient: newFakeCloudflareClient(indexedClient, fakeCF), APIReader: k8sClient,
		}
	})

	It("publishes ordered path rules and a single stable snapshot beside a wildcard", func() {
		const name = "native-path-order"
		tunnel := readyTunnel(ctx, reconciler, name, name)
		exposure := nativePathExposure(name, tunnel.Name)
		wildcard := createExposure(ctx, name+"-wildcard", tunnel.Name, "*.example.com", false)
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure, wildcard)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		document, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(document.Ingress).To(Equal([]cloudflare.IngressRule{
			{Hostname: exposure.Spec.Hostname, Path: `^/api/ready\.json$`, Service: "http://ready.svc:8080"},
			{Hostname: exposure.Spec.Hostname, Path: cloudflare.IngressPath(testNativePathAPIMatch, false), Service: "http://api.svc:80"},
			{Hostname: exposure.Spec.Hostname, Service: tunnelconfig.CatchAllService},
			{Hostname: wildcard.Spec.Hostname, Service: "http://" + wildcard.Spec.Origin.Host + ":8096"},
			{Service: tunnelconfig.CatchAllService},
		}))
		status := fetchTunnel(ctx, tunnel.Name).Status
		Expect(status.Routes).To(HaveLen(2))
		route := status.Routes[0]
		Expect(route.PathOrigins).To(HaveLen(2))
		Expect(route.PathOrigins[0].Name).To(Equal(testNativePathReadyName))
		desired, err := resolvedExposureRouteHash(ctx, k8sClient, exposure, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(route.Hash).To(Equal(desired))
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)

		exposure.Spec.Routes[0], exposure.Spec.Routes[1] = exposure.Spec.Routes[1], exposure.Spec.Routes[0]
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure, wildcard)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(Equal(status.Routes))

		exposure.Spec.Routes[0].Origin.Port++
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure, wildcard)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		updated, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Ingress[0].Service).To(Equal("http://ready.svc:8081"))
		Expect(updated.Ingress[1:]).To(Equal(document.Ingress[1:]))
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes[0].Hash).NotTo(Equal(route.Hash))
	})

	It("stages and rotates a path CA and denies only its match when the source disappears", func() {
		const name = "native-path-ca"
		tunnel := readyTunnel(ctx, reconciler, name, name)
		oldDigest, oldCA := testTunnelCABundle()
		newDigest, newCA := testTunnelCABundle()
		ca := &corev1.ConfigMap{Name: name, Namespace: exposureTestNamespace, Data: map[string]string{testProfileCAKey: string(oldCA)}}
		Expect(k8sClient.Create(ctx, ca)).To(Succeed())
		exposure := nativePathExposure(name, tunnel.Name)
		exposure.Spec.Routes[1].Origin.Protocol = testHTTPSProtocol
		exposure.Spec.Routes[1].Origin.TLS = &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: ca.Name}}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		Eventually(func() []cfztv1alpha1.CloudflareExposure { return exposuresForCAConfigMap(ctx, indexedClient, ca) }).Should(ContainElement(HaveField("Name", name)))
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(BeEmpty())
		ds := fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(oldDigest))
		pod := createCATestPod(ctx, ds, "path-ca-old")
		setCATestDaemonSetReady(ctx, ds)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		old := fetchTunnel(ctx, tunnel.Name).Status.Routes[0]
		Expect(old.PathOrigins[0].CAHash).To(Equal(oldDigest))

		ca.Data[testProfileCAKey] = string(newCA)
		Expect(k8sClient.Update(ctx, ca)).To(Succeed())
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		ds = fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(oldDigest, newDigest))
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes[0]).To(Equal(old))
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		newPod := createCATestPod(ctx, ds, "path-ca-staged")
		setCATestDaemonSetReady(ctx, ds)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		rotated := fetchTunnel(ctx, tunnel.Name).Status.Routes[0]
		Expect(rotated.PathOrigins[0].CAHash).To(Equal(newDigest))
		Expect(rotated.PathOrigins[1]).To(Equal(old.PathOrigins[1]))
		document, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(document.Ingress[0].OriginRequest.CAPool).To(Equal(workload.CAMountPath + "/" + newDigest + ".pem"))
		Expect(k8sClient.Delete(ctx, newPod)).To(Succeed())
		ds = fetchCATestDaemonSet(ctx, reconciler, tunnel)
		createCATestPod(ctx, ds, "path-ca-current")
		setCATestDaemonSetReady(ctx, ds)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		oldKey := types.NamespacedName{Namespace: ds.Namespace, Name: tunnelCAReplicaName(tunnel, oldDigest)}
		Expect(k8sClient.Get(ctx, oldKey, &corev1.ConfigMap{})).To(MatchError(ContainSubstring("not found")))

		Expect(k8sClient.Delete(ctx, ca)).To(Succeed())
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		invalid := fetchTunnel(ctx, tunnel.Name).Status.Routes[0]
		Expect(invalid.PathOrigins[0].Reason).To(Equal(tunnelconfig.InvalidPathCA))
		Expect(invalid.PathOrigins[0].CAHash).To(BeEmpty())
		Expect(invalid.PathOrigins[1]).To(Equal(old.PathOrigins[1]))
		denied, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(denied.Ingress[0]).To(Equal(cloudflare.IngressRule{
			Hostname: exposure.Spec.Hostname, Path: document.Ingress[0].Path, Service: cloudflare.UnavailableService,
		}))
		Expect(denied.Ingress[1:]).To(Equal(document.Ingress[1:]))
	})
})

func nativePathExposure(name, tunnel string) *cfztv1alpha1.CloudflareExposure {
	return &cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: exposureTestNamespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname: name + ".example.com", TunnelRef: cfztv1alpha1.TunnelRef{Name: tunnel},
			Routes: []cfztv1alpha1.ExposureRoute{
				{Name: testNativePathAPIName, Match: cfztv1alpha1.RouteMatch{PathPrefix: testNativePathAPIMatch}, Origin: cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "api.svc", Port: 80}},
				{Name: testNativePathReadyName, Match: cfztv1alpha1.RouteMatch{ExactPath: "/api/ready.json"}, Origin: cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "ready.svc", Port: 8080}},
			},
		},
	}
}
