package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/readiness"
)

const (
	promotionSignalGroup      = "signals.test.example"
	promotionSignalVersion    = "v1"
	promotionSignalAPIVersion = promotionSignalGroup + "/" + promotionSignalVersion
	promotionSignalKind       = "ReadinessSignal"
	promotionSignalResource   = "readinesssignals"

	promotionSitePrimary = "promotion-site-a"
	promotionSiteStandby = "promotion-site-b"
	promotionZoneID      = "zone-example"
	promotionZoneName    = "example.com"
)

var _ = Describe("Failover promotion evidence", func() {
	var (
		fake  *cloudflare.FakeClient
		now   time.Time
		gates *readiness.Evaluator
	)

	BeforeEach(func() {
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, promotionSitePrimary)
		ensureNamespace(ctx, promotionSiteStandby)
		_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
			CRDs: []*apiextensionsv1.CustomResourceDefinition{promotionSignalCRD()},
		})
		Expect(err).NotTo(HaveOccurred())
		gates, err = readiness.NewEvaluator(k8sClient, k8sClient.RESTMapper(), []readiness.AllowedResource{{
			APIVersion: promotionSignalAPIVersion,
			Kind:       promotionSignalKind,
			Resource:   promotionSignalResource,
			Namespaces: []string{promotionSitePrimary, promotionSiteStandby},
		}})
		Expect(err).NotTo(HaveOccurred())
		fake = cloudflare.NewFake()
		fake.AddZone(promotionZoneID, promotionZoneName)
		now = time.Now().Truncate(time.Second)
		fake.SetFailoverClock(func() time.Time { return now })
	})

	It("requires strict bootstrap and blocks takeover with a different Access policy", func() {
		const group = "promotion-security"
		primary := newPromotionSite(fake, gates, promotionSitePrimary, group, testUUID1, "")
		standby := newPromotionSite(fake, gates, promotionSiteStandby, group, testUUID2, "")

		current := primary.reconcile()
		assertPromotionCondition(current, ConditionConfigurationMatch, metav1.ConditionUnknown, ReasonConfigurationBootstrapRequired)
		Expect(primary.lease(fake).Owner).To(BeEmpty())
		records, err := fake.DNSRecords().List(ctx, promotionZoneID, primary.hostname(), testCNAMERecordType)
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(BeEmpty())
		apps, err := fake.AccessApplications().List(ctx, primary.hostname())
		Expect(err).NotTo(HaveOccurred())
		Expect(apps).To(BeEmpty())

		primary.force("bootstrap-security")
		current = primary.reconcile()
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		assertPromotionCondition(current, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch)
		baseline := primary.lease(fake)
		dnsWrites := fake.DNSWriteCalls()
		checkPromotionPublications(fake, primary)

		current = standby.reconcile()
		Expect(current.Status.Failover.Role).To(Equal(roleStandby))
		assertPromotionCondition(current, ConditionConfigurationMatch, metav1.ConditionFalse, ReasonConfigurationMismatch)
		assertPromotionCondition(current, ConditionFailoverEligible, metav1.ConditionFalse, ReasonConfigurationMismatch)

		const token = "promote-mismatched"
		standby.force(token)
		// Both a live lease and an expired lease must reject a mismatched forced takeover.
		for _, tick := range []time.Time{now, time.Unix(baseline.ExpiresAt+1, 0)} {
			now = tick
			current = standby.reconcile()
			assertPromotionCondition(current, ConditionConfigurationMatch, metav1.ConditionFalse, ReasonConfigurationMismatch)
			Expect(current.Status.Failover.LastForcePromoteToken).To(BeEmpty())
			Expect(standby.lease(fake).Generation).To(Equal(baseline.Generation))
			Expect(fake.DNSWriteCalls()).To(Equal(dnsWrites))
			checkPromotionPublications(fake, primary)
		}

		current.Spec.Access.Applications[0].Policies[0].PolicyRef.UUID = testUUID1
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		current = standby.reconcile()
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		Expect(current.Status.Failover.LastForcePromoteToken).To(Equal(token))
		assertPromotionCondition(current, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch)
		Expect(standby.lease(fake).Generation).To(Equal(baseline.Generation + 1))
		checkPromotionPublications(fake, standby)
	})

	It("blocks missing or stale readiness evidence and keeps renewing a live primary", func() {
		const group = "promotion-gates"
		primary := newPromotionSite(fake, gates, promotionSitePrimary, group, testUUID1, "source-database")
		standby := newPromotionSite(fake, gates, promotionSiteStandby, group, testUUID1, "recovery-database")
		fresh := time.Now().Add(-time.Second)
		stale := fresh.Add(-time.Hour)

		primary.setSignal(fresh, fresh)
		primary.force("bootstrap-gates")
		current := primary.reconcile()
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		assertPromotionCondition(current, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch)
		baseline := primary.lease(fake)
		dnsWrites := fake.DNSWriteCalls()

		// Losing current evidence on the live owner must not cause lease loss.
		primary.setSignal(stale, fresh)
		now = now.Add(30 * time.Second)
		current = primary.reconcile()
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		expectGateUnavailable(current)
		renewed := primary.lease(fake)
		Expect(renewed.Generation).To(Equal(baseline.Generation))
		Expect(renewed.RenewedAt).To(Equal(now.Unix()))
		Expect(fake.DNSWriteCalls()).To(Equal(dnsWrites))

		current = standby.reconcile()
		Expect(current.Status.Failover.Role).To(Equal(roleStandby))
		assertPromotionCondition(current, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch)
		expectGateUnavailable(current)

		now = time.Unix(renewed.ExpiresAt+1, 0)
		assertBlocked := func() {
			GinkgoHelper()
			current := standby.reconcile()
			expectGateUnavailable(current)
			Expect(current.Status.Promotion.ReadinessGates[0].Status).To(Equal(metav1.ConditionUnknown))
			Expect(current.Status.Failover.LastForcePromoteToken).To(BeEmpty())
			Expect(standby.lease(fake).Generation).To(Equal(renewed.Generation))
			Expect(fake.DNSWriteCalls()).To(Equal(dnsWrites))
			checkPromotionPublications(fake, primary)
		}
		assertBlocked()

		const token = "promote-after-evidence"
		standby.force(token)
		assertBlocked()
		standby.setSignal(stale, fresh)
		assertBlocked()
		standby.setSignal(fresh, stale)
		assertBlocked()

		standby.setSignal(fresh, fresh)
		current = standby.reconcile()
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		Expect(current.Status.Failover.LastForcePromoteToken).To(Equal(token))
		assertPromotionCondition(current, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch)
		Expect(current.Status.Promotion.ReadinessGates).To(HaveLen(1))
		gate := current.Status.Promotion.ReadinessGates[0]
		Expect(gate.Status).To(Equal(metav1.ConditionTrue))
		Expect(gate.ObservedAt).NotTo(BeNil())
		Expect(gate.ObservedAt.Unix()).To(Equal(fresh.Unix()))
		Expect(gate.LastVerifiedTime).NotTo(BeNil())
		Expect(gate.LastVerifiedTime.Unix()).To(Equal(fresh.Unix()))
		Expect(standby.lease(fake).Generation).To(Equal(renewed.Generation + 1))
		checkPromotionPublications(fake, standby)
	})
})

