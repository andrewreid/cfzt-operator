package cloudflare

import (
	"errors"
	"testing"
	"time"
)

const (
	testSwitchoverID         = "request-1"
	testSwitchoverDeadlineMS = 1030000
)

func switchoverTestSites(t *testing.T) (home, peer healthTestSite, record *DNSRecord, setTime func(int64)) {
	t.Helper()
	now := time.Unix(1000, 0)
	home, peer = healthTestClients(t, false, func() time.Time { return now })
	home.input.LeaseSeconds, peer.input.LeaseSeconds = 60, 60
	home.input.ForceToken = testHealthForceToken
	home.decide(t, FailoverAcquire, HealthDecisionServing, 1)
	publicationScope := home.scope
	publicationScope.ConfigurationFingerprint = ""
	record = exerciseProtectedPublication(t, t.Context(), home.client, publicationScope)
	home.confirm(t, nil)
	return home, peer, record, func(seconds int64) { now = time.Unix(seconds, 0) }
}

func testSwitchoverInput() SwitchoverInput {
	return SwitchoverInput{Action: SwitchoverStart, SiteID: testSiteHome, TargetSite: testSitePeer,
		RequestID: testSwitchoverID, DeadlineMillis: testSwitchoverDeadlineMS}
}

func requireSwitchover(t *testing.T, source healthTestSite, in SwitchoverInput, phase, reason string) SwitchoverState {
	t.Helper()
	state, err := source.client.Failover().Switchover(WithScope(t.Context(), source.scope), in)
	if err != nil || state == nil || state.Phase != phase || state.Reason != reason || !state.valid(source.scope) {
		t.Fatalf("Switchover %s = %#v, %v, want %s/%s", in.Action, state, err, phase, reason)
	}
	return *state
}

