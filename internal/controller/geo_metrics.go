package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

var (
	failoverLeaseExpiryGauge = newExposureGauge("cfzt_failover_lease_expiry_timestamp_seconds",
		"Expiry of the last observed failover lease as Unix time in seconds.")
	failoverLastTransitionGauge = newExposureGauge("cfzt_failover_last_transition_timestamp_seconds",
		"Last local failover role transition as Unix time in seconds.")
	failoverDrainingGauge = newExposureGauge("cfzt_failover_draining",
		"Whether the last HealthAware decision reports a draining local primary (0=No, 1=Yes).")
)

func init() {
	ctrlmetrics.Registry.MustRegister(failoverLeaseExpiryGauge, failoverLastTransitionGauge, failoverDrainingGauge)
}

func recordGeoMetrics(exposure *cfztv1alpha1.CloudflareExposure) {
	namespace, name := exposure.Namespace, exposure.Name
	if exposure.Spec.Failover == nil {
		deleteGeoMetrics(namespace, name)
		return
	}
	status := exposure.Status.Failover
	recordFailoverTimeMetric(failoverLeaseExpiryGauge, namespace, name, status.LeaseExpiresAt)
	recordFailoverTimeMetric(failoverLastTransitionGauge, namespace, name, status.LastRoleTransitionAt)
	if exposure.Spec.Failover.PromotionPolicy != cfztv1alpha1.PromotionHealthAware || status.HealthDecision == "" {
		failoverDrainingGauge.DeleteLabelValues(namespace, name)
		return
	}
	draining := float64(0)
	if status.Role == rolePrimary && status.HealthDecision == cloudflare.HealthDecisionDraining {
		draining = 1
	}
	failoverDrainingGauge.WithLabelValues(namespace, name).Set(draining)
}

func recordFailoverTimeMetric(gauge *prometheus.GaugeVec, namespace, name string, timestamp *metav1.Time) {
	if timestamp.IsZero() {
		gauge.DeleteLabelValues(namespace, name)
		return
	}
	gauge.WithLabelValues(namespace, name).Set(float64(timestamp.Unix()))
}

func deleteGeoMetrics(namespace, name string) {
	failoverLeaseExpiryGauge.DeleteLabelValues(namespace, name)
	failoverLastTransitionGauge.DeleteLabelValues(namespace, name)
	failoverDrainingGauge.DeleteLabelValues(namespace, name)
}
