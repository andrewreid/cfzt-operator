package controller

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
)

const (
	testSlowHealthRoute     = "slow"
	testOptionalHealthRoute = "optional"
	testFastHealthOrigin    = "fast.internal"
	testSlowHealthOrigin    = "slow.internal"
)

func TestRoutedProbeSchedulerSharesConnectorSlots(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	exposure, inputs := routedProbeSchedulerInputs()
	var active atomic.Int32
	var overloaded atomic.Bool
	routedWorkers := healthReconcileWorkers - 1
	started := make(chan string, routedWorkers*len(inputs.probes)+1)
	release := make(chan struct{})
	const legacyHost = "legacy-health.internal"
	r := &HealthReconciler{Query: func(ctx context.Context, _ string, _ map[string][]byte, request health.Request) (health.Result, error) {
		if active.Add(1) > health.ConnectorProbeConcurrency {
			overloaded.Store(true)
		}
		defer active.Add(-1)
		select {
		case started <- request.Origin.Host:
		case <-ctx.Done():
			return health.Result{}, ctx.Err()
		}
		if request.Origin.Host != legacyHost {
			select {
			case <-release:
			case <-ctx.Done():
				return health.Result{}, ctx.Err()
			}
		}
		return healthySchedulerResult(), nil
	}}
	completed := make(chan []routedProbeResult, routedWorkers)
	for range routedWorkers {
		go func() { completed <- r.collectRoutedHealth(ctx, exposure, inputs, time.Now()) }()
	}
	for range routedWorkers * routedHealthWorkers {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("routed probes did not enter their connector slots")
		}
	}
	legacy := inputs.shared
	legacy.request = health.Request{
		Origin: cfztv1alpha1.OriginSpec{Host: legacyHost}, Check: inputs.probes[0].check,
	}
	if results := r.collectConnectorHealth(ctx, legacy, legacy.request.Check.Timeout.Duration); len(results) != 1 {
		t.Fatalf("legacy probe could not share the connector: %v", results)
	}
	if host := <-started; host != legacyHost {
		t.Fatalf("routed queries exceeded their worker slots, next probe was %s", host)
	}
	close(release)
	for range routedWorkers {
		select {
		case results := <-completed:
			for i, result := range results {
				if len(result.results) != 1 {
					t.Fatalf("route %d did not obtain connector evidence: %v", i, result)
				}
			}
		case <-time.After(time.Second):
			t.Fatal("routed probe rounds did not complete")
		}
	}
	if overloaded.Load() {
		t.Fatal("routed and legacy health work exceeded the sidecar limit")
	}
}

