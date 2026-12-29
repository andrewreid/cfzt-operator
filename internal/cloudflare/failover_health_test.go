package cloudflare

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

const testHealthForceToken = "force-health-aware"

type healthTestSite struct {
	client Client
	scope  Scope
	input  FailoverInput
}

func (s *healthTestSite) decide(t *testing.T, action, decision string, generation int64) *FailoverState {
	t.Helper()
	state, err := s.client.Failover().Decide(WithScope(t.Context(), s.scope), s.input)
	requireFailoverDecision(t, state, err, action, generation)
	if state.HealthDecision != decision {
		t.Fatalf("health decision = %#v, want %s", state, decision)
	}
	if state.Owner == s.input.SiteID && (action == FailoverAcquire || action == FailoverRenew || action == FailoverHold || action == FailoverDrain) {
		s.scope.Generation = generation
	}
	return state
}

func (s healthTestSite) confirm(t *testing.T, want error) {
	t.Helper()
	state, err := s.client.Failover().Confirm(WithScope(t.Context(), s.scope), s.input)
	if want == nil {
		requireEvidenceDecision(t, state, err, FailoverHold, ConfigurationMatch, s.scope.Generation, true)
	} else if state != nil || !errors.Is(err, want) {
		t.Fatalf("Confirm = %#v, %v, want %v", state, err, want)
	}
}

func (s healthTestSite) inspectPublication(t *testing.T, generation, acquisition int64, allowed bool) {
	t.Helper()
	state, err := s.client.Failover().Inspect(WithScope(t.Context(), s.scope), s.input)
	requireFailoverDecision(t, state, err, FailoverHold, generation)
	if state.AcquisitionGeneration != acquisition || state.PublicationAllowed != allowed {
		t.Fatalf("Inspect = %#v, want acquisition %d and publication allowed %t", state, acquisition, allowed)
	}
}

func TestHealthAwareFailoverParity(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(t *testing.T, home, peer healthTestSite, setTime func(int64))
	}{
		{"publication", exerciseHealthAwarePublication},
		{"renewal without new evidence", exerciseHealthAwareRenewal},
		{"election and cooldown", exerciseHealthAwareElection},
		{"election tie and silent winner", exerciseHealthAwareSilentWinner},
		{"existing group migration", exerciseHealthAwareMigration},
		{"unconfirmed cutover", exerciseHealthAwareCutoverGates},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, worker := range []bool{false, true} {
				name := "fake"
				if worker {
					name = "Worker"
				}
				t.Run(name, func(t *testing.T) {
					var millis atomic.Int64
					setTime := func(seconds int64) { millis.Store(seconds * 1000) }
					setTime(1000)
					now := func() time.Time { return time.UnixMilli(millis.Load()) }
					home, peer := healthTestClients(t, worker, now)
					test.run(t, home, peer, setTime)
				})
			}
		})
	}
}

func healthTestClients(t *testing.T, worker bool, now func() time.Time) (home, peer healthTestSite) {
	t.Helper()
	if worker {
		server := startCoordinatorWorkerWithClock(t, now)
		home.client = coordinatorForTest(t, server, testWorkerAccountID, testSiteHome, workerFixtureToken(testSiteHome))
		peer.client = coordinatorForTest(t, server, testWorkerAccountID, testSitePeer, workerFixtureToken(testSitePeer))
	} else {
		fake := NewFake()
		fake.SetFailoverClock(now)
		home.client, peer.client = fake, fake
	}
	home.scope = Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, TunnelID: testHomeTunnelID, Hostname: testFailoverHostname,
		Group: testWorkerGroup, ConfigurationFingerprint: evidenceA}
	peer.scope = Scope{Kind: scopeKindExposure, UID: testPeerExposureUID, TunnelID: testPeerTunnelID, Hostname: testFailoverHostname,
		Group: testWorkerGroup, ConfigurationFingerprint: evidenceA}
	home.input = FailoverInput{SiteID: testSiteHome, Evidence: true, RequireMatch: true, ConfigurationFingerprint: evidenceA,
		Policy: failoverPolicyHealthAware, LeaseSeconds: 30, CooldownSeconds: 60, HealthState: FailoverHealthHealthy,
		HealthExpiresAtMillis: 1100000}
	peer.input = home.input
	peer.input.SiteID = testSitePeer
	return home, peer
}

