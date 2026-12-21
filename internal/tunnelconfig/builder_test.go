package tunnelconfig

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

const (
	testAppHostname   = "app.example.com"
	testNewOriginHost = "new.svc"
	testWildcardHost  = "*.example.com"
)

func TestTunnelConfigBuilderDeterministic(t *testing.T) {
	result, err := Build([]cfztv1alpha1.CloudflareExposure{
		exposure("b", "z.example.com", "z.media.svc.cluster.local", "uid-z"),
		exposure("a", "a.example.com", "a.media.svc.cluster.local", "uid-a"),
	})
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}
	if got, want := len(result.Config.Ingress), 3; got != want {
		t.Fatalf("ingress count = %d, want %d", got, want)
	}
	if got := result.Config.Ingress[0].Hostname; got != "a.example.com" {
		t.Fatalf("first hostname = %q", got)
	}
	if got := result.Config.Ingress[2].Service; got != CatchAllService {
		t.Fatalf("catch-all service = %q", got)
	}
	if result.Routes[0].Hash == "" || result.Routes[0].Hash != HashRule(result.Config.Ingress[0]) {
		t.Fatalf("route hash not stable")
	}
}

func TestHashRuleUsesCanonicalJSON(t *testing.T) {
	rule := resultIngressRule("jellyfin.example.com", "http://jellyfin.media.svc.cluster.local:80")

	got := HashRule(rule)
	want := "sha256:4c898e712c692aed20894bb3693c45f6ca5864015b5afd47d64864de6e30678c"
	if got != want {
		t.Fatalf("HashRule = %q, want %q", got, want)
	}
	if !strings.HasPrefix(got, "sha256:") {
		t.Fatalf("HashRule missing sha256 prefix: %q", got)
	}
}

func TestTunnelConfigBuilderHostnameCollision(t *testing.T) {
	_, err := Build([]cfztv1alpha1.CloudflareExposure{
		exposure("a", "same.example.com", "a.media.svc.cluster.local", "uid-a"),
		exposure("b", "same.example.com", "b.media.svc.cluster.local", "uid-b"),
	})
	if _, ok := err.(*HostnameConflictError); !ok {
		t.Fatalf("error = %T %v, want HostnameConflictError", err, err)
	}
}

func TestTunnelConfigBuilderEmptyExposureList(t *testing.T) {
	result, err := Build(nil)
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}
	if got, want := len(result.Config.Ingress), 1; got != want {
		t.Fatalf("ingress count = %d, want %d", got, want)
	}
	if got := result.Config.Ingress[0].Service; got != CatchAllService {
		t.Fatalf("catch-all service = %q", got)
	}
}

func TestTunnelConfigBuilderSkipsUnresolvedSourceRef(t *testing.T) {
	unresolved := exposure("route", "", "route.media.svc.cluster.local", "uid-route")
	result, err := Build([]cfztv1alpha1.CloudflareExposure{unresolved})
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}
	if got, want := len(result.Config.Ingress), 1; got != want {
		t.Fatalf("ingress count = %d, want %d", got, want)
	}
	if result.Config.Ingress[0].Hostname != "" || result.Config.Ingress[0].Service != CatchAllService {
		t.Fatalf("unresolved sourceRef produced ingress rule: %#v", result.Config.Ingress[0])
	}
	if len(result.Routes) != 0 {
		t.Fatalf("routes = %#v, want none", result.Routes)
	}
}

func TestTunnelConfigBuilderConcreteBeforeOverlappingWildcard(t *testing.T) {
	result, err := Build([]cfztv1alpha1.CloudflareExposure{
		exposure("wild", "*.example.com", "wild.media.svc.cluster.local", "uid-wild"),
		exposure("foo", "foo.example.com", "foo.media.svc.cluster.local", "uid-foo"),
	})
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}
	hosts := ingressHostnames(result)
	wantOrder := []string{"foo.example.com", "*.example.com", ""}
	assertHostOrder(t, hosts, wantOrder)
	assertRoutesAligned(t, result)
}

