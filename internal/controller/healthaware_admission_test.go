package controller

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

var _ = Describe("HealthAware failover admission", func() {
	const (
		group            = "admission-healthaware"
		failoverField    = "failover"
		promotionField   = "promotionPolicy"
		healthCheckField = "healthCheck"
		httpGetField     = "httpGet"
		healthField      = "health"
		healthyField     = "healthyFor"
		unhealthyField   = "unhealthyFor"
		failbackField    = "failback"
		cooldownField    = "cooldown"
		priorityField    = "priority"
		maintenanceField = "maintenance"
		probeRequired    = "HealthAware and failover.health require spec.healthCheck"
		policyRequired   = "priority, failback, cooldown, and maintenance require promotionPolicy: HealthAware"
	)

	BeforeEach(func() {
		ensureNamespace(ctx, testDefaultNamespace)
	})

	It("admits HealthAware with an implicit configuration match and default holds", func() {
		exposure := validAdmissionExposure("healthaware-defaults")
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
			Group:           group,
			PromotionPolicy: cfztv1alpha1.PromotionHealthAware,
			Health:          &cfztv1alpha1.FailoverHealthSpec{},
			Failback:        &cfztv1alpha1.FailbackSpec{},
		}
		exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })

		failover := exposure.Spec.Failover
		Expect(failover.ConfigurationPolicy).To(Equal(cfztv1alpha1.ConfigurationObserve))
		Expect(failover.EffectiveConfigurationPolicy()).To(Equal(cfztv1alpha1.ConfigurationRequireMatch))
		Expect(failover.Priority).To(BeZero())
		Expect(failover.Maintenance).To(BeFalse())
		Expect(failover.Health.HealthyFor.Duration).To(Equal(30 * time.Second))
		Expect(failover.Health.UnhealthyFor.Duration).To(Equal(time.Minute))
		Expect(failover.Failback.Policy).To(Equal(cfztv1alpha1.FailbackManual))
		Expect(failover.EffectiveCooldown()).To(Equal(10 * time.Minute))

		exposure.Spec.HealthCheck = nil
		err := k8sClient.Update(ctx, exposure)
		Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
		Expect(err).To(MatchError(ContainSubstring(probeRequired)))
	})

	It("persists explicit site settings and health decisions", func() {
		exposure := validAdmissionExposure("healthaware-status")
		settings := &cfztv1alpha1.FailoverSpec{
			Group:               group,
			LeaseSeconds:        60,
			PromotionPolicy:     cfztv1alpha1.PromotionHealthAware,
			ConfigurationPolicy: cfztv1alpha1.ConfigurationRequireMatch,
			Priority:            1000,
			Maintenance:         true,
			Health: &cfztv1alpha1.FailoverHealthSpec{
				HealthyFor:   metav1.Duration{Duration: time.Second},
				UnhealthyFor: metav1.Duration{Duration: 24 * time.Hour},
			},
			Failback: &cfztv1alpha1.FailbackSpec{Policy: cfztv1alpha1.FailbackManual},
			Cooldown: metav1.Duration{Duration: 24 * time.Hour},
		}
		exposure.Spec.Failover = settings.DeepCopy()
		exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })

		assessment := metav1.NewTime(time.Unix(1_800_000_000, 0))
		unhealthySince := metav1.NewTime(assessment.Add(-24 * time.Hour))
		cooldown := metav1.NewTime(assessment.Add(settings.Cooldown.Duration))
		healthStatus := &cfztv1alpha1.HealthCheckStatus{AssessmentTime: &assessment, UnhealthySince: &unhealthySince}
		failoverStatus := cfztv1alpha1.ExposureFailoverStatus{HealthDecision: "Draining", CooldownUntil: &cooldown}
		exposure.Status.HealthCheck = healthStatus.DeepCopy()
		exposure.Status.Failover = failoverStatus
		Expect(k8sClient.Status().Update(ctx, exposure)).To(Succeed())

		persisted := &cfztv1alpha1.CloudflareExposure{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), persisted)).To(Succeed())
		Expect(persisted.Spec.Failover).To(Equal(settings))
		Expect(persisted.Status.Failover).To(Equal(failoverStatus))
		Expect(persisted.Status.HealthCheck).To(Equal(healthStatus))
	})

	DescribeTable("allows local health observation without adding HealthAware settings to legacy policies",
		func(policy cfztv1alpha1.PromotionPolicy) {
			exposure := failoverYAMLExposure("healthaware-observe-"+strings.ToLower(string(policy)), group)
			Expect(unstructured.SetNestedField(exposure.Object, string(policy), testKeySpec, failoverField, promotionField)).To(Succeed())
			Expect(unstructured.SetNestedMap(exposure.Object, map[string]any{}, testKeySpec, failoverField, healthField)).To(Succeed())
			err := k8sClient.Create(ctx, exposure)
			Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
			Expect(err).To(MatchError(ContainSubstring(probeRequired)))

			healthCheck := map[string]any{httpGetField: map[string]any{}}
			Expect(unstructured.SetNestedMap(exposure.Object, healthCheck, testKeySpec, healthCheckField)).To(Succeed())
			Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })

			failover, found, err := unstructured.NestedMap(exposure.Object, testKeySpec, failoverField)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(failover).To(HaveKey(healthField))
			for _, field := range []string{priorityField, failbackField, cooldownField, maintenanceField} {
				Expect(failover).NotTo(HaveKey(field))
			}
		},
		Entry("Automatic", cfztv1alpha1.PromotionAutomatic),
		Entry("Manual", cfztv1alpha1.PromotionManual),
	)

	It("requires a probe when HealthAware omits the health settings", func() {
		exposure := validAdmissionExposure("healthaware-no-probe")
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: group, PromotionPolicy: cfztv1alpha1.PromotionHealthAware}
		err := k8sClient.Create(ctx, exposure)
		Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
		Expect(err).To(MatchError(ContainSubstring(probeRequired)))

		exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })
		Expect(exposure.Spec.Failover.Health).To(BeNil())
	})

	DescribeTable("restricts site settings to HealthAware", func(field string, value any) {
		exposure := failoverYAMLExposure("healthaware-site-setting", group)
		Expect(unstructured.SetNestedField(exposure.Object, value, testKeySpec, failoverField, field)).To(Succeed())
		err := k8sClient.Create(ctx, exposure)
		Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
		Expect(err).To(MatchError(ContainSubstring(policyRequired)))
	},
		Entry("priority zero", priorityField, int64(0)),
		Entry("empty failback", failbackField, map[string]any{}),
		Entry("cooldown", cooldownField, "10m"),
		Entry("maintenance false", maintenanceField, false),
	)

	DescribeTable("rejects invalid HealthAware settings", func(path []string, value any, wantErr string) {
		exposure := failoverYAMLExposure("healthaware-invalid", group)
		policy := string(cfztv1alpha1.PromotionHealthAware)
		healthCheck := map[string]any{httpGetField: map[string]any{}}
		Expect(unstructured.SetNestedField(exposure.Object, policy, testKeySpec, failoverField, promotionField)).To(Succeed())
		Expect(unstructured.SetNestedMap(exposure.Object, healthCheck, testKeySpec, healthCheckField)).To(Succeed())
		Expect(unstructured.SetNestedField(exposure.Object, value, append([]string{testKeySpec, failoverField}, path...)...)).To(Succeed())
		err := k8sClient.Create(ctx, exposure)
		Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
		Expect(err).To(MatchError(ContainSubstring(wantErr)))
	},
		Entry("negative priority", []string{priorityField}, int64(-1), priorityField),
		Entry("priority above 1000", []string{priorityField}, int64(1001), priorityField),
		Entry("automatic failback", []string{failbackField, "policy"}, string(cfztv1alpha1.PromotionAutomatic), "failback.policy"),
		Entry("short healthy hold", []string{healthField, healthyField}, "0s", healthyField+" must be a whole number"),
		Entry("fractional healthy hold", []string{healthField, healthyField}, "1.5s", healthyField+" must be a whole number"),
		Entry("long unhealthy hold", []string{healthField, unhealthyField}, "24h1s", unhealthyField+" must be a whole number"),
		Entry("short cooldown", []string{cooldownField}, "500ms", cooldownField+" must be a whole number"),
	)
})
