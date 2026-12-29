package controller

import (
	"context"
	"maps"
	"os"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

const (
	budgetDay                 = 24 * time.Hour
	budgetProbeInterval       = 15 * time.Second
	budgetSample              = 30 * time.Minute
	budgetSampleWindows       = 3
	budgetDNSZone             = "budget.example.com"
	budgetPrimarySite         = "budget-primary"
	budgetStandbySite         = "budget-standby"
	budgetAuthenticatedSuffix = "Authenticated"
)

type budgetScenario struct {
	name       string
	protected  bool
	managedIDP bool
	profile    bool
	policy     cfztv1alpha1.PromotionPolicy
	lease      int32
	max        int
	replicas   int
}

func TestCoordinatorDailyRequestBudget(t *testing.T) {
	var productionDay, measuredComponents int
	for _, scenario := range []budgetScenario{
		{name: "ordinary", max: 500},
		{name: "ordinary-protected", protected: true, max: 500},
		{name: "ordinary-protected-idp", protected: true, managedIDP: true, max: 500},
		{name: "profiled-protected-idp", protected: true, managedIDP: true, profile: true, max: 500, replicas: 15},
		{name: "kanidm", policy: cfztv1alpha1.PromotionHealthAware, lease: 60, max: 7000, replicas: 1},
		{name: "stalwart-meet", protected: true, policy: cfztv1alpha1.PromotionHealthAware, lease: 60, max: 7000, replicas: 1},
		{name: "step-ca", protected: true, policy: cfztv1alpha1.PromotionManual, lease: 120, max: 4000, replicas: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
			now := start
			backend := cloudflare.NewFake()
			backend.SetFailoverClock(func() time.Time { return now })
			backend.AddZone("budget-zone", budgetDNSZone)
			backend.AddIdentityProvider(testUUID1, testKanidmName)
			primary := newBudgetSite(t, budgetPrimarySite, scenario, &now, backend)
			sites := []*budgetSite{primary}
			if scenario.policy != "" {
				sites = append(sites, newBudgetSite(t, budgetStandbySite, scenario, &now, backend))
			}
			window, windows := budgetSimulationWindows()
			end := start.Add(window * time.Duration(windows))
			for windowEnd := start.Add(window); !windowEnd.After(end); windowEnd = windowEnd.Add(window) {
				for now.Before(windowEnd) {
					next := windowEnd
					for _, site := range sites {
						site.tick(t, now)
						next = site.nextEvent(next)
					}
					now = next
				}
				for _, site := range sites {
					site.projection.recordWindow(site.calls)
				}
			}

			total := 0
			for _, site := range sites {
				site.check(t, end, scenario.managedIDP)
				total += site.projection.report(t, site.reconciler.SiteID, window, site.reconciles)
			}
			if writes := backend.DNSWriteCalls(); writes != 1 {
				t.Errorf("stable hostname had %d DNS writes, want only its initial publication", writes)
			}
			if total > scenario.max {
				t.Errorf("total = %d requests/day, want <= %d", total, scenario.max)
			}
			// The independent profile consumer contributes one measured day per replica.
			productionDay += scenario.replicas * total
			if scenario.replicas > 0 {
				measuredComponents++
			}
		})
	}
	t.Run("profiled-tunnel", func(t *testing.T) {
		// Budget one tunnel per site, allowing bound-source refreshes on both.
		productionDay += 2 * simulateProfiledTunnelDay(t)
		measuredComponents++
	})
	if measuredComponents == 5 {
		t.Logf("production mix: %d requests/day across two healthy sites (including 15 profiled protected exposures and two tunnels)", productionDay)
		if productionDay >= 25000 {
			t.Errorf("production mix = %d requests/day, want < 25000", productionDay)
		}
	}
}

func budgetSimulationWindows() (time.Duration, int) {
	if os.Getenv("CFZT_COORDINATOR_BUDGET_FULL_DAY") == "1" {
		return budgetDay, 1
	}
	return budgetSample, budgetSampleWindows
}

type budgetProjection struct {
	first      budgetOperationCounts
	previous   budgetOperationCounts
	steadyPeak budgetOperationCounts
}

func (p *budgetProjection) recordWindow(cumulative budgetOperationCounts) {
	if p.first == nil {
		p.first = maps.Clone(cumulative)
		p.steadyPeak = budgetOperationCounts{}
	} else {
		for op, count := range cumulative {
			p.steadyPeak[op] = max(p.steadyPeak[op], count-p.previous[op])
		}
	}
	p.previous = maps.Clone(cumulative)
}

