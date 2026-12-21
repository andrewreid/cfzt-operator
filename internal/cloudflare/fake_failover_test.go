package cloudflare

import (
	"errors"
	"testing"
	"time"
)

func TestFakeFailoverConcurrentAcquisition(t *testing.T) {
	fake := NewFake()
	now := time.Unix(1_000, 0)
	fake.SetFailoverClock(func() time.Time { return now })
	results := make(chan FailoverState, 2)
	failures := make(chan error, 2)
	for _, site := range []string{testSiteHome, testSitePeer} {
		go func() {
			scope := Scope{Kind: scopeKindExposure, UID: site + "-uid", Hostname: testFailoverHostname, Group: testFailoverGroup, TunnelID: site + "-tunnel"}
			state, err := fake.Failover().Decide(WithScope(t.Context(), scope), FailoverInput{SiteID: site, Policy: failoverPolicyAutomatic, LeaseSeconds: 60})
			if err == nil {
				results <- *state
			}
			failures <- err
		}()
	}
	for range 2 {
		if err := <-failures; err != nil {
			t.Fatal(err)
		}
	}
	first, second := <-results, <-results
	if second.Action == FailoverAcquire {
		first, second = second, first
	}
	if first.Owner == "" || first.Generation != 1 || first.ExpiresAt != 1_060 || first.Action != FailoverAcquire ||
		second.Owner != first.Owner || second.Generation != first.Generation || second.Action != FailoverWait {
		t.Fatalf("concurrent decisions = %#v and %#v", first, second)
	}
}

func TestFakeFailoverEpochFencesWritesAndAllowsExpiredCleanup(t *testing.T) {
	fake := NewFake()
	now := time.Unix(1_000, 0)
	fake.SetFailoverClock(func() time.Time { return now })
	home := Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, Hostname: testFailoverHostname, Group: testFailoverGroup, TunnelID: testHomeTunnelID}
	peer := Scope{Kind: scopeKindExposure, UID: testPeerExposureUID, Hostname: home.Hostname, Group: home.Group, TunnelID: testPeerTunnelID}
	homeInput := FailoverInput{SiteID: testSiteHome, Policy: failoverPolicyAutomatic, LeaseSeconds: 60, ForceToken: "home-promotion"}
	peerInput := FailoverInput{SiteID: testSitePeer, Policy: failoverPolicyManual, LeaseSeconds: 60, ForceToken: "peer-promotion"}
	homeCtx := WithScope(t.Context(), home)

	state, err := fake.Failover().Decide(homeCtx, homeInput)
	requireFailoverDecision(t, state, err, FailoverAcquire, 1)
	home.Generation = state.Generation
	homeCtx = WithScope(t.Context(), home)
	input := DNSRecordInput{ZoneID: "zone", Name: home.Hostname, Type: dnsTypeCNAME, Content: home.TunnelID + ".cfargotunnel.com", Proxied: true,
		Comment: "managed-by=cfzt-operator source-uid=" + home.Group}
	record, err := fake.DNSRecords().Create(homeCtx, input)
	if err != nil {
		t.Fatalf("Create DNS: %v", err)
	}
	now = now.Add(29 * time.Second)
	state, err = fake.Failover().Decide(homeCtx, homeInput)
	if err != nil || state.Action != FailoverHold || state.RetryAfterSeconds != 1 || state.RenewedAt != 1_000 {
		t.Fatalf("Decide before half life = %#v, %v", state, err)
	}
	now = now.Add(time.Second)
	state, err = fake.Failover().Decide(homeCtx, homeInput)
	requireFailoverDecision(t, state, err, FailoverRenew, 1)
	if state.ExpiresAt != 1_090 {
		t.Fatalf("renewed lease expires at %d, want 1090", state.ExpiresAt)
	}
	state, err = fake.Failover().Decide(WithScope(t.Context(), peer), peerInput)
	requireFailoverDecision(t, state, err, FailoverAcquire, 2)
	peer.Generation = state.Generation
	peerCtx := WithScope(t.Context(), peer)
	if err := fake.DNSRecords().Delete(homeCtx, record.ZoneID, record.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("Delete DNS with stale generation = %v, want ErrConflict", err)
	}
	state, err = fake.Failover().Decide(homeCtx, homeInput)
	if err != nil || state.Action != FailoverWait || state.Owner != peerInput.SiteID {
		t.Fatalf("Decide with consumed force token = %#v, %v", state, err)
	}
	if _, err := fake.Failover().Release(peerCtx, peerInput); !errors.Is(err, ErrConflict) {
		t.Fatalf("Release before cleanup = %v, want ErrConflict", err)
	}

	now = now.Add(60 * time.Second)
	state, err = fake.Failover().Inspect(peerCtx, peerInput)
	requireFailoverDecision(t, state, err, FailoverHold, 2)
	if state.ExpiresAt != now.Unix() {
		t.Fatalf("inspected lease expires at %d, want %d", state.ExpiresAt, now.Unix())
	}
	input.Content = peer.TunnelID + ".cfargotunnel.com"
	if _, err := fake.DNSRecords().Update(peerCtx, record.ID, input); !errors.Is(err, ErrConflict) {
		t.Fatalf("Update DNS after expiry = %v, want ErrConflict", err)
	}
	if err := fake.DNSRecords().Delete(peerCtx, record.ZoneID, record.ID); err != nil {
		t.Fatalf("Delete DNS on expired matching epoch: %v", err)
	}
	for range 2 {
		state, err = fake.Failover().Release(peerCtx, peerInput)
		requireFailoverDecision(t, state, err, FailoverReleased, 2)
		if state.Owner != "" {
			t.Fatalf("released group still reports owner %q", state.Owner)
		}
	}
	if _, err := fake.Failover().Decide(peerCtx, FailoverInput{SiteID: peerInput.SiteID, Policy: failoverPolicyAutomatic}); !errors.Is(err, ErrConflict) {
		t.Fatalf("Decide from retired Exposure = %v, want ErrConflict", err)
	}
	otherGroup := home
	otherGroup.Group = "different-group"
	if _, err := fake.Failover().Decide(WithScope(t.Context(), otherGroup), homeInput); !errors.Is(err, ErrConflict) {
		t.Fatalf("Decide competing group for reserved hostname = %v, want ErrConflict", err)
	}
	state, err = fake.Failover().Decide(homeCtx, homeInput)
	requireFailoverDecision(t, state, err, FailoverAcquire, 3)
}

