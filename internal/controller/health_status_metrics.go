package controller

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

var (
	originHealthyGauge = newExposureHealthGauge("cfzt_origin_healthy",
		"Origin health observed by tunnel connectors (-1=Unknown, 0=False, 1=True).")
	originProbeDurationGauge = newExposureHealthGauge("cfzt_origin_probe_duration_seconds",
		"Duration of the most recent connector probe round in seconds.")
	originTLSExpiryGauge = newExposureHealthGauge("cfzt_origin_tls_expiry_timestamp_seconds",
		"Earliest verified leaf certificate expiry observed in the most recent probe round as Unix time in seconds.")
	originConsecutiveFailuresGauge = newExposureHealthGauge("cfzt_origin_consecutive_failures",
		"Number of consecutive rounds where all ready connectors reported a failed health check.")
	failoverEligibleGauge = newExposureHealthGauge("cfzt_failover_eligible",
		"Local failover eligibility evidence (-1=Unknown, 0=False, 1=True).")
)

func newExposureHealthGauge(name, help string) *prometheus.GaugeVec {
	return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name, Help: help}, []string{"namespace", "exposure"})
}

func init() {
	ctrlmetrics.Registry.MustRegister(originHealthyGauge, originProbeDurationGauge, originTLSExpiryGauge,
		originConsecutiveFailuresGauge, failoverEligibleGauge)
}

func recordHealthMetrics(exposure *cfztv1alpha1.CloudflareExposure) {
	namespace, name := exposure.Namespace, exposure.Name
	if exposure.Spec.HealthCheck == nil || !exposure.DeletionTimestamp.IsZero() {
		deleteHealthMetrics(namespace, name)
		return
	}
	originHealthyGauge.WithLabelValues(namespace, name).Set(healthConditionMetric(generationConditionStatus(exposure, ConditionOriginHealthy)))
	failoverEligibleGauge.WithLabelValues(namespace, name).Set(healthConditionMetric(generationConditionStatus(exposure, ConditionFailoverEligible)))
	status := exposure.Status.HealthCheck
	if status == nil || status.ObservedGeneration != exposure.Generation {
		originConsecutiveFailuresGauge.DeleteLabelValues(namespace, name)
		originProbeDurationGauge.DeleteLabelValues(namespace, name)
		originTLSExpiryGauge.DeleteLabelValues(namespace, name)
		return
	}
	originConsecutiveFailuresGauge.WithLabelValues(namespace, name).Set(float64(status.ConsecutiveFailures))
	if status.DurationMillis > 0 || status.RespondingConnectors > 0 {
		originProbeDurationGauge.WithLabelValues(namespace, name).Set(float64(status.DurationMillis) / float64(time.Second/time.Millisecond))
	} else {
		originProbeDurationGauge.DeleteLabelValues(namespace, name)
	}
	if status.TLSExpiryTime != nil {
		originTLSExpiryGauge.WithLabelValues(namespace, name).Set(float64(status.TLSExpiryTime.Unix()))
	} else {
		originTLSExpiryGauge.DeleteLabelValues(namespace, name)
	}
}

func deleteHealthMetrics(namespace, name string) {
	originHealthyGauge.DeleteLabelValues(namespace, name)
	originProbeDurationGauge.DeleteLabelValues(namespace, name)
	originTLSExpiryGauge.DeleteLabelValues(namespace, name)
	originConsecutiveFailuresGauge.DeleteLabelValues(namespace, name)
	failoverEligibleGauge.DeleteLabelValues(namespace, name)
}

func healthConditionMetric(status metav1.ConditionStatus) float64 {
	switch status {
	case metav1.ConditionTrue:
		return 1
	case metav1.ConditionFalse:
		return 0
	default:
		return -1
	}
}