func TestTunnelConfigBuilderMoreSpecificWildcardFirst(t *testing.T) {
	result, err := Build([]cfztv1alpha1.CloudflareExposure{
		exposure("broad", "*.example.com", "broad.media.svc.cluster.local", "uid-broad"),
		exposure("deep", "*.foo.example.com", "deep.media.svc.cluster.local", "uid-deep"),
		exposure("bar", "bar.foo.example.com", "bar.media.svc.cluster.local", "uid-bar"),
		exposure("foo", "foo.example.com", "foo.media.svc.cluster.local", "uid-foo"),
	})
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}
	hosts := ingressHostnames(result)
	// (a) more labels first, (b) concrete before wildcard at equal label count:
	// bar.foo.example.com(4,concrete), *.foo.example.com(4,wild),
	// foo.example.com(3,concrete), *.example.com(3,wild), then catch-all.
	wantOrder := []string{"bar.foo.example.com", "*.foo.example.com", "foo.example.com", "*.example.com", ""}
	assertHostOrder(t, hosts, wantOrder)
	// Key correctness invariants: each concrete host precedes any wildcard that
	// covers it, and the more-specific wildcard precedes the broader one.
	assertBefore(t, hosts, "foo.example.com", "*.example.com")
	assertBefore(t, hosts, "bar.foo.example.com", "*.foo.example.com")
	assertBefore(t, hosts, "*.foo.example.com", "*.example.com")
	assertRoutesAligned(t, result)
}

func TestTunnelConfigBuilderWildcardExactDuplicateConflicts(t *testing.T) {
	_, err := Build([]cfztv1alpha1.CloudflareExposure{
		exposure("a", "*.example.com", "a.media.svc.cluster.local", "uid-a"),
		exposure("b", "*.example.com", "b.media.svc.cluster.local", "uid-b"),
	})
	if _, ok := err.(*HostnameConflictError); !ok {
		t.Fatalf("error = %T %v, want HostnameConflictError", err, err)
	}
}

func TestRuleMapsHTTPSOrigin(t *testing.T) {
	caHash := strings.Repeat("a", 64)
	desired := httpsOrigin()
	rule, err := Rule(testAppHostname, desired, caHash)
	if err != nil {
		t.Fatal(err)
	}
	want := cloudflare.OriginRequest{
		OriginServerName: "origin.example.com",
		HTTPHostHeader:   "app.example.com:8443",
		HTTP2Origin:      true,
		ConnectTimeout:   5,
		TLSTimeout:       7,
		CAPool:           "/etc/cfzt/ca/" + caHash + ".pem",
	}
	if rule.Service != "https://[2001:db8::1]:8443" || rule.OriginRequest == nil || *rule.OriginRequest != want {
		t.Fatalf("rule has service %q and request %+v, want IPv6 service and request %+v", rule.Service, rule.OriginRequest, want)
	}

	explicitVerify := true
	desired.TLS.Verify = &explicitVerify
	explicit, err := Rule(rule.Hostname, desired, caHash)
	if err != nil || HashRule(explicit) != HashRule(rule) {
		t.Fatalf("verification by default changed the rule hash: %+v, %v", explicit, err)
	}
	rotated, err := Rule(rule.Hostname, desired, strings.Repeat("b", 64))
	if err != nil || HashRule(rotated) == HashRule(rule) {
		t.Fatalf("CA rotation did not change the rule hash: %+v, %v", rotated, err)
	}

	desired.TLS.CABundleRef = nil
	skipVerify := false
	desired.TLS.Verify = &skipVerify
	unverified, err := Rule(rule.Hostname, desired, "")
	if err != nil || unverified.OriginRequest == nil || !unverified.OriginRequest.NoTLSVerify {
		t.Fatalf("explicit verification opt-out did not set NoTLSVerify: %+v, %v", unverified, err)
	}
}

