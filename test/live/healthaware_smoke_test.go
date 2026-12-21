//go:build live

package live

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	cfapi "github.com/cloudflare/cloudflare-go/v4"
	cfdns "github.com/cloudflare/cloudflare-go/v4/dns"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/wait"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/ownership"
)

const healthSmokeCNAME = "CNAME"

type healthSmokeSite struct {
	endpoint cloudflare.Client
	scope    cloudflare.Scope
	id       string
	priority int32
}

type healthFailoverSmoke struct {
	t           *testing.T
	ctx         context.Context
	home, peer  healthSmokeSite
	fingerprint string
	zoneID      string
	dnsEnabled  bool
	dnsID       string
}

// TestHealthAwareFailover exercises the real coordinator with two disposable
// tunnels. CF_SMOKE_HEALTH_DNS enables a proxied test CNAME and its readback.
func TestHealthAwareFailover(t *testing.T) {
	if os.Getenv("CF_SMOKE_HEALTH_AWARE") != "1" {
		t.Skip("set CF_SMOKE_HEALTH_AWARE=1 with a disposable coordinator and group")
	}
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleTimeout)
	defer cancel()
	smoke := newHealthFailoverSmoke(t, ctx, "health", os.Getenv("CF_SMOKE_HEALTH_DNS") == "1")
	homeLease := smoke.bootstrap()
	smoke.drain(homeLease)
	peerLease := smoke.electPeer(homeLease)
	if smoke.dnsEnabled {
		smoke.publishDNS(smoke.peer)
		smoke.checkDNS(smoke.peer)
	} else {
		assertEvidenceHostnameUnpublished(t, ctx, smoke.peer.endpoint, smoke.peer.scope, smoke.zoneID)
	}
	smoke.confirm(smoke.peer)
	smoke.checkRecoveredHome(peerLease)
	smoke.releasePeer()
}

func newHealthFailoverSmoke(t *testing.T, ctx context.Context, purpose string, dnsEnabled bool) *healthFailoverSmoke {
	t.Helper()
	cfg := loadSmokeConfig(t)
	group := requiredEnv(t, "CF_EVIDENCE_GROUP")
	hostname := canonicalEvidenceHostname(requiredEnv(t, "CF_EVIDENCE_HOSTNAME"))
	if group == cfg.failoverGroup || hostname == canonicalEvidenceHostname(cfg.failoverHostname) ||
		!strings.HasSuffix(hostname, "."+canonicalEvidenceHostname(cfg.testZone)) {
		t.Fatal("health-aware smoke requires a distinct group and hostname under the test zone")
	}
	peerID := requiredEnv(t, "CF_COORDINATOR_PEER_SITE_ID")
	peerToken := requiredEnv(t, "CF_COORDINATOR_PEER_TOKEN")
	maskSecret(peerToken)
	if peerID == cfg.siteID {
		t.Fatal("health-aware smoke requires two distinct coordinator sites")
	}
	home := newCoordinatorClient(t, cfg, cfg.siteID, cfg.coordinatorToken)
	peer := newCoordinatorClient(t, cfg, peerID, peerToken)
	smoke := &healthFailoverSmoke{
		t: t, ctx: ctx, fingerprint: "v1:" + strings.Repeat("c", 64),
		dnsEnabled: dnsEnabled,
		home: healthSmokeSite{
			endpoint: home, id: cfg.siteID, priority: 100,
			scope: newEvidenceSmokeTunnel(t, ctx, home, cfg.tunnelName+"-"+purpose+"-home", hostname, group),
		},
		peer: healthSmokeSite{
			endpoint: peer, id: peerID, priority: 10,
			scope: newEvidenceSmokeTunnel(t, ctx, peer, cfg.tunnelName+"-"+purpose+"-peer", hostname, group),
		},
	}
	t.Cleanup(smoke.cleanup)
	homeCtx := cloudflare.WithScope(ctx, smoke.home.scope)
	before, err := home.Failover().Inspect(homeCtx, cloudflare.FailoverInput{})
	must(t, err, "inspect disposable health-aware group")
	if before.Generation != 0 || before.Owner != "" {
		t.Fatal("health-aware smoke group already has an ownership history")
	}
	zone, err := home.Zones().Resolve(homeCtx, hostname)
	must(t, err, "resolve health-aware test hostname")
	smoke.zoneID = zone.ID
	assertEvidenceHostnameUnpublished(t, ctx, home, smoke.home.scope, zone.ID)
	if smoke.dnsEnabled {
		assertEqual(t, "resolved DNS test zone", canonicalEvidenceHostname(cfg.testZone), zone.Name)
		requireEmptyHealthSmokeDNS(t, ctx, cfg, zone.ID, hostname)
	}
	return smoke
}

