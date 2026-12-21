package controller

import (
	"context"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const (
	gatewayTestGroup      = "gateway.networking.k8s.io"
	gatewayTestController = "example.com/test-gateway-controller"
	gatewayTestSection    = "listener"
	gatewayTestObjectType = "object"
	gatewayTestTimeout    = 8 * time.Second
)

var _ = Describe("Gateway API sources", func() {
	It("starts both controllers without Gateway API CRDs and publishes a Service source", func() {
		const name = "gateway-crds-absent"
		fakeCF, tunnel := newGatewayTestTunnel(name)
		available, err := DiscoverGatewayAPI(ctx, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(available).To(Equal(GatewayAPIAvailability{}))
		startGatewayTestManager(name, fakeCF, available)
		service := createService(ctx, name, "standalone", 8080)
		exposure := &cfztv1alpha1.CloudflareExposure{
			Name: "service", Namespace: name,
			Spec: cfztv1alpha1.CloudflareExposureSpec{
				TunnelRef: cfztv1alpha1.TunnelRef{Name: tunnel.Name}, Hostname: name + ".example.com",
				SourceRef: &cfztv1alpha1.SourceRef{ApiVersion: "v1", Kind: origin.ServiceKind, Name: service.Name},
			},
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		waitForGatewayRoute(fakeCF, exposure, "http://"+service.Name+"."+name+".svc.cluster.local:8080", nil)
		expectGatewayDNS(fakeCF, exposure)
		deleteGatewayExposure(exposure)
	})

	It("updates a Gateway listener destination when Service labels change and withdraws revoked route ingress", func() {
		const name = "gateway-http-sources"
		const routedHostname = "routed.example.com"
		const directHostname = "direct.example.com"
		const backendHostname = "origin-backend.example.com"
		available := installGatewayTestCRDs()
		fakeCF, tunnel := newGatewayTestTunnel(name)
		reader := newGatewayTestReader()
		gateway := newGatewayTestListener(reader, name, "HTTP", 8080)
		backend := createService(ctx, name, "backend", 8081)
		route := newGatewayTestRoute(reader, gateway, origin.HTTPRouteKind, "routed", routedHostname, backend.Name, 8081)
		backendRoute := newGatewayTestRoute(reader, gateway, origin.HTTPRouteKind, "backend", backendHostname, backend.Name, 8081)
		first := createService(ctx, name, "first-proxy", 8080)
		first.Labels = map[string]string{origin.GatewayNameLabel: gateway.GetName()}
		Expect(k8sClient.Update(ctx, first)).To(Succeed())
		second := createService(ctx, name, "second-proxy", 8080)

		By("waiting for accepted ingress before publishing DNS for a plain HTTP backend")
		base := Base{
			Client: indexedClient, Scheme: k8sClient.Scheme(), Recorder: newTestRecorder(),
			NewCloudflareClient: newFakeCloudflareClient(reader, fakeCF),
		}
		tunnelReconciler := &CloudflareTunnelReconciler{Base: base, APIReader: reader, GatewayAPI: available}
		reconcileTunnel(ctx, tunnelReconciler, tunnel.Name)
		backendExposure := newGatewayTestExposure(name, "backend", "", backendRoute, cfztv1alpha1.RoutingModeBackend, testProtocolHTTP)
		exposureReconciler := &CloudflareExposureReconciler{Base: base, APIReader: reader, GatewayAPI: available}
		reconcileExposure(ctx, exposureReconciler, backendExposure)
		reconcileExposure(ctx, exposureReconciler, backendExposure)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(backendExposure), backendExposure)).To(Succeed())
		Expect(backendExposure.Spec.Hostname).To(Equal(backendHostname))
		condition := meta.FindStatusCondition(backendExposure.Status.Conditions, ConditionReady)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(ReasonTunnelNotReady))
		Expect(condition.Message).To(Equal(waitingForIngressRoute))
		Expect(fakeCF.DNSWriteCalls()).To(BeZero())

		startGatewayTestManager(name, fakeCF, available)
		routed := newGatewayTestExposure(name, "routed", "", route, cfztv1alpha1.RoutingModeGateway, testProtocolHTTP)
		direct := newGatewayTestExposure(name, "direct", directHostname, gateway, cfztv1alpha1.RoutingModeGateway, testProtocolHTTP)
		oldTarget := "http://first-proxy." + name + ".svc.cluster.local:8080"
		newTarget := "http://second-proxy." + name + ".svc.cluster.local:8080"
		backendTarget := "http://backend." + name + ".svc.cluster.local:8081"
		waitForGatewayRoute(fakeCF, backendExposure, backendTarget, nil)
		waitForGatewayRoute(fakeCF, routed, oldTarget, &cloudflare.OriginRequest{HTTPHostHeader: routedHostname})
		waitForGatewayRoute(fakeCF, direct, oldTarget, &cloudflare.OriginRequest{HTTPHostHeader: directHostname})
		assertGatewaySource(routed, route, routedHostname, cfztv1alpha1.RoutingModeGateway, testProtocolHTTP)
		assertGatewaySource(direct, gateway, directHostname, cfztv1alpha1.RoutingModeGateway, testProtocolHTTP)
		expectGatewayDNS(fakeCF, routed)
		expectGatewayDNS(fakeCF, direct)
		firstHash := routeHashForExposure(fetchTunnel(ctx, tunnel.Name), routed)
		Expect(firstHash).NotTo(BeEmpty())

		By("withdrawing the ambiguous routes when a second Service claims the listener")
		second.Labels = map[string]string{origin.GatewayNameLabel: gateway.GetName()}
		Expect(k8sClient.Update(ctx, second)).To(Succeed())
		waitForGatewayWithdrawal(fakeCF, routed)
		waitForGatewayWithdrawal(fakeCF, direct)

		By("resolving the surviving listener Service without persisting its host or port")
		first.Labels = nil
		Expect(k8sClient.Update(ctx, first)).To(Succeed())
		waitForGatewayRoute(fakeCF, routed, newTarget, &cloudflare.OriginRequest{HTTPHostHeader: routedHostname})
		waitForGatewayRoute(fakeCF, direct, newTarget, &cloudflare.OriginRequest{HTTPHostHeader: directHostname})
		assertGatewaySource(routed, route, routedHostname, cfztv1alpha1.RoutingModeGateway, testProtocolHTTP)
		accepted := fetchTunnel(ctx, tunnel.Name)
		acceptedHash := routeHashForExposure(accepted, routed)
		Expect(acceptedHash).NotTo(BeEmpty())
		Expect(acceptedHash).NotTo(Equal(firstHash))
		expectGatewayDNS(fakeCF, routed)
		expectGatewayDNS(fakeCF, direct)

		By("reaccepting a changed HTTPRoute backend behind the same Gateway destination")
		acceptedExposure := routed.DeepCopy()
		replacement := createService(ctx, name, "replacement-backend", 8081)
		previousGeneration := route.GetGeneration()
		Expect(unstructured.SetNestedSlice(route.Object, gatewayTestBackendRules(replacement.Name, 8081), testKeySpec, testKeyRules)).To(Succeed())
		Expect(reader.Update(ctx, route)).To(Succeed())
		Expect(route.GetGeneration()).To(BeNumerically(">", previousGeneration))
		setGatewayTestRouteStatus(reader, route, gateway, true)
		Eventually(func() string {
			return routeHashForExposure(fetchTunnel(ctx, tunnel.Name), routed)
		}, gatewayTestTimeout).Should(And(Not(BeEmpty()), Not(Equal(acceptedHash))))
		waitForGatewayRoute(fakeCF, routed, newTarget, &cloudflare.OriginRequest{HTTPHostHeader: routedHostname})
		check := (cfztv1alpha1.HealthCheckSpec{}).Effective()
		_, probeHash, _, reason := healthRequestForRoute(ctx, reader, available, acceptedExposure, accepted, check)
		Expect(reason).To(Equal(healthWaitingForRoute))
		Expect(probeHash).To(BeEmpty())
		Expect(verifyExpectedPromotionRoute(ctx, reader, available, acceptedExposure, accepted, acceptedHash)).To(MatchError(errPromotionInputsChanged))
		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.IngressDocHash).To(Equal(accepted.Status.IngressDocHash))
		_, currentProbeHash, _, reason := healthRequestForRoute(ctx, reader, available, routed, current, check)
		Expect(reason).To(BeEmpty())
		Expect(currentProbeHash).To(Equal(routeHashForExposure(current, routed)))
		Expect(verifyExpectedPromotionRoute(ctx, reader, available, routed, current, currentProbeHash)).To(Succeed())

		By("revoking the selected parent through a status-only change")
		setGatewayTestRouteStatus(reader, route, gateway, false)
		waitForGatewayWithdrawal(fakeCF, routed)
		waitForGatewayRoute(fakeCF, direct, newTarget, &cloudflare.OriginRequest{HTTPHostHeader: directHostname})
		waitForGatewayRoute(fakeCF, backendExposure, backendTarget, nil)
		expectGatewayDNS(fakeCF, direct)
		expectGatewayDNS(fakeCF, backendExposure)

		// Envtest does not run garbage collection. Deleting the Exposure
		// explicitly exercises the finalizer a source cascade would trigger.
		Expect(reader.Delete(ctx, route)).To(Succeed())
		deleteGatewayExposure(routed)
		records, err := fakeCF.DNSRecords().List(ctx, promotionZoneID, routed.Spec.Hostname, testCNAMERecordType)
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(BeEmpty())
		deleteGatewayExposure(direct)
		deleteGatewayExposure(backendExposure)
	})

	It("uses the same TLSRoute backend for ingress, health, promotion and switchover", func() {
		const name = "gateway-tls-backend"
		const hostname = name + ".example.com"
		available := installGatewayTestCRDs()
		fakeCF, tunnel := newGatewayTestTunnel(name)
		reader := newGatewayTestReader()
		gateway := newGatewayTestListener(reader, name, "TLS", 8443)
		backend := createService(ctx, name, "backend", 9443)
		route := newGatewayTestRoute(reader, gateway, origin.TLSRouteKind, "backend", hostname, backend.Name, 9443)
		startGatewayTestManager(name, fakeCF, available)
		exposure := newGatewayTestExposure(name, "backend", "", route, cfztv1alpha1.RoutingModeBackend, testHTTPSProtocol)
		waitForGatewayRoute(fakeCF, exposure, "https://backend."+name+".svc.cluster.local:9443", &cloudflare.OriginRequest{OriginServerName: hostname})
		assertGatewaySource(exposure, route, hostname, cfztv1alpha1.RoutingModeBackend, testHTTPSProtocol)
		expectGatewayDNS(fakeCF, exposure)

		currentTunnel := fetchTunnel(ctx, tunnel.Name)
		hash := routeHashForExposure(currentTunnel, exposure)
		Expect(hash).NotTo(BeEmpty())
		check := (cfztv1alpha1.HealthCheckSpec{}).Effective()
		probe, probeHash, _, reason := healthRequestForRoute(ctx, reader, available, exposure, currentTunnel, check)
		Expect(reason).To(BeEmpty())
		Expect(probeHash).To(Equal(hash))
		Expect(probe.Hostname).To(Equal(hostname))
		Expect(probe.Origin.Host).To(Equal("backend." + name + ".svc.cluster.local"))
		Expect(probe.Origin.Port).To(Equal(int32(9443)))
		Expect(probe.Origin.RoutingMode).To(BeEmpty())
		Expect(probe.Origin.TLS).NotTo(BeNil())
		Expect(probe.Origin.TLS.ServerName).To(Equal(hostname))
		Expect(verifyExpectedPromotionRoute(ctx, reader, available, exposure, currentTunnel, hash)).To(Succeed())

		incumbent := exposure.DeepCopy()
		incumbent.Spec.Failover = &cfztv1alpha1.FailoverSpec{PromotionPolicy: cfztv1alpha1.PromotionHealthAware}
		incumbent.Spec.HealthCheck = &check
		incumbent.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{
			Role: rolePrimary, SiteID: name, LeaseOwner: name, HealthDecision: cloudflare.HealthDecisionServing,
			ObservedPrimaryTunnelID: currentTunnel.Status.TunnelId,
		}
		incumbent.Status.Promotion = &cfztv1alpha1.PromotionStatus{
			ObservedGeneration: incumbent.Generation, ConfigurationFingerprint: "matching-configuration",
		}
		setExposureCondition(incumbent, ConditionPublicationReady, metav1.ConditionTrue, ReasonReconciled, "Exposure reconciled")
		setExposureCondition(incumbent, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch, "Configuration matches")
		switchover := &CloudflareFailoverRequestReconciler{APIReader: reader, GatewayAPI: available, SiteID: name}
		Expect(switchover.sourceServing(ctx, incumbent, currentTunnel)).To(BeTrue())

		By("advancing the route generation without updating the parent acceptance conditions")
		previousGeneration := route.GetGeneration()
		Expect(unstructured.SetNestedStringSlice(route.Object, []string{hostname, name + "-alternate.example.com"}, testKeySpec, "hostnames")).To(Succeed())
		Expect(reader.Update(ctx, route)).To(Succeed())
		Expect(route.GetGeneration()).To(BeNumerically(">", previousGeneration))
		_, probeHash, _, reason = healthRequestForRoute(ctx, reader, available, exposure, currentTunnel, check)
		Expect(reason).To(Equal(healthOriginUnavailable))
		Expect(probeHash).To(BeEmpty())
		Expect(verifyExpectedPromotionRoute(ctx, reader, available, exposure, currentTunnel, hash)).To(MatchError(origin.ErrInvalidOrigin))
		Expect(switchover.sourceServing(ctx, incumbent, currentTunnel)).To(BeFalse())
		waitForGatewayWithdrawal(fakeCF, exposure)
		deleteGatewayExposure(exposure)
	})
})