func exerciseHealthAwareRenewal(t *testing.T, home, _ healthTestSite, setTime func(int64)) {
	t.Helper()
	home.input.ForceToken = testHealthForceToken
	home.input.HealthExpiresAtMillis = 1020000
	home.decide(t, FailoverAcquire, HealthDecisionServing, 1)
	scope := home.scope
	scope.ConfigurationFingerprint = ""
	input := FailoverRenewalInput{SiteID: home.input.SiteID, LeaseSeconds: 30, ConfigurationFingerprint: evidenceA}
	renew := func(in FailoverRenewalInput) (*FailoverState, error) {
		return home.client.Failover().Renew(WithScope(t.Context(), scope), in)
	}
	if _, err := renew(input); !errors.Is(err, ErrConflict) {
		t.Fatalf("renewed an unconfirmed cutover: %v", err)
	}
	home.confirm(t, nil)

	bad := input
	bad.ConfigurationFingerprint = evidenceB
	if _, err := renew(bad); !errors.Is(err, ErrConflict) {
		t.Fatalf("renewed a mismatched fingerprint: %v", err)
	}
	setTime(1016)
	state, err := renew(input)
	requireFailoverDecision(t, state, err, FailoverRenew, 1)
	if state.RenewedAt != 1016 || state.ExpiresAt != 1046 || state.AcquisitionGeneration != 1 || state.PublicationAllowed {
		t.Fatalf("renewal changed publication authority: %#v", state)
	}
	home.inspectPublication(t, 1, 1, true)

	setTime(1021)
	home.inspectPublication(t, 1, 1, false)
	if _, err := renew(input); !errors.Is(err, ErrConflict) {
		t.Fatalf("renewed after the original health evidence expired: %v", err)
	}
}

func exerciseHealthAwarePublication(t *testing.T, home, peer healthTestSite, setTime func(int64)) {
	t.Helper()
	home.decide(t, FailoverBlocked, HealthDecisionConfigurationBlocked, 0)
	home.input.ForceToken, home.input.Maintenance = testHealthForceToken, true
	home.decide(t, FailoverBlocked, HealthDecisionIneligible, 0)
	home.input.Maintenance = false
	home.input.HealthExpiresAtMillis = 1000000
	home.decide(t, FailoverBlocked, HealthDecisionIneligible, 0)
	home.input.HealthExpiresAtMillis = 1002000
	lease := home.decide(t, FailoverAcquire, HealthDecisionServing, 1)
	// Recover ownership even if the caller did not record the Acquire result.
	beforeAcquire := home
	beforeAcquire.scope.Generation = 0
	beforeAcquire.inspectPublication(t, 1, 1, true)
	home.confirm(t, nil)
	scope := home.scope
	scope.ConfigurationFingerprint = ""
	record := exerciseProtectedPublication(t, t.Context(), home.client, scope)
	home.input.Maintenance, home.input.BlockAcquisition = true, true
	home.decide(t, FailoverHold, HealthDecisionServing, 1)

	setTime(1003)
	home.inspectPublication(t, 1, 1, false)
	home.confirm(t, ErrConflict)
	home.checkHealthDelete(t, record, ErrConflict)
	home.input.HealthExpiresAtMillis = 1100000
	home.decide(t, FailoverHold, HealthDecisionServing, 2)
	home.inspectPublication(t, 2, 1, true)
	setTime(1004)
	home.input.HealthState = FailoverHealthUnknown
	home.decide(t, FailoverHold, HealthDecisionUnknown, 3)
	home.inspectPublication(t, 3, 1, false)
	home.confirm(t, ErrConflict)
	home.checkHealthDelete(t, record, ErrConflict)
	legacy := home
	legacy.input.Policy = failoverPolicyAutomatic
	legacy.decide(t, FailoverBlocked, "", 3)
	legacy.input.Evidence = false
	legacy.decide(t, FailoverBlocked, "", 3)
	home.input.HealthState = FailoverHealthHealthy
	home.decide(t, FailoverHold, HealthDecisionServing, 4)
	home.inspectPublication(t, 4, 1, true)
	home.confirm(t, nil)

	home.input.HealthState = FailoverHealthUnhealthy
	home.decide(t, FailoverDrain, HealthDecisionDraining, 5)
	setTime(1016)
	home.input.HealthState = FailoverHealthHealthy
	drained := home.decide(t, FailoverDrain, HealthDecisionDraining, 5)
	if drained.ExpiresAt != lease.ExpiresAt || drained.RenewedAt != lease.RenewedAt {
		t.Fatalf("draining changed the lease from %#v to %#v", lease, drained)
	}
	peer.decide(t, FailoverWait, HealthDecisionWaiting, 5)
	home.confirm(t, ErrConflict)
	home.checkHealthDelete(t, record, ErrConflict)
	home.scope.Cleanup = true
	home.checkHealthDelete(t, record, nil)
	state, err := home.client.Failover().Release(WithScope(t.Context(), home.scope), home.input)
	requireFailoverDecision(t, state, err, FailoverReleased, 5)
	legacy = peer
	legacy.input.Policy = failoverPolicyAutomatic
	legacy.decide(t, FailoverBlocked, "", 5)
	peer.decide(t, FailoverBlocked, HealthDecisionElecting, 5)
}