func requireEmptyHealthSmokeDNS(t *testing.T, ctx context.Context, cfg smokeConfig, zoneID, hostname string) {
	t.Helper()
	// The coordinator's DNS list only returns CNAMEs. Screen all record types
	// with the test account's read credential before attempting publication.
	dnsAPI := cfapi.NewClient(option.WithAPIToken(cfg.apiToken)).DNS.Records
	pager := dnsAPI.ListAutoPaging(ctx, cfdns.RecordListParams{
		ZoneID: cfapi.F(zoneID),
		Name:   cfapi.F(cfdns.RecordListParamsName{Exact: cfapi.F(hostname)}),
	})
	if pager.Next() {
		t.Fatal("disposable health-aware hostname already has a DNS record")
	}
	must(t, pager.Err(), "check the disposable hostname for all DNS record types")
}

func (s *healthFailoverSmoke) input(site healthSmokeSite, health string) cloudflare.FailoverInput {
	return cloudflare.FailoverInput{
		Policy: string(cfztv1alpha1.PromotionHealthAware), LeaseSeconds: 30, Evidence: true, RequireMatch: true,
		ConfigurationFingerprint: s.fingerprint, Priority: site.priority, CooldownSeconds: 120,
		HealthState: health, HealthExpiresAtMillis: time.Now().Add(time.Minute).UnixMilli(),
	}
}

func (s *healthFailoverSmoke) decide(site healthSmokeSite, input cloudflare.FailoverInput) *cloudflare.FailoverState {
	s.t.Helper()
	state, err := site.endpoint.Failover().Decide(cloudflare.WithScope(s.ctx, site.scope), input)
	must(s.t, err, "decide health-aware failover")
	return state
}

func (s *healthFailoverSmoke) bootstrap() *cloudflare.FailoverState {
	s.t.Helper()
	in := s.input(s.home, cloudflare.FailoverHealthHealthy)
	state := s.decide(s.home, in)
	assertEqual(s.t, "strict bootstrap action", cloudflare.FailoverBlocked, state.Action)
	assertEqual(s.t, "strict bootstrap comparison", cloudflare.ConfigurationBootstrapRequired, state.ConfigurationResult)
	in.ForceToken = uuid.NewString()
	state = s.decide(s.home, in)
	assertEqual(s.t, "healthy bootstrap action", cloudflare.FailoverAcquire, state.Action)
	assertEqual(s.t, "bootstrap owner", s.home.id, state.Owner)
	assertEqual(s.t, "bootstrap health decision", cloudflare.HealthDecisionServing, state.HealthDecision)
	s.home.scope.Generation = state.Generation
	s.home.scope.ConfigurationFingerprint = s.fingerprint
	if s.dnsEnabled {
		s.publishDNS(s.home)
		s.checkDNS(s.home)
	}
	s.confirm(s.home)
	return state
}

func (s *healthFailoverSmoke) confirm(site healthSmokeSite) {
	s.t.Helper()
	ctx := cloudflare.WithScope(s.ctx, site.scope)
	confirmed, err := site.endpoint.Failover().Confirm(ctx, s.input(site, cloudflare.FailoverHealthHealthy))
	must(s.t, err, "confirm the health-aware cutover")
	assertEqual(s.t, "confirmed baseline", cloudflare.ConfigurationMatch, confirmed.ConfigurationResult)
	assertEqual(s.t, "confirmed cutover pending", false, confirmed.CutoverPending)
}

