package cloudflare

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/andrewreid/cfzt-operator/internal/ownership"
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/types"
)

const fakePublicBypassPolicyID = "fake-public-bypass"

// FakeClient is an in-memory implementation of Client for unit tests.
// No global state; each instance is independent.
type FakeClient struct {
	mu                        sync.Mutex
	tunnels                   map[string]*Tunnel
	tokens                    map[string]string
	configurations            map[string]TunnelConfiguration
	configurationUpdateCalls  map[string]int
	accessApps                map[string]*AccessApplication
	verifiedBypassPolicies    map[string][]AccessPolicy
	publicBypassPolicyID      string
	accessTags                map[string]bool
	accessPolicies            map[string]*AccessPolicy
	unsupportedAccessPolicies map[string]bool
	identityProviders         map[string]string
	tunnelRoutes              map[string]*TunnelRoute
	dnsRecords                map[string]*DNSRecord
	zones                     map[string]*Zone
	zoneCache                 []Zone
	zoneCacheReady            bool
	zoneListCalls             int
	dnsWriteCalls             int
	failoverNow               func() time.Time
	failoverGroups            map[string]*fakeFailoverGroup
	failoverTunnelSites       map[string]string
	switchovers               map[fakeSwitchoverKey]*fakeSwitchover
	switchoverEndpointProof   map[string]bool
	standaloneClaims          map[string]string
	standaloneResources       map[fakeStandaloneIdentity]fakePublicResources
	retiredStandalone         map[fakeStandaloneIdentity]string
	pendingResources          map[fakePendingScope][]string
}

// NewFake returns a ready-to-use FakeClient.
func NewFake() *FakeClient {
	return &FakeClient{
		tunnels:                   make(map[string]*Tunnel),
		tokens:                    make(map[string]string),
		configurations:            make(map[string]TunnelConfiguration),
		configurationUpdateCalls:  make(map[string]int),
		accessApps:                make(map[string]*AccessApplication),
		verifiedBypassPolicies:    make(map[string][]AccessPolicy),
		publicBypassPolicyID:      fakePublicBypassPolicyID,
		accessTags:                make(map[string]bool),
		accessPolicies:            make(map[string]*AccessPolicy),
		unsupportedAccessPolicies: make(map[string]bool),
		identityProviders:         make(map[string]string),
		tunnelRoutes:              make(map[string]*TunnelRoute),
		dnsRecords:                make(map[string]*DNSRecord),
		zones:                     make(map[string]*Zone),
		failoverNow:               time.Now,
		failoverGroups:            make(map[string]*fakeFailoverGroup),
		failoverTunnelSites:       make(map[string]string),
		switchovers:               make(map[fakeSwitchoverKey]*fakeSwitchover),
		switchoverEndpointProof:   make(map[string]bool),
		standaloneClaims:          make(map[string]string),
		standaloneResources:       make(map[fakeStandaloneIdentity]fakePublicResources),
		retiredStandalone:         make(map[fakeStandaloneIdentity]string),
		pendingResources:          make(map[fakePendingScope][]string),
	}
}

// SetTunnelToken overrides the deterministic token for id.
func (f *FakeClient) SetTunnelToken(id, token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens[id] = token
}

func (f *FakeClient) Configuration(tunnelID string) (*TunnelConfiguration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	config, ok := f.configurations[tunnelID]
	if !ok {
		return nil, ErrNotFound
	}
	return copyConfiguration(config), nil
}

func (f *FakeClient) ConfigurationUpdateCalls(tunnelID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.configurationUpdateCalls[tunnelID]
}

// DNSWriteCalls returns the total number of DNS record Create + Update calls.
// A no-op reconcile must not increment it, so tests use it to prove DNS writes
// are not re-issued on every pass.
func (f *FakeClient) DNSWriteCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dnsWriteCalls
}

func (f *FakeClient) SetAccessApplicationPolicyUUIDs(id string, policyUUIDs []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	app, ok := f.accessApps[id]
	if !ok {
		return ErrNotFound
	}
	app.PolicyUUIDs = append([]string(nil), policyUUIDs...)
	return nil
}