func (p *budgetProjection) report(t *testing.T, name string, window time.Duration, reconciles int) int {
	t.Helper()
	daily := maps.Clone(p.first)
	for op, steady := range p.steadyPeak {
		daily[op] += steady * (int(budgetDay/window) - 1)
	}
	total := daily.total()
	if window == budgetDay {
		t.Logf("%s: measured %d requests/day in %d reconciliations, %v", name, total, reconciles, daily)
	} else {
		// Each window covers two 15-minute drift cycles and the 15s, 24s,
		// 30s, 60s, and 90s cadences. Count startup once and use the higher
		// steady rate for each operation across two subsequent windows.
		t.Logf("%s: projected %d requests/day, %v; measured %v in %d reconciliations", name, total, daily, p.previous, reconciles)
	}
	return total
}

type budgetSite struct {
	reconciler *CloudflareExposureReconciler
	request    ctrl.Request
	route      string
	wantRole   string
	calls      budgetOperationCounts
	projection budgetProjection
	requeue    time.Time
	probe      time.Time
	watch      time.Time
	reconciles int
}

func newBudgetSite(t *testing.T, siteID string, scenario budgetScenario, now *time.Time, backend *cloudflare.FakeClient) *budgetSite {
	t.Helper()
	name := scenario.name
	exposure := &cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: siteID, UID: types.UID(siteID + "-" + name), Generation: 1,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname: name + "." + budgetDNSZone, TunnelRef: cfztv1alpha1.TunnelRef{Name: siteID},
			Origin: &cfztv1alpha1.OriginSpec{Protocol: testHTTPSProtocol, Host: "service.example.com", Port: 443},
		},
	}
	tunnel := &cfztv1alpha1.CloudflareTunnel{Name: siteID, UID: types.UID(siteID), Generation: 1}
	tunnel.Spec.Dns.Manage = true
	tunnel.Status.TunnelId = siteID + "-tunnel"
	tunnel.Status.IngressDocHash = "accepted-ingress"
	tunnel.Status.Conditions = []metav1.Condition{{
		Type: ConditionReady, Status: metav1.ConditionTrue, ObservedGeneration: tunnel.Generation,
	}}
	objects := []client.Object{exposure, tunnel}
	if scenario.protected {
		exposure.Spec.Access.Enabled = true
		exposure.Spec.Access.Applications = []cfztv1alpha1.AccessApplicationTarget{{
			Name: "default", Domains: []cfztv1alpha1.AccessApplicationDomain{cfztv1alpha1.AccessApplicationDomain(exposure.Spec.Hostname)},
			Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID2}}},
		}}
	}
	if scenario.managedIDP && !scenario.profile {
		exposure.Spec.Access.Authentication = testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, true)
	}
	if scenario.profile {
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: "budget-profile", UID: "budget-profile", Generation: 1,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
				RequireAccess: true,
				Access: &cfztv1alpha1.ExposureProfileAccess{
					Authentication: testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, true),
				},
			},
		}
		exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
		objects = append(objects, profile)
	}
	wantRole := ""
	if scenario.policy != "" {
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: name, PromotionPolicy: scenario.policy, LeaseSeconds: scenario.lease}
		wantRole = roleStandby
		if siteID == budgetPrimarySite {
			wantRole = rolePrimary
			exposure.Annotations = map[string]string{annotationForcePromote: "budget-bootstrap"}
		}
	}
	if scenario.policy == cfztv1alpha1.PromotionHealthAware {
		exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{
			HTTPGet:  cfztv1alpha1.HTTPGetHealthCheck{Path: "/readyz"},
			Interval: metav1.Duration{Duration: budgetProbeInterval}, Timeout: metav1.Duration{Duration: 3 * time.Second},
			SuccessThreshold: 1, FailureThreshold: 1,
		}
	}

	scheme := runtime.NewScheme()
	if err := cfztv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(exposure, tunnel).
		WithIndex(exposure, exposureIndexHostname, func(obj client.Object) []string {
			return []string{obj.(*cfztv1alpha1.CloudflareExposure).Spec.Hostname}
		}).WithIndex(exposure, exposureIndexTunnelRefName, func(obj client.Object) []string {
		return []string{obj.(*cfztv1alpha1.CloudflareExposure).Spec.TunnelRef.Name}
	}).WithIndex(exposure, exposureIndexFailoverGroup, func(obj client.Object) []string {
		if failover := obj.(*cfztv1alpha1.CloudflareExposure).Spec.Failover; failover != nil {
			return []string{failover.Group}
		}
		return nil
	}).Build()

	effective := exposure.DeepCopy()
	sourceHash, err := applyExposureProfile(t.Context(), kube, effective, "")
	if err != nil {
		t.Fatal(err)
	}
	rule, err := tunnelconfig.Rule(exposure.Spec.Hostname, effective.Spec.Origin, "")
	if err != nil {
		t.Fatal(err)
	}
	ruleHash := tunnelconfig.HashRule(rule)
	tunnel.Status.Routes = []cfztv1alpha1.RouteStatus{{
		ExposureUid: exposure.UID, Namespace: exposure.Namespace, Name: exposure.Name,
		Hostname: exposure.Spec.Hostname, Hash: ruleHash, SourceHash: sourceHash,
	}}
	if err := kube.Status().Update(t.Context(), tunnel); err != nil {
		t.Fatal(err)
	}

	counts := budgetOperationCounts{}
	endpoint := budgetCoordinator{backend: backend, calls: counts}
	base := Base{
		Client: kube, Recorder: budgetEventRecorder{}, NewCloudflareClient: func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return endpoint, nil
		},
	}
	site := &budgetSite{
		reconciler: &CloudflareExposureReconciler{
			Base:      base,
			APIReader: kube, SiteID: siteID, geoClock: func() time.Time { return *now },
		},
		request: ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)},
		route:   acceptedExposureRouteHash(ruleHash, sourceHash), wantRole: wantRole, calls: counts,
		requeue: *now, watch: now.Add(19 * time.Second),
	}
	if healthAware(exposure) {
		// Independent probe phases mean a lease tick usually sees a still-fresh
		// observation from several seconds earlier.
		latest := now.Add(-8 * time.Second)
		if siteID == budgetStandbySite {
			latest = latest.Add(5 * time.Second)
		}
		for at := latest.Add(-3 * budgetProbeInterval); !at.After(latest); at = at.Add(budgetProbeInterval) {
			site.observe(t, at)
		}
		site.probe = latest.Add(budgetProbeInterval)
	}
	t.Cleanup(func() {
		deletePromotionMetrics(exposure.Namespace, exposure.Name)
		if exposure.Spec.Failover != nil {
			labels := []string{exposure.Namespace, exposure.Name, exposure.Spec.Failover.Group, siteID}
			failoverRoleGauge.DeleteLabelValues(labels...)
			failoverPromotionPending.DeleteLabelValues(labels...)
			failoverLeaseRenewTotal.DeleteLabelValues(labels...)
			failoverPromotionTotal.DeleteLabelValues(labels...)
		}
	})
	return site
}

