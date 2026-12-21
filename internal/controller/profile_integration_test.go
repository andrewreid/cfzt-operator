package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/readiness"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

const profileTestTimeout = 8 * time.Second

var _ = Describe("Exposure profile integration", func() {
	It("publishes and withdraws a Service source as its namespaced profile changes", func() {
		const name = "profile-service"
		fake, tunnel := newGatewayTestTunnel(name)
		startProfileTestManager(name, fake, nil, nil)
		service := createService(ctx, name, "backend", 8443)
		backend := service.Name + "." + service.Namespace + ".svc.cluster.local"
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: "shared", Namespace: name,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
				Origin: &cfztv1alpha1.ExposureProfileOrigin{
					TLS: &cfztv1alpha1.ExposureProfileTLS{},
					Timeouts: &cfztv1alpha1.OriginTimeouts{
						Connect: &metav1.Duration{Duration: 25 * time.Second}, TLSHandshake: &metav1.Duration{Duration: 4 * time.Second},
					},
				},
			},
		}
		foreign := profile.DeepCopy()
		foreign.Namespace = "profile-other-namespace"
		ensureNamespace(ctx, foreign.Namespace)
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		exposure := newProfileTestExposure(tunnel, profile)
		exposure.Annotations = map[string]string{"test.example/source": "user-configured"}
		exposure.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "v1", Kind: origin.ServiceKind, Name: service.Name}
		exposure.Spec.Origin = &cfztv1alpha1.OriginSpec{
			Protocol: testHTTPSProtocol, Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: 3 * time.Second}},
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForProfileWithdrawal(fake, exposure, profile.Name)
		Expect(fake.DNSWriteCalls()).To(BeZero())

		By("publishing the route when its local profile is created")
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		waitForProfileReady(profile, metav1.ConditionTrue)
		Expect(profile.Finalizers).To(BeEmpty())
		Expect(profile.OwnerReferences).To(BeEmpty())
		want := &cloudflare.OriginRequest{ConnectTimeout: 3, TLSTimeout: 4}
		target := "https://" + backend + ":8443"
		waitForGatewayRoute(fake, exposure, target, want)
		expectGatewayDNS(fake, exposure)
		Expect(exposure.Spec.Origin).To(Equal(&cfztv1alpha1.OriginSpec{
			Protocol: testHTTPSProtocol, Host: backend, Port: 8443,
			Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: 3 * time.Second}},
		}))
		Expect(exposure.OwnerReferences).To(HaveLen(1))
		Expect(exposure.OwnerReferences[0].UID).To(Equal(service.UID))
		Expect(exposure.Annotations).To(Equal(map[string]string{"test.example/source": "user-configured"}))
		baseline := exposure.DeepCopy()
		initialHash := exposure.Status.Cloudflare.PublicHostnameRouteHash
		initialProfile := profile.DeepCopy()

		By("applying profile timeout changes without rewriting the exposure")
		updateProfileTestObject(profile, func() { profile.Spec.Origin.Timeouts.TLSHandshake.Duration = 7 * time.Second })
		waitForProfileReady(profile, metav1.ConditionTrue)
		want.TLSTimeout = 7
		waitForGatewayRoute(fake, exposure, target, want)
		Expect(exposure.Status.Cloudflare.PublicHostnameRouteHash).To(MatchRegexp("^sha256:[0-9a-f]{64}$"))
		Expect(exposure.Status.Cloudflare.PublicHostnameRouteHash).NotTo(Equal(initialHash))
		expectProfileExposureUnchanged(exposure, baseline)

		By("withdrawing ingress when the profile is deleted and rebinding a replacement")
		replacement := &cfztv1alpha1.CloudflareExposureProfile{Name: profile.Name, Namespace: profile.Namespace, Spec: initialProfile.Spec}
		Expect(k8sClient.Delete(ctx, profile)).To(Succeed())
		waitForProfileWithdrawal(fake, exposure, profile.Name)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(profile), profile)).To(MatchError(apierrors.IsNotFound, "a deleted profile"))
		expectProfileExposureUnchanged(exposure, baseline)
		Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
		Expect(replacement.UID).NotTo(Equal(initialProfile.UID))
		Expect(replacement.Generation).To(Equal(initialProfile.Generation))
		want.TLSTimeout = 4
		waitForGatewayRoute(fake, exposure, target, want)
		Expect(exposure.Status.Cloudflare.PublicHostnameRouteHash).NotTo(Equal(initialHash))
		expectProfileExposureUnchanged(exposure, baseline)

		By("cleaning up the exposure's DNS when its profile is missing")
		Expect(k8sClient.Delete(ctx, replacement)).To(Succeed())
		waitForProfileWithdrawal(fake, exposure, profile.Name)
		deleteGatewayExposure(exposure)
		records, err := fake.DNSRecords().List(ctx, promotionZoneID, exposure.Spec.Hostname, testCNAMERecordType)
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(BeEmpty())
	})

	It("requires a bare-host Access app and withdraws an inherited invalid CA", func() {
		const name = "profile-security"
		fake, tunnel := newGatewayTestTunnel(name)
		ds := startProfileTestManager(name, fake, nil, nil)
		digest, bundle := testTunnelCABundle()
		ca := &corev1.ConfigMap{Name: "roots", Namespace: name, Data: map[string]string{workload.CABundleKey: string(bundle)}}
		Expect(k8sClient.Create(ctx, ca)).To(Succeed())
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: "secure", Namespace: name,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
				RequireAccess: true,
				Origin: &cfztv1alpha1.ExposureProfileOrigin{
					TLS: &cfztv1alpha1.ExposureProfileTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: ca.Name, Key: workload.CABundleKey}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		waitForProfileReady(profile, metav1.ConditionTrue)
		exposure := newProfileTestExposure(tunnel, profile)
		exposure.Spec.Origin.Protocol = testHTTPSProtocol
		exposure.Spec.Access.Enabled = true
		exposure.Spec.Access.Applications = defaultAccessApplications(exposure.Spec.Hostname)
		exposure.Spec.Access.Applications[0].Domains[0] += "/protected"
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForProfileWithdrawal(fake, exposure, "bare hostname")
		Expect(fake.DNSWriteCalls()).To(BeZero())
		apps, err := fake.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(apps).To(BeEmpty())

		By("publishing only after the explicit root app and verified HTTPS are configured")
		updateProfileTestObject(exposure, func() { exposure.Spec.Access.Applications = defaultAccessApplications(exposure.Spec.Hostname) })
		wantSpec := exposure.Spec.DeepCopy()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(Succeed())
			g.Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(digest))
		}, profileTestTimeout).Should(Succeed())
		createCATestPod(ctx, ds, "ready")
		setCATestDaemonSetReady(ctx, ds)
		target := "https://" + exposure.Spec.Origin.Host + ":8096"
		request := &cloudflare.OriginRequest{CAPool: workload.CAMountPath + "/" + digest + ".pem"}
		waitForGatewayRoute(fake, exposure, target, request)
		expectGatewayDNS(fake, exposure)
		apps, err = fake.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(apps).To(HaveLen(1))
		Expect(apps[0].PolicyUUIDs).To(Equal([]string{testUUID1}))
		Expect(exposure.Spec).To(Equal(*wantSpec))

		By("withdrawing ingress when a ConfigMap used only by the profile becomes invalid")
		updateProfileTestObject(ca, func() { ca.Data[workload.CABundleKey] = "invalid PEM" })
		waitForProfileReady(profile, metav1.ConditionFalse)
		waitForProfileWithdrawal(fake, exposure, ca.Name)
		Expect(exposure.Spec).To(Equal(*wantSpec))

		By("recovering through the ConfigMap watch")
		updateProfileTestObject(ca, func() { ca.Data[workload.CABundleKey] = string(bundle) })
		waitForProfileReady(profile, metav1.ConditionTrue)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(Succeed())
			g.Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(digest))
		}, profileTestTimeout).Should(Succeed())
		setCATestDaemonSetReady(ctx, ds)
		waitForGatewayRoute(fake, exposure, target, request)
		Expect(exposure.Spec).To(Equal(*wantSpec))
	})

	It("schedules a profile-only check and records gate status for HealthAware failover", func() {
		const name = "profile-health"
		const gateName = "recovery-database"
		fake, tunnel := newGatewayTestTunnel(name)
		_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{promotionSignalCRD()}})
		Expect(err).NotTo(HaveOccurred())
		gates, err := readiness.NewEvaluator(k8sClient, k8sClient.RESTMapper(), []readiness.AllowedResource{{
			APIVersion: promotionSignalAPIVersion, Kind: promotionSignalKind, Resource: promotionSignalResource, Namespaces: []string{name},
		}})
		Expect(err).NotTo(HaveOccurred())
		checks := make(chan health.Request, 8)
		scheduler := &HealthReconciler{Query: func(_ context.Context, _ string, _ map[string][]byte, request health.Request) (health.Result, error) {
			select {
			case checks <- request:
			default:
			}
			return healthySchedulerResult(), nil
		}}
		ds := startProfileTestManager(name, fake, gates, scheduler)
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: "monitored", Namespace: name,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{HealthCheck: &cfztv1alpha1.ExposureProfileHealthCheck{}},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		waitForProfileReady(profile, metav1.ConditionTrue)
		want := (cfztv1alpha1.HealthCheckSpec{}).Effective()
		Expect(cfztv1alpha1.HealthCheckSpec(*profile.Spec.HealthCheck)).To(Equal(want))
		exposure := newProfileTestExposure(tunnel, profile)
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
			Group: name, PromotionPolicy: cfztv1alpha1.PromotionHealthAware,
			ReadinessGates: []cfztv1alpha1.ReadinessGate{{APIVersion: promotionSignalAPIVersion, Kind: promotionSignalKind, Name: gateName, Condition: ConditionReady}},
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		wantSpec := exposure.Spec.DeepCopy()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(Succeed())
			g.Expect(ds.Spec.Template.Annotations).To(HaveKey(workload.ProbeChecksumAnnotation))
		}, profileTestTimeout).Should(Succeed())
		createHealthTestPod(ctx, ds, "current", "10.0.0.32", true)
		setCATestDaemonSetReady(ctx, ds)

		var request health.Request
		Eventually(checks, profileTestTimeout).Should(Receive(&request))
		Expect(request.Check).To(Equal(want))
		Expect(request.Hostname).To(Equal(exposure.Spec.Hostname))
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), exposure)).To(Succeed())
			g.Expect(exposure.Status.HealthCheck).NotTo(BeNil())
			g.Expect(exposure.Status.HealthCheck.RespondingConnectors).To(Equal(int32(1)))
			g.Expect(exposure.Status.HealthCheck.ObservedGeneration).To(Equal(exposure.Generation))
			g.Expect(exposure.Status.Promotion).NotTo(BeNil())
			g.Expect(exposure.Status.Promotion.ReadinessGates).To(HaveLen(1))
			g.Expect(exposure.Status.Promotion.ReadinessGates[0].Status).To(Equal(metav1.ConditionUnknown))
		}, profileTestTimeout).Should(Succeed())
		Expect(exposure.Spec).To(Equal(*wantSpec))
		baseline := exposure.DeepCopy()
		firstHash := exposure.Status.HealthCheck.RouteHash
		Expect(firstHash).NotTo(BeEmpty())
		tunnel = fetchTunnel(ctx, tunnel.Name)
		configWrites := fake.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
		Expect(fake.DNSWriteCalls()).To(BeZero())

		By("probing a new profile generation and rechecking gate evidence")
		signalTime := time.Now().UTC().Truncate(time.Second)
		(&promotionTestSite{exposure: exposure, gateName: gateName}).setSignal(signalTime, signalTime)
		updateProfileTestObject(profile, func() { profile.Spec.HealthCheck.HTTPGet.Path = "/origin-ready" })
		Eventually(checks, profileTestTimeout).Should(Receive(&request))
		want.HTTPGet.Path = "/origin-ready"
		Expect(request.Check).To(Equal(want))
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), exposure)).To(Succeed())
			g.Expect(exposure.Status.HealthCheck).NotTo(BeNil())
			g.Expect(exposure.Status.HealthCheck.RouteHash).NotTo(Equal(firstHash))
			g.Expect(exposure.Status.HealthCheck.RespondingConnectors).To(Equal(int32(1)))
			g.Expect(exposure.Status.Promotion).NotTo(BeNil())
			g.Expect(exposure.Status.Promotion.ReadinessGates).To(HaveLen(1))
			gate := exposure.Status.Promotion.ReadinessGates[0]
			g.Expect(gate.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(gate.ObservedAt).NotTo(BeNil())
			g.Expect(gate.ObservedAt.Unix()).To(Equal(signalTime.Unix()))
			g.Expect(meta.IsStatusConditionTrue(exposure.Status.Conditions, ConditionReadinessGatesReady)).To(BeTrue())
		}, profileTestTimeout).Should(Succeed())
		expectProfileExposureUnchanged(exposure, baseline)
		Expect(fake.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(configWrites))
	})
})

