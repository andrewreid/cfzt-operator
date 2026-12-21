package cloudflare

import (
	"context"
	"strings"
	"time"

	"github.com/andrewreid/cfzt-operator/internal/ownership"
	"k8s.io/apimachinery/pkg/types"
)

type fakeFailover struct{ fc *FakeClient }

type fakeFailoverGroup struct {
	hostname  string
	uid       string
	state     FailoverState
	released  bool
	retired   map[fakeExposureIdentity]string
	forces    map[fakeForceToken]struct{}
	resources fakePublicResources
}

type fakePublicResources uint8

const (
	fakeDNS fakePublicResources = 1 << iota
	fakeAccess
)

type fakeExposureIdentity struct {
	site string
	uid  string
}

type fakeForceToken struct {
	site  string
	token string
}

type fakeStandaloneIdentity struct {
	hostname string
	uid      string
}

func (f *FakeClient) Failover() Failover {
	return fakeFailover{f}
}

// SetFailoverClock replaces the fake coordinator's clock. A nil clock resets
// the fake to real time.
func (f *FakeClient) SetFailoverClock(now func() time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if now == nil {
		now = time.Now
	}
	f.failoverNow = now
}

func (f fakeFailover) Decide(ctx context.Context, in FailoverInput) (*FailoverState, error) {
	f.fc.mu.Lock()
	defer f.fc.mu.Unlock()
	scope := scopeFromContext(ctx)
	group, err := f.fc.failoverGroupLocked(scope, in.SiteID)
	if err != nil {
		return nil, err
	}
	if scope.TunnelID == "" || (in.Policy != "" && in.Policy != failoverPolicyAutomatic && in.Policy != failoverPolicyManual) || len(in.ForceToken) > 1024 {
		return nil, ErrInvalid
	}
	seconds := int64(in.LeaseSeconds)
	if seconds == 0 {
		seconds = 60
	}
	if seconds < 30 || seconds > 600 {
		return nil, ErrInvalid
	}
	identity := fakeExposureIdentity{site: in.SiteID, uid: scope.UID}
	if group == nil {
		group = &fakeFailoverGroup{
			hostname: canonicalFakeHostname(scope.Hostname),
			retired:  make(map[fakeExposureIdentity]string),
			forces:   make(map[fakeForceToken]struct{}),
		}
		f.fc.failoverGroups[scope.Group] = group
	} else if _, retired := group.retired[identity]; retired {
		return nil, ErrConflict
	}
	now := f.fc.failoverNow().Unix()
	live := group.live(now)
	owns := group.matches(scope, in.SiteID)
	if live && group.state.Owner == in.SiteID && !owns {
		return nil, ErrConflict
	}
	forceKey := fakeForceToken{site: in.SiteID, token: in.ForceToken}
	_, seen := group.forces[forceKey]
	forced := in.ForceToken != "" && !seen
	if forced {
		group.forces[forceKey] = struct{}{}
	}
	halfLife := (seconds + 1) / 2
	switch {
	case live && owns:
		renew := group.state.RenewedAt + (group.state.ExpiresAt-group.state.RenewedAt+1)/2
		if renew > now {
			return group.result(FailoverHold, renew-now), nil
		}
		group.state.RenewedAt, group.state.ExpiresAt = now, now+seconds
		return group.result(FailoverRenew, halfLife), nil
	case forced || (!live && in.Policy != failoverPolicyManual):
		group.uid = scope.UID
		group.state = FailoverState{
			Owner:      in.SiteID,
			TunnelID:   scope.TunnelID,
			Generation: group.state.Generation + 1,
			RenewedAt:  now,
			ExpiresAt:  now + seconds,
		}
		group.released = false
		group.resources |= fakeDNS
		return group.result(FailoverAcquire, halfLife), nil
	case live:
		return group.result(FailoverWait, min(group.state.ExpiresAt-now, halfLife)), nil
	default:
		return group.result(FailoverAwaitingPromotion, halfLife), nil
	}
}

func (f fakeFailover) Inspect(ctx context.Context, in FailoverInput) (*FailoverState, error) {
	f.fc.mu.Lock()
	defer f.fc.mu.Unlock()
	scope := scopeFromContext(ctx)
	if scope.Group == "" {
		if scope.Kind != scopeKindExposure || scope.UID == "" || scope.Hostname == "" {
			return nil, ErrInvalid
		}
		identity := fakeStandaloneIdentity{hostname: canonicalFakeHostname(scope.Hostname), uid: scope.UID}
		resources := f.fc.standaloneResources[identity]
		action := FailoverWait
		if f.fc.standaloneClaims[identity.hostname] == identity.uid {
			action = FailoverHold
		}
		return &FailoverState{Action: action, DNSClaimed: resources&fakeDNS != 0, AccessClaimed: resources&fakeAccess != 0}, nil
	}
	group, err := f.fc.failoverGroupLocked(scope, in.SiteID)
	if err != nil {
		return nil, err
	}
	switch {
	case group.matches(scope, in.SiteID):
		return group.result(FailoverHold, 0), nil
	case group != nil && group.released:
		return group.result(FailoverReleased, 0), nil
	default:
		return group.result(FailoverWait, 0), nil
	}
}