func TestRuleRejectsMalformedInputs(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		caHash string
		change func(*cfztv1alpha1.OriginSpec) *cfztv1alpha1.OriginSpec
	}{
		{name: "empty hostname", host: ""},
		{name: "catch-all hostname", host: "*"},
		{name: "long DNS label", host: strings.Repeat("a", 64) + ".example.com"},
		{name: "invalid hostname", host: "a.example.com/path"},
		{name: "unresolved origin", host: testAppHostname, change: func(*cfztv1alpha1.OriginSpec) *cfztv1alpha1.OriginSpec {
			return nil
		}},
		{name: "invalid origin scheme", host: testAppHostname, change: func(o *cfztv1alpha1.OriginSpec) *cfztv1alpha1.OriginSpec {
			o.Protocol = "tcp"
			return o
		}},
		{name: "origin userinfo and path", host: testAppHostname, change: func(o *cfztv1alpha1.OriginSpec) *cfztv1alpha1.OriginSpec {
			o.Host = "127.0.0.1@localhost/path"
			return o
		}},
		{name: "invalid origin port", host: testAppHostname, change: func(o *cfztv1alpha1.OriginSpec) *cfztv1alpha1.OriginSpec {
			o.Port = 65536
			return o
		}},
		{name: "malformed CA digest", host: testAppHostname, caHash: strings.Repeat("a", 58) + "/x.pem", change: withCA},
		{name: "missing CA digest", host: testAppHostname, change: withCA},
		{name: "digest without reference", host: testAppHostname, caHash: strings.Repeat("a", 64)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			desired := httpsOrigin()
			desired.TLS.CABundleRef = nil
			if tc.change != nil {
				desired = tc.change(desired)
			}
			if _, err := Rule(tc.host, desired, tc.caHash); err == nil {
				t.Fatal("Rule accepted malformed input")
			}
		})
	}
}

