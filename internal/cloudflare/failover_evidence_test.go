package cloudflare

import (
	"context"
	"errors"
	"testing"
	"time"
)

const (
	evidenceA = "v1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	evidenceB = "v1:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestFakeFailoverEvidence(t *testing.T) {
	fake := NewFake()
	exerciseFailoverEvidence(t, fake, fake)
}

func TestCoordinatorWorkerFailoverEvidence(t *testing.T) {
	server := startCoordinatorWorker(t)
	home := coordinatorForTest(t, server, testWorkerAccountID, testSiteHome, workerFixtureToken(testSiteHome))
	peer := coordinatorForTest(t, server, testWorkerAccountID, testSitePeer, workerFixtureToken(testSitePeer))
	exerciseFailoverEvidence(t, home, peer)
}

func exerciseFailoverEvidence(t *testing.T, home, peer Client) {
	t.Helper()
	homeScope := Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, TunnelID: testHomeTunnelID, Hostname: testFailoverHostname, Group: testWorkerGroup}
	peerScope := Scope{Kind: scopeKindExposure, UID: testPeerExposureUID, TunnelID: testPeerTunnelID, Hostname: homeScope.Hostname, Group: homeScope.Group}
	ctx := t.Context()
	homeInput := FailoverInput{SiteID: testSiteHome, Evidence: true, RequireMatch: true, ConfigurationFingerprint: evidenceA}
	peerInput := FailoverInput{SiteID: testSitePeer, Evidence: true, RequireMatch: true, ConfigurationFingerprint: evidenceA}
	decide := func(site Client, scope Scope, in FailoverInput, action, result string, epoch int64, required bool) {
		t.Helper()
		state, err := site.Failover().Decide(WithScope(ctx, scope), in)
		requireEvidenceDecision(t, state, err, action, result, epoch, required)
	}
	confirm := func(site Client, scope Scope, in FailoverInput, wantErr error) {
		t.Helper()
		state, err := site.Failover().Confirm(WithScope(ctx, scope), in)
		if wantErr != nil {
			if state != nil || !errors.Is(err, wantErr) {
				t.Fatalf("Confirm = %#v, %v, want %v", state, err, wantErr)
			}
			return
		}
		requireEvidenceDecision(t, state, err, FailoverHold, ConfigurationMatch, scope.Generation, true)
	}

	decide(home, homeScope, homeInput, FailoverBlocked, ConfigurationBootstrapRequired, 0, false)
	homeInput.ForceToken = "bootstrap-home"
	decide(home, homeScope, homeInput, FailoverAcquire, ConfigurationPending, 1, true)
	homeScope.Generation, peerScope.Generation = 1, 1
	confirm(peer, peerScope, peerInput, ErrConflict)
	confirm(home, homeScope, homeInput, nil)
	confirm(home, homeScope, homeInput, nil)
	oldHomeScope := homeScope

	homeInput.ConfigurationFingerprint, homeInput.BlockAcquisition = evidenceB, true
	decide(home, homeScope, homeInput, FailoverHold, ConfigurationPending, 2, true)
	homeScope.Generation = 2
	peerInput.ForceToken = "promote-peer"
	decide(peer, peerScope, peerInput, FailoverBlocked, ConfigurationPending, 2, true)
	homeInput.ConfigurationFingerprint = evidenceA
	decide(home, homeScope, homeInput, FailoverHold, ConfigurationPending, 3, true)
	homeScope.Generation = 3
	decide(peer, peerScope, peerInput, FailoverBlocked, ConfigurationPending, 3, true)
	confirm(home, oldHomeScope, homeInput, ErrConflict)
	confirm(home, homeScope, homeInput, nil)

	peerInput.ConfigurationFingerprint = evidenceB
	decide(peer, peerScope, peerInput, FailoverBlocked, ConfigurationMismatch, 3, true)
	peerInput.ConfigurationFingerprint, peerInput.BlockAcquisition = evidenceA, true
	decide(peer, peerScope, peerInput, FailoverBlocked, ConfigurationMatch, 3, true)
	wrongHost := peerScope
	wrongHost.Hostname = "different.example.com"
	decide(peer, wrongHost, peerInput, FailoverBlocked, ConfigurationMismatch, 0, false)
	legacy := peerInput
	legacy.Evidence = false
	decide(peer, peerScope, legacy, FailoverBlocked, "", 3, false)

	record := exerciseProtectedPublication(t, ctx, home, homeScope)
	peerInput.BlockAcquisition = false
	peerInput.EvidenceExpiresAtMillis = time.Now().Add(-time.Minute).UnixMilli()
	decide(peer, peerScope, peerInput, FailoverBlocked, ConfigurationMatch, 3, true)
	peerInput.EvidenceExpiresAtMillis = 0
	decide(peer, peerScope, peerInput, FailoverAcquire, ConfigurationMatch, 4, true)
	confirm(home, homeScope, homeInput, ErrConflict)
	peerScope.Generation, peerScope.Cleanup = 4, true
	if err := peer.DNSRecords().Delete(WithScope(ctx, peerScope), record.ZoneID, record.ID); err != nil {
		t.Fatalf("cleanup delete: %v", err)
	}
	state, err := peer.Failover().Release(WithScope(ctx, peerScope), FailoverInput{SiteID: testSitePeer})
	requireEvidenceDecision(t, state, err, FailoverReleased, "", 4, false)
	legacy = homeInput
	legacy.Evidence = false
	decide(home, homeScope, legacy, FailoverBlocked, "", 4, false)
	decide(home, homeScope, homeInput, FailoverBlocked, ConfigurationMatch, 4, true)
	homeInput.BlockAcquisition = false
	decide(home, homeScope, homeInput, FailoverAcquire, ConfigurationMatch, 5, true)
}

