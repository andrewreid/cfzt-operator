//go:build live

package live

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/google/uuid"
)

// TestFailoverEvidence requires a fresh group and hostname authorized for two
// sites in a disposable coordinator. It creates tunnels but does not publish.
func TestFailoverEvidence(t *testing.T) {
	if os.Getenv("CF_SMOKE_EVIDENCE") != "1" {
		t.Skip("set CF_SMOKE_EVIDENCE=1 with a disposable coordinator and group")
	}
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleTimeout)
	defer cancel()
	cfg := loadSmokeConfig(t)
	group := requiredEnv(t, "CF_EVIDENCE_GROUP")
	hostname := canonicalEvidenceHostname(requiredEnv(t, "CF_EVIDENCE_HOSTNAME"))
	if group == cfg.failoverGroup || hostname == canonicalEvidenceHostname(cfg.failoverHostname) ||
		!strings.HasSuffix(hostname, "."+canonicalEvidenceHostname(cfg.testZone)) {
		t.Fatal("evidence smoke requires a distinct group and hostname under the test zone")
	}
	peerID := requiredEnv(t, "CF_COORDINATOR_PEER_SITE_ID")
	peerToken := requiredEnv(t, "CF_COORDINATOR_PEER_TOKEN")
	maskSecret(peerToken)
	if peerID == cfg.siteID {
		t.Fatal("evidence smoke requires two distinct coordinator sites")
	}
	home := newCoordinatorClient(t, cfg, cfg.siteID, cfg.coordinatorToken)
	peer := newCoordinatorClient(t, cfg, peerID, peerToken)
	homeScope := newEvidenceSmokeTunnel(t, ctx, home, cfg.tunnelName+"-evidence-home", hostname, group)
	peerScope := newEvidenceSmokeTunnel(t, ctx, peer, cfg.tunnelName+"-evidence-peer", hostname, group)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), failoverCleanupTimeout)
		defer cancel()
		releaseEvidenceSmokeOwner(t, cleanupCtx, home, homeScope)
		releaseEvidenceSmokeOwner(t, cleanupCtx, peer, peerScope)
	})

	before, err := home.Failover().Inspect(cloudflare.WithScope(ctx, homeScope), cloudflare.FailoverInput{})
	must(t, err, "inspect disposable evidence group")
	if before.Generation != 0 || before.Owner != "" {
		t.Fatal("evidence smoke group already has an ownership history")
	}
	zone, err := home.Zones().Resolve(cloudflare.WithScope(ctx, homeScope), hostname)
	must(t, err, "resolve evidence hostname")
	assertEvidenceHostnameUnpublished(t, ctx, home, homeScope, zone.ID)

	fingerprint := "v1:" + strings.Repeat("a", 64)
	homeInput := cloudflare.FailoverInput{
		Evidence: true, ConfigurationFingerprint: fingerprint, RequireMatch: true,
		Policy: "Automatic", LeaseSeconds: 120,
	}
	decide := func(endpoint cloudflare.Client, scope cloudflare.Scope, in cloudflare.FailoverInput,
		action, result string, generation int64, required bool,
	) *cloudflare.FailoverState {
		t.Helper()
		state, err := endpoint.Failover().Decide(cloudflare.WithScope(ctx, scope), in)
		must(t, err, "decide evidence failover")
		assertEqual(t, "decision action", action, state.Action)
		assertEqual(t, "configuration result", result, state.ConfigurationResult)
		assertEqual(t, "decision epoch", generation, state.Generation)
		assertEqual(t, "sticky match requirement", required, state.MatchRequired)
		return state
	}
	decide(home, homeScope, homeInput, cloudflare.FailoverBlocked, cloudflare.ConfigurationBootstrapRequired, 0, false)
	homeInput.ForceToken = uuid.NewString()
	owner := decide(home, homeScope, homeInput, cloudflare.FailoverAcquire, cloudflare.ConfigurationPending, 1, true)
	assertEqual(t, "bootstrap owner", cfg.siteID, owner.Owner)
	homeScope.Generation = owner.Generation
	stalePeerScope := peerScope
	stalePeerScope.Generation = homeScope.Generation
	_, err = peer.Failover().Confirm(cloudflare.WithScope(ctx, stalePeerScope), homeInput)
	if !errors.Is(err, cloudflare.ErrConflict) {
		t.Fatalf("expected standby confirmation to conflict, got %v", err)
	}
	confirmed, err := home.Failover().Confirm(cloudflare.WithScope(ctx, homeScope), homeInput)
	must(t, err, "confirm home proposal")
	assertEqual(t, "confirmation action", cloudflare.FailoverHold, confirmed.Action)
	assertEqual(t, "confirmation result", cloudflare.ConfigurationMatch, confirmed.ConfigurationResult)

	peerInput := homeInput
	peerInput.ForceToken = uuid.NewString()
	peerInput.ConfigurationFingerprint = "v1:" + strings.Repeat("b", 64)
	decide(peer, peerScope, peerInput, cloudflare.FailoverBlocked, cloudflare.ConfigurationMismatch, 1, true)
	peerInput.ConfigurationFingerprint, peerInput.BlockAcquisition = fingerprint, true
	decide(peer, peerScope, peerInput, cloudflare.FailoverBlocked, cloudflare.ConfigurationMatch, 1, true)
	peerInput.BlockAcquisition = false
	peerInput.EvidenceExpiresAtMillis = time.Now().Add(-time.Minute).UnixMilli()
	decide(peer, peerScope, peerInput, cloudflare.FailoverBlocked, cloudflare.ConfigurationMatch, 1, true)
	peerInput.EvidenceExpiresAtMillis = 0
	owner = decide(peer, peerScope, peerInput, cloudflare.FailoverAcquire, cloudflare.ConfigurationMatch, 2, true)
	assertEqual(t, "takeover owner", peerID, owner.Owner)
	peerScope.Generation = owner.Generation
	assertEvidenceHostnameUnpublished(t, ctx, peer, peerScope, zone.ID)

	releaseChecks := cloudflare.FailoverInput{CheckDNS: true, CheckAccess: true}
	released, err := peer.Failover().Release(cloudflare.WithScope(ctx, peerScope), releaseChecks)
	must(t, err, "release evidence group after peer takeover")
	assertEqual(t, "release action", cloudflare.FailoverReleased, released.Action)
}

