package controller

import (
	"errors"
	"slices"
	"testing"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

func TestRoutedAccessBypassIntent(t *testing.T) {
	exposure := pathAdmissionExposure("routed-bypass-intent")
	exposure.Spec.Access = cfztv1alpha1.AccessSpec{Enabled: true, Policies: pathBindings(testUUID1)}
	bindings := []cfztv1alpha1.AccessApplicationPolicyBinding{
		{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1}},
		{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID2}},
	}
	exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Policies: bindings}
	before, err := routedAccessHash(t.Context(), nil, exposure)
	if err != nil {
		t.Fatal(err)
	}
	bindings[1].Bypass = true
	desired, after, err := routedAccessIntent(t.Context(), nil, nil, exposure)
	if err != nil || before == after {
		t.Fatalf("marking the same binding as bypass produced %q, %v (original %q)", after, err, before)
	}
	for _, app := range desired {
		if app.spec.Name == exposure.Spec.Routes[0].Name &&
			(!slices.Equal(app.input.PolicyUUIDs, []string{testUUID1, testUUID2}) || !slices.Equal(app.bypassPolicyUUIDs, []string{testUUID2})) {
			t.Fatalf("ordered policies = %v, bypass policies = %v", app.input.PolicyUUIDs, app.bypassPolicyUUIDs)
		}
	}
	bindings[1].PolicyRef.UUID = testUUID1
	if _, err := routedAccessHash(t.Context(), nil, exposure); !errors.Is(err, errAccessApplicationsUnsupported) {
		t.Fatalf("routed access with a duplicate policy = %v", err)
	}
}

func TestRoutedFingerprint(t *testing.T) {
	exposure := pathAdmissionExposure("routed-fingerprint")
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: "routed-fingerprint", PromotionPolicy: cfztv1alpha1.PromotionHealthAware}
	exposure.Spec.Access = pathAdmissionAccess()
	exposure.Spec.Routes[0].HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
	exposure.Spec.Routes = append(exposure.Spec.Routes, pathAdmissionRoute("download", cfztv1alpha1.RouteMatch{PathPrefix: "/download"}))
	exposure.Spec.Routes[1].Access = &cfztv1alpha1.RouteAccessSpec{Public: true}
	exposure.Spec.Routes[1].HealthCheck = &cfztv1alpha1.HealthCheckSpec{}

	apps := []desiredAccessApplication{
		{input: cloudflare.AccessApplicationInput{Domains: []string{exposure.Spec.Hostname}, PolicyUUIDs: []string{testUUID1}},
			canonicalDomains: []string{exposure.Spec.Hostname}},
		{input: cloudflare.AccessApplicationInput{Domains: []string{exposure.Spec.Hostname + "/download"}, Public: true},
			canonicalDomains: []string{exposure.Spec.Hostname + "/download"}},
	}
	fingerprint := func(object *cfztv1alpha1.CloudflareExposure, apps []desiredAccessApplication) string {
		t.Helper()
		hash, err := configurationFingerprintFor(object, apps)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	want := fingerprint(exposure, apps)

	peer := exposure.DeepCopy()
	route := &peer.Spec.Routes[0]
	route.RequiredForFailover = new(true)
	route.Name, route.Origin.Host, route.Origin.Port = "peer-api", "other.internal", 8181
	*route.HealthCheck = route.HealthCheck.Effective()
	slices.Reverse(peer.Spec.Routes)
	reordered := slices.Clone(apps)
	slices.Reverse(reordered)
	if got := fingerprint(peer, reordered); got != want {
		t.Fatalf("equivalent routes fingerprint = %q, want %q", got, want)
	}
	for _, tc := range []struct {
		name string
		edit func(*cfztv1alpha1.CloudflareExposureSpec, []desiredAccessApplication)
	}{
		{"path case", func(s *cfztv1alpha1.CloudflareExposureSpec, _ []desiredAccessApplication) {
			s.Routes[0].Match.PathPrefix = "/API"
		}},
		{"path match type", func(s *cfztv1alpha1.CloudflareExposureSpec, _ []desiredAccessApplication) {
			s.Routes[0].Match = cfztv1alpha1.RouteMatch{ExactPath: testNativePathAPIMatch}
		}},
		{"fallback", func(s *cfztv1alpha1.CloudflareExposureSpec, _ []desiredAccessApplication) {
			s.Origin = s.Routes[0].Origin.DeepCopy()
			s.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		}},
		{"origin TLS", func(s *cfztv1alpha1.CloudflareExposureSpec, _ []desiredAccessApplication) {
			s.Routes[0].Origin.Protocol = testHTTPSProtocol
		}},
		{"probe", func(s *cfztv1alpha1.CloudflareExposureSpec, _ []desiredAccessApplication) {
			s.Routes[0].HealthCheck.HTTPGet.Path = "/different-readiness-check"
		}},
		{"required participation", func(s *cfztv1alpha1.CloudflareExposureSpec, _ []desiredAccessApplication) {
			s.Routes[1].RequiredForFailover = new(false)
		}},
		{"public override", func(s *cfztv1alpha1.CloudflareExposureSpec, targets []desiredAccessApplication) {
			s.Routes[1].Access = &cfztv1alpha1.RouteAccessSpec{Policies: s.Access.Policies}
			targets[1].input.Public = false
			targets[1].input.PolicyUUIDs = []string{testUUID2}
		}},
		{"default policies", func(_ *cfztv1alpha1.CloudflareExposureSpec, targets []desiredAccessApplication) {
			targets[0].input.PolicyUUIDs = []string{testUUID2}
		}},
		{"same default policy marked for Bypass", func(_ *cfztv1alpha1.CloudflareExposureSpec, targets []desiredAccessApplication) {
			targets[0].bypassPolicyUUIDs = []string{testUUID1}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := exposure.DeepCopy()
			targets := slices.Clone(apps)
			tc.edit(&changed.Spec, targets)
			if got := fingerprint(changed, targets); got == want {
				t.Fatalf("changing %s left the fingerprint unchanged", tc.name)
			}
		})
	}
}
