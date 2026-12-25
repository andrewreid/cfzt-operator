package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const fallbackHealthName = "default"

// Each path queries each connector at most once. All health reconcile workers
// can run at once against the same connector.
const routedHealthWorkers = health.ConnectorProbeConcurrency / healthReconcileWorkers

type routeProbe struct {
	name   string
	origin *cfztv1alpha1.OriginSpec
	check  cfztv1alpha1.HealthCheckSpec
}

type routedProbeInputs struct {
	effective *cfztv1alpha1.CloudflareExposure
	shared    healthInputs
	probes    []routeProbe
	ca        map[string]string
}

type routedProbeResult struct {
	started  time.Time
	duration time.Duration
	results  map[connectorTarget]health.Result
}

type routedProbeJob struct {
	index      int
	lastProbed time.Time
	budget     time.Duration
}

func hasExposureHealthCheck(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return exposure.Spec.HealthCheck != nil || slices.ContainsFunc(exposure.Spec.Routes, func(route cfztv1alpha1.ExposureRoute) bool {
		return route.HealthCheck != nil
	})
}

func hasPublicationHealthChecks(exposure *cfztv1alpha1.CloudflareExposure) bool {
	return hasExposureHealthCheck(exposure) || (profiledExposure(exposure) && len(exposure.Status.RouteHealth) != 0)
}

func routeProbes(exposure *cfztv1alpha1.CloudflareExposure) []routeProbe {
	probes := make([]routeProbe, 0, len(exposure.Spec.Routes)+1)
	if exposure.Spec.Origin != nil && exposure.Spec.HealthCheck != nil {
		probes = append(probes, routeProbe{fallbackHealthName, exposure.Spec.Origin, exposure.Spec.HealthCheck.Effective()})
	}
	for i := range exposure.Spec.Routes {
		route := &exposure.Spec.Routes[i]
		if route.HealthCheck != nil {
			probes = append(probes, routeProbe{route.Name, &route.Origin, route.HealthCheck.Effective()})
		}
	}
	slices.SortFunc(probes, func(left, right routeProbe) int { return strings.Compare(left.name, right.name) })
	return probes
}