func (s *budgetSite) current(t *testing.T) *cfztv1alpha1.CloudflareExposure {
	t.Helper()
	var exposure cfztv1alpha1.CloudflareExposure
	if err := s.reconciler.Get(t.Context(), s.request.NamespacedName, &exposure); err != nil {
		t.Fatal(err)
	}
	return &exposure
}

func (s *budgetSite) observe(t *testing.T, now time.Time) {
	t.Helper()
	exposure := s.current(t)
	applyHealthObservation(exposure, healthObservation{
		Now: now, RouteHash: s.route, DNSManaged: true, ConnectorsKnown: true, TunnelReady: true, ReadyConnectors: 1,
		Results: []health.Result{successfulOriginProbe(now.Add(48 * time.Hour))},
	})
	if err := s.reconciler.Status().Update(t.Context(), exposure); err != nil {
		t.Fatal(err)
	}
}

func (s *budgetSite) tick(t *testing.T, now time.Time) {
	t.Helper()
	probeUpdated := now.Equal(s.probe)
	if probeUpdated {
		s.observe(t, now)
		s.probe = now.Add(budgetProbeInterval)
	}
	due, watched := now.Equal(s.requeue), now.Equal(s.watch)
	if !due && !watched && !probeUpdated {
		return
	}
	if due {
		s.requeue = time.Time{}
	}
	if watched {
		// A tunnel or dependency watch can enqueue before the delayed item is
		// due. The previously scheduled wake-up stays queued.
		s.watch = now.Add(90 * time.Second)
	}

	s.reconciles++
	if s.reconciles > 24_000 {
		t.Fatalf("%s ran more than 24000 reconciliations before %v", s.reconciler.SiteID, now)
	}
	result, err := s.reconciler.Reconcile(t.Context(), s.request)
	if err != nil {
		t.Fatalf("%s at %v: %v", s.reconciler.SiteID, now, err)
	}
	if result.RequeueAfter > 0 {
		next := now.Add(result.RequeueAfter)
		if s.requeue.IsZero() || next.Before(s.requeue) {
			s.requeue = next
		}
	}
}