func startProfileTestManager(name string, fake *cloudflare.FakeClient, gates *readiness.Evaluator, scheduler *HealthReconciler) *appsv1.DaemonSet {
	GinkgoHelper()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: k8sClient.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: new(true)},
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{name: {}},
			ByObject: map[client.Object]cache.ByObject{
				&cfztv1alpha1.CloudflareTunnel{}: {Field: fields.OneTermEqualSelector("metadata.name", name)},
			},
		},
	})
	Expect(err).NotTo(HaveOccurred())
	base := Base{
		Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Recorder: newTestRecorder(),
		NewCloudflareClient: newFakeCloudflareClient(mgr.GetAPIReader(), fake),
	}
	Expect((&CloudflareExposureProfileReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr)).To(Succeed())
	Expect((&CloudflareExposureReconciler{Base: base, APIReader: mgr.GetAPIReader(), SiteID: name, GateEvaluator: gates}).SetupWithManager(mgr)).To(Succeed())
	Expect((&CloudflareTunnelReconciler{Base: base, APIReader: mgr.GetAPIReader(), ProbeImage: "probe:profile-test"}).SetupWithManager(mgr)).To(Succeed())
	if scheduler != nil {
		scheduler.Client, scheduler.APIReader = mgr.GetClient(), mgr.GetAPIReader()
		Expect(scheduler.SetupWithManager(mgr)).To(Succeed())
	}
	mgrCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(mgrCtx) }()
	DeferCleanup(func() {
		cancel()
		Eventually(stopped, profileTestTimeout).Should(Receive(Succeed()))
	})
	ds := &appsv1.DaemonSet{}
	key := client.ObjectKey{Namespace: name, Name: naming.DaemonSetName(name)}
	Eventually(func() error { return k8sClient.Get(ctx, key, ds) }, profileTestTimeout).Should(Succeed())
	markDaemonSetReady(ctx, ds)
	return ds
}