func (f fakeFailover) Release(ctx context.Context, in FailoverInput) (*FailoverState, error) {
	f.fc.mu.Lock()
	defer f.fc.mu.Unlock()
	scope := scopeFromContext(ctx)
	if scope.Kind != scopeKindExposure || scope.UID == "" || scope.Hostname == "" {
		return nil, ErrInvalid
	}
	hostname := canonicalFakeHostname(scope.Hostname)
	if scope.Group == "" {
		identity := fakeStandaloneIdentity{hostname: hostname, uid: scope.UID}
		if _, retired := f.fc.retiredStandalone[identity]; retired {
			return &FailoverState{Action: FailoverReleased}, nil
		}
		resources := f.fc.standaloneResources[identity] | requestedResources(in)
		if f.fc.hasOwnedPublicResourcesLocked(hostname, ownership.From(types.UID(scope.UID)), resources) {
			return nil, ErrConflict
		}
		if f.fc.standaloneClaims[hostname] == scope.UID {
			delete(f.fc.standaloneClaims, hostname)
		}
		delete(f.fc.standaloneResources, identity)
		f.fc.retiredStandalone[identity] = struct{}{}
		return &FailoverState{Action: FailoverReleased}, nil
	}

	group, err := f.fc.failoverGroupLocked(scope, in.SiteID)
	if err != nil {
		return nil, err
	}
	if group == nil || group.state.Generation != scope.Generation || scope.Generation == 0 {
		return nil, ErrConflict
	}
	identity := fakeExposureIdentity{site: in.SiteID, uid: scope.UID}
	if tunnel, retired := group.retired[identity]; group.released && retired && tunnel == scope.TunnelID {
		return group.result(FailoverReleased, 0), nil
	}
	if !group.matches(scope, in.SiteID) ||
		f.fc.hasOwnedPublicResourcesLocked(hostname, ownership.FromFailoverGroup(scope.Group), group.resources|requestedResources(in)) {
		return nil, ErrConflict
	}
	group.state = FailoverState{Generation: scope.Generation}
	group.released = true
	group.resources = 0
	group.retired[identity] = scope.TunnelID
	return group.result(FailoverReleased, 0), nil
}

func (f *FakeClient) failoverGroupLocked(scope Scope, site string) (*fakeFailoverGroup, error) {
	if scope.Kind != scopeKindExposure || scope.UID == "" || scope.Hostname == "" || scope.Group == "" || site == "" {
		return nil, ErrInvalid
	}
	hostname := canonicalFakeHostname(scope.Hostname)
	if f.standaloneClaims[hostname] != "" {
		return nil, ErrConflict
	}
	for name, group := range f.failoverGroups {
		if name == scope.Group && group.hostname != hostname || name != scope.Group && group.hostname == hostname {
			return nil, ErrConflict
		}
	}
	return f.failoverGroups[scope.Group], nil
}

func (f *FakeClient) checkExposureWriteLocked(ctx context.Context, resources fakePublicResources, deleting bool) error {
	scope := scopeFromContext(ctx)
	if scope.Kind != scopeKindExposure {
		return nil
	}
	hostname := canonicalFakeHostname(scope.Hostname)
	if scope.Group == "" {
		identity := fakeStandaloneIdentity{hostname: hostname, uid: scope.UID}
		if _, retired := f.retiredStandalone[identity]; retired {
			return ErrConflict
		}
		if uid := f.standaloneClaims[hostname]; uid != "" && uid != scope.UID {
			return ErrConflict
		}
		for _, group := range f.failoverGroups {
			if group.hostname == hostname {
				return ErrConflict
			}
		}
		f.standaloneClaims[hostname] = scope.UID
		f.standaloneResources[identity] |= resources
		return nil
	}
	group := f.failoverGroups[scope.Group]
	if group == nil || group.hostname != hostname || group.uid != scope.UID || group.state.TunnelID != scope.TunnelID ||
		group.state.Owner == "" || group.state.Generation != scope.Generation || (!deleting && !group.live(f.failoverNow().Unix())) {
		return ErrConflict
	}
	group.resources |= resources
	return nil
}

func requestedResources(in FailoverInput) fakePublicResources {
	var resources fakePublicResources
	if in.CheckDNS {
		resources |= fakeDNS
	}
	if in.CheckAccess {
		resources |= fakeAccess
	}
	return resources
}

func (f *FakeClient) hasOwnedPublicResourcesLocked(hostname string, owner ownership.Owner, resources fakePublicResources) bool {
	if resources&fakeDNS != 0 {
		for _, record := range f.dnsRecords {
			if canonicalFakeHostname(record.Name) == hostname && owner.MatchesComment(record.Comment) {
				return true
			}
		}
	}
	if resources&fakeAccess != 0 {
		for _, app := range f.accessApps {
			if accessApplicationMatchesHostname(*app, hostname) && owner.MatchesTags(app.Tags) {
				return true
			}
		}
	}
	return false
}

func (f *FakeClient) tunnelHasFailoverOwnerLocked(id string) bool {
	for _, group := range f.failoverGroups {
		if group.state.TunnelID == id {
			return true
		}
	}
	return false
}

func (g *fakeFailoverGroup) live(now int64) bool {
	return g.state.Owner != "" && g.state.ExpiresAt > now
}

func (g *fakeFailoverGroup) matches(scope Scope, site string) bool {
	return g != nil && g.state.Owner == site && g.uid == scope.UID && g.state.TunnelID == scope.TunnelID
}

func (g *fakeFailoverGroup) result(action string, retry int64) *FailoverState {
	var result FailoverState
	if g != nil {
		result = g.state
		result.DNSClaimed = g.resources&fakeDNS != 0
		result.AccessClaimed = g.resources&fakeAccess != 0
	}
	result.Action, result.RetryAfterSeconds = action, retry
	return &result
}

func canonicalFakeHostname(hostname string) string {
	return strings.ToLower(strings.TrimSuffix(hostname, "."))
}