func (s *budgetSite) check(t *testing.T, end time.Time, managedIDP bool) {
	t.Helper()
	current := s.current(t)
	siteID := s.reconciler.SiteID
	condition := ConditionReady
	if healthAware(current) {
		condition = ConditionPublicationReady
	}
	if current.Status.Failover.Role != s.wantRole || generationConditionStatus(current, condition) != metav1.ConditionTrue {
		t.Errorf("%s did not end ready as %q: failover=%+v, conditions=%+v", siteID, s.wantRole, current.Status.Failover, current.Status.Conditions)
	}
	if s.wantRole == rolePrimary {
		if leaseExpiry := current.Status.Failover.LeaseExpiresAt; leaseExpiry == nil || leaseExpiry.Time.Before(end) {
			t.Errorf("%s lease did not cover the simulated period: expiry=%v, want at least %v", siteID, leaseExpiry, end)
		}
	}
	if s.wantRole != roleStandby && s.calls["DNSRecords.List"] < 2 {
		t.Errorf("%s did not check DNS for drift after initial publication", siteID)
	}
	if managedIDP && s.calls["IdentityProviders.Resolve"] < 2 {
		t.Errorf("%s did not periodically revalidate the named IdP", siteID)
	}
}

func (s *budgetSite) nextEvent(next time.Time) time.Time {
	for _, candidate := range []time.Time{s.probe, s.requeue, s.watch} {
		if !candidate.IsZero() && candidate.Before(next) {
			next = candidate
		}
	}
	return next
}

type budgetEventRecorder struct{}

func (budgetEventRecorder) Eventf(runtime.Object, string, string, string, ...any) {}

type budgetOperationCounts map[string]int

func (ops budgetOperationCounts) total() int {
	total := 0
	for _, count := range ops {
		total += count
	}
	return total
}

// Each method counts the operation sent by the coordinator client. The fake
// supplies resource ownership, lease timing, and readback. Client interfaces
// unused by these Exposure workflows remain unset so a new caller cannot skip
// the counter silently.
type budgetCoordinator struct {
	cloudflare.Client
	backend *cloudflare.FakeClient
	calls   budgetOperationCounts
}

func (c budgetCoordinator) Failover() cloudflare.Failover {
	return budgetFailover{Failover: c.backend.Failover(), calls: c.calls}
}

func (c budgetCoordinator) AccessApplications() cloudflare.AccessApplications {
	return budgetAccess{AccessApplications: c.backend.AccessApplications(), calls: c.calls}
}

func (c budgetCoordinator) DNSRecords() cloudflare.DNSRecords {
	return budgetDNS{DNSRecords: c.backend.DNSRecords(), calls: c.calls}
}

func (c budgetCoordinator) Zones() cloudflare.Zones { return c }

func (c budgetCoordinator) List(ctx context.Context) ([]cloudflare.Zone, error) {
	c.calls["Zones.List"]++
	return c.backend.Zones().List(ctx)
}

func (c budgetCoordinator) Resolve(ctx context.Context, hostname string) (*cloudflare.Zone, error) {
	c.calls["Zones.Resolve"]++
	return c.backend.Zones().Resolve(ctx, hostname)
}

func (c budgetCoordinator) IdentityProviders() cloudflare.IdentityProviders {
	return budgetIdentityProviders{IdentityProviders: c.backend.IdentityProviders(), calls: c.calls}
}

func (c budgetCoordinator) AccessTags() cloudflare.AccessTags { return c }

func (c budgetCoordinator) Ensure(ctx context.Context, name string) error {
	c.calls["AccessTags.Ensure"]++
	return c.backend.AccessTags().Ensure(ctx, name)
}

func (c budgetCoordinator) Delete(ctx context.Context, name string) error {
	c.calls["AccessTags.Delete"]++
	return c.backend.AccessTags().Delete(ctx, name)
}

type budgetFailover struct {
	cloudflare.Failover
	calls budgetOperationCounts
}

func (f budgetFailover) Decide(ctx context.Context, in cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	op := "Failover.Decide"
	if in.Policy == string(cfztv1alpha1.PromotionHealthAware) {
		op = "Failover.DecideV3"
	} else if in.Evidence {
		op = "Failover.DecideV2"
	}
	f.calls[op]++
	return f.Failover.Decide(ctx, in)
}

