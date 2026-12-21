package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	testMetricNamespace = "promotion-metrics"
	testMetricExposure  = "sample"
	testMatchMetric     = "cfzt_failover_configuration_match"
	testEligibleMetric  = "cfzt_failover_eligible"
)

func TestPromotionMetricsLifecycle(t *testing.T) {
	exposure := &cfztv1alpha1.CloudflareExposure{
		Namespace:  testMetricNamespace,
		Name:       testMetricExposure,
		Generation: 1,
	}
	t.Cleanup(func() {
		deletePromotionMetrics(testMetricNamespace, testMetricExposure)
		deleteHealthMetrics(testMetricNamespace, testMetricExposure)
	})
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, testMatchMetric, 0, false)
	requirePromotionMetric(t, testEligibleMetric, 0, false)

	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: testFailoverExposureName}
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, testMatchMetric, -1, true)
	requirePromotionMetric(t, testEligibleMetric, -1, true)

	setExposureCondition(exposure, ConditionConfigurationMatch, metav1.ConditionTrue, ReasonConfigurationMatch, "Configuration matched")
	setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionTrue, ReasonReconciled, "Standby eligible")
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, testMatchMetric, 1, true)
	requirePromotionMetric(t, testEligibleMetric, 1, true)

	// Health cleanup for a failover-only Exposure preserves promotion metrics.
	recordHealthMetrics(exposure)
	requirePromotionMetric(t, testMatchMetric, 1, true)
	requirePromotionMetric(t, testEligibleMetric, 1, true)

	exposure.Generation++
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, testMatchMetric, -1, true)
	requirePromotionMetric(t, testEligibleMetric, -1, true)

	setExposureCondition(exposure, ConditionConfigurationMatch, metav1.ConditionFalse, ReasonConfigurationMismatch, "Configuration differs")
	setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionFalse, ReasonConfigurationMismatch, "Configuration differs")
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, testMatchMetric, 0, true)
	requirePromotionMetric(t, testEligibleMetric, 0, true)

	exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
	setExposureCondition(exposure, ConditionFailoverEligible, metav1.ConditionUnknown, ReasonReadinessGatesUnknown, "No current evidence")
	recordHealthMetrics(exposure)
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, testMatchMetric, 0, true)
	requirePromotionMetric(t, testEligibleMetric, -1, true)

	exposure.DeletionTimestamp = new(metav1.Now())
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, testMatchMetric, 0, false)
	requirePromotionMetric(t, testEligibleMetric, 0, false)
}

func requirePromotionMetric(t *testing.T, name string, want float64, present bool) {
	t.Helper()
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string, len(metric.Label))
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			if labels[failoverLabelNamespace] != testMetricNamespace || labels[exposureMetricLabel] != testMetricExposure {
				continue
			}
			if got := metric.GetGauge().GetValue(); !present || got != want || len(labels) != 2 {
				t.Fatalf("metric %s has value %v and labels %v, want value %v present %t", name, got, labels, want, present)
			}
			return
		}
	}
	if present {
		t.Fatalf("metric %s missing, want %v", name, want)
	}
}