func installGatewayTestCRDs() GatewayAPIAvailability {
	GinkgoHelper()
	fixtures := []struct {
		kind, plural, singular string
		scope                  apiextensionsv1.ResourceScope
	}{
		{origin.GatewayClassKind, "gatewayclasses", "gatewayclass", apiextensionsv1.ClusterScoped},
		{origin.GatewayKind, "gateways", "gateway", apiextensionsv1.NamespaceScoped},
		{origin.HTTPRouteKind, "httproutes", "httproute", apiextensionsv1.NamespaceScoped},
		{origin.TLSRouteKind, "tlsroutes", "tlsroute", apiextensionsv1.NamespaceScoped},
	}
	options := envtest.CRDInstallOptions{ErrorIfPathMissing: true}
	for _, fixture := range fixtures {
		name := fixture.plural + "." + gatewayTestGroup
		if directory := os.Getenv("CFZT_GATEWAY_API_CRD_DIR"); directory != "" {
			options.Paths = append(options.Paths, filepath.Join(directory, gatewayTestGroup+"_"+fixture.plural+".yaml"))
			continue
		}
		options.CRDs = append(options.CRDs, &apiextensionsv1.CustomResourceDefinition{
			Name: name,
			Annotations: map[string]string{
				apiextensionsv1.KubeAPIApprovedAnnotation: "unapproved, test-only",
			},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: gatewayTestGroup, Scope: fixture.scope,
				Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: fixture.kind, Plural: fixture.plural, Singular: fixture.singular},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
					Name: "v1", Served: true, Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type: gatewayTestObjectType, Properties: map[string]apiextensionsv1.JSONSchemaProps{
							testKeySpec:   {Type: gatewayTestObjectType, XPreserveUnknownFields: new(true)},
							testKeyStatus: {Type: gatewayTestObjectType, XPreserveUnknownFields: new(true)},
						},
					}},
					Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				}},
			},
		})
	}
	crds, err := envtest.InstallCRDs(cfg, options)
	DeferCleanup(func() {
		Expect(envtest.UninstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: crds})).To(Succeed())
		Eventually(func(g Gomega) {
			available, err := DiscoverGatewayAPI(ctx, k8sClient)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(available).To(Equal(GatewayAPIAvailability{}))
			for _, crd := range crds {
				object := gatewayTestObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", crd.Name, nil)
				g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object))).To(BeTrue(), crd.Name)
			}
		}, gatewayTestTimeout).Should(Succeed())
	})
	Expect(err).NotTo(HaveOccurred())
	available, err := DiscoverGatewayAPI(ctx, newGatewayTestReader())
	Expect(err).NotTo(HaveOccurred())
	Expect(available).To(Equal(GatewayAPIAvailability{Gateway: true, GatewayClass: true, HTTPRoute: true, TLSRoute: true}))
	return available
}