func (s *healthFailoverSmoke) drain(owner *cloudflare.FailoverState) {
	s.t.Helper()
	in := s.input(s.peer, cloudflare.FailoverHealthUnhealthy)
	in.ForceToken = uuid.NewString()
	blocked := s.decide(s.peer, in)
	assertEqual(s.t, "unhealthy forced action", cloudflare.FailoverBlocked, blocked.Action)
	assertEqual(s.t, "unhealthy forced decision", cloudflare.HealthDecisionIneligible, blocked.HealthDecision)
	assertEqual(s.t, "owner after unhealthy force", s.home.id, blocked.Owner)

	draining := s.decide(s.home, s.input(s.home, cloudflare.FailoverHealthUnhealthy))
	assertEqual(s.t, "unhealthy incumbent action", cloudflare.FailoverDrain, draining.Action)
	assertEqual(s.t, "draining incumbent", s.home.id, draining.Owner)
	assertEqual(s.t, "draining lease expiry", owner.ExpiresAt, draining.ExpiresAt)
	in = s.input(s.home, cloudflare.FailoverHealthHealthy)
	draining = s.decide(s.home, in)
	assertEqual(s.t, "recovered incumbent action", cloudflare.FailoverDrain, draining.Action)
	assertEqual(s.t, "recovered lease expiry", owner.ExpiresAt, draining.ExpiresAt)
	scope := s.home.scope
	scope.Generation = draining.Generation
	drainCtx := cloudflare.WithScope(s.ctx, scope)
	if _, err := s.home.endpoint.Failover().Confirm(drainCtx, in); !errors.Is(err, cloudflare.ErrConflict) {
		s.t.Fatalf("expected draining incumbent confirmation to conflict, got %v", err)
	}
	if s.dnsEnabled {
		_, err := s.home.endpoint.DNSRecords().Update(drainCtx, s.dnsID, s.dnsInput(s.home))
		if !errors.Is(err, cloudflare.ErrConflict) {
			s.t.Fatalf("expected draining incumbent CNAME update to conflict, got %v", err)
		}
		s.checkDNS(s.home)
	}
}

func (s *healthFailoverSmoke) electPeer(previous *cloudflare.FailoverState) *cloudflare.FailoverState {
	s.t.Helper()
	var elected *cloudflare.FailoverState
	var sawElection bool
	err := wait.PollUntilContextTimeout(s.ctx, time.Second, time.Minute, true, func(context.Context) (bool, error) {
		state := s.decide(s.peer, s.input(s.peer, cloudflare.FailoverHealthHealthy))
		switch state.HealthDecision {
		case cloudflare.HealthDecisionWaiting:
			assertEqual(s.t, "owner before lease expiry", s.home.id, state.Owner)
		case cloudflare.HealthDecisionElecting:
			sawElection = true
		case cloudflare.HealthDecisionServing:
			elected = state
			return true, nil
		default:
			s.t.Fatalf("unexpected peer decision during election: %+v", state)
		}
		return false, nil
	})
	must(s.t, err, "wait for the peer lease after expiry and election")
	assertEqual(s.t, "peer observed the election", true, sawElection)
	assertEqual(s.t, "peer acquisition action", cloudflare.FailoverAcquire, elected.Action)
	assertEqual(s.t, "elected owner", s.peer.id, elected.Owner)
	assertEqual(s.t, "elected configuration", cloudflare.ConfigurationMatch, elected.ConfigurationResult)
	assertEqual(s.t, "elected cutover pending", true, elected.CutoverPending)
	if delay := elected.RenewedAt - previous.ExpiresAt; delay < 5 {
		s.t.Fatalf("peer acquired %d seconds after expiry, expected at least five seconds for election", delay)
	}
	s.t.Logf("peer acquired %d seconds after home lease expiry", elected.RenewedAt-previous.ExpiresAt)
	s.peer.scope.Generation = elected.Generation
	s.peer.scope.ConfigurationFingerprint = s.fingerprint
	return elected
}

func (s *healthFailoverSmoke) checkRecoveredHome(peerLease *cloudflare.FailoverState) {
	s.t.Helper()
	state := s.decide(s.home, s.input(s.home, cloudflare.FailoverHealthHealthy))
	assertEqual(s.t, "higher-priority recovered home action", cloudflare.FailoverBlocked, state.Action)
	assertEqual(s.t, "higher-priority recovered home decision", cloudflare.HealthDecisionCooldown, state.HealthDecision)
	assertEqual(s.t, "owner after home recovery", s.peer.id, state.Owner)
	assertEqual(s.t, "epoch after home recovery", peerLease.Generation, state.Generation)
	if state.CooldownUntil <= time.Now().Unix() {
		s.t.Fatalf("expected future cooldown for displaced home, got %d", state.CooldownUntil)
	}
}

