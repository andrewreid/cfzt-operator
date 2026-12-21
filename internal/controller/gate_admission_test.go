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

var _ = Describe("Promotion evidence admission", func() {
	const (
		group              = "admission-promotion"
		failoverField      = "failover"
		gatesField         = "readinessGates"
		configurationField = "configurationPolicy"
		conditionField     = "condition"
		maxAgeField        = "maxAge"
		maxDataAgeField    = "maxDataAge"
		database           = "database"
	)

	BeforeEach(func() {
		ensureNamespace(ctx, testDefaultNamespace)
	})

	It("defaults an existing failover spec to Observe without enabling gates", func() {
		exposure := validAdmissionExposure("promotion-observe")
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: group}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })
		Expect(exposure.Spec.Failover.ConfigurationPolicy).To(Equal(cfztv1alpha1.ConfigurationObserve))
		Expect(exposure.Spec.Failover.ReadinessGates).To(BeEmpty())

		exposure.Spec.Failover.ReadinessGates = []cfztv1alpha1.ReadinessGate{{
			APIVersion: promotionSignalAPIVersion,
			Kind:       promotionSignalKind,
			Name:       database,
			Condition:  ConditionReady,
		}}
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		Expect(exposure.Spec.Failover.ReadinessGates).To(HaveLen(1))
		gate := exposure.Spec.Failover.ReadinessGates[0]
		Expect(gate.Status).To(Equal(string(metav1.ConditionTrue)))
		Expect(gate.MaxAge.Duration).To(Equal(5 * time.Minute))
		Expect(gate.MaxDataAge).To(BeNil())
	})

	It("persists configured gates and their results through the status subresource", func() {
		exposure := validAdmissionExposure("promotion-status")
		settings := &cfztv1alpha1.FailoverSpec{
			Group:               group,
			LeaseSeconds:        60,
			PromotionPolicy:     cfztv1alpha1.PromotionAutomatic,
			ConfigurationPolicy: cfztv1alpha1.ConfigurationRequireMatch,
			ReadinessGates: []cfztv1alpha1.ReadinessGate{{
				APIVersion: promotionSignalAPIVersion,
				Kind:       promotionSignalKind,
				Name:       "database-0.recovery",
				Condition:  "recovery.example/SyncInProgress",
				Status:     string(metav1.ConditionFalse),
				MaxAge:     metav1.Duration{Duration: time.Second},
				MaxDataAge: &metav1.Duration{Duration: 720 * time.Hour},
			}, {
				APIVersion: promotionSignalAPIVersion,
				Kind:       promotionSignalKind,
				Name:       "database-1.recovery",
				Condition:  ConditionReady,
				Status:     string(metav1.ConditionTrue),
				MaxAge:     metav1.Duration{Duration: 24 * time.Hour},
				MaxDataAge: &metav1.Duration{Duration: time.Second},
			}},
		}
		exposure.Spec.Failover = settings.DeepCopy()
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })

		now := metav1.NewTime(time.Unix(1_800_000_000, 0))
		probeTime := metav1.NewTime(now.Add(-time.Second))
		verifiedTime := metav1.NewTime(now.Add(-time.Hour))
		exposure.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{Role: roleStandby}
		status := &cfztv1alpha1.PromotionStatus{
			ObservedGeneration:       exposure.Generation,
			ConfigurationFingerprint: "v1:" + strings.Repeat("a", 64),
			ConfigurationMatch:       metav1.ConditionTrue,
			ConfigurationReason:      "Match",
			EvaluatedAt:              &now,
			ReadinessGates: []cfztv1alpha1.ReadinessGateStatus{{
				Index:            0,
				Status:           metav1.ConditionTrue,
				Reason:           "ConditionMet",
				ObservedAt:       &probeTime,
				LastVerifiedTime: &verifiedTime,
			}, {
				Index:  1,
				Status: metav1.ConditionUnknown,
				Reason: "ObjectNotFound",
			}},
		}
		exposure.Status.Promotion = status.DeepCopy()
		Expect(k8sClient.Status().Update(ctx, exposure)).To(Succeed())

		persisted := &cfztv1alpha1.CloudflareExposure{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), persisted)).To(Succeed())
		Expect(persisted.Spec.Failover).To(Equal(settings))
		Expect(persisted.Status.Failover.Role).To(Equal(roleStandby))
		Expect(persisted.Status.Promotion).To(Equal(status))
	})

	DescribeTable("rejects invalid gate settings", func(field string, value any) {
		exposure := failoverYAMLExposure("promotion-invalid-gate", group)
		gate := map[string]any{
			testKeyAPIVersion: promotionSignalAPIVersion,
			testKeyKind:       promotionSignalKind,
			testKeyName:       database,
			conditionField:    ConditionReady,
		}
		if value == nil {
			delete(gate, field)
		} else {
			gate[field] = value
		}
		Expect(unstructured.SetNestedSlice(exposure.Object, []any{gate}, testKeySpec, failoverField, gatesField)).To(Succeed())
		err := k8sClient.Create(ctx, exposure)
		Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
		Expect(err).To(MatchError(ContainSubstring(field)))
	},
		Entry("missing apiVersion", testKeyAPIVersion, nil),
		Entry("core apiVersion", testKeyAPIVersion, "v1"),
		Entry("malformed apiVersion", testKeyAPIVersion, "signals.example/v1/status"),
		Entry("oversized API group", testKeyAPIVersion, strings.Repeat("a.", 127)+"a/v1"),
		Entry("missing kind", testKeyKind, nil),
		Entry("kind wildcard", testKeyKind, "*"),
		Entry("oversized kind", testKeyKind, strings.Repeat("A", 64)),
		Entry("missing name", testKeyName, nil),
		Entry("name with namespace", testKeyName, "production/database"),
		Entry("oversized name label", testKeyName, strings.Repeat("a", 64)),
		Entry("missing condition", conditionField, nil),
		Entry("arbitrary condition path", conditionField, "status.conditions[0].ready"),
		Entry("oversized condition name", conditionField, strings.Repeat("A", 64)),
		Entry("unknown expected status", "status", string(metav1.ConditionUnknown)),
		Entry("malformed max age", maxAgeField, "ten minutes"),
		Entry("short max age", maxAgeField, "999ms"),
		Entry("long max age", maxAgeField, "24h1s"),
		Entry("malformed max data age", maxDataAgeField, "30d"),
		Entry("short max data age", maxDataAgeField, "0s"),
		Entry("long max data age", maxDataAgeField, "720h1s"),
	)

	DescribeTable("rejects unknown gate fields with strict validation", func(field, value string) {
		exposure := failoverYAMLExposure("promotion-unknown-field", group)
		gate := map[string]any{
			testKeyAPIVersion: promotionSignalAPIVersion,
			testKeyKind:       promotionSignalKind,
			testKeyName:       database,
			conditionField:    ConditionReady,
			field:             value,
		}
		Expect(unstructured.SetNestedSlice(exposure.Object, []any{gate}, testKeySpec, failoverField, gatesField)).To(Succeed())
		err := k8sClient.Create(ctx, exposure, client.FieldValidation(metav1.FieldValidationStrict))
		Expect(err).To(MatchError(apierrors.IsBadRequest, "unknown field"))
		Expect(err).To(MatchError(ContainSubstring(field)))
	},
		Entry("namespace", "namespace", "other-namespace"),
		Entry("status path", "path", "status.conditions[0]"),
	)

	It("rejects an unsupported configuration policy", func() {
		exposure := failoverYAMLExposure("promotion-invalid-policy", group)
		Expect(unstructured.SetNestedField(exposure.Object, "Enforce", testKeySpec, failoverField, configurationField)).To(Succeed())
		err := k8sClient.Create(ctx, exposure)
		Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
		Expect(err).To(MatchError(ContainSubstring(configurationField)))
	})

	It("rejects more than eight gates", func() {
		exposure := failoverYAMLExposure("promotion-too-many-gates", group)
		gates := make([]any, 9)
		for i := range gates {
			gates[i] = map[string]any{
				testKeyAPIVersion: promotionSignalAPIVersion,
				testKeyKind:       promotionSignalKind,
				testKeyName:       database,
				conditionField:    ConditionReady,
			}
		}
		Expect(unstructured.SetNestedSlice(exposure.Object, gates, testKeySpec, failoverField, gatesField)).To(Succeed())
		err := k8sClient.Create(ctx, exposure)
		Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
		Expect(err).To(MatchError(ContainSubstring(gatesField)))
	})
})