func newProfileTestExposure(tunnel *cfztv1alpha1.CloudflareTunnel, profile *cfztv1alpha1.CloudflareExposureProfile) *cfztv1alpha1.CloudflareExposure {
	exposure := validAdmissionExposure(tunnel.Name)
	exposure.Namespace = profile.Namespace
	exposure.Spec.TunnelRef.Name = tunnel.Name
	exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
	exposure.Spec.Access = cfztv1alpha1.AccessSpec{}
	return exposure
}

func updateProfileTestObject(object client.Object, change func()) {
	GinkgoHelper()
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			return err
		}
		change()
		return k8sClient.Update(ctx, object)
	})).To(Succeed())
}

func waitForProfileReady(profile *cfztv1alpha1.CloudflareExposureProfile, status metav1.ConditionStatus) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(profile), profile)).To(Succeed())
		ready := meta.FindStatusCondition(profile.Status.Conditions, ConditionReady)
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.ObservedGeneration).To(Equal(profile.Generation))
		g.Expect(ready.Status).To(Equal(status), "%+v", ready)
		progressing := meta.FindStatusCondition(profile.Status.Conditions, ConditionProgressing)
		g.Expect(progressing).NotTo(BeNil())
		g.Expect(progressing.ObservedGeneration).To(Equal(profile.Generation))
		g.Expect(progressing.Status).NotTo(Equal(status), "%+v", progressing)
	}, profileTestTimeout).Should(Succeed())
}