func TestPlanKeepsAcceptedRouteDuringInvalidEditsAndCollisions(t *testing.T) {
	owner := exposure("owner", "same.example.com", "old.svc", "uid-owner")
	owner.Spec.Origin = httpsOrigin()
	sibling := exposure("sibling", "sibling.example.com", "old.svc", "uid-sibling")
	oldCA := strings.Repeat("a", 64)
	oldHashes := map[types.UID]string{owner.UID: oldCA}
	oldSourceHash := strings.Repeat("c", 64)
	first, err := Plan([]cfztv1alpha1.CloudflareExposure{owner, sibling}, nil, PlanOptions{
		CAHashes: oldHashes, SourceHashes: map[types.UID]string{owner.UID: oldSourceHash},
	})
	if err != nil {
		t.Fatal(err)
	}
	previous := []cfztv1alpha1.RouteStatus{record(first.Routes[0]), record(first.Routes[1])}
	owner.Spec.Origin.Host = testNewOriginHost
	sibling.Spec.Origin.Host = testNewOriginHost

	invalidEdit, err := Plan([]cfztv1alpha1.CloudflareExposure{sibling, owner}, previous, PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if invalidEdit.Routes[0].CAHash != oldCA || invalidEdit.Routes[0].Hash != previous[0].Hash ||
		invalidEdit.Routes[0].SourceHash != oldSourceHash ||
		invalidEdit.Routes[1].Hash == previous[1].Hash || invalidEdit.Routes[1].LastAppliedOrigin.Host != testNewOriginHost {
		t.Fatalf("plan did not preserve accepted HTTPS route and change healthy sibling: %+v", invalidEdit.Routes)
	}

	duplicate := exposure("duplicate", owner.Spec.Hostname, "other.svc", "uid-duplicate")
	newcomer := exposure("newcomer", "unresolved.example.com", testNewOriginHost, "uid-newcomer")
	pending := exposure("pending", "pending.example.com", testNewOriginHost, "uid-pending")
	pending.Spec.Origin = httpsOrigin()
	oldHashes[owner.UID] = strings.Repeat("b", 64)
	collision, err := Plan([]cfztv1alpha1.CloudflareExposure{duplicate, newcomer, pending, owner, sibling}, previous, PlanOptions{CAHashes: oldHashes, Invalid: map[types.UID]bool{newcomer.UID: true}})
	if err != nil {
		t.Fatal(err)
	}
	assertHostOrder(t, ingressHostnames(collision), []string{owner.Spec.Hostname, sibling.Spec.Hostname, ""})
	assertRoutesAligned(t, collision)
	if collision.Routes[0].ExposureUID != owner.UID || collision.Routes[0].CAHash != oldCA || collision.Routes[0].Hash != previous[0].Hash {
		t.Fatalf("collision changed accepted route: %+v", collision.Routes[0])
	}
	if got := collision.Routes[0].LastAppliedOrigin.Host; got != "2001:db8::1" {
		t.Fatalf("accepted origin host = %q", got)
	}

	repaired, err := Plan([]cfztv1alpha1.CloudflareExposure{owner, sibling}, previous, PlanOptions{CAHashes: oldHashes})
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Routes[0].Hash == previous[0].Hash || repaired.Routes[0].LastAppliedOrigin.Host != testNewOriginHost || repaired.Routes[0].CAHash != oldHashes[owner.UID] {
		t.Fatalf("valid edit did not replace accepted route: %+v", repaired.Routes[0])
	}
}

func TestPlanFallbackRequiresExactActiveIdentity(t *testing.T) {
	owner := exposure("owner", testAppHostname, "old.svc", "uid-owner")
	first, err := Plan([]cfztv1alpha1.CloudflareExposure{owner}, nil, PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previous := []cfztv1alpha1.RouteStatus{record(first.Routes[0])}
	now := metav1.Now()
	tests := []struct {
		name   string
		change func(*cfztv1alpha1.CloudflareExposure)
	}{
		{"replacement UID", func(exposure *cfztv1alpha1.CloudflareExposure) { exposure.UID = "new-uid" }},
		{"other namespace", func(exposure *cfztv1alpha1.CloudflareExposure) { exposure.Namespace = "other" }},
		{"other name", func(exposure *cfztv1alpha1.CloudflareExposure) { exposure.Name = "other" }},
		{"other hostname", func(exposure *cfztv1alpha1.CloudflareExposure) { exposure.Spec.Hostname = "new.example.com" }},
		{"deleting exposure", func(exposure *cfztv1alpha1.CloudflareExposure) { exposure.DeletionTimestamp = &now }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			current := *owner.DeepCopy()
			tc.change(&current)
			result, err := Plan([]cfztv1alpha1.CloudflareExposure{current}, previous, PlanOptions{Invalid: map[types.UID]bool{current.UID: true}})
			if err != nil {
				t.Fatal(err)
			}
			assertHostOrder(t, ingressHostnames(result), []string{""})
		})
	}
	deleted, err := Plan(nil, previous, PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertHostOrder(t, ingressHostnames(deleted), []string{""})
}

func TestPlanGuardsBlockedHostsCoveredByAcceptedWildcards(t *testing.T) {
	broad := exposure("broad", testWildcardHost, "broad.svc", "uid-broad")
	narrow := exposure("narrow", "*.team.example.com", "narrow.svc", "uid-narrow")
	deep := exposure("deep", "app.team.example.com", "app.svc", "uid-app")
	cold := exposure("cold", "cold.example.com", "cold.svc", "uid-cold")
	duplicate := exposure("duplicate", cold.Spec.Hostname, "other.svc", "uid-duplicate")
	uncovered := exposure("uncovered", "app.other.net", "uncovered.svc", "uid-uncovered")
	result, err := Plan(
		[]cfztv1alpha1.CloudflareExposure{duplicate, cold, uncovered, deep, narrow, broad}, nil,
		PlanOptions{Invalid: map[types.UID]bool{narrow.UID: true, uncovered.UID: true}},
	)
	if err != nil {
		t.Fatal(err)
	}
	assertHostOrder(t, ingressHostnames(result), []string{deep.Spec.Hostname, narrow.Spec.Hostname, cold.Spec.Hostname, broad.Spec.Hostname, ""})
	for _, index := range []int{1, 2} {
		guard := result.Config.Ingress[index]
		if guard.Service != cloudflare.UnavailableService || guard.OriginRequest != nil {
			t.Fatalf("guard = %+v, want HTTP 503", guard)
		}
	}
	if len(result.Routes) != 2 || result.Routes[0].ExposureUID != deep.UID || result.Routes[1].ExposureUID != broad.UID {
		t.Fatalf("blocked routes must not publish status: %+v", result.Routes)
	}
}

func TestPlanWithdrawsDeletingRouteAndKeepsWildcardGuard(t *testing.T) {
	owner := exposure("owner", testAppHostname, "app.svc", "uid-app")
	wildcard := exposure("wildcard", testWildcardHost, "wildcard.svc", "uid-wildcard")
	initial, err := Plan([]cfztv1alpha1.CloudflareExposure{owner, wildcard}, nil, PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previous := []cfztv1alpha1.RouteStatus{record(initial.Routes[0]), record(initial.Routes[1])}
	owner.DeletionTimestamp = new(metav1.Now())
	wildcard.Spec.Origin.Host = testNewOriginHost

	fallback, err := Plan([]cfztv1alpha1.CloudflareExposure{owner, wildcard}, previous, PlanOptions{
		Invalid:   map[types.UID]bool{wildcard.UID: true},
		Withdrawn: map[types.UID]bool{owner.UID: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertHostOrder(t, ingressHostnames(fallback), []string{owner.Spec.Hostname, wildcard.Spec.Hostname, ""})
	if fallback.Config.Ingress[0].Service != cloudflare.UnavailableService || len(fallback.Routes) != 1 ||
		fallback.Routes[0].Hash != previous[1].Hash || fallback.Routes[0].ExposureUID != wildcard.UID {
		t.Fatalf("withdrawal did not guard the hostname and retain the prior wildcard: %+v", fallback)
	}

	cleaned, err := Plan([]cfztv1alpha1.CloudflareExposure{wildcard}, []cfztv1alpha1.RouteStatus{record(fallback.Routes[0])}, PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertHostOrder(t, ingressHostnames(cleaned), []string{wildcard.Spec.Hostname, ""})
}

func TestPlanReconstructsLegacyRouteFromMatchingRule(t *testing.T) {
	owner := exposure("owner", testAppHostname, "old.svc", "uid-owner")
	duplicate := exposure("duplicate", owner.Spec.Hostname, "other.svc", "uid-duplicate")
	sibling := exposure("sibling", "sibling.example.com", testNewOriginHost, "uid-sibling")
	first, err := Plan([]cfztv1alpha1.CloudflareExposure{owner}, nil, PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	legacy := record(first.Routes[0])
	legacy.LastAppliedOrigin = nil
	result, err := Plan([]cfztv1alpha1.CloudflareExposure{owner, duplicate, sibling}, []cfztv1alpha1.RouteStatus{legacy}, PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertHostOrder(t, ingressHostnames(result), []string{owner.Spec.Hostname, sibling.Spec.Hostname, ""})
	if result.Routes[0].Hash != legacy.Hash || result.Routes[0].LastAppliedOrigin == nil || result.Routes[0].LastAppliedOrigin.Host != owner.Spec.Origin.Host {
		t.Fatalf("legacy route was not reconstructed: %+v", result.Routes[0])
	}
}

func TestPlanBlocksReplacementWithoutVerifiedSnapshot(t *testing.T) {
	owner := exposure("owner", testAppHostname, "old.svc", "uid-owner")
	sibling := exposure("sibling", "sibling.example.com", testNewOriginHost, "uid-sibling")
	first, err := Plan([]cfztv1alpha1.CloudflareExposure{owner}, nil, PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	owner.Spec.Origin.Host = testNewOriginHost
	for _, name := range []string{"legacy", "corrupt"} {
		t.Run(name, func(t *testing.T) {
			status := record(first.Routes[0])
			if name == "legacy" {
				status.LastAppliedOrigin = nil
			} else {
				status.LastAppliedOrigin.Host = "different.svc"
			}
			result, err := Plan([]cfztv1alpha1.CloudflareExposure{owner, sibling}, []cfztv1alpha1.RouteStatus{status}, PlanOptions{Invalid: map[types.UID]bool{owner.UID: true}})
			if err == nil || result != nil {
				t.Fatalf("unverified previous origin returned result %+v with error %v", result, err)
			}
		})
	}
}

func httpsOrigin() *cfztv1alpha1.OriginSpec {
	return &cfztv1alpha1.OriginSpec{
		Protocol: "https",
		Host:     "2001:db8::1",
		Port:     8443,
		TLS: &cfztv1alpha1.OriginTLS{
			ServerName:  "origin.example.com",
			CABundleRef: &cfztv1alpha1.CABundleRef{Name: "test-ca"},
		},
		HTTP: &cfztv1alpha1.OriginHTTP{
			HostHeader: "app.example.com:8443",
			HTTP2:      true,
		},
		Timeouts: &cfztv1alpha1.OriginTimeouts{
			Connect:      &metav1.Duration{Duration: 5 * time.Second},
			TLSHandshake: &metav1.Duration{Duration: 7 * time.Second},
		},
	}
}

func withCA(desired *cfztv1alpha1.OriginSpec) *cfztv1alpha1.OriginSpec {
	desired.TLS.CABundleRef = &cfztv1alpha1.CABundleRef{Name: "test-ca"}
	return desired
}

func record(route Route) cfztv1alpha1.RouteStatus {
	return cfztv1alpha1.RouteStatus{
		ExposureUid:       route.ExposureUID,
		Namespace:         route.Namespace,
		Name:              route.Name,
		Hostname:          route.Hostname,
		Hash:              route.Hash,
		SourceHash:        route.SourceHash,
		LastAppliedOrigin: route.LastAppliedOrigin.DeepCopy(),
		CAHash:            route.CAHash,
	}
}

func ingressHostnames(result *Result) []string {
	hosts := make([]string, 0, len(result.Config.Ingress))
	for _, rule := range result.Config.Ingress {
		hosts = append(hosts, rule.Hostname)
	}
	return hosts
}

func assertHostOrder(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("ingress hostnames = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ingress hostnames = %v, want %v", got, want)
		}
	}
}

func assertBefore(t *testing.T, hosts []string, first, second string) {
	t.Helper()
	fi, si := indexOf(hosts, first), indexOf(hosts, second)
	if fi < 0 || si < 0 {
		t.Fatalf("missing host: %q@%d %q@%d in %v", first, fi, second, si, hosts)
	}
	if fi >= si {
		t.Fatalf("%q (idx %d) must precede %q (idx %d) in %v", first, fi, second, si, hosts)
	}
}

func assertRoutesAligned(t *testing.T, result *Result) {
	t.Helper()
	// Routes exclude the trailing catch-all rule; they must line up 1:1 with the
	// emitted ingress rules and carry matching hashes.
	if len(result.Routes) != len(result.Config.Ingress)-1 {
		t.Fatalf("routes = %d, ingress (minus catch-all) = %d", len(result.Routes), len(result.Config.Ingress)-1)
	}
	for i, route := range result.Routes {
		rule := result.Config.Ingress[i]
		if route.Hostname != rule.Hostname {
			t.Fatalf("route[%d] hostname %q != ingress[%d] hostname %q", i, route.Hostname, i, rule.Hostname)
		}
		if route.Hash != HashRule(rule) {
			t.Fatalf("route[%d] hash %q != HashRule(ingress[%d])", i, route.Hash, i)
		}
	}
}

func indexOf(hosts []string, host string) int {
	for i, h := range hosts {
		if h == host {
			return i
		}
	}
	return -1
}

func exposure(name, hostname, host, uid string) cfztv1alpha1.CloudflareExposure {
	return cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: "media", UID: types.UID(uid),
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname:  hostname,
			TunnelRef: cfztv1alpha1.TunnelRef{Name: "homelab"},
			Origin:    &cfztv1alpha1.OriginSpec{Protocol: "http", Host: host, Port: 80},
		},
	}
}

func resultIngressRule(hostname, service string) cloudflare.IngressRule {
	return cloudflare.IngressRule{Hostname: hostname, Service: service}
}