func (r *HealthReconciler) readRoutedProbeInputs(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (routedProbeInputs, error) {
	ctx, cancel := context.WithTimeout(ctx, healthReadTimeout)
	defer cancel()
	reader := r.reader()
	resolved, sourceHash, err := currentExposureOrigin(ctx, reader, r.GatewayAPI, exposure)
	if err != nil {
		return routedProbeInputs{}, err
	}
	inputs := routedProbeInputs{effective: resolved, probes: routeProbes(resolved)}
	if len(inputs.probes) == 0 {
		return inputs, nil
	}
	obs := &inputs.shared.observation
	var tunnel cfztv1alpha1.CloudflareTunnel
	err = reader.Get(ctx, client.ObjectKey{Name: exposure.Spec.TunnelRef.Name}, &tunnel)
	if apierrors.IsNotFound(err) || !tunnel.DeletionTimestamp.IsZero() {
		obs.UnknownReason = healthTunnelUnavailable
		return inputs, nil
	}
	if err != nil {
		return routedProbeInputs{}, err
	}
	inputs.shared.tunnelUID, inputs.shared.sourceOwners = tunnel.UID, resolved.OwnerReferences
	obs.DNSManaged = tunnel.Spec.Dns.Manage

	plan, _, err := resolveExposurePathPlan(ctx, reader, resolved)
	if err != nil {
		return routedProbeInputs{}, err
	}
	expected := acceptedExposureRouteHash(plan.Hash, sourceHash)
	if tunnel.Status.TunnelId == "" || tunnel.Status.IngressDocHash == "" ||
		(tunnel.Status.PendingIngressDocHash != "" && !acceptedProtectedPathRoute(&tunnel, resolved, expected)) ||
		routeHashForExposure(&tunnel, resolved) != expected {
		obs.UnknownReason = healthWaitingForRoute
	} else {
		obs.RouteHash = expected
		inputs.ca = make(map[string]string, len(plan.PathOrigins)+1)
		if plan.LastAppliedOrigin != nil {
			inputs.ca[fallbackHealthName] = plan.CAHash
		}
		for _, path := range plan.PathOrigins {
			if path.LastAppliedOrigin != nil {
				inputs.ca[path.Name] = path.CAHash
			}
		}
	}
	connectorReader := client.Reader(r.Client)
	geographic := geographicHealthConfigured(resolved)
	if geographic {
		connectorReader = reader
	}
	inputs.shared.readConnectorHealth(ctx, reader, connectorReader, &tunnel, geographic)
	return inputs, nil
}

func (r *HealthReconciler) reconcileRoutedHealth(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (ctrl.Result, error) {
	if !exposure.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.writeRoutedHealth(ctx, exposure, exposure, nil, healthObservation{})
	}
	inputs, err := r.readRoutedProbeInputs(ctx, exposure)
	if errors.Is(err, origin.ErrInvalidOrigin) {
		return ctrl.Result{}, r.writeRoutedHealth(ctx, exposure, exposure, nil, healthObservation{})
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(inputs.probes) == 0 {
		return ctrl.Result{}, r.writeRoutedHealth(ctx, exposure, inputs.effective, nil, healthObservation{})
	}

	now := r.now()
	round := r.collectRoutedHealth(ctx, exposure, inputs, now)
	current := inputs
	if slices.ContainsFunc(round, func(result routedProbeResult) bool { return !result.started.IsZero() }) {
		current, err = r.readRoutedProbeInputs(ctx, exposure)
		if err != nil {
			return ctrl.Result{}, err
		}
		// Rebuild all probe requests after a route or profile revision changes.
		// Results can never be reused across revisions.
		if inputs.shared.observation.RouteHash != current.shared.observation.RouteHash {
			return ctrl.Result{RequeueAfter: time.Millisecond}, nil
		}
	}

	obs := current.shared.observation
	obs.Now = r.now().UTC().Truncate(time.Second)
	sameConnectors := inputs.shared.sameRouteAndCredentials(current.shared)
	status := make([]cfztv1alpha1.RouteHealthStatus, 0, len(current.probes))
	delay := time.Hour
	for i, probe := range current.probes {
		previous := findRouteHealth(exposure, probe.name)
		pathObs := obs
		result := round[i]
		queried := !result.started.IsZero()
		if _, ok := current.ca[probe.name]; !ok && pathObs.RouteHash != "" {
			pathObs.UnknownReason, pathObs.ConnectorsDown, pathObs.Attempted = healthOriginUnavailable, false, false
		}
		if queried && sameConnectors && pathObs.UnknownReason == "" {
			pathObs.Now = result.started.UTC().Truncate(time.Second)
			pathObs.Duration, pathObs.Attempted = result.duration, true
			addCurrentConnectorResults(&pathObs, current.shared.targets, result.results)
		} else if queried && pathObs.UnknownReason == "" {
			pathObs.UnknownReason = healthProbeUnavailable
		}
		wait := routedProbeDelay(previous, exposure.Generation, pathObs.RouteHash, probe.check.Interval.Duration, now)
		if !queried && wait > 0 && (pathObs.UnknownReason == "" || pathObs.ConnectorsDown) {
			status = append(status, *previous)
			delay = min(delay, wait)
			continue
		}
		if !queried && pathObs.UnknownReason == "" && freshRouteHealth(previous, exposure.Generation, pathObs.RouteHash, obs.Now) {
			// An unstarted job supplies no new evidence. Keep the prior result
			// at its original timestamp while it is still fresh.
			status = append(status, *previous)
			delay = min(delay, healthPrerequisiteDelay)
			continue
		}
		updated := applyRouteHealthObservation(current.effective, probe, previous, pathObs)
		status = append(status, updated)
		if pathObs.Attempted || pathObs.ConnectorsDown {
			delay = min(delay, pathObs.Now.Sub(now.UTC().Truncate(time.Second))+probe.check.Interval.Duration)
		} else {
			delay = min(delay, healthPrerequisiteDelay)
		}
	}
	if err := r.writeRoutedHealth(ctx, exposure, current.effective, status, obs); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: max(time.Millisecond, now.Add(delay).Sub(r.now()))}, nil
}

func (r *HealthReconciler) collectRoutedHealth(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, inputs routedProbeInputs, now time.Time) []routedProbeResult {
	results := make([]routedProbeResult, len(inputs.probes))
	if inputs.shared.observation.UnknownReason != "" {
		return results
	}
	var required, optional []routedProbeJob
	remaining := time.Duration(1<<63 - 1)
	for i, probe := range inputs.probes {
		if _, usable := inputs.ca[probe.name]; !usable {
			continue
		}
		previous := findRouteHealth(exposure, probe.name)
		hash := inputs.shared.observation.RouteHash
		wait := routedProbeDelay(previous, exposure.Generation, hash, probe.check.Interval.Duration, now)
		participates := routeRequiredForFailover(exposure, probe.name)
		if participates {
			window := 2*probe.check.Interval.Duration + probe.check.Timeout.Duration - healthReadTimeout
			if wait > 0 && freshRouteHealth(previous, exposure.Generation, hash, now) {
				window = min(window, previous.ExpiresAt.Sub(now)-healthReadTimeout)
			}
			remaining = min(remaining, max(time.Millisecond, window))
		}
		if wait > 0 {
			continue
		}
		next := routedProbeJob{index: i, budget: connectorHealthRoundBudget(len(inputs.shared.targets), probe.check.Interval.Duration, probe.check.Timeout.Duration)}
		if previous != nil && previous.HealthCheck.LastProbeTime != nil {
			next.lastProbed = previous.HealthCheck.LastProbeTime.Time
		}
		if participates {
			required = append(required, next)
		} else {
			optional = append(optional, next)
		}
	}
	jobs := orderRoutedProbeJobs(required, optional)
	if len(jobs) == 0 {
		return results
	}
	ctx, cancel := context.WithTimeout(ctx, min(remaining, routedHealthRoundBudget(jobs)))
	defer cancel()
	queue := make(chan routedProbeJob, len(jobs))
	for _, job := range jobs {
		queue <- job
	}
	close(queue)
	var workers sync.WaitGroup
	for range min(routedHealthWorkers, len(jobs)) {
		workers.Go(func() {
			for job := range queue {
				if ctx.Err() != nil {
					return
				}
				probe := inputs.probes[job.index]
				pathInputs := inputs.shared
				pathInputs.request = health.Request{Origin: *probe.origin, Hostname: exposure.Spec.Hostname, CAHash: inputs.ca[probe.name], Check: probe.check}
				started, observedAt := time.Now(), r.now()
				// The path has a worker slot before creating its round and per-query deadlines.
				values := r.collectConnectorHealth(ctx, pathInputs, probe.check.Timeout.Duration)
				results[job.index] = routedProbeResult{observedAt, time.Since(started), values}
			}
		})
	}
	workers.Wait()
	return results
}

func orderRoutedProbeJobs(required, optional []routedProbeJob) []routedProbeJob {
	slices.SortStableFunc(required, func(left, right routedProbeJob) int { return left.lastProbed.Compare(right.lastProbed) })
	slices.SortStableFunc(optional, func(left, right routedProbeJob) int { return left.lastProbed.Compare(right.lastProbed) })
	if len(required) == 0 || len(optional) == 0 {
		return append(required, optional...)
	}
	// Reserve one slot for the oldest optional path. Every subsequent slot
	// gives priority to pending required probes before other optional paths.
	jobs := make([]routedProbeJob, 0, len(required)+len(optional))
	jobs = append(jobs, required[0], optional[0])
	jobs = append(jobs, required[1:]...)
	return append(jobs, optional[1:]...)
}

func routedHealthRoundBudget(jobs []routedProbeJob) time.Duration {
	var total, longest time.Duration
	for _, job := range jobs {
		total += job.budget
		longest = max(longest, job.budget)
	}
	// A greedy worker pool completes in at most one longest job after
	// distributing all other work across the workers.
	return longest + (total-longest)/time.Duration(routedHealthWorkers)
}

func routedProbeDelay(previous *cfztv1alpha1.RouteHealthStatus, generation int64, hash string, interval time.Duration, now time.Time) time.Duration {
	if previous == nil {
		return 0
	}
	last := &previous.HealthCheck
	if last.ObservedGeneration != generation || last.RouteHash != hash || last.LastProbeTime == nil || last.LastProbeTime.After(now) {
		return 0
	}
	return last.LastProbeTime.Add(interval).Sub(now)
}

func findRouteHealth(exposure *cfztv1alpha1.CloudflareExposure, name string) *cfztv1alpha1.RouteHealthStatus {
	status := exposure.Status.RouteHealth
	i := slices.IndexFunc(status, func(entry cfztv1alpha1.RouteHealthStatus) bool { return entry.Name == name })
	if i < 0 {
		return nil
	}
	return &status[i]
}

func applyRouteHealthObservation(exposure *cfztv1alpha1.CloudflareExposure, probe routeProbe, previous *cfztv1alpha1.RouteHealthStatus, obs healthObservation) cfztv1alpha1.RouteHealthStatus {
	// Apply the same connector consensus, streak and hold rules independently
	// for each origin. Publication and host-level conditions remain separate.
	route := cfztv1alpha1.CloudflareExposure{
		Generation: exposure.Generation,
		Spec:       cfztv1alpha1.CloudflareExposureSpec{Origin: probe.origin, HealthCheck: &probe.check, Failover: exposure.Spec.Failover},
	}
	if previous != nil {
		route.Status.HealthCheck = &previous.HealthCheck
		setExposureCondition(&route, ConditionOriginHealthy, previous.Status, previous.Reason, "")
	}
	if !applyProbeObservation(&route, obs) {
		return *previous
	}
	healthy := meta.FindStatusCondition(route.Status.Conditions, ConditionOriginHealthy)
	entry := cfztv1alpha1.RouteHealthStatus{
		Name: probe.name, HealthCheck: *route.Status.HealthCheck, Status: healthy.Status, Reason: healthy.Reason,
	}
	if entry.HealthCheck.LastProbeTime != nil && (obs.Attempted || obs.ConnectorsDown) {
		deadline := entry.HealthCheck.LastProbeTime.Add(2*probe.check.Interval.Duration + probe.check.Timeout.Duration)
		if entry.Status == metav1.ConditionTrue && entry.HealthCheck.TLSExpiryTime != nil && entry.HealthCheck.TLSExpiryTime.Time.Before(deadline) {
			deadline = entry.HealthCheck.TLSExpiryTime.Time
		}
		entry.ExpiresAt = &metav1.Time{Time: deadline}
	}
	return entry
}

func (r *HealthReconciler) writeRoutedHealth(ctx context.Context, snapshot, effective *cfztv1alpha1.CloudflareExposure, status []cfztv1alpha1.RouteHealthStatus, obs healthObservation) error {
	ctx, cancel := context.WithTimeout(ctx, healthReadTimeout)
	defer cancel()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current cfztv1alpha1.CloudflareExposure
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(snapshot), &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != snapshot.UID || current.Generation != snapshot.Generation ||
			!equality.Semantic.DeepEqual(current.Status.RouteHealth, snapshot.Status.RouteHealth) {
			return nil
		}
		next := current.DeepCopy()
		next.Spec = effective.Spec
		if len(status) == 0 || !current.DeletionTimestamp.IsZero() {
			deleteHealthMetrics(current.Namespace, current.Name)
			if len(current.Status.RouteHealth) == 0 {
				return nil
			}
			clearHealthStatus(next)
		} else {
			next.Status.RouteHealth = status
			if obs.RouteHash != "" && healthPublicationChanged(snapshot, &current, obs.RouteHash) {
				publication := meta.FindStatusCondition(current.Status.Conditions, ConditionPublicationReady)
				pendingPath := protectedPathExposure(&current) && publication != nil && publication.Reason == ReasonTunnelNotReady &&
					obs.RouteHash == current.Status.Cloudflare.PublicHostnameRouteHash && len(current.Status.RouteHealth) != 0
				if !pendingPath {
					next.Status.RouteHealth = nil
				}
			}
			next.Status.HealthCheck = nil
			if fallback := findRouteHealth(next, fallbackHealthName); fallback != nil {
				next.Status.HealthCheck = &fallback.HealthCheck
			}
			setObservedTunnelReadiness(next, obs)
			setHealthDNSCondition(next, obs.DNSManaged, obs.UnknownReason != healthTunnelUnavailable)
			setHealthReadiness(next, obs.Now)
		}
		if !equality.Semantic.DeepEqual(next.Status, current.Status) {
			next.Spec = current.Spec
			patch := client.MergeFromWithOptions(&current, client.MergeFromWithOptimisticLock{})
			if err := r.Client.Status().Patch(ctx, next, patch); err != nil {
				return err
			}
			next.Spec = effective.Spec
		}
		recordHealthMetrics(next)
		recordPromotionMetrics(next)
		return nil
	})
}