func (s healthTestSite) checkHealthDelete(t *testing.T, record *DNSRecord, want error) {
	t.Helper()
	err := s.client.DNSRecords().Delete(WithScope(t.Context(), s.scope), record.ZoneID, record.ID)
	if !errors.Is(err, want) {
		t.Fatalf("DNS Delete = %v, want %v", err, want)
	}
}

func exerciseHealthAwareElection(t *testing.T, home, peer healthTestSite, setTime func(int64)) {
	t.Helper()
	home.input.ForceToken = testHealthForceToken
	home.decide(t, FailoverAcquire, HealthDecisionServing, 1)
	home.confirm(t, nil)
	peer.input.Priority = 2
	peer.decide(t, FailoverWait, HealthDecisionWaiting, 1)
	setTime(1030)
	home.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	setTime(1032)
	peer.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	setTime(1035)
	home.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	peer.decide(t, FailoverAcquire, HealthDecisionServing, 2)
	peer.inspectPublication(t, 2, 2, true)
	if state := home.decide(t, FailoverBlocked, HealthDecisionCooldown, 2); state.CooldownUntil != 1095 || state.RetryAfterSeconds > 5 {
		t.Fatalf("cooldown = %#v, want deadline 1095 and a bounded retry", state)
	}
	peer.input.HealthState = FailoverHealthUnhealthy
	peer.decide(t, FailoverDrain, HealthDecisionDraining, 3)
	home.input.ForceToken, home.input.ConfigurationFingerprint = "force-return", evidenceB
	home.decide(t, FailoverBlocked, HealthDecisionConfigurationBlocked, 3)
	home.input.ConfigurationFingerprint = evidenceA
	home.decide(t, FailoverAcquire, HealthDecisionServing, 4)
	home.confirm(t, nil)
	peer.input.HealthState = FailoverHealthHealthy
	if state := peer.decide(t, FailoverBlocked, HealthDecisionCooldown, 4); state.CooldownUntil != 1095 {
		t.Fatalf("displaced site cooldown = %#v, want deadline 1095", state)
	}
}

func exerciseHealthAwareSilentWinner(t *testing.T, home, peer healthTestSite, setTime func(int64)) {
	t.Helper()
	home.input.ForceToken = testHealthForceToken
	home.decide(t, FailoverAcquire, HealthDecisionServing, 1)
	home.confirm(t, nil)
	setTime(1030)
	peer.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	setTime(1033)
	home.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	setTime(1035)
	peer.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	setTime(1039)
	peer.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	setTime(1040)
	peer.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	setTime(1045)
	home.input.Priority = 10
	home.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	peer.decide(t, FailoverAcquire, HealthDecisionServing, 2)
}