func newGatewayTestReader() client.Client {
	GinkgoHelper()
	reader, err := client.New(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	return reader
}

func newGatewayTestTunnel(name string) (*cloudflare.FakeClient, *cfztv1alpha1.CloudflareTunnel) {
	GinkgoHelper()
	ensureCredentialsSecret(ctx, name, testCredsSecretName)
	fakeCF := cloudflare.NewFake()
	fakeCF.AddZone(promotionZoneID, promotionZoneName)
	tunnel := &cfztv1alpha1.CloudflareTunnel{
		Name: name,
		Spec: cfztv1alpha1.CloudflareTunnelSpec{
			CredentialsSecretRef: cfztv1alpha1.CredentialsSecretRef{Name: testCredsSecretName},
			TunnelName:           name, Dns: cfztv1alpha1.DnsSpec{Manage: true},
			Cloudflared: cfztv1alpha1.CloudflaredSpec{Namespace: name},
		},
	}
	Expect(k8sClient.Create(ctx, tunnel)).To(Succeed())
	return fakeCF, tunnel
}

func startGatewayTestManager(name string, fakeCF *cloudflare.FakeClient, available GatewayAPIAvailability) {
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
		NewCloudflareClient: newFakeCloudflareClient(mgr.GetAPIReader(), fakeCF),
	}
	Expect((&CloudflareExposureReconciler{
		Base: base, APIReader: mgr.GetAPIReader(), GatewayAPI: available, SiteID: name,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&CloudflareTunnelReconciler{
		Base: base, APIReader: mgr.GetAPIReader(), GatewayAPI: available,
	}).SetupWithManager(mgr)).To(Succeed())
	mgrCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(mgrCtx) }()
	DeferCleanup(func() {
		cancel()
		Eventually(stopped, gatewayTestTimeout).Should(Receive(Succeed()))
	})
	key := client.ObjectKey{Namespace: name, Name: naming.DaemonSetName(name)}
	ds := &appsv1.DaemonSet{}
	Eventually(func() error { return k8sClient.Get(ctx, key, ds) }, gatewayTestTimeout).Should(Succeed())
	markDaemonSetReady(ctx, ds)
}

