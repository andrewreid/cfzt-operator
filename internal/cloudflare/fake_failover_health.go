package cloudflare

import "time"

const healthElectionWindowMillis = 5000

type fakeFailoverHealth struct {
	protected        bool
	suspended        bool
	draining         bool
	publicationUntil int64 // Unix milliseconds
	cutoverPending   bool
	cutoverGateUntil int64 // Unix milliseconds
	ownerCooldown    int64 // seconds
	cooldowns        map[string]int64
	election         fakeHealthElection
}

type fakeHealthElection struct {
	collectUntil int64 // Unix milliseconds
	candidates   map[string]fakeHealthCandidate
}

type fakeHealthCandidate struct {
	uid         string
	tunnel      string
	fingerprint string
	priority    int32
	validUntil  int64 // Unix milliseconds
}

func (h fakeFailoverHealth) canPublish(nowMillis int64) bool {
	return !h.draining && !h.suspended && (!h.protected || h.publicationUntil > nowMillis) &&
		(!h.cutoverPending || h.cutoverGateUntil == 0 || h.cutoverGateUntil > nowMillis)
}

func (g *fakeFailoverGroup) suspendHealthPublication() {
	if !g.health.suspended {
		g.state.Generation++
	}
	g.health.suspended = true
	g.health.publicationUntil = 0
	g.health.cutoverGateUntil = 0
}

func (g *fakeFailoverGroup) decideHealthAware(scope Scope, in FailoverInput, clock time.Time, seconds int64) *FailoverState {
	now, nowMillis := clock.Unix(), clock.UnixMilli()
	live, owns := g.live(now), g.matches(scope, in.SiteID)
	forceKey := fakeForceToken{site: in.SiteID, token: in.ForceToken}
	_, seen := g.forces[forceKey]
	forced := in.ForceToken != "" && !seen
	if in.HealthExpiresAtMillis <= nowMillis || in.HealthExpiresAtMillis == 0 || in.HealthState == "" {
		in.HealthState = FailoverHealthUnknown
	}
	var state *FailoverState
	if live && owns {
		state = g.decideHealthIncumbent(in, now, nowMillis, seconds)
	} else {
		state = g.decideHealthCandidate(scope, in, now, nowMillis, seconds, live, owns, forced)
	}
	if forced && (live && owns || state.Action == FailoverAcquire) {
		g.forces[forceKey] = struct{}{}
	}
	state.CutoverPending = g.health.cutoverPending && g.matches(scope, in.SiteID)
	return state
}

func (g *fakeFailoverGroup) decideHealthIncumbent(in FailoverInput, now, nowMillis, seconds int64) *FailoverState {
	h := &g.health
	retry := min(g.state.ExpiresAt-now, (seconds+1)/2)
	if h.draining || in.HealthState == FailoverHealthUnhealthy {
		g.suspendHealthPublication()
		h.draining = true
		return g.healthDecision(in, FailoverDrain, HealthDecisionDraining, now, retry)
	}
	var decision string
	switch {
	case in.HealthState != FailoverHealthHealthy:
		decision = HealthDecisionUnknown
	case in.ConfigurationFingerprint == "" || h.cutoverPending && in.ConfigurationFingerprint != g.evidence.proposed:
		decision = HealthDecisionConfigurationBlocked
	case h.cutoverPending && (in.BlockAcquisition || in.Maintenance):
		decision = HealthDecisionIneligible
	}
	action := FailoverHold
	if decision == "" || !h.cutoverPending {
		action, retry = g.renew(now, seconds)
	}
	if decision != "" {
		g.suspendHealthPublication()
		return g.healthDecision(in, action, decision, now, retry)
	}

	superseded := g.evidence.propose(in)
	if superseded || !h.protected || !h.canPublish(nowMillis) {
		g.state.Generation++
	}
	h.protected, h.suspended = true, false
	h.publicationUntil, h.ownerCooldown = in.HealthExpiresAtMillis, in.CooldownSeconds
	if h.cutoverPending {
		h.cutoverGateUntil = in.EvidenceExpiresAtMillis
	}
	return g.healthDecision(in, action, HealthDecisionServing, now, retry)
}