// SetAccessApplicationAuthentication injects a live change for drift tests.
func (f *FakeClient) SetAccessApplicationAuthentication(id string, authentication *AccessAuthentication) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	app, ok := f.accessApps[id]
	if !ok {
		return ErrNotFound
	}
	app.Authentication = nil
	if authentication != nil {
		app.Authentication = observedAccessAuthentication(authentication.AllowedIdPs, authentication.InstantAuth)
	}
	return nil
}

// SetPublicBypassPolicyID changes the configured reusable policy for public path overrides.
func (f *FakeClient) SetPublicBypassPolicyID(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publicBypassPolicyID = id
}

func (f *FakeClient) Tunnels() Tunnels {
	return &fakeTunnels{fc: f}
}

func (f *FakeClient) Configurations() Configurations {
	return &fakeConfigurations{fc: f}
}

func (f *FakeClient) AccessApplications() AccessApplications {
	return &fakeAccessApplications{fc: f}
}

func (f *FakeClient) AccessTags() AccessTags {
	return &fakeAccessTags{fc: f}
}

func (f *FakeClient) AccessPolicies() AccessPolicies {
	return &fakeAccessPolicies{fc: f}
}

func (f *FakeClient) IdentityProviders() IdentityProviders {
	return fakeIdentityProviders{client: f}
}

func (f *FakeClient) AddIdentityProvider(id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.identityProviders[strings.ToLower(id)] = name
}

func (f *FakeClient) RemoveIdentityProvider(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.identityProviders, strings.ToLower(id))
}

func (f *FakeClient) TunnelRoutes() TunnelRoutes {
	return &fakeTunnelRoutes{fc: f}
}

func (f *FakeClient) DNSRecords() DNSRecords {
	return &fakeDNSRecords{fc: f}
}

func (f *FakeClient) Zones() Zones {
	return &fakeZones{fc: f}
}

func (f *FakeClient) AddZone(id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.zones[id] = &Zone{ID: id, Name: name}
}

func (f *FakeClient) ZoneListCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.zoneListCalls
}

// MarkAccessPolicyUnsupported makes Get return ErrUnsupportedAccessRule for id.
func (f *FakeClient) MarkAccessPolicyUnsupported(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unsupportedAccessPolicies[id] = true
}

type fakeTunnels struct {
	fc *FakeClient
}

func (t *fakeTunnels) Create(ctx context.Context, in CreateTunnelInput) (*Tunnel, error) {
	t.fc.mu.Lock()
	defer t.fc.mu.Unlock()
	id := uuid.New().String()
	tun := &Tunnel{ID: id, Name: in.Name}
	t.fc.tunnels[id] = tun
	t.fc.rememberCreatedResourceLocked(ctx, scopeKindTunnel, id)
	copy := *tun
	return &copy, nil
}

func (t *fakeTunnels) Rename(_ context.Context, id string, in RenameTunnelInput) (*Tunnel, error) {
	t.fc.mu.Lock()
	defer t.fc.mu.Unlock()
	tun, ok := t.fc.tunnels[id]
	if !ok {
		return nil, ErrNotFound
	}
	tun.Name = in.Name
	copy := *tun
	return &copy, nil
}