// promotionSiteClient uses namespaces to separate each site's Exposure indexes
// on the shared test API server. Both sites still use the real API for reads and writes.
type promotionSiteClient struct {
	client.Client
	namespace string
}

func (c promotionSiteClient) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	if _, ok := list.(*cfztv1alpha1.CloudflareExposureList); ok {
		options = append(options, client.InNamespace(c.namespace))
	}
	return c.Client.List(ctx, list, options...)
}

type promotionTestSite struct {
	exposure   *cfztv1alpha1.CloudflareExposure
	tunnelID   string
	reconciler *CloudflareExposureReconciler
	gateName   string
}

func newPromotionSite(fake *cloudflare.FakeClient, evaluator *readiness.Evaluator, name, group, policy, gate string) *promotionTestSite {
	GinkgoHelper()
	base := Base{
		Client:              promotionSiteClient{Client: indexedClient, namespace: name},
		Scheme:              indexedClient.Scheme(),
		NewCloudflareClient: newFakeCloudflareClient(indexedClient, fake),
		Recorder:            newTestRecorder(),
	}
	tunnelReconciler := &CloudflareTunnelReconciler{Base: base}
	tunnelName := group + "-" + name
	tunnel := readyTunnel(ctx, tunnelReconciler, tunnelName, tunnelName)
	exposure := validAdmissionExposure(group)
	exposure.Namespace = name
	exposure.Spec.TunnelRef.Name = tunnel.Name
	exposure.Spec.Access = cfztv1alpha1.AccessSpec{
		Enabled:      true,
		Applications: defaultAccessApplications(exposure.Spec.Hostname),
	}
	exposure.Spec.Access.Applications[0].Policies[0].PolicyRef.UUID = policy
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
		Group:               group,
		ConfigurationPolicy: cfztv1alpha1.ConfigurationRequireMatch,
	}
	if gate != "" {
		exposure.Spec.Failover.ReadinessGates = []cfztv1alpha1.ReadinessGate{{
			APIVersion: promotionSignalAPIVersion,
			Kind:       promotionSignalKind,
			Name:       gate,
			Condition:  ConditionReady,
			MaxDataAge: &metav1.Duration{Duration: 5 * time.Minute},
		}}
	}
	Expect(k8sClient.Create(ctx, exposure)).To(Succeed())

	Eventually(func(g Gomega) {
		reconcileTunnel(ctx, tunnelReconciler, tunnel.Name)
		ready := fetchTunnel(ctx, tunnel.Name)
		g.Expect(routeHashForExposure(ready, exposure)).NotTo(BeEmpty())
		g.Expect(ready.Status.PendingIngressDocHash).To(BeEmpty())
	}, 5*time.Second, 50*time.Millisecond).Should(Succeed())

	return &promotionTestSite{
		exposure: exposure,
		tunnelID: tunnel.Status.TunnelId,
		reconciler: &CloudflareExposureReconciler{
			Base:          base,
			APIReader:     k8sClient,
			SiteID:        name,
			GateEvaluator: evaluator,
		},
		gateName: gate,
	}
}