func (s *healthFailoverSmoke) dnsInput(site healthSmokeSite) cloudflare.DNSRecordInput {
	return cloudflare.DNSRecordInput{
		ZoneID: s.zoneID, Name: site.scope.Hostname, Type: healthSmokeCNAME, Proxied: true,
		Content: site.scope.TunnelID + ".cfargotunnel.com",
		Comment: ownership.FromFailoverGroup(site.scope.Group).Comment(),
	}
}

func (s *healthFailoverSmoke) publishDNS(site healthSmokeSite) {
	s.t.Helper()
	ctx := cloudflare.WithScope(s.ctx, site.scope)
	if s.dnsID == "" {
		record, err := site.endpoint.DNSRecords().Create(ctx, s.dnsInput(site))
		must(s.t, err, "publish disposable health-aware CNAME")
		s.dnsID = record.ID
		return
	}
	record, err := site.endpoint.DNSRecords().Update(ctx, s.dnsID, s.dnsInput(site))
	must(s.t, err, "update the disposable CNAME to the elected peer")
	assertEqual(s.t, "CNAME ID after takeover", s.dnsID, record.ID)
}

func (s *healthFailoverSmoke) checkDNS(site healthSmokeSite) {
	s.t.Helper()
	records, err := site.endpoint.DNSRecords().List(
		cloudflare.WithScope(s.ctx, site.scope), s.zoneID, site.scope.Hostname, healthSmokeCNAME,
	)
	must(s.t, err, "read back the disposable health-aware CNAME")
	assertEqual(s.t, "CNAME count", 1, len(records))
	input := s.dnsInput(site)
	assertEqual(s.t, "CNAME ID", s.dnsID, records[0].ID)
	assertEqual(s.t, "CNAME target", input.Content, records[0].Content)
	assertEqual(s.t, "CNAME proxy", true, records[0].Proxied)
	assertEqual(s.t, "CNAME ownership marker", input.Comment, records[0].Comment)
}

func (s *healthFailoverSmoke) releasePeer() {
	s.t.Helper()
	released, err := s.release(s.ctx, s.peer)
	must(s.t, err, "release the elected health-aware lease")
	assertEqual(s.t, "peer release action", cloudflare.FailoverReleased, released.Action)
	assertEvidenceHostnameUnpublished(s.t, s.ctx, s.peer.endpoint, s.peer.scope, s.zoneID)
}

func (s *healthFailoverSmoke) release(
	ctx context.Context, site healthSmokeSite,
) (*cloudflare.FailoverState, error) {
	if s.dnsEnabled {
		if err := s.deleteSmokeDNS(ctx, site); err != nil {
			return nil, err
		}
	}
	return site.endpoint.Failover().Release(
		cloudflare.WithScope(ctx, site.scope), cloudflare.FailoverInput{CheckDNS: true, CheckAccess: true},
	)
}

func (s *healthFailoverSmoke) deleteSmokeDNS(ctx context.Context, site healthSmokeSite) error {
	site.scope.Cleanup = true
	ctx = cloudflare.WithScope(ctx, site.scope)
	records, err := site.endpoint.DNSRecords().List(ctx, s.zoneID, site.scope.Hostname, healthSmokeCNAME)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.Comment != s.dnsInput(site).Comment || (s.dnsID != "" && record.ID != s.dnsID) {
			continue
		}
		err := site.endpoint.DNSRecords().Delete(ctx, s.zoneID, record.ID)
		if err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (s *healthFailoverSmoke) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), failoverCleanupTimeout)
	defer cancel()
	for _, site := range []healthSmokeSite{s.home, s.peer} {
		state, err := site.endpoint.Failover().Inspect(cloudflare.WithScope(ctx, site.scope), cloudflare.FailoverInput{})
		if err != nil {
			s.t.Errorf("inspect health-aware group during cleanup: %v", err)
			continue
		}
		if state.Action == cloudflare.FailoverHold && state.TunnelID == site.scope.TunnelID {
			site.scope.Generation = state.Generation
			if _, err := s.release(ctx, site); err != nil {
				s.t.Errorf("release health-aware group during cleanup: %v", err)
			}
		}
	}
}
