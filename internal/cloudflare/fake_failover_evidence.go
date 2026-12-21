package cloudflare

import (
	"context"
	"regexp"
)

var configurationFingerprintPattern = regexp.MustCompile(`^v1:[0-9a-f]{64}$`)

func validConfigurationFingerprint(fingerprint string) bool {
	return fingerprint == "" || configurationFingerprintPattern.MatchString(fingerprint)
}

type fakeConfigurationEvidence struct {
	confirmed string
	proposed  string
	required  bool
	pending   bool
}

func (e fakeConfigurationEvidence) result(in FailoverInput) string {
	switch {
	case in.ConfigurationFingerprint == "":
		return ConfigurationUnknown
	case e.required && !in.RequireMatch:
		return ConfigurationMismatch
	case e.pending:
		return ConfigurationPending
	case e.confirmed == "" && in.RequireMatch:
		return ConfigurationBootstrapRequired
	case e.confirmed == "":
		return ConfigurationUnknown
	case e.confirmed == in.ConfigurationFingerprint:
		return ConfigurationMatch
	default:
		return ConfigurationMismatch
	}
}

func (e fakeConfigurationEvidence) canAcquire(in FailoverInput, forced, live, owns bool) bool {
	if !in.Evidence {
		return !e.required
	}
	if in.BlockAcquisition || in.ConfigurationFingerprint == "" || e.required && !in.RequireMatch {
		return false
	}
	if !in.RequireMatch {
		return true
	}
	switch e.result(in) {
	case ConfigurationMatch:
		return true
	case ConfigurationPending:
		return !live && owns && e.proposed == in.ConfigurationFingerprint
	case ConfigurationBootstrapRequired:
		return !live && forced
	default:
		return false
	}
}

// propose reports whether accepting a different digest supersedes an existing
// proposal and requires a new epoch to fence in-flight confirmations.
func (e *fakeConfigurationEvidence) propose(in FailoverInput) bool {
	if !in.Evidence || in.ConfigurationFingerprint == "" || e.required && !in.RequireMatch {
		return false
	}
	supersedes := e.proposed != "" && e.proposed != in.ConfigurationFingerprint
	e.required = e.required || in.RequireMatch
	e.proposed = in.ConfigurationFingerprint
	e.pending = e.pending || e.proposed != e.confirmed
	return supersedes
}

func (e *fakeConfigurationEvidence) proposeOnAcquire(in FailoverInput) {
	if !in.Evidence {
		*e = fakeConfigurationEvidence{}
		return
	}
	e.propose(in)
}

func (e fakeConfigurationEvidence) matchesPublication(fingerprint string) bool {
	digest := e.proposed
	if digest == "" {
		digest = e.confirmed
	}
	return digest != "" && digest == fingerprint
}

func (g *fakeFailoverGroup) decisionResult(in FailoverInput, action string, retry int64) *FailoverState {
	state := g.result(action, retry)
	if in.Evidence {
		state.ConfigurationResult = g.evidence.result(in)
		state.MatchRequired = g.evidence.required
	}
	return state
}

func (f fakeFailover) Confirm(ctx context.Context, in FailoverInput) (*FailoverState, error) {
	f.fc.mu.Lock()
	defer f.fc.mu.Unlock()
	scope := scopeFromContext(ctx)
	fingerprint := in.ConfigurationFingerprint
	if scope.TunnelID == "" || fingerprint == "" || !validConfigurationFingerprint(fingerprint) {
		return nil, ErrInvalid
	}
	group, err := f.fc.failoverGroupLocked(scope, in.SiteID)
	if err != nil {
		return nil, err
	}
	if site := f.fc.failoverTunnelSites[scope.TunnelID]; site != "" && site != in.SiteID {
		return nil, ErrForbidden
	}
	now := f.fc.failoverNow()
	if !group.matches(scope, in.SiteID) || !group.live(now.Unix()) || scope.Generation == 0 ||
		group.state.Generation != scope.Generation || group.evidence.proposed != fingerprint || !group.health.canPublish(now.UnixMilli()) {
		return nil, ErrConflict
	}
	group.evidence.confirmed = fingerprint
	group.evidence.pending = false
	group.health.cutoverPending = false
	group.health.cutoverGateUntil = 0
	state := group.result(FailoverHold, 0)
	state.ConfigurationResult = ConfigurationMatch
	state.MatchRequired = group.evidence.required
	return state, nil
}
