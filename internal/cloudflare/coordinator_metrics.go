package cloudflare

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	coordinatorRequestLabels = []string{"operation", "kind", "site_id", "result"}
	coordinatorCacheLabels   = []string{"operation", "kind", "site_id"}

	coordinatorRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cfzt_coordinator_requests_total",
		Help: "Coordinator HTTP request attempts, including failures.",
	}, coordinatorRequestLabels)
	coordinatorRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "cfzt_coordinator_request_duration_seconds",
		Help:    "Time to send a coordinator HTTP request and process its response.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 25, 30},
	}, coordinatorRequestLabels)
	coordinatorErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cfzt_coordinator_errors_total",
		Help: "Coordinator HTTP request attempts with a transport, response, or coordinator error.",
	}, coordinatorRequestLabels)
	coordinatorCacheHits = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cfzt_coordinator_cache_hits_total",
		Help: "Reconciliation decisions that reused previously confirmed coordinator state or results.",
	}, coordinatorCacheLabels)
	coordinatorCacheMisses = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cfzt_coordinator_cache_misses_total",
		Help: "Reconciliation decisions that required coordinator work instead of reuse.",
	}, coordinatorCacheLabels)
)

func init() {
	ctrlmetrics.Registry.MustRegister(coordinatorRequests, coordinatorRequestDuration, coordinatorErrors,
		coordinatorCacheHits, coordinatorCacheMisses)
}

func recordCoordinatorRequest(operation, kind, siteID string, duration time.Duration, err error) {
	// execute only receives operations chosen by the typed client methods.
	result := coordinatorRequestResult(err)
	labels := []string{operation, coordinatorMetricKind(kind), siteID, result}
	coordinatorRequests.WithLabelValues(labels...).Inc()
	coordinatorRequestDuration.WithLabelValues(labels...).Observe(duration.Seconds())
	if err != nil {
		coordinatorErrors.WithLabelValues(labels...).Inc()
	}
}

func coordinatorRequestResult(err error) string {
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, ErrAccessPending):
		return "access_pending"
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, ErrForbidden):
		return "forbidden"
	case errors.Is(err, ErrInvalid):
		return "invalid"
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, ErrUnsupportedAccessRule):
		return "unsupported_access_rule"
	default:
		return "unavailable"
	}
}

func coordinatorMetricKind(kind string) string {
	switch kind {
	case scopeKindAccessPolicy, scopeKindExposure, scopeKindTunnel, scopeKindTunnelRoute:
		return kind
	default:
		return "other"
	}
}

// CoordinatorCacheOperation identifies a bounded category of reusable coordinator work.
type CoordinatorCacheOperation string

const (
	CoordinatorCacheFailoverDecision         CoordinatorCacheOperation = "Failover.Decide"
	CoordinatorCacheExposurePublication      CoordinatorCacheOperation = "Exposure.Publication"
	CoordinatorCacheIdentityProvidersResolve CoordinatorCacheOperation = identityProvidersResolveOp
	CoordinatorCacheTunnelRemoteIdentity     CoordinatorCacheOperation = "Tunnel.RemoteIdentity"
)

// RecordCoordinatorCacheHit records a reconciliation decision to reuse a confirmed result.
func RecordCoordinatorCacheHit(operation CoordinatorCacheOperation, kind, siteID string) {
	recordCoordinatorCache(coordinatorCacheHits, operation, kind, siteID)
}

// RecordCoordinatorCacheMiss records a reconciliation decision that needs remote revalidation.
func RecordCoordinatorCacheMiss(operation CoordinatorCacheOperation, kind, siteID string) {
	recordCoordinatorCache(coordinatorCacheMisses, operation, kind, siteID)
}

func recordCoordinatorCache(counter *prometheus.CounterVec, operation CoordinatorCacheOperation, kind, siteID string) {
	if !coordinatorIdentifier.MatchString(siteID) {
		return
	}
	switch operation {
	case CoordinatorCacheFailoverDecision, CoordinatorCacheExposurePublication,
		CoordinatorCacheIdentityProvidersResolve, CoordinatorCacheTunnelRemoteIdentity:
		counter.WithLabelValues(string(operation), coordinatorMetricKind(kind), siteID).Inc()
	}
}