func newEvidenceSmokeTunnel(
	t *testing.T, ctx context.Context, endpoint cloudflare.Client, name, hostname, group string,
) cloudflare.Scope {
	t.Helper()
	tunnelScope := cloudflare.Scope{Kind: "Tunnel", UID: uuid.NewString()}
	tunnel, err := endpoint.Tunnels().Create(cloudflare.WithScope(ctx, tunnelScope), cloudflare.CreateTunnelInput{
		Name: name, ConfigSrc: "cloudflare",
	})
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), failoverCleanupTimeout)
		defer cancel()
		cleanupCtx = cloudflare.WithScope(cleanupCtx, tunnelScope)
		var cleanupErr error
		if tunnel == nil {
			cleanupErr = cloudflare.CleanupPending(cleanupCtx, endpoint)
		} else {
			cleanupErr = endpoint.Tunnels().Delete(cleanupCtx, tunnel.ID)
		}
		if cleanupErr != nil && !errors.Is(cleanupErr, cloudflare.ErrNotFound) {
			t.Errorf("clean up evidence smoke tunnel %s: %v", name, cleanupErr)
		}
	})
	must(t, err, "create disposable evidence tunnel")
	return cloudflare.Scope{Kind: "Exposure", UID: uuid.NewString(), Hostname: hostname, Group: group, TunnelID: tunnel.ID}
}

func releaseEvidenceSmokeOwner(t *testing.T, ctx context.Context, endpoint cloudflare.Client, scope cloudflare.Scope) {
	t.Helper()
	state, err := endpoint.Failover().Inspect(cloudflare.WithScope(ctx, scope), cloudflare.FailoverInput{})
	if err != nil {
		t.Errorf("inspect evidence group during cleanup: %v", err)
		return
	}
	if state.Action == cloudflare.FailoverHold && state.TunnelID == scope.TunnelID {
		scope.Generation = state.Generation
		if _, err := endpoint.Failover().Release(cloudflare.WithScope(ctx, scope), cloudflare.FailoverInput{}); err != nil {
			t.Errorf("release evidence group during cleanup: %v", err)
		}
	}
}

func assertEvidenceHostnameUnpublished(
	t *testing.T, ctx context.Context, endpoint cloudflare.Client, scope cloudflare.Scope, zoneID string,
) {
	t.Helper()
	ctx = cloudflare.WithScope(ctx, scope)
	cnames, err := endpoint.DNSRecords().List(ctx, zoneID, scope.Hostname, "CNAME")
	must(t, err, "list evidence hostname CNAMEs")
	apps, err := endpoint.AccessApplications().List(ctx, scope.Hostname)
	must(t, err, "list evidence hostname Access applications")
	if len(cnames) != 0 || len(apps) != 0 {
		t.Fatal("disposable evidence hostname has public resources")
	}
}

func canonicalEvidenceHostname(hostname string) string {
	return strings.ToLower(strings.TrimSuffix(hostname, "."))
}
