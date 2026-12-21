package cloudflare

import (
	"testing"
	"time"
)

func TestFakeFailoverEvidenceExpiryBounds(t *testing.T) {
	const (
		healthLead = 2*time.Hour + time.Minute
		gateLead   = 24*time.Hour + 30*time.Second
	)
	t.Run("V2 gate expiry", func(t *testing.T) {
		now := time.Unix(1000, 0)
		home, _ := healthTestClients(t, false, func() time.Time { return now })
		home.input.Policy, home.input.ForceToken = failoverPolicyAutomatic, testHealthForceToken
		home.input.EvidenceExpiresAtMillis = now.Add(gateLead).UnixMilli() + 1
		home.decide(t, FailoverBlocked, "", 0)
		home.input.EvidenceExpiresAtMillis--
		home.decide(t, FailoverAcquire, "", 1)
		home.confirm(t, nil)

		now = now.Add(15 * time.Second)
		home.input.EvidenceExpiresAtMillis = now.Add(gateLead).UnixMilli() + 1
		home.decide(t, FailoverRenew, "", 1)
	})

	t.Run("V3 health and gate expiry", func(t *testing.T) {
		now := time.Unix(1000, 0)
		home, _ := healthTestClients(t, false, func() time.Time { return now })
		home.input.ForceToken = testHealthForceToken
		home.input.HealthExpiresAtMillis = now.Add(healthLead).UnixMilli() + 1
		home.input.EvidenceExpiresAtMillis = now.Add(gateLead).UnixMilli()
		home.decide(t, FailoverBlocked, HealthDecisionIneligible, 0)
		home.input.HealthExpiresAtMillis--
		home.input.EvidenceExpiresAtMillis++
		home.decide(t, FailoverBlocked, HealthDecisionIneligible, 0)
		home.input.EvidenceExpiresAtMillis--
		home.decide(t, FailoverAcquire, HealthDecisionServing, 1)

		home.input.EvidenceExpiresAtMillis++
		home.decide(t, FailoverHold, HealthDecisionIneligible, 2)
		home.confirm(t, ErrConflict)
		home.input.EvidenceExpiresAtMillis--
		home.decide(t, FailoverHold, HealthDecisionServing, 3)
		home.confirm(t, nil)

		now = now.Add(15 * time.Second)
		home.input.HealthState = FailoverHealthUnhealthy
		home.input.HealthExpiresAtMillis = maxWireInteger
		home.decide(t, FailoverRenew, HealthDecisionUnknown, 4)
		home.confirm(t, ErrConflict)
	})
}
