package cloudflare

import (
	"testing"
	"time"
)

func TestFakeIneligiblePendingCutoverExpires(t *testing.T) {
	now := time.Unix(1000, 0)
	home, peer := healthTestClients(t, false, func() time.Time { return now })
	third := peer
	third.scope.UID, third.scope.TunnelID, third.input.SiteID = "third-uid", "third-tunnel", "third"
	home.input.ForceToken = testHealthForceToken
	home.decide(t, FailoverAcquire, HealthDecisionServing, 1)
	home.confirm(t, nil)

	now = time.Unix(1030, 0)
	peer.input.Priority = 10
	peer.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	third.decide(t, FailoverBlocked, HealthDecisionElecting, 1)
	now = time.Unix(1035, 0)
	pending := peer.decide(t, FailoverAcquire, HealthDecisionServing, 2)
	if !pending.CutoverPending {
		t.Fatalf("lease = %#v, want a pending cutover", pending)
	}
	third.decide(t, FailoverWait, HealthDecisionWaiting, 2)

	now = time.Unix(1050, 0)
	peer.input.Maintenance = true
	held := peer.decide(t, FailoverHold, HealthDecisionIneligible, 3)
	if held.ExpiresAt != pending.ExpiresAt || held.RenewedAt != pending.RenewedAt || held.RetryAfterSeconds != 15 || !held.CutoverPending {
		t.Fatalf("ineligible cutover = %#v, want the original lease %#v with a 15 second retry", held, pending)
	}
	peer.confirm(t, ErrConflict)

	now = time.Unix(1064, 0)
	held = peer.decide(t, FailoverHold, HealthDecisionIneligible, 3)
	waiting := third.decide(t, FailoverWait, HealthDecisionWaiting, 3)
	if held.ExpiresAt != pending.ExpiresAt || held.RetryAfterSeconds != 1 || waiting.RetryAfterSeconds != 1 {
		t.Fatalf("pending owner and contender = %#v, %#v, want a retry at the original expiry %d", held, waiting, pending.ExpiresAt)
	}
	now = time.Unix(1065, 0)
	peer.decide(t, FailoverBlocked, HealthDecisionIneligible, 3)
	third.decide(t, FailoverBlocked, HealthDecisionElecting, 3)
	now = time.Unix(1070, 0)
	third.decide(t, FailoverAcquire, HealthDecisionServing, 4)
	peer.confirm(t, ErrConflict)
	third.confirm(t, nil)
}