func gatewayTestObject(apiVersion, kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetAPIVersion(apiVersion)
	object.SetKind(kind)
	object.SetNamespace(namespace)
	object.SetName(name)
	if spec != nil {
		object.Object[testKeySpec] = spec
	}
	return object
}

func gatewayTestCondition(generation int64, kind string, passed bool) map[string]any {
	status, reason := "True", kind
	if !passed {
		status, reason = "False", "Rejected"
	}
	return map[string]any{
		"type": kind, testKeyStatus: status, "reason": reason, "message": reason,
		"observedGeneration": generation, "lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
	}
}

func newGatewayTestListener(reader client.Client, namespace, protocol string, port int64) *unstructured.Unstructured {
	GinkgoHelper()
	class := gatewayTestObject(origin.HTTPRouteAPIVersion, origin.GatewayClassKind, "", namespace, map[string]any{
		"controllerName": gatewayTestController,
	})
	Expect(reader.Create(ctx, class)).To(Succeed())
	listener := map[string]any{
		testKeyName: gatewayTestSection, "hostname": testWildcardHostname, "protocol": protocol, testKeyPort: port,
		"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Same"}},
	}
	kind := origin.HTTPRouteKind
	if protocol == "TLS" {
		listener["tls"] = map[string]any{"mode": "Passthrough"}
		kind = origin.TLSRouteKind
	}
	gateway := gatewayTestObject(origin.HTTPRouteAPIVersion, origin.GatewayKind, namespace, "edge", map[string]any{
		testKeyGatewayClassName: class.GetName(), "listeners": []any{listener},
	})
	Expect(reader.Create(ctx, gateway)).To(Succeed())
	generation := gateway.GetGeneration()
	accepted := gatewayTestCondition(generation, "Accepted", true)
	programmed := gatewayTestCondition(generation, "Programmed", true)
	gateway.Object[testKeyStatus] = map[string]any{
		testKeyConditions: []any{accepted, programmed},
		"listeners": []any{map[string]any{
			testKeyName: gatewayTestSection, "attachedRoutes": int64(1),
			"supportedKinds":  []any{map[string]any{testKeyGroup: gatewayTestGroup, testKeyKind: kind}},
			testKeyConditions: []any{accepted, programmed, gatewayTestCondition(generation, "ResolvedRefs", true)},
		}},
	}
	Expect(reader.Status().Update(ctx, gateway)).To(Succeed())
	return gateway
}