func TestRoutedProbeTimeoutStartsWhenWorkerIsAvailable(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	exposure, inputs := routedProbeSchedulerInputs()
	type queryStart struct {
		host     string
		deadline time.Time
	}
	starts := make(chan queryStart, len(inputs.probes))
	release := make(chan struct{})
	r := &HealthReconciler{Query: func(ctx context.Context, _ string, _ map[string][]byte, request health.Request) (health.Result, error) {
		deadline, _ := ctx.Deadline()
		starts <- queryStart{host: request.Origin.Host, deadline: deadline}
		select {
		case <-release:
			return healthySchedulerResult(), nil
		case <-ctx.Done():
			return health.Result{}, ctx.Err()
		}
	}}
	results := make(chan []routedProbeResult, 1)
	go func() { results <- r.collectRoutedHealth(ctx, exposure, inputs, time.Now()) }()
	var initial time.Time
	var hosts []string
	for range routedHealthWorkers {
		select {
		case start := <-starts:
			if start.deadline.After(initial) {
				initial = start.deadline
			}
			hosts = append(hosts, start.host)
		case <-time.After(time.Second):
			t.Fatal("initial path queries did not acquire workers")
		}
	}
	if !slices.Contains(hosts, "probe-0.internal") || !slices.Contains(hosts, "probe-fallback.internal") {
		t.Fatalf("the first paths should include required and optional work: %v", hosts)
	}
	const queued = 60 * time.Millisecond
	time.Sleep(2 * queued)
	close(release)
	select {
	case start := <-starts:
		if !start.deadline.After(initial.Add(queued)) {
			t.Fatalf("queued query lost time before acquisition: its deadline is %v, first deadline is %v", start.deadline, initial)
		}
	case <-time.After(time.Second):
		t.Fatal("queued path did not acquire a worker")
	}
	select {
	case round := <-results:
		for i, result := range round {
			if len(result.results) != 1 {
				t.Fatalf("route %d did not complete: %v", i, result)
			}
			if !slices.Contains(hosts, inputs.probes[i].origin.Host) && result.started.Before(round[0].started.Add(queued)) {
				t.Fatalf("queued path %s inherited an older probe timestamp", inputs.probes[i].name)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("queued rounds did not finish")
	}
}

func routedProbeSchedulerInputs() (*cfztv1alpha1.CloudflareExposure, routedProbeInputs) {
	exposure := pathAdmissionExposure("routing-probe-scheduler")
	exposure.Spec.Routes = nil
	check := &cfztv1alpha1.HealthCheckSpec{Interval: metav1.Duration{Duration: time.Minute}, Timeout: metav1.Duration{Duration: time.Second}}
	for i := range 8 {
		name := fmt.Sprintf("probe-%d", i)
		route := pathAdmissionRoute(name, cfztv1alpha1.RouteMatch{PathPrefix: "/" + name})
		route.Origin.Host, route.HealthCheck = name+".internal", check
		if i == 0 {
			route.RequiredForFailover = new(false)
		}
		exposure.Spec.Routes = append(exposure.Spec.Routes, route)
	}
	exposure.Spec.Origin = exposure.Spec.Routes[0].Origin.DeepCopy()
	exposure.Spec.Origin.Host = "probe-fallback.internal"
	exposure.Spec.HealthCheck = check
	inputs := routedProbeInputs{
		probes: routeProbes(exposure),
		shared: healthInputs{targets: []connectorTarget{{uid: "test-shared-connector", ip: "10.0.0.9"}}},
		ca:     make(map[string]string),
	}
	for _, probe := range inputs.probes {
		inputs.ca[probe.name] = ""
	}
	return exposure, inputs
}

func TestRoutedGeographicHealth(t *testing.T) {
	exposure := pathAdmissionExposure("routed-geographic-health")
	exposure.Generation = 2
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
		Group: "routing-group", PromotionPolicy: cfztv1alpha1.PromotionHealthAware,
		Health: &cfztv1alpha1.FailoverHealthSpec{
			HealthyFor: metav1.Duration{Duration: 10 * time.Second}, UnhealthyFor: metav1.Duration{Duration: 10 * time.Second},
		},
	}
	exposure.Spec.Routes = append(exposure.Spec.Routes,
		pathAdmissionRoute(testSlowHealthRoute, cfztv1alpha1.RouteMatch{PathPrefix: "/slow"}),
		pathAdmissionRoute(testOptionalHealthRoute, cfztv1alpha1.RouteMatch{ExactPath: "/optional"}),
	)
	exposure.Spec.Routes[2].RequiredForFailover = new(false)
	for i, interval := range []time.Duration{10, 30, 10} {
		exposure.Spec.Routes[i].HealthCheck = &cfztv1alpha1.HealthCheckSpec{
			Interval: metav1.Duration{Duration: interval * time.Second}, SuccessThreshold: 1, FailureThreshold: 1,
		}
	}
	probes := routeProbes(exposure)
	now := time.Unix(1_800_000_000, 0)
	hash := "accepted-routed-configuration"
	exposure.Status.Cloudflare.PublicHostnameRouteHash = hash
	healthy := healthySchedulerResult()
	unhealthy := healthy
	unhealthy.Healthy, unhealthy.StatusCode, unhealthy.Reason = metav1.ConditionFalse, 503, health.ReasonUnexpectedStatusCode
	observe := func(name string, result health.Result, at time.Time) {
		t.Helper()
		for _, probe := range probes {
			if probe.name != name {
				continue
			}
			obs := healthObservation{Now: at, RouteHash: hash, TunnelReady: true, ReadyConnectors: 1, Results: []health.Result{result}, Attempted: true}
			previous := findRouteHealth(exposure, name)
			entry := applyRouteHealthObservation(exposure, probe, previous, obs)
			if previous != nil {
				*previous = entry
			} else {
				exposure.Status.RouteHealth = append(exposure.Status.RouteHealth, entry)
			}
			return
		}
		t.Fatalf("probe %q missing", name)
	}
	for _, round := range []time.Time{now, now.Add(10 * time.Second)} {
		observe(testNativePathAPIName, healthy, round)
		observe(testSlowHealthRoute, healthy, round)
		observe(testOptionalHealthRoute, unhealthy, round)
	}
	if got := routedOriginHealth(exposure, now.Add(11*time.Second), false); got != metav1.ConditionFalse {
		t.Fatalf("optional failure must be visible, got %q", got)
	}
	if got := routedOriginHealth(exposure, now.Add(11*time.Second), true); got != metav1.ConditionTrue {
		t.Fatalf("required health should exclude the optional failure, got %q", got)
	}
	if state, expiry := geographicHealth(exposure, hash, now.Add(10*time.Second)); state != cloudflare.FailoverHealthHealthy || !expiry.Equal(now.Add(35*time.Second)) {
		t.Fatalf("geographic health = %q until %v, expected shortest required route freshness", state, expiry)
	}
	missing := exposure.DeepCopy()
	missing.Spec.Routes[1].HealthCheck = nil
	if state, _ := geographicHealth(missing, hash, now.Add(10*time.Second)); state != cloudflare.FailoverHealthUnknown {
		t.Fatalf("previous evidence accepted for a required route without a probe: %q", state)
	}
	missing.Spec.Routes[1].RequiredForFailover = new(false)
	if state, _ := geographicHealth(missing, hash, now.Add(10*time.Second)); state != cloudflare.FailoverHealthHealthy {
		t.Fatalf("optional route without a probe blocked promotion: %q", state)
	}
	missing.Spec.Origin = missing.Spec.Routes[0].Origin.DeepCopy()
	if state, _ := geographicHealth(missing, hash, now.Add(10*time.Second)); state != cloudflare.FailoverHealthUnknown {
		t.Fatalf("explicit fallback origin without a probe allowed promotion: %q", state)
	}
	if state, _ := geographicHealth(exposure, hash, now.Add(36*time.Second)); state != cloudflare.FailoverHealthUnknown {
		t.Fatalf("one stale required route must prevent healthy promotion, got %q", state)
	}
	if state, _ := geographicHealth(exposure, "different-ingress", now.Add(20*time.Second)); state != cloudflare.FailoverHealthUnknown {
		t.Fatalf("evidence for a different routing configuration was used: %q", state)
	}
	observe(testNativePathAPIName, unhealthy, now.Add(20*time.Second))
	if state, _ := geographicHealth(exposure, hash, now.Add(20*time.Second)); state != cloudflare.FailoverHealthUnknown {
		t.Fatalf("a new required failure must satisfy the hold, got %q", state)
	}
	observe(testNativePathAPIName, unhealthy, now.Add(30*time.Second))
	if state, expiry := geographicHealth(exposure, hash, now.Add(30*time.Second)); state != cloudflare.FailoverHealthUnhealthy || !expiry.Equal(now.Add(55*time.Second)) {
		t.Fatalf("sustained required failure = %q until %v", state, expiry)
	}
}

var _ = Describe("Native path health scheduler", func() {
	It("checks each origin on its configured interval and persists path evidence", func() {
		const name = "native-path-health"
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, testDefaultNamespace)
		tunnel := createTunnel(ctx, name, name)
		exposure := pathAdmissionExposure(name)
		exposure.Spec.TunnelRef.Name = tunnel.Name
		exposure.Spec.Routes = append(exposure.Spec.Routes, pathAdmissionRoute(testSlowHealthRoute, cfztv1alpha1.RouteMatch{ExactPath: "/slow"}))
		exposure.Spec.Routes[1].RequiredForFailover = new(false)
		for i, settings := range []struct {
			host     string
			interval time.Duration
		}{
			{testFastHealthOrigin, 5 * time.Second}, {testSlowHealthOrigin, time.Minute},
		} {
			exposure.Spec.Routes[i].Origin.Host = settings.host
			exposure.Spec.Routes[i].HealthCheck = &cfztv1alpha1.HealthCheckSpec{
				Interval: metav1.Duration{Duration: settings.interval}, SuccessThreshold: 1, FailureThreshold: 1,
			}
		}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })
		plan, _, err := resolveExposurePathPlan(ctx, k8sClient, exposure)
		Expect(err).NotTo(HaveOccurred())
		tunnel.Status.TunnelId = name
		tunnel.Status.IngressDocHash = "accepted-routed-health-ingress"
		tunnel.Status.Routes = []cfztv1alpha1.RouteStatus{{
			ExposureUid: exposure.UID, Namespace: exposure.Namespace, Name: exposure.Name, Hostname: exposure.Spec.Hostname,
			Hash: plan.Hash, PathOrigins: plan.PathOrigins, LastWrittenAt: metav1.Now(),
		}}
		Expect(k8sClient.Status().Update(ctx, tunnel)).To(Succeed())
		exposure.Status.Cloudflare.PublicHostnameRouteHash = plan.Hash
		Expect(k8sClient.Status().Update(ctx, exposure)).To(Succeed())
		ds, _ := createHealthTestWorkload(ctx, tunnel)
		createHealthTestPod(ctx, ds, "ready", "10.0.0.10", true)

		var mu sync.Mutex
		calls := make(map[string]int)
		now := time.Now().UTC().Truncate(time.Second)
		r := &HealthReconciler{Client: k8sClient, clock: func() time.Time { return now }}
		r.Query = func(_ context.Context, _ string, _ map[string][]byte, request health.Request) (health.Result, error) {
			mu.Lock()
			calls[request.Origin.Host]++
			mu.Unlock()
			result := healthySchedulerResult()
			if request.Origin.Host == testSlowHealthOrigin {
				result.Healthy, result.StatusCode, result.Reason = metav1.ConditionFalse, 503, health.ReasonUnexpectedStatusCode
			}
			return result, nil
		}
		key := client.ObjectKeyFromObject(exposure)
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(5 * time.Second))
		Expect(calls).To(Equal(map[string]int{testFastHealthOrigin: 1, testSlowHealthOrigin: 1}))
		var observed cfztv1alpha1.CloudflareExposure
		Expect(k8sClient.Get(ctx, key, &observed)).To(Succeed())
		Expect(observed.Status.HealthCheck).To(BeNil())
		Expect(findRouteHealth(&observed, testNativePathAPIName).Status).To(Equal(metav1.ConditionTrue))
		Expect(findRouteHealth(&observed, testSlowHealthRoute).Status).To(Equal(metav1.ConditionFalse))
		Expect(routedOriginHealth(&observed, now, true)).To(Equal(metav1.ConditionTrue))

		now = now.Add(5 * time.Second)
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal(map[string]int{testFastHealthOrigin: 2, testSlowHealthOrigin: 1}))
		Expect(k8sClient.Get(ctx, key, &observed)).To(Succeed())
		Expect(findRouteHealth(&observed, testNativePathAPIName).HealthCheck.ConsecutiveSuccesses).To(Equal(int32(2)))
		Expect(findRouteHealth(&observed, testSlowHealthRoute).HealthCheck.ConsecutiveFailures).To(Equal(int32(1)))
	})
})
