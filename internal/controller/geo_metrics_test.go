package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

func TestGeoMetricsLifecycle(t *testing.T) {
	const (
		expiryMetric     = "cfzt_failover_lease_expiry_timestamp_seconds"
		transitionMetric = "cfzt_failover_last_transition_timestamp_seconds"
		drainingMetric   = "cfzt_failover_draining"
	)
	exposure := &cfztv1alpha1.CloudflareExposure{
		Namespace: testMetricNamespace,
		Name:      testMetricExposure,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Failover: &cfztv1alpha1.FailoverSpec{PromotionPolicy: cfztv1alpha1.PromotionHealthAware},
		},
	}
	t.Cleanup(func() { deletePromotionMetrics(exposure.Namespace, exposure.Name) })
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, expiryMetric, 0, false)
	requirePromotionMetric(t, transitionMetric, 0, false)
	requirePromotionMetric(t, drainingMetric, 0, false)

	const expiryUnix, transitionUnix = 1704067230, 1704067200
	exposure.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{
		Role:                 rolePrimary,
		HealthDecision:       cloudflare.HealthDecisionServing,
		LeaseExpiresAt:       new(metav1.NewTime(time.Unix(expiryUnix, 0))),
		LastRoleTransitionAt: new(metav1.NewTime(time.Unix(transitionUnix, 0))),
	}
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, expiryMetric, expiryUnix, true)
	requirePromotionMetric(t, transitionMetric, transitionUnix, true)
	requirePromotionMetric(t, drainingMetric, 0, true)

	exposure.Status.Failover.HealthDecision = cloudflare.HealthDecisionDraining
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, drainingMetric, 1, true)
	requirePromotionMetric(t, expiryMetric, expiryUnix, true)
	requirePromotionMetric(t, transitionMetric, transitionUnix, true)

	exposure.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionAutomatic
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, drainingMetric, 0, false)
	requirePromotionMetric(t, expiryMetric, expiryUnix, true)
	requirePromotionMetric(t, transitionMetric, transitionUnix, true)

	exposure.Spec.Failover = nil
	exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
	recordPromotionMetrics(exposure)
	requirePromotionMetric(t, expiryMetric, 0, false)
	requirePromotionMetric(t, transitionMetric, 0, false)
	requirePromotionMetric(t, drainingMetric, 0, false)
}