func newGatewayTestRoute(reader client.Client, gateway *unstructured.Unstructured, kind, name, hostname, backend string, port int64) *unstructured.Unstructured {
	GinkgoHelper()
	route := gatewayTestObject(origin.HTTPRouteAPIVersion, kind, gateway.GetNamespace(), name, map[string]any{
		"hostnames":       []any{hostname},
		testKeyParentRefs: []any{map[string]any{testKeyName: gateway.GetName(), "sectionName": gatewayTestSection}},
		testKeyRules:      gatewayTestBackendRules(backend, port),
	})
	Expect(reader.Create(ctx, route)).To(Succeed())
	setGatewayTestRouteStatus(reader, route, gateway, true)
	return route
}

func gatewayTestBackendRules(backend string, port int64) []any {
	return []any{map[string]any{testKeyBackendRefs: []any{map[string]any{testKeyName: backend, testKeyPort: port}}}}
}

func setGatewayTestRouteStatus(reader client.Client, route, gateway *unstructured.Unstructured, accepted bool) {
	GinkgoHelper()
	route.Object[testKeyStatus] = map[string]any{
		"parents": []any{map[string]any{
			"parentRef":      map[string]any{testKeyName: gateway.GetName(), "sectionName": gatewayTestSection},
			"controllerName": gatewayTestController,
			testKeyConditions: []any{
				gatewayTestCondition(route.GetGeneration(), "Accepted", accepted),
				gatewayTestCondition(route.GetGeneration(), "ResolvedRefs", true),
			},
		}},
	}
	Expect(reader.Status().Update(ctx, route)).To(Succeed())
}