func waitForProfileWithdrawal(fake *cloudflare.FakeClient, exposure *cfztv1alpha1.CloudflareExposure, dependency string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), exposure)).To(Succeed())
		ready := meta.FindStatusCondition(exposure.Status.Conditions, ConditionReady)
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionFalse), "%+v", ready)
		g.Expect(ready.Reason).To(Equal(ReasonProfileInvalid))
		g.Expect(ready.ObservedGeneration).To(Equal(exposure.Generation))
		g.Expect(ready.Message).To(ContainSubstring(dependency))
		g.Expect(exposure.Status.Cloudflare.PublicHostnameRouteHash).To(BeEmpty())
		tunnel := fetchTunnel(ctx, exposure.Spec.TunnelRef.Name)
		g.Expect(tunnel.Status.PendingIngressDocHash).To(BeEmpty())
		g.Expect(routeHashForExposure(tunnel, exposure)).To(BeEmpty())
		document, err := fake.Configuration(tunnel.Status.TunnelId)
		g.Expect(err).NotTo(HaveOccurred())
		for _, rule := range document.Ingress {
			g.Expect(rule.Hostname).NotTo(Equal(exposure.Spec.Hostname))
		}
	}, profileTestTimeout).Should(Succeed())
}

func expectProfileExposureUnchanged(exposure, baseline *cfztv1alpha1.CloudflareExposure) {
	GinkgoHelper()
	Expect(exposure.UID).To(Equal(baseline.UID))
	Expect(exposure.Generation).To(Equal(baseline.Generation))
	Expect(exposure.Spec).To(Equal(baseline.Spec))
	Expect(exposure.Finalizers).To(Equal(baseline.Finalizers))
	Expect(exposure.Annotations).To(Equal(baseline.Annotations))
	Expect(exposure.OwnerReferences).To(Equal(baseline.OwnerReferences))
}
