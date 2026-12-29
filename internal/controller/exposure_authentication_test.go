package controller

import (
	"context"
	"errors"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

const (
	testKanidmName  = "kanidm"
	testOtherIDP    = "other"
	testRouteAuthID = "00000000-0000-4000-8000-000000000003"
)

func testAuthentication(ref cfztv1alpha1.IdentityProviderRef, instant bool) *cfztv1alpha1.AccessAuthentication {
	return &cfztv1alpha1.AccessAuthentication{AllowedIdPs: []cfztv1alpha1.IdentityProviderRef{ref}, InstantAuth: instant}
}

var _ = Describe("Access application authentication admission", func() {
	BeforeEach(func() {
		ensureNamespace(ctx, testDefaultNamespace)
	})

	It("admits a profile with authentication as its only default", func() {
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: "idp-default", Namespace: testDefaultNamespace,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
				Access: &cfztv1alpha1.ExposureProfileAccess{
					Authentication: testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, true),
				},
			},
		}
		Expect(k8sClient.Create(ctx, profile, client.DryRunAll)).To(Succeed())
	})

	It("admits authentication-only prefix overrides", func() {
		exposure := pathAdmissionExposure("idp-routed-admission")
		exposure.Spec.Access = pathAdmissionAccess()
		exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{
			Authentication: testAuthentication(cfztv1alpha1.IdentityProviderRef{UUID: testUUID1}, true),
		}
		Expect(k8sClient.Create(ctx, exposure, client.DryRunAll)).To(Succeed())
		exposure.Spec.Routes[0].Access.Public = true
		expectInvalidPathAdmission(exposure, "public routes cannot configure policies or authentication")
		exposure.Spec.Routes[0].Access.Public = false
		exposure.Spec.Routes[0].Match = cfztv1alpha1.RouteMatch{ExactPath: testNativePathAPIMatch}
		expectInvalidPathAdmission(exposure, "exactPath routes must inherit Access")
	})

	DescribeTable("rejects invalid application authentication", func(auth *cfztv1alpha1.AccessAuthentication, want string) {
		exposure := validAdmissionExposure("invalid-app-authentication")
		exposure.Spec.Access.Applications[0].Authentication = auth
		expectInvalidPathAdmission(exposure, want)
	},
		Entry("empty list", &cfztv1alpha1.AccessAuthentication{AllowedIdPs: []cfztv1alpha1.IdentityProviderRef{}}, "at least 1 items"),
		Entry("no reference", testAuthentication(cfztv1alpha1.IdentityProviderRef{}, false), "exactly one of name or uuid"),
		Entry("both references", testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName, UUID: testUUID1}, false), "exactly one of name or uuid"),
		Entry("duplicate references", &cfztv1alpha1.AccessAuthentication{
			AllowedIdPs: []cfztv1alpha1.IdentityProviderRef{{Name: testKanidmName}, {Name: testKanidmName}},
		}, "Duplicate value"),
		Entry("instant auth with multiple providers", &cfztv1alpha1.AccessAuthentication{
			AllowedIdPs: []cfztv1alpha1.IdentityProviderRef{{Name: testKanidmName}, {UUID: testUUID2}}, InstantAuth: true,
		}, "instantAuth requires exactly one"),
	)
})