func routeRequiredForFailover(exposure *cfztv1alpha1.CloudflareExposure, name string) bool {
	if name == fallbackHealthName {
		return exposure.Spec.Origin != nil
	}
	for i := range exposure.Spec.Routes {
		if exposure.Spec.Routes[i].Name == name {
			return exposure.Spec.Routes[i].EffectiveRequiredForFailover()
		}
	}
	return false
}

func validateRoutedHealthChecks(exposure *cfztv1alpha1.CloudflareExposure) error {
	if !geographicHealthConfigured(exposure) {
		return nil
	}
	participating := exposure.Spec.Origin != nil
	if participating && exposure.Spec.HealthCheck == nil {
		return errors.New("HealthAware and failover.health require an effective health check for the fallback origin")
	}
	for _, route := range exposure.Spec.Routes {
		if !route.EffectiveRequiredForFailover() {
			continue
		}
		if route.HealthCheck == nil {
			return fmt.Errorf("HealthAware and failover.health require an effective health check for route %q", route.Name)
		}
		participating = true
	}
	if !participating {
		return errors.New("HealthAware and failover.health require a participating route or fallback origin")
	}
	return nil
}

func freshRouteHealth(entry *cfztv1alpha1.RouteHealthStatus, generation int64, hash string, now time.Time) bool {
	return entry != nil && hash != "" && entry.HealthCheck.RouteHash == hash &&
		entry.HealthCheck.ObservedGeneration == generation && entry.HealthCheck.LastProbeTime != nil &&
		!entry.HealthCheck.LastProbeTime.After(now) && entry.ExpiresAt != nil && entry.ExpiresAt.After(now)
}

