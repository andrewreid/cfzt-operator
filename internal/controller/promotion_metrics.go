package controller

import (
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

var (
	failoverConfigurationMatchGauge = newExposureGauge("cfzt_failover_configuration_match",
		"Cross-site failover configuration comparison (-1=Unknown, 0=Mismatch, 1=Match).")
	failoverEligibleGauge = newExposureGauge("cfzt_failover_eligible",
		"Local failover eligibility evidence (-1=Unknown, 0=False, 1=True).")
)

func init() {
	ctrlmetrics.Registry.MustRegister(failoverConfigurationMatchGauge, failoverEligibleGauge)
}

func recordPromotionMetrics(exposure *cfztv1alpha1.CloudflareExposure) {
	namespace, name := exposure.Namespace, exposure.Name
	if !exposure.DeletionTimestamp.IsZero() || (exposure.Spec.Failover == nil && exposure.Spec.HealthCheck == nil) {
		deletePromotionMetrics(namespace, name)
		return
	}
	if exposure.Spec.Failover == nil {
		failoverConfigurationMatchGauge.DeleteLabelValues(namespace, name)
	} else {
		match := generationConditionStatus(exposure, ConditionConfigurationMatch)
		failoverConfigurationMatchGauge.WithLabelValues(namespace, name).Set(conditionMetricValue(match))
	}
	eligible := generationConditionStatus(exposure, ConditionFailoverEligible)
	failoverEligibleGauge.WithLabelValues(namespace, name).Set(conditionMetricValue(eligible))
	recordGeoMetrics(exposure)
}

func deletePromotionMetrics(namespace, name string) {
	failoverConfigurationMatchGauge.DeleteLabelValues(namespace, name)
	failoverEligibleGauge.DeleteLabelValues(namespace, name)
	deleteGeoMetrics(namespace, name)
}