func TestRoutedApplicationAuthentication(t *testing.T) {
	exposure := pathAdmissionExposure("routed-authentication")
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: "routed-authentication"}
	exposure.Spec.Access = cfztv1alpha1.AccessSpec{Enabled: true, Policies: pathBindings(testUUID1)}
	exposure.Spec.Access.Authentication = testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, true)
	exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{
		Authentication: testAuthentication(cfztv1alpha1.IdentityProviderRef{UUID: testUUID2}, false),
	}
	exposure.Spec.Routes = append(exposure.Spec.Routes, pathAdmissionRoute(publicPathName, cfztv1alpha1.RouteMatch{PathPrefix: publicPath}))
	exposure.Spec.Routes[1].Access = &cfztv1alpha1.RouteAccessSpec{Public: true}

	fake := cloudflare.NewFake()
	fake.AddIdentityProvider(testUUID1, testKanidmName)
	fake.AddIdentityProvider(testUUID2, testOtherIDP)
	apps, hash, err := routedAccessIntent(t.Context(), nil, fake, exposure)
	if err != nil || len(apps) != 3 {
		t.Fatalf("routed authentication plan = %v, %v", apps, err)
	}
	if got := apps[0]; got.spec.Name != testNativePathAPIName || !slices.Equal(got.input.PolicyUUIDs, []string{testUUID1}) ||
		!accessAuthenticationMatches(got.input.Authentication, &cloudflare.AccessAuthentication{AllowedIdPs: []string{testUUID2}}) {
		t.Fatalf("prefix did not inherit default policies with its own authentication: %#v", got)
	}
	if got := apps[1].input.Authentication; !accessAuthenticationMatches(got, &cloudflare.AccessAuthentication{AllowedIdPs: []string{testUUID1}, InstantAuth: true}) {
		t.Fatalf("hostname authentication = %#v", got)
	}
	if got := apps[2].input; !got.Public || got.Authentication != nil {
		t.Fatalf("public application = %#v", got)
	}
	fingerprint, err := configurationFingerprintFor(exposure, apps)
	if err != nil {
		t.Fatal(err)
	}

	peer := exposure.DeepCopy()
	peer.Spec.Access.Authentication.AllowedIdPs[0] = cfztv1alpha1.IdentityProviderRef{UUID: testUUID1}
	peerApps, peerHash, err := routedAccessIntent(t.Context(), nil, fake, peer)
	if err != nil || hash != peerHash {
		t.Fatalf("equivalent name and UUID settings produced different hashes: %q, %q, %v", hash, peerHash, err)
	}
	peerFingerprint, err := configurationFingerprintFor(peer, peerApps)
	if err != nil || fingerprint != peerFingerprint {
		t.Fatalf("equivalent name and UUID settings produced different fingerprints: %q, %q, %v", fingerprint, peerFingerprint, err)
	}

	fake.RemoveIdentityProvider(testUUID1)
	fake.AddIdentityProvider(testRouteAuthID, testKanidmName)
	movedApps, movedHash, err := routedAccessIntent(t.Context(), nil, fake, exposure)
	if err != nil || movedHash == hash {
		t.Fatalf("replacement provider with identical name produced %q, %v", movedHash, err)
	}
	movedFingerprint, err := configurationFingerprintFor(exposure, movedApps)
	if err != nil || movedFingerprint == fingerprint {
		t.Fatalf("replacement provider with identical name produced fingerprint %q, %v", movedFingerprint, err)
	}

	t.Run("rejects ambiguous names and duplicate resolved aliases", func(t *testing.T) {
		fake.AddIdentityProvider(testUUID1, testKanidmName)
		if _, _, err := routedAccessIntent(t.Context(), nil, fake, exposure); !errors.Is(err, cloudflare.ErrConflict) {
			t.Fatalf("ambiguous name produced %v", err)
		}
		fake.RemoveIdentityProvider(testUUID1)
		both := exposure.DeepCopy()
		both.Spec.Access.Authentication.InstantAuth = false
		both.Spec.Access.Authentication.AllowedIdPs = append(both.Spec.Access.Authentication.AllowedIdPs, cfztv1alpha1.IdentityProviderRef{UUID: testRouteAuthID})
		if _, _, err := routedAccessIntent(t.Context(), nil, fake, both); !errors.Is(err, errIdentityProvidersUnresolved) {
			t.Fatalf("duplicate resolved alias produced %v", err)
		}
	})

	t.Run("rejects inherited public policy", func(t *testing.T) {
		invalid := exposure.DeepCopy()
		invalid.Spec.Routes[0].Match.PathPrefix = publicPath + "/protected"
		if _, _, err := routedAccessIntent(t.Context(), nil, fake, invalid); !errors.Is(err, errAccessApplicationsUnsupported) {
			t.Fatalf("authentication under public route produced %v", err)
		}
	})
}

