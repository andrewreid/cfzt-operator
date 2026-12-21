//go:build live

package live

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

// TestSwitchover uses a fresh, disposable group authorized for two sites and
// a source authorized for switchover. Its tunnels have no connected origins.
func TestSwitchover(t *testing.T) {
	if os.Getenv("CF_SMOKE_SWITCHOVER") != "1" {
		t.Skip("set CF_SMOKE_SWITCHOVER=1 with a disposable coordinator, group and hostname")
	}
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleTimeout)
	defer cancel()
	smoke := newHealthFailoverSmoke(t, ctx, "switchover", true)
	home := smoke.bootstrap()
	peerInput := smoke.input(smoke.peer, cloudflare.FailoverHealthHealthy)
	peer := smoke.decide(smoke.peer, peerInput)
	assertEqual(t, "eligible peer waiting before Start", cloudflare.HealthDecisionWaiting, peer.HealthDecision)
	assertEqual(t, "matching peer settings", cloudflare.ConfigurationMatch, peer.ConfigurationResult)

	scoped := cloudflare.WithScope(ctx, smoke.home.scope)
	switchover := smoke.home.endpoint.Failover()
	input := cloudflare.SwitchoverInput{
		Action: cloudflare.SwitchoverStart, RequestID: uuid.NewString(), TargetSite: smoke.peer.id,
		DeadlineMillis: time.Now().Add(2 * time.Minute).UnixMilli(),
	}
	failed, err := switchover.Switchover(scoped, input)
	must(t, err, "start switchover with the configured CNAME and disconnected source tunnel")
	assertEqual(t, "preflight phase", cloudflare.SwitchoverFailed, failed.Phase)
	assertEqual(t, "preflight reason", "SourceVerificationFailed", failed.Reason)
	assertEqual(t, "preflight allocated no target generation", int64(0), failed.TargetGeneration)
	assertEqual(t, "preflight allocated no target tunnel", "", failed.TargetTunnelID)

	for _, action := range []string{cloudflare.SwitchoverStart, cloudflare.SwitchoverPoll} {
		input.Action = action
		replayed, err := switchover.Switchover(scoped, input)
		must(t, err, "read the durable preflight failure with "+action)
		assertEqual(t, "replayed preflight result", *failed, *replayed)
	}
	peer = smoke.decide(smoke.peer, smoke.input(smoke.peer, cloudflare.FailoverHealthHealthy))
	assertEqual(t, "eligible peer waiting after failure", cloudflare.HealthDecisionWaiting, peer.HealthDecision)
	assertEqual(t, "owner after preflight failure", smoke.home.id, peer.Owner)
	assertEqual(t, "generation after preflight failure", home.Generation, peer.Generation)
	assertEqual(t, "cutover pending after preflight failure", false, peer.CutoverPending)
	smoke.checkDNS(smoke.home)
}