func (t *fakeTunnels) List(_ context.Context, name string) ([]Tunnel, error) {
	t.fc.mu.Lock()
	defer t.fc.mu.Unlock()
	var out []Tunnel
	for _, tun := range t.fc.tunnels {
		if name != "" && tun.Name != name {
			continue
		}
		out = append(out, *tun)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (t *fakeTunnels) Get(_ context.Context, id string) (*Tunnel, error) {
	t.fc.mu.Lock()
	defer t.fc.mu.Unlock()
	tun, ok := t.fc.tunnels[id]
	if !ok {
		return nil, ErrNotFound
	}
	copy := *tun
	return &copy, nil
}

func (t *fakeTunnels) Delete(_ context.Context, id string) error {
	t.fc.mu.Lock()
	defer t.fc.mu.Unlock()
	if _, ok := t.fc.tunnels[id]; !ok {
		return ErrNotFound
	}
	if t.fc.tunnelHasFailoverOwnerLocked(id) {
		return ErrConflict
	}
	delete(t.fc.tunnels, id)
	delete(t.fc.failoverTunnelSites, id)
	return nil
}

// Token returns a deterministic token derived from the tunnel ID so callers get
// the same value on repeated calls and different IDs produce different tokens.
func (t *fakeTunnels) Token(_ context.Context, id string) (string, error) {
	t.fc.mu.Lock()
	defer t.fc.mu.Unlock()
	if _, ok := t.fc.tunnels[id]; !ok {
		return "", ErrNotFound
	}
	if token, ok := t.fc.tokens[id]; ok {
		return token, nil
	}
	sum := sha256.Sum256([]byte("fake-token:" + id))
	return fmt.Sprintf("%x", sum), nil
}

type fakeConfigurations struct {
	fc *FakeClient
}

func (c *fakeConfigurations) Update(_ context.Context, tunnelID string, config TunnelConfiguration) error {
	if err := config.validate(); err != nil {
		return err
	}
	c.fc.mu.Lock()
	defer c.fc.mu.Unlock()
	if _, ok := c.fc.tunnels[tunnelID]; !ok {
		return ErrNotFound
	}
	c.fc.configurations[tunnelID] = *copyConfiguration(config)
	c.fc.configurationUpdateCalls[tunnelID]++
	return nil
}

type fakeAccessApplications struct {
	fc *FakeClient
}

func (*fakeAccessApplications) TracksAuthenticationOwnership() bool { return true }

type fakeAccessTags struct {
	fc *FakeClient
}

func (t *fakeAccessTags) Ensure(ctx context.Context, name string) error {
	t.fc.mu.Lock()
	defer t.fc.mu.Unlock()
	if err := t.fc.checkExposureWriteLocked(ctx, fakeAccess, false); err != nil {
		return err
	}
	t.fc.accessTags[name] = true
	return nil
}

func (t *fakeAccessTags) Delete(ctx context.Context, name string) error {
	t.fc.mu.Lock()
	defer t.fc.mu.Unlock()
	if err := t.fc.checkExposureWriteLocked(ctx, fakeAccess, true); err != nil {
		return err
	}
	if !t.fc.accessTags[name] {
		return ErrNotFound
	}
	delete(t.fc.accessTags, name)
	return nil
}

func (a *fakeAccessApplications) List(_ context.Context, domain string) ([]AccessApplication, error) {
	a.fc.mu.Lock()
	defer a.fc.mu.Unlock()
	var out []AccessApplication
	for _, app := range a.fc.accessApps {
		if !accessApplicationMatchesHostname(*app, domain) {
			continue
		}
		out = append(out, a.fc.copyAccessApplication(app))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (a *fakeAccessApplications) Verify(ctx context.Context, in AccessApplicationVerification) error {
	scope := scopeFromContext(ctx)
	if scope.Kind != scopeKindExposure || scope.Hostname == "" || scope.TunnelID == "" || len(in.Applications) == 0 {
		return ErrInvalid
	}
	owner := ownership.From(types.UID(scope.UID))
	if scope.Group != "" {
		owner = ownership.FromFailoverGroup(scope.Group)
	}
	a.fc.mu.Lock()
	defer a.fc.mu.Unlock()
	if err := a.fc.checkExposureWriteLocked(ctx, fakeAccess, false); err != nil {
		return err
	}
	hostname := canonicalFakeHostname(scope.Hostname)
	missingResource := ErrAccessPending
	if in.RecheckBypass {
		missingResource = ErrConflict
	}
	if err := a.fc.verifyRoutedAccessDNS(hostname, scope.TunnelID, owner, missingResource); err != nil {
		return err
	}
	expected, err := fakeRoutedAccessExpectations(in)
	if err != nil {
		return err
	}
	approved := make(map[string][]AccessPolicy)
	for id, live := range a.fc.accessApps {
		if !accessApplicationMatchesHostname(*live, hostname) {
			continue
		}
		app, present := expected[id]
		if !present || !owner.MatchesTags(live.Tags) || !slices.Equal(live.Domains, app.Domains) ||
			!matchesAccessAuthentication(live.Authentication, app.Authentication) {
			return ErrConflict
		}
		if len(app.BypassPolicyUUIDs) > 0 {
			snapshot, ok := a.fc.routedBypassPolicySnapshot(live, app)
			if !ok || (in.RecheckBypass && !reflect.DeepEqual(snapshot, a.fc.verifiedBypassPolicies[id])) {
				return ErrConflict
			}
			approved[id] = snapshot
		} else if !in.RecheckBypass && !a.fc.matchesRoutedAccessPolicies(live, app) {
			return ErrConflict
		}
		delete(expected, id)
	}
	if len(expected) != 0 {
		return missingResource
	}
	if !in.RecheckBypass {
		maps.Copy(a.fc.verifiedBypassPolicies, approved)
	}
	return nil
}

func (f *FakeClient) verifyRoutedAccessDNS(hostname, tunnelID string, owner ownership.Owner, missingResource error) error {
	var nameRecords int
	for _, record := range f.dnsRecords {
		if canonicalFakeHostname(record.Name) == hostname && record.Type == dnsTypeCNAME {
			nameRecords++
			if !owner.MatchesComment(record.Comment) || !record.Proxied || record.Content != tunnelID+".cfargotunnel.com" {
				return ErrConflict
			}
		}
	}
	if nameRecords == 0 {
		return missingResource
	}
	if nameRecords != 1 {
		return ErrConflict
	}
	return nil
}

func fakeRoutedAccessExpectations(in AccessApplicationVerification) (map[string]AccessApplicationExpectation, error) {
	expected := make(map[string]AccessApplicationExpectation, len(in.Applications))
	hasBypass := false
	for _, app := range in.Applications {
		if _, exists := expected[app.ID]; app.ID == "" || exists || len(app.Domains) == 0 || app.Public == (len(app.PolicyUUIDs) > 0) ||
			!validExpectedBypassPolicies(app) || !validAccessAuthentication(app.Authentication, true) {
			return nil, ErrInvalid
		}
		hasBypass = hasBypass || len(app.BypassPolicyUUIDs) != 0
		expected[app.ID] = app
	}
	if in.RecheckBypass && !hasBypass {
		return nil, ErrInvalid
	}
	return expected, nil
}

func validExpectedBypassPolicies(want AccessApplicationExpectation) bool {
	seen := make(map[string]bool, len(want.PolicyUUIDs))
	for _, id := range want.PolicyUUIDs {
		if id == "" || seen[id] {
			return false
		}
		seen[id] = true
	}
	for _, id := range want.BypassPolicyUUIDs {
		if !seen[id] {
			return false
		}
		delete(seen, id)
	}
	return true
}

func (f *FakeClient) routedBypassPolicySnapshot(live *AccessApplication, want AccessApplicationExpectation) ([]AccessPolicy, bool) {
	if !slices.Equal(live.PolicyUUIDs, want.PolicyUUIDs) {
		return nil, false
	}
	policies := make([]AccessPolicy, 0, len(want.PolicyUUIDs))
	for _, id := range want.PolicyUUIDs {
		policy := f.accessPolicies[id]
		if policy == nil || id == f.publicBypassPolicyID || (policy.Decision == AccessDecisionBypass) != slices.Contains(want.BypassPolicyUUIDs, id) {
			return nil, false
		}
		if policy.Decision != AccessDecisionBypass {
			policies = append(policies, AccessPolicy{ID: id, Decision: policy.Decision})
			continue
		}
		if f.unsupportedAccessPolicies[id] || policy.PurposeJustificationRequired || !ConditionalBypassRules(policy.Include, policy.Exclude, policy.Require) {
			return nil, false
		}
		policies = append(policies, copyAccessPolicy(policy))
	}
	return policies, true
}

func (f *FakeClient) matchesRoutedAccessPolicies(live *AccessApplication, want AccessApplicationExpectation) bool {
	if want.Public {
		return f.isPublicAccessApp(live)
	}
	return slices.Equal(live.PolicyUUIDs, want.PolicyUUIDs) && !slices.ContainsFunc(live.PolicyUUIDs, func(id string) bool {
		policy := f.accessPolicies[id]
		return id == f.publicBypassPolicyID || (policy != nil && policy.Decision == AccessDecisionBypass)
	})
}

func (a *fakeAccessApplications) Create(ctx context.Context, in AccessApplicationInput) (*AccessApplication, error) {
	if in.Public && len(in.PolicyUUIDs) != 0 {
		return nil, ErrInvalid
	}
	a.fc.mu.Lock()
	defer a.fc.mu.Unlock()
	if err := a.fc.checkExposureWriteLocked(ctx, fakeAccess, false); err != nil {
		return nil, err
	}
	id := uuid.New().String()
	app := &AccessApplication{ID: id}
	if err := a.fc.applyAccessApplication(app, in); err != nil {
		return nil, err
	}
	ensureFakeAccessTagsLocked(a.fc, in.Tags)
	a.fc.accessApps[id] = app
	copy := a.fc.copyAccessApplication(app)
	return &copy, nil
}

func (a *fakeAccessApplications) Update(ctx context.Context, id string, in AccessApplicationInput) (*AccessApplication, error) {
	if in.Public && len(in.PolicyUUIDs) != 0 {
		return nil, ErrInvalid
	}
	a.fc.mu.Lock()
	defer a.fc.mu.Unlock()
	if err := a.fc.checkExposureWriteLocked(ctx, fakeAccess, false); err != nil {
		return nil, err
	}
	app, ok := a.fc.accessApps[id]
	if !ok {
		return nil, ErrNotFound
	}
	if err := a.fc.applyAccessApplication(app, in); err != nil {
		return nil, err
	}
	ensureFakeAccessTagsLocked(a.fc, in.Tags)
	copy := a.fc.copyAccessApplication(app)
	return &copy, nil
}

func (a *fakeAccessApplications) Delete(ctx context.Context, id string) error {
	a.fc.mu.Lock()
	defer a.fc.mu.Unlock()
	if err := a.fc.checkExposureWriteLocked(ctx, fakeAccess, true); err != nil {
		return err
	}
	if _, ok := a.fc.accessApps[id]; !ok {
		return ErrNotFound
	}
	delete(a.fc.accessApps, id)
	delete(a.fc.verifiedBypassPolicies, id)
	return nil
}

type fakeDNSRecords struct {
	fc *FakeClient
}

type fakeTunnelRoutes struct {
	fc *FakeClient
}

func (r *fakeTunnelRoutes) List(_ context.Context, filter ListTunnelRoutesFilter) ([]TunnelRoute, error) {
	r.fc.mu.Lock()
	defer r.fc.mu.Unlock()
	var out []TunnelRoute
	for _, route := range r.fc.tunnelRoutes {
		if filter.Network != "" && route.Network != filter.Network {
			continue
		}
		if filter.TunnelID != "" && route.TunnelID != filter.TunnelID {
			continue
		}
		if filter.VirtualNetworkID != "" && route.VirtualNetworkID != filter.VirtualNetworkID {
			continue
		}
		out = append(out, *route)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *fakeTunnelRoutes) Create(ctx context.Context, in TunnelRouteInput) (*TunnelRoute, error) {
	r.fc.mu.Lock()
	defer r.fc.mu.Unlock()
	id := uuid.New().String()
	route := &TunnelRoute{ID: id}
	applyTunnelRoute(route, in)
	r.fc.tunnelRoutes[id] = route
	r.fc.rememberCreatedResourceLocked(ctx, scopeKindTunnelRoute, id)
	copy := *route
	return &copy, nil
}

func (r *fakeTunnelRoutes) Get(_ context.Context, id string) (*TunnelRoute, error) {
	r.fc.mu.Lock()
	defer r.fc.mu.Unlock()
	route, ok := r.fc.tunnelRoutes[id]
	if !ok {
		return nil, ErrNotFound
	}
	copy := *route
	return &copy, nil
}

func (r *fakeTunnelRoutes) Edit(_ context.Context, id string, in TunnelRouteInput) (*TunnelRoute, error) {
	r.fc.mu.Lock()
	defer r.fc.mu.Unlock()
	route, ok := r.fc.tunnelRoutes[id]
	if !ok {
		return nil, ErrNotFound
	}
	applyTunnelRoute(route, in)
	copy := *route
	return &copy, nil
}

func (r *fakeTunnelRoutes) Delete(_ context.Context, id string) error {
	r.fc.mu.Lock()
	defer r.fc.mu.Unlock()
	if _, ok := r.fc.tunnelRoutes[id]; !ok {
		return ErrNotFound
	}
	delete(r.fc.tunnelRoutes, id)
	return nil
}

func applyTunnelRoute(route *TunnelRoute, in TunnelRouteInput) {
	route.Network = in.Network
	route.TunnelID = in.TunnelID
	route.VirtualNetworkID = in.VirtualNetworkID
	route.Comment = in.Comment
}

func (d *fakeDNSRecords) List(_ context.Context, zoneID, name, recordType string) ([]DNSRecord, error) {
	d.fc.mu.Lock()
	defer d.fc.mu.Unlock()
	var out []DNSRecord
	for _, record := range d.fc.dnsRecords {
		if zoneID != "" && record.ZoneID != zoneID {
			continue
		}
		if name != "" && record.Name != name {
			continue
		}
		if recordType != "" && record.Type != recordType {
			continue
		}
		out = append(out, *record)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (d *fakeDNSRecords) Create(ctx context.Context, in DNSRecordInput) (*DNSRecord, error) {
	d.fc.mu.Lock()
	defer d.fc.mu.Unlock()
	if in.Type != dnsTypeCNAME {
		return nil, ErrInvalid
	}
	if err := d.fc.checkExposureWriteLocked(ctx, fakeDNS, false); err != nil {
		return nil, err
	}
	if err := d.fc.verifyDNSAccessAppAuthentication(ctx, in); err != nil {
		return nil, err
	}
	id := uuid.New().String()
	record := &DNSRecord{ID: id}
	applyDNSRecord(record, in)
	d.fc.dnsRecords[id] = record
	d.fc.dnsWriteCalls++
	copy := *record
	return &copy, nil
}

func (d *fakeDNSRecords) Update(ctx context.Context, id string, in DNSRecordInput) (*DNSRecord, error) {
	d.fc.mu.Lock()
	defer d.fc.mu.Unlock()
	if in.Type != dnsTypeCNAME {
		return nil, ErrInvalid
	}
	if err := d.fc.checkExposureWriteLocked(ctx, fakeDNS, false); err != nil {
		return nil, err
	}
	if err := d.fc.verifyDNSAccessAppAuthentication(ctx, in); err != nil {
		return nil, err
	}
	record, ok := d.fc.dnsRecords[id]
	if !ok {
		return nil, ErrNotFound
	}
	applyDNSRecord(record, in)
	d.fc.dnsWriteCalls++
	copy := *record
	return &copy, nil
}

func (d *fakeDNSRecords) Delete(ctx context.Context, zoneID, id string) error {
	d.fc.mu.Lock()
	defer d.fc.mu.Unlock()
	if err := d.fc.checkExposureWriteLocked(ctx, fakeDNS, true); err != nil {
		return err
	}
	record, ok := d.fc.dnsRecords[id]
	if !ok || record.ZoneID != zoneID {
		return ErrNotFound
	}
	delete(d.fc.dnsRecords, id)
	return nil
}

type fakeZones struct {
	fc *FakeClient
}

func (z *fakeZones) List(_ context.Context) ([]Zone, error) {
	z.fc.mu.Lock()
	defer z.fc.mu.Unlock()
	z.fc.zoneListCalls++
	out := make([]Zone, 0, len(z.fc.zones))
	for _, zone := range z.fc.zones {
		out = append(out, *zone)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (z *fakeZones) Resolve(ctx context.Context, hostname string) (*Zone, error) {
	z.fc.mu.Lock()
	if z.fc.zoneCacheReady {
		if zone, ok := LongestMatchingZone(z.fc.zoneCache, hostname); ok {
			z.fc.mu.Unlock()
			return zone, nil
		}
	}
	z.fc.mu.Unlock()

	zones, err := z.List(ctx)
	if err != nil {
		return nil, err
	}
	z.fc.mu.Lock()
	z.fc.zoneCache = append([]Zone(nil), zones...)
	z.fc.zoneCacheReady = true
	z.fc.mu.Unlock()

	zone, ok := LongestMatchingZone(zones, hostname)
	if !ok {
		return nil, ErrNotFound
	}
	return zone, nil
}

func copyConfiguration(config TunnelConfiguration) *TunnelConfiguration {
	out := TunnelConfiguration{Ingress: append([]IngressRule(nil), config.Ingress...)}
	for index, rule := range out.Ingress {
		if rule.OriginRequest != nil {
			options := *rule.OriginRequest
			out.Ingress[index].OriginRequest = &options
		}
	}
	return &out
}

func (f *FakeClient) verifyDNSAccessAppAuthentication(ctx context.Context, in DNSRecordInput) error {
	if len(in.AccessAppAuthentication) == 0 {
		return nil
	}
	if !validDNSAccessAppAuthentication(in) {
		return ErrInvalid
	}
	scope := scopeFromContext(ctx)
	owner := ownership.From(types.UID(scope.UID))
	if scope.Group != "" {
		owner = ownership.FromFailoverGroup(scope.Group)
	}
	for _, expected := range in.AccessAppAuthentication {
		app, found := f.accessApps[expected.ID]
		if !found {
			return ErrAccessPending
		}
		if !owner.MatchesTags(app.Tags) || !accessApplicationMatchesHostname(*app, scope.Hostname) ||
			!matchesAccessAuthentication(app.Authentication, expected.Authentication) {
			return ErrConflict
		}
	}
	return nil
}

func (f *FakeClient) applyAccessApplication(app *AccessApplication, in AccessApplicationInput) error {
	if in.Authentication != nil && (in.Public || !validAccessAuthentication(in.Authentication, false)) {
		return ErrInvalid
	}
	domains := accessApplicationInputDomains(in)
	policyUUIDs := accessApplicationInputPolicyUUIDs(in)
	if in.Public {
		if f.publicBypassPolicyID == "" {
			return ErrUnavailable
		}
		policyUUIDs = []string{f.publicBypassPolicyID}
	}

	app.Name = in.Name
	app.Domains = append([]string(nil), domains...)
	app.Domain = accessApplicationPrimaryDomain(domains)
	app.PolicyUUIDs = append([]string(nil), policyUUIDs...)
	app.Tags = append([]string(nil), in.Tags...)
	if in.Authentication != nil {
		app.Authentication = observedAccessAuthentication(in.Authentication.AllowedIdPs, in.Authentication.InstantAuth)
		app.AuthenticationManaged = true
	} else if in.UpdateAuthentication {
		app.Authentication = nil
		app.AuthenticationManaged = true
	}
	return nil
}

func ensureFakeAccessTagsLocked(fc *FakeClient, tags []string) {
	for _, tag := range tags {
		fc.accessTags[tag] = true
	}
}

func (f *FakeClient) isPublicAccessApp(app *AccessApplication) bool {
	return f.publicBypassPolicyID != "" && len(app.PolicyUUIDs) == 1 && app.PolicyUUIDs[0] == f.publicBypassPolicyID
}

func (f *FakeClient) copyAccessApplication(app *AccessApplication) AccessApplication {
	copy := *app
	copy.Public = f.isPublicAccessApp(app)
	copy.Domains = append([]string(nil), app.Domains...)
	copy.PolicyUUIDs = append([]string(nil), app.PolicyUUIDs...)
	copy.Tags = append([]string(nil), app.Tags...)
	if app.Authentication != nil {
		copy.Authentication = observedAccessAuthentication(app.Authentication.AllowedIdPs, app.Authentication.InstantAuth)
	}
	return copy
}

func applyDNSRecord(record *DNSRecord, in DNSRecordInput) {
	record.ZoneID = in.ZoneID
	record.Name = in.Name
	record.Type = in.Type
	record.Content = in.Content
	record.Proxied = in.Proxied
	record.Comment = in.Comment
}

type fakeAccessPolicies struct {
	fc *FakeClient
}

func (p *fakeAccessPolicies) List(_ context.Context) ([]AccessPolicy, error) {
	p.fc.mu.Lock()
	defer p.fc.mu.Unlock()
	out := make([]AccessPolicy, 0, len(p.fc.accessPolicies))
	for _, pol := range p.fc.accessPolicies {
		out = append(out, accessPolicyMetadata(pol))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (p *fakeAccessPolicies) GetMetadata(_ context.Context, id string) (*AccessPolicy, error) {
	p.fc.mu.Lock()
	defer p.fc.mu.Unlock()
	pol, ok := p.fc.accessPolicies[id]
	if !ok {
		return nil, ErrNotFound
	}
	c := accessPolicyMetadata(pol)
	return &c, nil
}

func (p *fakeAccessPolicies) Get(_ context.Context, id string) (*AccessPolicy, error) {
	p.fc.mu.Lock()
	defer p.fc.mu.Unlock()
	pol, ok := p.fc.accessPolicies[id]
	if !ok {
		return nil, ErrNotFound
	}
	if p.fc.unsupportedAccessPolicies[id] {
		return nil, ErrUnsupportedAccessRule
	}
	c := copyAccessPolicy(pol)
	return &c, nil
}

func (p *fakeAccessPolicies) Create(ctx context.Context, in AccessPolicyInput) (*AccessPolicy, error) {
	if !validIdentitySelectors(in) {
		return nil, ErrInvalid
	}
	p.fc.mu.Lock()
	defer p.fc.mu.Unlock()
	id := uuid.New().String()
	pol := &AccessPolicy{ID: id}
	applyAccessPolicy(pol, in)
	p.fc.accessPolicies[id] = pol
	p.fc.rememberCreatedResourceLocked(ctx, scopeKindAccessPolicy, id)
	c := copyAccessPolicy(pol)
	return &c, nil
}

func (p *fakeAccessPolicies) Update(_ context.Context, id string, in AccessPolicyInput) (*AccessPolicy, error) {
	if !validIdentitySelectors(in) {
		return nil, ErrInvalid
	}
	p.fc.mu.Lock()
	defer p.fc.mu.Unlock()
	pol, ok := p.fc.accessPolicies[id]
	if !ok {
		return nil, ErrNotFound
	}
	applyAccessPolicy(pol, in)
	c := copyAccessPolicy(pol)
	return &c, nil
}

func (p *fakeAccessPolicies) Delete(_ context.Context, id string) error {
	p.fc.mu.Lock()
	defer p.fc.mu.Unlock()
	if _, ok := p.fc.accessPolicies[id]; !ok {
		return ErrNotFound
	}
	delete(p.fc.accessPolicies, id)
	return nil
}

func applyAccessPolicy(pol *AccessPolicy, in AccessPolicyInput) {
	pol.Name = in.Name
	pol.Decision = in.Decision
	pol.Include = append([]AccessRule(nil), in.Include...)
	pol.Exclude = append([]AccessRule(nil), in.Exclude...)
	pol.Require = append([]AccessRule(nil), in.Require...)
	pol.SessionDuration = in.SessionDuration
	pol.PurposeJustificationRequired = in.PurposeJustificationRequired
	pol.PurposeJustificationPrompt = in.PurposeJustificationPrompt
}

func copyAccessPolicy(pol *AccessPolicy) AccessPolicy {
	c := *pol
	c.Include = append([]AccessRule(nil), pol.Include...)
	c.Exclude = append([]AccessRule(nil), pol.Exclude...)
	c.Require = append([]AccessRule(nil), pol.Require...)
	return c
}

func accessPolicyMetadata(pol *AccessPolicy) AccessPolicy {
	return AccessPolicy{
		ID:                           pol.ID,
		Name:                         pol.Name,
		Decision:                     pol.Decision,
		SessionDuration:              pol.SessionDuration,
		PurposeJustificationRequired: pol.PurposeJustificationRequired,
		PurposeJustificationPrompt:   pol.PurposeJustificationPrompt,
	}
}