func TestFakeSwitchoverVerifiesCutoverAndAllowsDeliberateReturn(t *testing.T) {
	home, peer, record, _ := switchoverTestSites(t)
	peer.decide(t, FailoverWait, HealthDecisionWaiting, 1)
	request := testSwitchoverInput()
	waiting := requireSwitchover(t, home, request, SwitchoverAwaitingTarget, "WaitingForTarget")
	if replay := requireSwitchover(t, home, request, waiting.Phase, waiting.Reason); replay != waiting {
		t.Fatalf("Start replay = %#v, want %#v", replay, waiting)
	}
	peer.input.Maintenance = true
	peer.decide(t, FailoverBlocked, HealthDecisionIneligible, 1)
	peer.input.Maintenance, peer.input.BlockAcquisition = false, true
	peer.decide(t, FailoverBlocked, HealthDecisionIneligible, 1)
	peer.input.BlockAcquisition = false
	peer.input.ConfigurationFingerprint = evidenceB
	peer.decide(t, FailoverBlocked, HealthDecisionConfigurationBlocked, 1)
	peer.input.ConfigurationFingerprint = evidenceA
	if state := peer.decide(t, FailoverAcquire, HealthDecisionServing, 2); !state.CutoverPending {
		t.Fatalf("planned acquisition did not require confirmation: %#v", state)
	}
	home.checkHealthDelete(t, record, ErrConflict)
	request.Action = SwitchoverPoll
	verifying := requireSwitchover(t, home, request, SwitchoverVerifying, "WaitingForConfirmation")
	if verifying.TargetTunnelID != peer.scope.TunnelID || verifying.TargetGeneration != peer.scope.Generation {
		t.Fatalf("Verifying = %#v, want target tunnel %s at epoch %d", verifying, peer.scope.TunnelID, peer.scope.Generation)
	}
	peer.confirm(t, nil)
	// Confirmation cannot substitute for DNS readback or endpoint proof.
	requireSwitchover(t, home, request, SwitchoverVerifying, "TargetVerificationPending")
	fake := home.client.(*FakeClient)
	fake.SetSwitchoverEndpointVerification(testSitePeer, false)
	_, err := peer.client.DNSRecords().Update(WithScope(t.Context(), peer.scope), record.ID, DNSRecordInput{
		ZoneID: record.ZoneID, Name: record.Name, Type: record.Type, Proxied: true, Comment: record.Comment,
		Content: peer.scope.TunnelID + ".cfargotunnel.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	requireSwitchover(t, home, request, SwitchoverVerifying, "TargetVerificationPending")
	fake.SetSwitchoverEndpointVerification(testSitePeer, true)
	request.Action = SwitchoverStart
	done := requireSwitchover(t, home, request, SwitchoverSucceeded, "SwitchoverVerified")
	originalSource := home
	home.decide(t, FailoverBlocked, HealthDecisionCooldown, 2)
	returnRequest := SwitchoverInput{Action: SwitchoverStart, SiteID: testSitePeer, TargetSite: testSiteHome,
		RequestID: "return-request", DeadlineMillis: testSwitchoverDeadlineMS}
	requireSwitchover(t, peer, returnRequest, SwitchoverAwaitingTarget, "WaitingForTarget")
	home.decide(t, FailoverAcquire, HealthDecisionServing, 3)
	request.Action = SwitchoverPoll
	if replay := requireSwitchover(t, originalSource, request, done.Phase, done.Reason); replay != done {
		t.Fatalf("Poll after later acquisition = %#v, want %#v", replay, done)
	}
}

func TestFakeSwitchoverCancellationBindsRequestAndPreventsLateStart(t *testing.T) {
	home, peer, _, _ := switchoverTestSites(t)
	request := testSwitchoverInput()
	request.Action = SwitchoverCancel
	requireSwitchover(t, home, request, SwitchoverCancelled, SwitchoverCancelled)
	request.Action = SwitchoverStart
	requireSwitchover(t, home, request, SwitchoverCancelled, SwitchoverCancelled)
	request.DeadlineMillis++
	if state, err := home.client.Failover().Switchover(WithScope(t.Context(), home.scope), request); state != nil || !errors.Is(err, ErrConflict) {
		t.Fatalf("reused ID with changed deadline = %#v, %v, want ErrConflict", state, err)
	}
	peer.decide(t, FailoverWait, HealthDecisionWaiting, 1)
}

func TestFakeSwitchoverDeadlinesAndSinglePendingHandoff(t *testing.T) {
	home, peer, _, setTime := switchoverTestSites(t)
	request := testSwitchoverInput()
	requireSwitchover(t, home, request, SwitchoverAwaitingTarget, "WaitingForTarget")
	second := request
	second.RequestID, second.DeadlineMillis = "request-2", testSwitchoverDeadlineMS+10000
	requireSwitchover(t, home, second, SwitchoverFailed, "SwitchoverInProgress")
	setTime(1030)
	peer.decide(t, FailoverWait, HealthDecisionWaiting, 1)
	request.Action = SwitchoverPoll
	requireSwitchover(t, home, request, SwitchoverTimedOut, "DeadlineExceeded")
	requireSwitchover(t, home, second, SwitchoverFailed, "SwitchoverInProgress")
	second.RequestID = "request-3"
	requireSwitchover(t, home, second, SwitchoverAwaitingTarget, "WaitingForTarget")
	peer.decide(t, FailoverAcquire, HealthDecisionServing, 2)
	setTime(1040)
	second.Action = SwitchoverPoll
	requireSwitchover(t, home, second, SwitchoverUncertain, "VerificationDeadlineExceeded")
	home.decide(t, FailoverBlocked, HealthDecisionCooldown, 2)
}

func TestFakeSwitchoverSourceVerificationFailurePersists(t *testing.T) {
	home, peer, record, _ := switchoverTestSites(t)
	home.checkHealthDelete(t, record, nil)
	request := testSwitchoverInput()
	requireSwitchover(t, home, request, SwitchoverFailed, "SourceVerificationFailed")
	publicationScope := home.scope
	publicationScope.ConfigurationFingerprint = ""
	exerciseProtectedPublication(t, t.Context(), home.client, publicationScope)
	requireSwitchover(t, home, request, SwitchoverFailed, "SourceVerificationFailed")
	peer.decide(t, FailoverWait, HealthDecisionWaiting, 1)
}