func exerciseHealthAwareMigration(t *testing.T, home, peer healthTestSite, setTime func(int64)) {
	t.Helper()
	legacy := home
	legacy.input.Policy, legacy.input.RequireMatch = failoverPolicyAutomatic, false
	legacy.decide(t, FailoverAcquire, "", 1)
	state, err := legacy.client.Failover().Confirm(WithScope(t.Context(), legacy.scope), legacy.input)
	requireEvidenceDecision(t, state, err, FailoverHold, ConfigurationMatch, 1, false)
	peer.input.ForceToken = testHealthForceToken
	peer.decide(t, FailoverBlocked, HealthDecisionConfigurationBlocked, 1)
	home.input.HealthState, home.input.ConfigurationFingerprint = FailoverHealthUnknown, evidenceB
	home.decide(t, FailoverHold, HealthDecisionUnknown, 2)
	legacy.decide(t, FailoverBlocked, "", 2)
	setTime(1015)
	home.input.HealthState = FailoverHealthHealthy
	home.decide(t, FailoverRenew, HealthDecisionServing, 3)
	home.confirm(t, nil)
	legacy.decide(t, FailoverBlocked, "", 3)
	peer.decide(t, FailoverBlocked, HealthDecisionConfigurationBlocked, 3)
}

func exerciseHealthAwareCutoverGates(t *testing.T, home, peer healthTestSite, setTime func(int64)) {
	t.Helper()
	home.input.ForceToken = testHealthForceToken
	home.decide(t, FailoverAcquire, HealthDecisionServing, 1)
	home.confirm(t, nil)
	peer.input.ForceToken = testHealthForceToken
	peer.input.EvidenceExpiresAtMillis = 1002000
	acquired := peer.decide(t, FailoverAcquire, HealthDecisionServing, 2)
	if !acquired.CutoverPending || acquired.ConfigurationResult != ConfigurationMatch {
		t.Fatalf("matching acquisition = %#v, want a cutover pending confirmation", acquired)
	}
	setTime(1002)
	peer.confirm(t, ErrConflict)
	dns := DNSRecordInput{ZoneID: testWorkerZoneID, Name: peer.scope.Hostname, Type: dnsTypeCNAME,
		Content: peer.scope.TunnelID + ".cfargotunnel.com", Proxied: true, Comment: "managed-by=cfzt-operator source-uid=" + peer.scope.Group}
	if _, err := peer.client.DNSRecords().Create(WithScope(t.Context(), peer.scope), dns); !errors.Is(err, ErrConflict) {
		t.Fatalf("DNS Create with expired cutover gates = %v, want ErrConflict", err)
	}
	peer.input.EvidenceExpiresAtMillis, peer.input.Maintenance = 1004000, true
	peer.decide(t, FailoverHold, HealthDecisionIneligible, 3)
	peer.confirm(t, ErrConflict)
	peer.input.Maintenance = false
	peer.input.ConfigurationFingerprint = evidenceB
	peer.decide(t, FailoverHold, HealthDecisionConfigurationBlocked, 3)
	peer.confirm(t, ErrConflict)
	peer.input.ConfigurationFingerprint = evidenceA
	peer.decide(t, FailoverHold, HealthDecisionServing, 4)
	peer.confirm(t, nil)
	setTime(1005)
	state := peer.decide(t, FailoverHold, HealthDecisionServing, 4)
	if state.CutoverPending {
		t.Fatalf("confirmed lease = %#v, want renewal independent of expired acquisition gates", state)
	}
	if _, err := peer.client.DNSRecords().Create(WithScope(t.Context(), peer.scope), dns); err != nil {
		t.Fatalf("DNS Create after Confirm = %v", err)
	}
}