func routedOriginHealth(exposure *cfztv1alpha1.CloudflareExposure, now time.Time, requiredOnly bool) metav1.ConditionStatus {
	monitored := make(map[string]*cfztv1alpha1.RouteHealthStatus, len(exposure.Status.RouteHealth))
	for i := range exposure.Status.RouteHealth {
		entry := &exposure.Status.RouteHealth[i]
		if entry.HealthCheck.ObservedGeneration == exposure.Generation {
			monitored[entry.Name] = entry
		}
	}
	for _, probe := range routeProbes(exposure) {
		if _, ok := monitored[probe.name]; !ok {
			monitored[probe.name] = nil
		}
	}
	state := metav1.ConditionTrue
	for name, entry := range monitored {
		if requiredOnly && !routeRequiredForFailover(exposure, name) {
			continue
		}
		if !freshRouteHealth(entry, exposure.Generation, exposure.Status.Cloudflare.PublicHostnameRouteHash, now) {
			state = metav1.ConditionUnknown
			continue
		}
		switch entry.Status {
		case metav1.ConditionFalse:
			return metav1.ConditionFalse
		case metav1.ConditionTrue:
		default:
			state = metav1.ConditionUnknown
		}
	}
	return state
}

func assessRoutedGeographicHealth(exposure *cfztv1alpha1.CloudflareExposure, hash string, now time.Time) (state string, expiry time.Time, pending bool) {
	if !geographicHealthConfigured(exposure) || validateRoutedHealthChecks(exposure) != nil {
		return cloudflare.FailoverHealthUnknown, time.Time{}, false
	}
	var healthy, unhealthy time.Time
	participating, allHealthy := false, true
	for _, probe := range routeProbes(exposure) {
		if !routeRequiredForFailover(exposure, probe.name) {
			continue
		}
		participating = true
		entry := findRouteHealth(exposure, probe.name)
		if !freshRouteHealth(entry, exposure.Generation, hash, now) || !entry.HealthCheck.AssessmentTime.Equal(entry.HealthCheck.LastProbeTime) {
			allHealthy = false
			continue
		}
		obs := &entry.HealthCheck
		switch {
		case entry.Status == metav1.ConditionTrue && windowCoversHold(obs.HealthySince, obs.AssessmentTime, exposure.Spec.Failover.EffectiveHealthyFor()):
			deadline := entry.ExpiresAt.Time
			if healthy.IsZero() || deadline.Before(healthy) {
				healthy = deadline
			}
			continue
		case windowCoversHold(obs.UnhealthySince, obs.AssessmentTime, exposure.Spec.Failover.EffectiveUnhealthyFor()):
			if entry.ExpiresAt.After(unhealthy) {
				unhealthy = entry.ExpiresAt.Time
			}
		default:
			pending = pending || obs.ConsecutiveSuccesses > 0 || obs.ConsecutiveFailures > 0
		}
		allHealthy = false
	}
	switch {
	case !unhealthy.IsZero():
		return cloudflare.FailoverHealthUnhealthy, unhealthy, false
	case participating && allHealthy:
		return cloudflare.FailoverHealthHealthy, healthy, false
	default:
		return cloudflare.FailoverHealthUnknown, time.Time{}, pending
	}
}