func newGatewayTestExposure(namespace, name, hostname string, source *unstructured.Unstructured, mode, protocol string) *cfztv1alpha1.CloudflareExposure {
	GinkgoHelper()
	exposure := &cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: namespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			TunnelRef: cfztv1alpha1.TunnelRef{Name: namespace}, Hostname: hostname,
			SourceRef: &cfztv1alpha1.SourceRef{
				ApiVersion: source.GetAPIVersion(), Kind: source.GetKind(), Name: source.GetName(), SectionName: gatewayTestSection,
			},
			Origin: &cfztv1alpha1.OriginSpec{RoutingMode: mode, Protocol: protocol},
		},
	}
	Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
	return exposure
}

func waitForGatewayRoute(fakeCF *cloudflare.FakeClient, exposure *cfztv1alpha1.CloudflareExposure, target string, request *cloudflare.OriginRequest) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), exposure)).To(Succeed())
		condition := meta.FindStatusCondition(exposure.Status.Conditions, ConditionReady)
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%+v", condition)
		tunnel := fetchTunnel(ctx, exposure.Spec.TunnelRef.Name)
		g.Expect(tunnel.Status.PendingIngressDocHash).To(BeEmpty())
		g.Expect(routeHashForExposure(tunnel, exposure)).NotTo(BeEmpty())
		g.Expect(exposure.Status.Cloudflare.PublicHostnameRouteHash).To(Equal(routeHashForExposure(tunnel, exposure)))
		config, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(config.Ingress).To(ContainElement(cloudflare.IngressRule{
			Hostname: exposure.Spec.Hostname, Service: target, OriginRequest: request,
		}))
	}, gatewayTestTimeout).Should(Succeed())
}