func requireFailoverDecision(t *testing.T, state *FailoverState, err error, action string, generation int64) {
	t.Helper()
	if err != nil || state == nil || state.Action != action || state.Generation != generation {
		t.Fatalf("failover state = %#v, %v, want %s at generation %d", state, err, action, generation)
	}
}

func TestDirectClientFailoverFailsClosed(t *testing.T) {
	failover := (&RealClient{}).Failover()
	for _, call := range []func() (state *FailoverState, err error){
		func() (*FailoverState, error) { return failover.Decide(t.Context(), FailoverInput{}) },
		func() (*FailoverState, error) { return failover.Confirm(t.Context(), FailoverInput{}) },
		func() (*FailoverState, error) { return failover.Inspect(t.Context(), FailoverInput{}) },
		func() (*FailoverState, error) { return failover.Release(t.Context(), FailoverInput{}) },
	} {
		state, err := call()
		if state != nil || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("direct client failover = %#v, %v, want ErrUnavailable", state, err)
		}
	}
}

func TestFakePendingCleanupUsesResourceScope(t *testing.T) {
	fake := NewFake()
	scope := WithScope(t.Context(), Scope{Kind: scopeKindTunnel, UID: testTunnelUID})
	tunnel, err := fake.Tunnels().Create(scope, CreateTunnelInput{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	foreignScope := WithScope(t.Context(), Scope{Kind: scopeKindTunnel, UID: "other-uid"})
	if err := CleanupPending(foreignScope, fake); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.Tunnels().Get(scope, tunnel.ID); err != nil {
		t.Fatalf("foreign cleanup affected tunnel: %v", err)
	}
	routeScope := WithScope(t.Context(), Scope{Kind: scopeKindTunnelRoute, UID: testRouteUID, TunnelID: tunnel.ID})
	route, err := fake.TunnelRoutes().Create(routeScope, TunnelRouteInput{TunnelID: tunnel.ID, Network: "10.0.0.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	if err := CleanupPending(scope, fake); !errors.Is(err, ErrConflict) {
		t.Fatalf("CleanupPending tunnel with dependent route = %v, want ErrConflict", err)
	}
	if err := CleanupPending(routeScope, fake); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.TunnelRoutes().Get(routeScope, route.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get route after cleanup = %v, want ErrNotFound", err)
	}
	for range 2 {
		if err := CleanupPending(scope, fake); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fake.Tunnels().Get(scope, tunnel.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get tunnel after cleanup = %v, want ErrNotFound", err)
	}
}