func (s *promotionTestSite) hostname() string {
	return s.exposure.Spec.Hostname
}

func (s *promotionTestSite) current() *cfztv1alpha1.CloudflareExposure {
	GinkgoHelper()
	current := &cfztv1alpha1.CloudflareExposure{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(s.exposure), current)).To(Succeed())
	return current
}

func (s *promotionTestSite) reconcile() *cfztv1alpha1.CloudflareExposure {
	GinkgoHelper()
	reconcileExposure(ctx, s.reconciler, s.exposure)
	return s.current()
}

func (s *promotionTestSite) force(token string) {
	GinkgoHelper()
	current := s.current()
	current.Annotations = map[string]string{annotationForcePromote: token}
	Expect(k8sClient.Update(ctx, current)).To(Succeed())
}

func (s *promotionTestSite) lease(fake *cloudflare.FakeClient) *cloudflare.FailoverState {
	GinkgoHelper()
	scope := cloudflare.WithScope(ctx, exposureScope(s.exposure, s.tunnelID))
	state, err := fake.Failover().Inspect(scope, cloudflare.FailoverInput{SiteID: s.reconciler.SiteID})
	Expect(err).NotTo(HaveOccurred())
	return state
}

func (s *promotionTestSite) setSignal(probe, verified time.Time) {
	GinkgoHelper()
	signal := &unstructured.Unstructured{}
	signal.SetAPIVersion(promotionSignalAPIVersion)
	signal.SetKind(promotionSignalKind)
	signal.SetName(s.gateName)
	signal.SetNamespace(s.exposure.Namespace)
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, signal))).To(Succeed())
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(signal), signal)).To(Succeed())
	condition := map[string]any{
		"type":               ConditionReady,
		"status":             string(metav1.ConditionTrue),
		"observedGeneration": signal.GetGeneration(),
		"lastProbeTime":      probe.UTC().Format(time.RFC3339),
		"lastVerifiedTime":   verified.UTC().Format(time.RFC3339),
	}
	Expect(unstructured.SetNestedSlice(signal.Object, []any{condition}, "status", "conditions")).To(Succeed())
	Expect(k8sClient.Status().Update(ctx, signal)).To(Succeed())
}

func checkPromotionPublications(fake *cloudflare.FakeClient, owner *promotionTestSite) {
	GinkgoHelper()
	records, err := fake.DNSRecords().List(ctx, promotionZoneID, owner.hostname(), testCNAMERecordType)
	Expect(err).NotTo(HaveOccurred())
	Expect(records).To(HaveLen(1))
	Expect(records[0].Content).To(Equal(owner.tunnelID + ".cfargotunnel.com"))
	apps, err := fake.AccessApplications().List(ctx, owner.hostname())
	Expect(err).NotTo(HaveOccurred())
	Expect(apps).To(HaveLen(1))
	Expect(apps[0].PolicyUUIDs).To(Equal([]string{testUUID1}))
}

func assertPromotionCondition(exposure *cfztv1alpha1.CloudflareExposure, typ string, status metav1.ConditionStatus, reason string) {
	GinkgoHelper()
	condition := meta.FindStatusCondition(exposure.Status.Conditions, typ)
	Expect(condition).NotTo(BeNil(), "expected %s", typ)
	Expect(condition.Status).To(Equal(status))
	Expect(condition.Reason).To(Equal(reason))
	Expect(condition.ObservedGeneration).To(Equal(exposure.Generation))
}

func expectGateUnavailable(exposure *cfztv1alpha1.CloudflareExposure) {
	GinkgoHelper()
	Expect(exposure.Status.Promotion).NotTo(BeNil())
	Expect(exposure.Status.Promotion.ReadinessGates).To(HaveLen(1))
	Expect(exposure.Status.Promotion.ReadinessGates[0].Status).NotTo(Equal(metav1.ConditionTrue))
	condition := meta.FindStatusCondition(exposure.Status.Conditions, ConditionReadinessGatesReady)
	Expect(condition).NotTo(BeNil())
	Expect(condition.Status).NotTo(Equal(metav1.ConditionTrue))
}

func promotionSignalCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		Name: promotionSignalResource + "." + promotionSignalGroup,
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: promotionSignalGroup,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Kind:   promotionSignalKind,
				Plural: promotionSignalResource,
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name:    promotionSignalVersion,
				Served:  true,
				Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type: "object",
						Properties: map[string]apiextensionsv1.JSONSchemaProps{
							"status": {Type: "object", XPreserveUnknownFields: new(true)},
						},
					},
				},
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
			}},
		},
	}
}