func waitForGatewayWithdrawal(fakeCF *cloudflare.FakeClient, exposure *cfztv1alpha1.CloudflareExposure) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), exposure)).To(Succeed())
		condition := meta.FindStatusCondition(exposure.Status.Conditions, ConditionReady)
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionFalse), "%+v", condition)
		g.Expect(condition.Reason).To(Equal(ReasonOriginInvalid))
		tunnel := fetchTunnel(ctx, exposure.Spec.TunnelRef.Name)
		g.Expect(tunnel.Status.PendingIngressDocHash).To(BeEmpty())
		g.Expect(routeHashForExposure(tunnel, exposure)).To(BeEmpty())
		config, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		g.Expect(err).NotTo(HaveOccurred())
		for _, rule := range config.Ingress {
			g.Expect(rule.Hostname).NotTo(Equal(exposure.Spec.Hostname))
		}
	}, gatewayTestTimeout).Should(Succeed())
}

func assertGatewaySource(exposure *cfztv1alpha1.CloudflareExposure, source *unstructured.Unstructured, hostname, mode, protocol string) {
	GinkgoHelper()
	Expect(exposure.Spec.Hostname).To(Equal(hostname))
	Expect(exposure.Spec.Origin).To(Equal(&cfztv1alpha1.OriginSpec{RoutingMode: mode, Protocol: protocol}))
	Expect(exposure.OwnerReferences).To(Equal([]metav1.OwnerReference{{
		APIVersion: source.GetAPIVersion(), Kind: source.GetKind(), Name: source.GetName(), UID: source.GetUID(),
		BlockOwnerDeletion: new(false),
	}}))
}

func expectGatewayDNS(fakeCF *cloudflare.FakeClient, exposure *cfztv1alpha1.CloudflareExposure) {
	GinkgoHelper()
	currentTunnel := fetchTunnel(ctx, exposure.Spec.TunnelRef.Name)
	records, err := fakeCF.DNSRecords().List(ctx, promotionZoneID, exposure.Spec.Hostname, testCNAMERecordType)
	Expect(err).NotTo(HaveOccurred())
	Expect(records).To(HaveLen(1))
	Expect(records[0].Content).To(Equal(currentTunnel.Status.TunnelId + ".cfargotunnel.com"))
}

func deleteGatewayExposure(exposure *cfztv1alpha1.CloudflareExposure) {
	GinkgoHelper()
	Expect(k8sClient.Delete(ctx, exposure)).To(Succeed())
	Eventually(func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), exposure))
	}, gatewayTestTimeout).Should(BeTrue())
}