func (f budgetFailover) Confirm(ctx context.Context, in cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	f.calls["Failover.Confirm"]++
	return f.Failover.Confirm(ctx, in)
}

func (f budgetFailover) Inspect(ctx context.Context, in cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	f.calls["Failover.Inspect"]++
	return f.Failover.Inspect(ctx, in)
}

func (f budgetFailover) Renew(ctx context.Context, in cloudflare.FailoverRenewalInput) (*cloudflare.FailoverState, error) {
	f.calls["Failover.Renew"]++
	return f.Failover.Renew(ctx, in)
}

func (f budgetFailover) Release(ctx context.Context, in cloudflare.FailoverInput) (*cloudflare.FailoverState, error) {
	f.calls["Failover.Release"]++
	return f.Failover.Release(ctx, in)
}

func (f budgetFailover) Switchover(ctx context.Context, in cloudflare.SwitchoverInput) (*cloudflare.SwitchoverState, error) {
	f.calls["Failover.Switchover"]++
	return f.Failover.Switchover(ctx, in)
}

type budgetAccess struct {
	cloudflare.AccessApplications
	calls budgetOperationCounts
}

func (a budgetAccess) List(ctx context.Context, domain string) ([]cloudflare.AccessApplication, error) {
	a.calls["AccessApplications.List"]++
	return a.AccessApplications.List(ctx, domain)
}

func (a budgetAccess) Create(ctx context.Context, in cloudflare.AccessApplicationInput) (*cloudflare.AccessApplication, error) {
	op := "AccessApplications.Create"
	if in.Authentication != nil {
		op += budgetAuthenticatedSuffix
	}
	a.calls[op]++
	return a.AccessApplications.Create(ctx, in)
}

func (a budgetAccess) Update(ctx context.Context, id string, in cloudflare.AccessApplicationInput) (*cloudflare.AccessApplication, error) {
	op := "AccessApplications.Update"
	if in.Authentication != nil || in.UpdateAuthentication {
		op += budgetAuthenticatedSuffix
	}
	a.calls[op]++
	return a.AccessApplications.Update(ctx, id, in)
}

func (a budgetAccess) Delete(ctx context.Context, id string) error {
	a.calls["AccessApplications.Delete"]++
	return a.AccessApplications.Delete(ctx, id)
}

func (a budgetAccess) Verify(ctx context.Context, in cloudflare.AccessApplicationVerification) error {
	op := "AccessApplications.Verify"
	for _, app := range in.Applications {
		if app.Authentication != nil {
			op = "AccessApplications.VerifyAuthentication"
			break
		}
	}
	a.calls[op]++
	return a.AccessApplications.Verify(ctx, in)
}

type budgetDNS struct {
	cloudflare.DNSRecords
	calls budgetOperationCounts
}

func (d budgetDNS) List(ctx context.Context, zoneID, name, recordType string) ([]cloudflare.DNSRecord, error) {
	d.calls["DNSRecords.List"]++
	return d.DNSRecords.List(ctx, zoneID, name, recordType)
}

func (d budgetDNS) Create(ctx context.Context, in cloudflare.DNSRecordInput) (*cloudflare.DNSRecord, error) {
	d.calls["DNSRecords.Create"+budgetDNSSuffix(in)]++
	return d.DNSRecords.Create(ctx, in)
}

func (d budgetDNS) Update(ctx context.Context, id string, in cloudflare.DNSRecordInput) (*cloudflare.DNSRecord, error) {
	d.calls["DNSRecords.Update"+budgetDNSSuffix(in)]++
	return d.DNSRecords.Update(ctx, id, in)
}

func (d budgetDNS) Delete(ctx context.Context, zoneID, id string) error {
	d.calls["DNSRecords.Delete"]++
	return d.DNSRecords.Delete(ctx, zoneID, id)
}

func budgetDNSSuffix(in cloudflare.DNSRecordInput) string {
	if len(in.AccessAppAuthentication) > 0 {
		return budgetAuthenticatedSuffix
	}
	if len(in.AccessAppIDs) > 0 {
		return "Protected"
	}
	return ""
}

type budgetIdentityProviders struct {
	cloudflare.IdentityProviders
	calls budgetOperationCounts
}

func (i budgetIdentityProviders) Resolve(ctx context.Context, refs []cloudflare.IdentityProviderRef) ([]string, error) {
	i.calls["IdentityProviders.Resolve"]++
	return i.IdentityProviders.Resolve(ctx, refs)
}
