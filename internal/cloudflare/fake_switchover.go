package cloudflare

import (
	"context"
	"time"

	"github.com/andrewreid/cfzt-operator/internal/ownership"
)

type fakeSwitchoverKey struct {
	site      string
	requestID string
}

type fakeSwitchover struct {
	input     SwitchoverInput
	scope     Scope
	targetUID string
	state     SwitchoverState
}

// SetSwitchoverEndpointVerification overrides site-specific endpoint proof.
// The fake verifies the DNS record and assumes a successful endpoint response
// for sites without an override.
func (f *FakeClient) SetSwitchoverEndpointVerification(siteID string, verified bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.switchoverEndpointProof[siteID] = verified
}

func (f fakeFailover) Switchover(ctx context.Context, in SwitchoverInput) (*SwitchoverState, error) {
	scope := scopeFromContext(ctx)
	if !coordinatorIdentifier.MatchString(in.SiteID) || !in.valid(scope, in.SiteID) {
		return nil, ErrInvalid
	}
	scope.Hostname = canonicalFakeHostname(scope.Hostname)
	action := in.Action
	in.Action = ""
	key := fakeSwitchoverKey{site: in.SiteID, requestID: in.RequestID}
	f.fc.mu.Lock()
	defer f.fc.mu.Unlock()
	clock := f.fc.failoverNow()
	now, nowMillis := clock.Unix(), clock.UnixMilli()
	group := f.fc.failoverGroups[scope.Group]
	request := f.fc.switchovers[key]
	if request == nil {
		if action == SwitchoverPoll {
			return nil, ErrNotFound
		}
		if in.DeadlineMillis-nowMillis > time.Hour.Milliseconds() {
			return nil, ErrInvalid
		}
		request = &fakeSwitchover{input: in, scope: scope}
		if action == SwitchoverCancel {
			request.setPhase(SwitchoverCancelled, SwitchoverCancelled)
		} else {
			f.fc.startSwitchoverLocked(request, group, now, nowMillis)
		}
		f.fc.switchovers[key] = request
	} else {
		if request.input != in || request.scope != scope {
			return nil, ErrConflict
		}
		if request.active() && !request.expire(nowMillis) {
			if action == SwitchoverCancel {
				request.cancel()
			} else {
				f.fc.progressSwitchoverLocked(request, group, now, nowMillis)
			}
		}
	}
	state := request.state
	return &state, nil
}

func (f *FakeClient) startSwitchoverLocked(r *fakeSwitchover, group *fakeFailoverGroup, now, nowMillis int64) {
	switch {
	case r.expire(nowMillis):
		return
	case !r.sourceServing(group, now, nowMillis):
		r.setPhase(SwitchoverFailed, "SourceNotServing")
	default:
		if current := group.switchover; current != nil && current.active() && current.input.DeadlineMillis > nowMillis &&
			max(current.scope.Generation, current.state.TargetGeneration) == group.state.Generation {
			r.setPhase(SwitchoverFailed, "SwitchoverInProgress")
			return
		}
		if !f.verifySwitchoverSiteLocked(r.scope, r.input.SiteID, r.scope.TunnelID) {
			r.setPhase(SwitchoverFailed, "SourceVerificationFailed")
			return
		}
		r.setPhase(SwitchoverAwaitingTarget, "WaitingForTarget")
		group.switchover = r
	}
}

func (r *fakeSwitchover) setPhase(phase, reason string) {
	r.state.Phase, r.state.Reason = phase, reason
}

func (r *fakeSwitchover) active() bool {
	return r.state.Phase == SwitchoverAwaitingTarget || r.state.Phase == SwitchoverVerifying
}

func (r *fakeSwitchover) sourceServing(group *fakeFailoverGroup, now, nowMillis int64) bool {
	return group.matches(r.scope, r.input.SiteID) && group.hostname == r.scope.Hostname &&
		group.live(now) && group.state.Generation == r.scope.Generation && group.resources&fakeDNS != 0 &&
		group.confirmedSwitchoverPublication(r.scope.ConfigurationFingerprint, nowMillis)
}

func (g *fakeFailoverGroup) confirmedSwitchoverPublication(fingerprint string, nowMillis int64) bool {
	return g.health.protected && !g.health.cutoverPending && g.health.canPublish(nowMillis) &&
		g.evidence.required && !g.evidence.pending && g.evidence.confirmed == fingerprint && g.evidence.proposed == fingerprint
}

func (r *fakeSwitchover) expire(nowMillis int64) bool {
	if nowMillis < r.input.DeadlineMillis {
		return false
	}
	if r.state.TargetGeneration != 0 {
		r.setPhase(SwitchoverUncertain, "VerificationDeadlineExceeded")
	} else {
		r.setPhase(SwitchoverTimedOut, "DeadlineExceeded")
	}
	return true
}

func (f *FakeClient) progressSwitchoverLocked(r *fakeSwitchover, group *fakeFailoverGroup, now, nowMillis int64) {
	switch r.state.Phase {
	case SwitchoverAwaitingTarget:
		if !r.sourceServing(group, now, nowMillis) || group.switchover != r {
			r.setPhase(SwitchoverFailed, "SourceChanged")
		}
	case SwitchoverVerifying:
		if group == nil || group.hostname != r.scope.Hostname || !group.live(now) || group.uid != r.targetUID ||
			group.state.Owner != r.input.TargetSite || group.state.Generation != r.state.TargetGeneration ||
			group.state.TunnelID != r.state.TargetTunnelID {
			r.setPhase(SwitchoverUncertain, "TargetSuperseded")
			return
		}
		f.verifySwitchoverTargetLocked(r, group, nowMillis)
	}
}

func (r *fakeSwitchover) cancel() {
	switch r.state.Phase {
	case SwitchoverAwaitingTarget:
		r.setPhase(SwitchoverCancelled, SwitchoverCancelled)
	case SwitchoverVerifying:
		r.setPhase(SwitchoverUncertain, "CancelledAfterTransfer")
	}
}

func (f *FakeClient) verifySwitchoverTargetLocked(r *fakeSwitchover, group *fakeFailoverGroup, nowMillis int64) {
	if !group.confirmedSwitchoverPublication(r.scope.ConfigurationFingerprint, nowMillis) {
		r.setPhase(SwitchoverVerifying, "WaitingForConfirmation")
	} else if !f.verifySwitchoverSiteLocked(r.scope, r.input.TargetSite, r.state.TargetTunnelID) {
		r.setPhase(SwitchoverVerifying, "TargetVerificationPending")
	} else {
		r.setPhase(SwitchoverSucceeded, "SwitchoverVerified")
	}
}

func (f *FakeClient) verifySwitchoverSiteLocked(scope Scope, site, tunnelID string) bool {
	if verified, configured := f.switchoverEndpointProof[site]; configured && !verified {
		return false
	}
	var match *DNSRecord
	for _, record := range f.dnsRecords {
		if canonicalFakeHostname(record.Name) != scope.Hostname || record.Type != dnsTypeCNAME {
			continue
		}
		if match != nil {
			return false
		}
		match = record
	}
	return match != nil && match.Proxied && canonicalFakeHostname(match.Content) == canonicalFakeHostname(tunnelID+".cfargotunnel.com") &&
		ownership.FromFailoverGroup(scope.Group).MatchesComment(match.Comment)
}