type failingIdentityProviderClient struct {
	cloudflare.Client
	err error
}

func (c failingIdentityProviderClient) IdentityProviders() cloudflare.IdentityProviders { return c }

func (c failingIdentityProviderClient) Resolve(context.Context, []cloudflare.IdentityProviderRef) ([]string, error) {
	return nil, c.err
}

func TestRoutedIdentityProviderLookupFailures(t *testing.T) {
	exposure := pathAdmissionExposure("routed-authentication-failure")
	exposure.Spec.Access = cfztv1alpha1.AccessSpec{
		Enabled: true, Policies: pathBindings(testUUID1),
		Authentication: testAuthentication(cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, true),
	}
	exposure.UID, exposure.Generation = "published-exposure", 1
	routeHash, err := resolvedExposureRouteHash(t.Context(), nil, exposure, "")
	if err != nil {
		t.Fatal(err)
	}
	status := &exposure.Status.Cloudflare
	status.RoutesAccessReady = true
	status.RoutesAccessHash = "approved-access"
	status.RoutesAccessTunnelID = "published-tunnel"
	status.PublicHostnameRouteHash = routeHash
	status.AccessApplications = []cfztv1alpha1.ExposureAccessApplicationStatus{{Name: fallbackHealthName, AppID: "root-app"}}
	recordRoutedAccessApproval(status, exposure)
	tunnel := &cfztv1alpha1.CloudflareTunnel{
		Spec: cfztv1alpha1.CloudflareTunnelSpec{Dns: cfztv1alpha1.DnsSpec{Manage: true}},
		Status: cfztv1alpha1.CloudflareTunnelStatus{
			TunnelId: status.RoutesAccessTunnelID, IngressDocHash: "published-ingress",
			Routes: []cfztv1alpha1.RouteStatus{{
				ExposureUid: exposure.UID, Namespace: exposure.Namespace, Name: exposure.Name, Hostname: exposure.Spec.Hostname,
				Hash: routeHash, RoutesAccessHash: status.RoutesAccessHash,
				PathOrigins: []cfztv1alpha1.PathOriginStatus{{
					Name: exposure.Spec.Routes[0].Name, Match: exposure.Spec.Routes[0].Match,
					LastAppliedOrigin: exposure.Spec.Routes[0].Origin.DeepCopy(), AccessAppID: "root-app",
				}},
			}},
		},
	}
	for _, tc := range []struct {
		err     error
		blocked bool
	}{
		{err: cloudflare.ErrNotFound, blocked: true},
		{err: cloudflare.ErrConflict, blocked: true},
		{err: cloudflare.ErrInvalid, blocked: true},
		{err: cloudflare.ErrUnavailable},
		{err: cloudflare.ErrRateLimited},
		{err: cloudflare.ErrForbidden},
		{err: context.DeadlineExceeded},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			access, err := currentPathAccess(t.Context(), nil, failingIdentityProviderClient{err: tc.err}, exposure, tunnel, false)
			if !errors.Is(err, tc.err) || access.Blocked != tc.blocked {
				t.Fatalf("path access = %#v with %v, want Blocked = %t with %v", access, err, tc.blocked, tc.err)
			}
		})
	}
}

func TestAccessAuthenticationOwnershipReadback(t *testing.T) {
	auth := &cloudflare.AccessAuthentication{AllowedIdPs: []string{testUUID1}, InstantAuth: true}
	app := cloudflare.AccessApplication{
		Name: testRootName, Domain: "access.example.com", Domains: []string{"access.example.com"}, Authentication: auth,
	}
	want := cloudflare.AccessApplicationInput{Name: app.Name, Domains: app.Domains, Authentication: auth}
	if accessApplicationMatchesDesired(app, want, true) {
		t.Fatal("accepted matching authentication without durable ownership")
	}
	if !accessApplicationMatchesDesired(app, want, false) {
		t.Fatal("direct SDK client would repeatedly update matching authentication")
	}
	app.AuthenticationManaged = true
	if !accessApplicationMatchesDesired(app, want, true) {
		t.Fatal("rejected matching authentication with durable ownership")
	}
}