func exerciseProtectedPublication(t *testing.T, ctx context.Context, site Client, scope Scope) *DNSRecord {
	t.Helper()
	in := DNSRecordInput{
		ZoneID: testWorkerZoneID, Name: scope.Hostname, Type: dnsTypeCNAME, Content: scope.TunnelID + ".cfargotunnel.com",
		Proxied: true, Comment: "managed-by=cfzt-operator source-uid=" + scope.Group,
	}
	if _, err := site.DNSRecords().Create(WithScope(ctx, scope), in); !errors.Is(err, ErrConflict) {
		t.Fatalf("protected DNS write without current digest = %v, want ErrConflict", err)
	}
	scope.ConfigurationFingerprint, scope.Cleanup = evidenceA, true
	if _, err := site.DNSRecords().Create(WithScope(ctx, scope), in); !errors.Is(err, ErrConflict) {
		t.Fatalf("normal write in cleanup scope = %v, want ErrConflict", err)
	}
	scope.Cleanup = false
	record, err := site.DNSRecords().Create(WithScope(ctx, scope), in)
	if err != nil {
		t.Fatalf("protected DNS write with current digest: %v", err)
	}
	return record
}

func TestFakeFailoverEvidenceResumesPendingAfterExpiry(t *testing.T) {
	fake := NewFake()
	now := time.Unix(1000, 0)
	fake.SetFailoverClock(func() time.Time { return now })
	homeScope := Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, TunnelID: testHomeTunnelID, Hostname: testFailoverHostname, Group: testFailoverGroup}
	peerScope := Scope{Kind: scopeKindExposure, UID: testPeerExposureUID, TunnelID: testPeerTunnelID, Hostname: homeScope.Hostname, Group: homeScope.Group}
	failover := fake.Failover()
	homeInput := FailoverInput{SiteID: testSiteHome, Evidence: true, RequireMatch: true, ForceToken: "bootstrap", ConfigurationFingerprint: evidenceA}
	state, err := failover.Decide(WithScope(t.Context(), homeScope), homeInput)
	requireEvidenceDecision(t, state, err, FailoverAcquire, ConfigurationPending, 1, true)
	now = now.Add(time.Minute)
	peerInput := FailoverInput{SiteID: testSitePeer, Evidence: true, RequireMatch: true, ForceToken: "try-expired", ConfigurationFingerprint: evidenceA}
	state, err = failover.Decide(WithScope(t.Context(), peerScope), peerInput)
	requireEvidenceDecision(t, state, err, FailoverBlocked, ConfigurationPending, 1, true)
	homeScope.Generation = 1
	if _, err := failover.Confirm(WithScope(t.Context(), homeScope), homeInput); !errors.Is(err, ErrConflict) {
		t.Fatalf("confirm expired proposal = %v, want ErrConflict", err)
	}
	state, err = failover.Decide(WithScope(t.Context(), homeScope), homeInput)
	requireEvidenceDecision(t, state, err, FailoverAcquire, ConfigurationPending, 2, true)
	homeScope.Generation = 2
	state, err = failover.Confirm(WithScope(t.Context(), homeScope), homeInput)
	requireEvidenceDecision(t, state, err, FailoverHold, ConfigurationMatch, 2, true)
}

func requireEvidenceDecision(t *testing.T, state *FailoverState, err error, action, result string, epoch int64, required bool) {
	t.Helper()
	requireFailoverDecision(t, state, err, action, epoch)
	if state.ConfigurationResult != result || state.MatchRequired != required {
		t.Fatalf("evidence result = %#v, want %q with match required %t", state, result, required)
	}
}