func (g *fakeFailoverGroup) decideHealthCandidate(
	scope Scope, in FailoverInput, now, nowMillis, seconds int64, live, owns, forced bool,
) *FailoverState {
	h := &g.health
	retry := (seconds + 1) / 2
	if live {
		retry = min(g.state.ExpiresAt-now, retry)
	}
	if in.HealthState != FailoverHealthHealthy || in.Maintenance || in.BlockAcquisition {
		delete(h.election.candidates, in.SiteID)
		return g.healthDecision(in, FailoverBlocked, HealthDecisionIneligible, now, retry)
	}
	canMigrate := h.protected || g.evidence.confirmed == "" && forced
	if !canMigrate || !g.evidence.canAcquire(in, forced, live, owns) {
		delete(h.election.candidates, in.SiteID)
		return g.healthDecision(in, FailoverBlocked, HealthDecisionConfigurationBlocked, now, retry)
	}
	if forced {
		return g.acquireHealthAware(scope, in, now, seconds)
	}
	if request := g.switchover; request != nil && request.state.Phase == SwitchoverAwaitingTarget &&
		request.input.TargetSite == in.SiteID && request.input.DeadlineMillis > nowMillis && request.sourceServing(g, now, nowMillis) {
		state := g.acquireHealthAware(scope, in, now, seconds)
		request.targetUID = scope.UID
		request.state.TargetTunnelID = scope.TunnelID
		request.state.TargetGeneration = state.Generation
		request.setPhase(SwitchoverVerifying, "WaitingForConfirmation")
		return state
	}
	if h.cooldowns[in.SiteID] > now {
		delete(h.election.candidates, in.SiteID)
		return g.healthDecision(in, FailoverBlocked, HealthDecisionCooldown, now, min(5, h.cooldowns[in.SiteID]-now))
	}
	if live {
		return g.healthDecision(in, FailoverWait, HealthDecisionWaiting, now, retry)
	}
	if won, electionRetry := h.election.register(scope, in, nowMillis); !won {
		return g.healthDecision(in, FailoverBlocked, HealthDecisionElecting, now, electionRetry)
	}
	return g.acquireHealthAware(scope, in, now, seconds)
}

func (g *fakeFailoverGroup) acquireHealthAware(scope Scope, in FailoverInput, now, seconds int64) *FailoverState {
	h := &g.health
	for site, expires := range h.cooldowns {
		if expires <= now || site == in.SiteID {
			delete(h.cooldowns, site)
		}
	}
	if g.state.Owner != "" && g.state.Owner != in.SiteID && h.ownerCooldown > 0 {
		if h.cooldowns == nil {
			h.cooldowns = make(map[string]int64)
		}
		h.cooldowns[g.state.Owner] = now + h.ownerCooldown
	}
	g.acquire(scope, in, now, seconds)
	h.protected, h.suspended, h.draining = true, false, false
	h.publicationUntil, h.ownerCooldown = in.HealthExpiresAtMillis, in.CooldownSeconds
	h.cutoverPending, h.cutoverGateUntil = true, in.EvidenceExpiresAtMillis
	h.election = fakeHealthElection{}
	return g.healthDecision(in, FailoverAcquire, HealthDecisionServing, now, (seconds+1)/2)
}

func (g *fakeFailoverGroup) healthDecision(in FailoverInput, action, health string, now, retry int64) *FailoverState {
	state := g.decisionResult(in, action, retry)
	state.HealthDecision = health
	if cooldown := g.health.cooldowns[in.SiteID]; cooldown > now {
		state.CooldownUntil = cooldown
	}
	return state
}

func (e *fakeHealthElection) register(scope Scope, in FailoverInput, nowMillis int64) (won bool, retry int64) {
	hasCurrentRound := e.candidates != nil && nowMillis < e.collectUntil+healthElectionWindowMillis
	if hasCurrentRound {
		e.prune(nowMillis)
		if nowMillis >= e.collectUntil {
			return e.selectWinner(scope, in, nowMillis)
		}
	} else {
		e.start(nowMillis)
	}
	e.record(scope, in)
	return false, electionRetry(e.collectUntil, nowMillis)
}

func (e *fakeHealthElection) start(nowMillis int64) {
	e.collectUntil = nowMillis + healthElectionWindowMillis
	e.candidates = make(map[string]fakeHealthCandidate)
}

func (e *fakeHealthElection) prune(nowMillis int64) {
	for site, candidate := range e.candidates {
		if candidate.validUntil <= nowMillis {
			delete(e.candidates, site)
		}
	}
}

func (e *fakeHealthElection) record(scope Scope, in FailoverInput) {
	validUntil := min(in.HealthExpiresAtMillis, e.collectUntil+healthElectionWindowMillis)
	if in.EvidenceExpiresAtMillis != 0 {
		validUntil = min(validUntil, in.EvidenceExpiresAtMillis)
	}
	e.candidates[in.SiteID] = fakeHealthCandidate{
		uid: scope.UID, tunnel: scope.TunnelID, fingerprint: in.ConfigurationFingerprint, priority: in.Priority, validUntil: validUntil,
	}
}

func (e *fakeHealthElection) selectWinner(scope Scope, in FailoverInput, nowMillis int64) (won bool, retry int64) {
	candidate, registered := e.candidates[in.SiteID]
	if registered && (candidate.uid != scope.UID || candidate.tunnel != scope.TunnelID || candidate.fingerprint != in.ConfigurationFingerprint) {
		delete(e.candidates, in.SiteID)
	}
	winner := e.winner()
	if winner != "" {
		return winner == in.SiteID, electionRetry(e.candidates[winner].validUntil, nowMillis)
	}
	e.start(nowMillis)
	e.record(scope, in)
	return false, electionRetry(e.collectUntil, nowMillis)
}

func (e fakeHealthElection) winner() string {
	var winner string
	for site, candidate := range e.candidates {
		if winner == "" || candidate.priority > e.candidates[winner].priority ||
			candidate.priority == e.candidates[winner].priority && site < winner {
			winner = site
		}
	}
	return winner
}

func electionRetry(untilMillis, nowMillis int64) int64 {
	return max(1, (untilMillis-nowMillis+999)/1000)
}
