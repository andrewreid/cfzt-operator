package controller

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const (
	testProfileResolverHostname        = "www.example.com"
	testProfileResolverGatewayRevision = "resolver-gateway"
	testProfileResolverCAName          = "roots"
	testProfileResolverServerName      = "resolver-origin.example.com"
)

func TestApplyExposureProfileMergesEffectiveSettings(t *testing.T) {
	exposure, profile := resolverProfileObjects()
	exposure.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{
		ServerName:  testProfileResolverServerName,
		CABundleRef: &cfztv1alpha1.CABundleRef{Name: testProfileResolverCAName},
	}
	exposure.Spec.Origin.Timeouts = &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: 4 * time.Second}}
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{PromotionPolicy: cfztv1alpha1.PromotionHealthAware}
	profile.Spec.Origin = &cfztv1alpha1.ExposureProfileOrigin{
		TLS: &cfztv1alpha1.ExposureProfileTLS{
			CABundleRef: &cfztv1alpha1.CABundleRef{Name: testProfileResolverCAName, Key: testProfileCAKey},
		},
		Timeouts: &cfztv1alpha1.OriginTimeouts{
			Connect:      &metav1.Duration{Duration: 8 * time.Second},
			TLSHandshake: &metav1.Duration{Duration: 12 * time.Second},
		},
	}
	reader := resolverProfileClient(t, profile)
	unmerged := exposure.DeepCopy()
	originalOrigin := exposure.Spec.Origin
	hash, err := applyExposureProfile(t.Context(), reader, exposure, "gateway-revision")
	if err != nil || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(hash) {
		t.Fatalf("apply returned hash=%q, err=%v", hash, err)
	}
	got := exposure.Spec.Origin
	if !reflect.DeepEqual(got, &cfztv1alpha1.OriginSpec{
		Protocol: testHTTPSProtocol, Host: "origin.apps.svc.cluster.local", Port: 8443,
		TLS: &cfztv1alpha1.OriginTLS{
			Verify:      new(true),
			ServerName:  testProfileResolverServerName,
			CABundleRef: &cfztv1alpha1.CABundleRef{Name: testProfileResolverCAName, Key: testProfileCAKey},
		},
		Timeouts: &cfztv1alpha1.OriginTimeouts{
			Connect:      &metav1.Duration{Duration: 4 * time.Second},
			TLSHandshake: &metav1.Duration{Duration: 12 * time.Second},
		},
	}) {
		t.Fatalf("unexpected merged origin: %#v (TLS %#v, timeouts %#v)", got, got.TLS, got.Timeouts)
	}
	defaultCheck := cfztv1alpha1.HealthCheckSpec{}.Effective()
	if !reflect.DeepEqual(exposure.Spec.HealthCheck, &defaultCheck) {
		t.Fatalf("unexpected inherited check: %#v", exposure.Spec.HealthCheck)
	}
	check, err := effectiveProfileHealth(t.Context(), reader, unmerged)
	if err != nil || !reflect.DeepEqual(check, exposure.Spec.HealthCheck) {
		t.Fatalf("health-only merge = %#v, %v", check, err)
	}
	got.Timeouts.Connect.Duration = 9 * time.Second
	got.TLS.CABundleRef.Name = "another"
	if originalOrigin.Timeouts.Connect.Duration != 4*time.Second || originalOrigin.TLS.CABundleRef.Name != testProfileResolverCAName {
		t.Fatal("mutating the effective origin changed the unmerged origin")
	}
}

func TestApplyExposureProfileHealthOverrideReplacesEntireCheck(t *testing.T) {
	exposure, profile := resolverProfileObjects()
	profile.Spec.HealthCheck = &cfztv1alpha1.ExposureProfileHealthCheck{
		HTTPGet: cfztv1alpha1.HTTPGetHealthCheck{
			Path: "/profile-health", ExpectedStatusCodes: []int32{202, 204},
		},
		Interval: metav1.Duration{Duration: 50 * time.Second}, FailureThreshold: 7, SuccessThreshold: 6,
	}
	exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{
		HTTPGet: cfztv1alpha1.HTTPGetHealthCheck{Path: "/inline"},
	}
	want := exposure.Spec.HealthCheck.Effective()
	reader := resolverProfileClient(t, profile)
	if _, err := applyExposureProfile(t.Context(), reader, exposure, ""); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(exposure.Spec.HealthCheck, &want) {
		t.Fatalf("effective check = %#v, want %#v", exposure.Spec.HealthCheck, want)
	}
}

func TestApplyExposureProfileBindsBothSourceRevisions(t *testing.T) {
	exposure, profile := resolverProfileObjects()
	hash := func(source string, profiles ...client.Object) string {
		t.Helper()
		value, err := applyExposureProfile(t.Context(), resolverProfileClient(t, profiles...), exposure.DeepCopy(), source)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := hash(testProfileResolverGatewayRevision, profile)
	if again := hash(testProfileResolverGatewayRevision, profile); again != before {
		t.Fatalf("repeat hash = %q, want %q", again, before)
	}
	if hash("different-gateway", profile) == before {
		t.Fatal("Gateway revision did not change the profile-bound hash")
	}
	next := profile.DeepCopy()
	next.Generation++
	if hash(testProfileResolverGatewayRevision, next) == before {
		t.Fatal("profile generation did not change the profile-bound hash")
	}
	replacement := profile.DeepCopy()
	replacement.UID = "recreated-profile-uid"
	if hash(testProfileResolverGatewayRevision, replacement) == before {
		t.Fatal("profile UID did not change the profile-bound hash")
	}
	exposure.Spec.ProfileRef = nil
	if got, err := applyExposureProfile(t.Context(), nil, exposure, testProfileResolverGatewayRevision); err != nil || got != testProfileResolverGatewayRevision {
		t.Fatalf("no profile returned %q, %v", got, err)
	}
}

func TestApplyExposureProfileRejectsInvalidPolicy(t *testing.T) {
	tls := func() *cfztv1alpha1.ExposureProfileOrigin {
		return &cfztv1alpha1.ExposureProfileOrigin{TLS: &cfztv1alpha1.ExposureProfileTLS{}}
	}
	for _, tc := range []struct {
		name   string
		want   string
		change func(*cfztv1alpha1.CloudflareExposure, *cfztv1alpha1.CloudflareExposureProfile)
	}{
		{"HTTP origin with required TLS", "requires an HTTPS origin", func(e *cfztv1alpha1.CloudflareExposure, p *cfztv1alpha1.CloudflareExposureProfile) {
			e.Spec.Origin.Protocol = origin.DefaultProtocol
			p.Spec.Origin = tls()
		}},
		{"exposure disables verification", "requires TLS verification", func(e *cfztv1alpha1.CloudflareExposure, p *cfztv1alpha1.CloudflareExposureProfile) {
			e.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{Verify: new(false)}
			p.Spec.Origin = tls()
		}},
		{"profile disables verification", "must be true", func(_ *cfztv1alpha1.CloudflareExposure, p *cfztv1alpha1.CloudflareExposureProfile) {
			p.Spec.Origin = tls()
			p.Spec.Origin.TLS.Verify = new(false)
		}},
		{"different CA key", "conflicts with the profile CA", func(e *cfztv1alpha1.CloudflareExposure, p *cfztv1alpha1.CloudflareExposureProfile) {
			e.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: testProfileResolverCAName, Key: "different.pem"}}
			p.Spec.Origin = tls()
			p.Spec.Origin.TLS.CABundleRef = &cfztv1alpha1.CABundleRef{Name: testProfileResolverCAName}
		}},
		{"different CA name", "conflicts with the profile CA", func(e *cfztv1alpha1.CloudflareExposure, p *cfztv1alpha1.CloudflareExposureProfile) {
			e.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: "different-roots"}}
			p.Spec.Origin = tls()
			p.Spec.Origin.TLS.CABundleRef = &cfztv1alpha1.CABundleRef{Name: testProfileResolverCAName}
		}},
		{"HTTP origin with profile TLS handshake timeout", "require HTTPS", func(e *cfztv1alpha1.CloudflareExposure, p *cfztv1alpha1.CloudflareExposureProfile) {
			e.Spec.Origin.Protocol = origin.DefaultProtocol
			p.Spec.Origin = &cfztv1alpha1.ExposureProfileOrigin{Timeouts: &cfztv1alpha1.OriginTimeouts{
				TLSHandshake: &metav1.Duration{Duration: time.Second},
			}}
		}},
		{"HealthAware without check", "effective health check", func(e *cfztv1alpha1.CloudflareExposure, p *cfztv1alpha1.CloudflareExposureProfile) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{PromotionPolicy: cfztv1alpha1.PromotionHealthAware}
			p.Spec.HealthCheck = nil
			p.Spec.Origin = tls()
		}},
		{"Automatic health policy without check", "effective health check", func(e *cfztv1alpha1.CloudflareExposure, p *cfztv1alpha1.CloudflareExposureProfile) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{Health: &cfztv1alpha1.FailoverHealthSpec{}}
			p.Spec.HealthCheck = nil
			p.Spec.Origin = tls()
		}},
		{"invalid profile check with valid inline check", "profile healthCheck", func(e *cfztv1alpha1.CloudflareExposure, p *cfztv1alpha1.CloudflareExposureProfile) {
			e.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
			p.Spec.HealthCheck.HTTPGet.Path = "//foreign.example.com"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exposure, profile := resolverProfileObjects()
			tc.change(exposure, profile)
			before := exposure.DeepCopy()
			hash, err := applyExposureProfile(t.Context(), resolverProfileClient(t, profile), exposure, testProfileResolverGatewayRevision)
			if hash != "" || !errors.Is(err, errInvalidProfile) || !errors.Is(err, origin.ErrInvalidOrigin) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("apply returned %q, %v, want invalid profile mentioning %q", hash, err, tc.want)
			}
			if !reflect.DeepEqual(exposure, before) {
				t.Fatal("invalid profile changed the effective exposure")
			}
		})
	}
}

func TestApplyExposureProfileRequiresBareAccessDomainAndPolicies(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hostname   string
		domains    []cfztv1alpha1.AccessApplicationDomain
		hasAccess  bool
		hasPolicy  bool
		wantReject bool
	}{
		{"disabled Access", testProfileResolverHostname, []cfztv1alpha1.AccessApplicationDomain{testProfileResolverHostname}, false, true, true},
		{"missing explicit hostname", "", nil, true, true, true},
		{"missing application policy", testProfileResolverHostname, []cfztv1alpha1.AccessApplicationDomain{testProfileResolverHostname}, true, false, true},
		{"path target", testProfileResolverHostname, []cfztv1alpha1.AccessApplicationDomain{testProfileResolverHostname + "/private"}, true, true, true},
		{"glob target", testProfileResolverHostname, []cfztv1alpha1.AccessApplicationDomain{testProfileResolverHostname + "/*"}, true, true, true},
		{"foreign target", testProfileResolverHostname, []cfztv1alpha1.AccessApplicationDomain{"foreign-profile.example.net"}, true, true, true},
		{"bare and foreign target", testProfileResolverHostname, []cfztv1alpha1.AccessApplicationDomain{testProfileResolverHostname, "foreign-profile.example.net"}, true, true, true},
		{"duplicate root coverage", testProfileResolverHostname, []cfztv1alpha1.AccessApplicationDomain{testProfileResolverHostname, testProfileResolverHostname + "/*"}, true, true, true},
		{"bare hostname", testProfileResolverHostname, []cfztv1alpha1.AccessApplicationDomain{testProfileResolverHostname, testProfileResolverHostname + "/private"}, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exposure, profile := resolverProfileObjects()
			profile.Spec.RequireAccess = true
			app := cfztv1alpha1.AccessApplicationTarget{Name: "root", Domains: tc.domains}
			if tc.hasPolicy {
				app.Policies = []cfztv1alpha1.AccessApplicationPolicyBinding{
					{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1}},
				}
			}
			exposure.Spec.Hostname = tc.hostname
			exposure.Spec.Access = cfztv1alpha1.AccessSpec{Enabled: tc.hasAccess, Applications: []cfztv1alpha1.AccessApplicationTarget{app}}
			before := exposure.Spec.Access.DeepCopy()
			_, err := applyExposureProfile(t.Context(), resolverProfileClient(t, profile), exposure, "")
			if tc.wantReject && !errors.Is(err, errInvalidProfile) || !tc.wantReject && err != nil {
				t.Fatalf("apply returned %v, want rejection=%t", err, tc.wantReject)
			}
			if !reflect.DeepEqual(&exposure.Spec.Access, before) {
				t.Fatal("profile changed the explicit Access configuration")
			}
		})
	}
}

func TestApplyExposureProfileRequiresCurrentNamedAccessPolicies(t *testing.T) {
	exposure, profile := resolverProfileObjects()
	profile.Spec.RequireAccess = true
	policy := &cfztv1alpha1.CloudflareAccessPolicy{
		Name: "resolver-policy", Generation: 2,
		Status: cfztv1alpha1.CloudflareAccessPolicyStatus{
			PolicyId: testUUID1,
			Conditions: []metav1.Condition{
				{Type: ConditionReady, Status: metav1.ConditionTrue, ObservedGeneration: 2},
			},
		},
	}
	exposure.Spec.Access = cfztv1alpha1.AccessSpec{
		Enabled: true,
		Applications: []cfztv1alpha1.AccessApplicationTarget{
			{
				Name:    "root",
				Domains: []cfztv1alpha1.AccessApplicationDomain{testProfileResolverHostname},
				Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{
					{PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: policy.Name}},
				},
			},
		},
	}
	ctx := t.Context()
	reader := resolverProfileClient(t, profile)
	if _, err := applyExposureProfile(ctx, reader, exposure.DeepCopy(), ""); !errors.Is(err, errInvalidProfile) || !errors.Is(err, errPolicyNotFound) {
		t.Fatalf("missing Access policy returned %v, want invalid profile and policy not found", err)
	}
	stale := policy.DeepCopy()
	stale.Status.Conditions[0].ObservedGeneration--
	if err := reader.Create(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if _, err := applyExposureProfile(ctx, reader, exposure.DeepCopy(), ""); !errors.Is(err, errInvalidProfile) || !errors.Is(err, errPolicyNotReady) {
		t.Fatalf("stale Access policy returned %v, want invalid profile and policy not ready", err)
	}
	stale.Status = policy.Status
	stale.Finalizers = []string{"policy.example.com/hold"}
	if err := reader.Update(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if _, err := applyExposureProfile(ctx, reader, exposure.DeepCopy(), ""); err != nil {
		t.Fatalf("current Access policy returned %v", err)
	}
	transient := apierrors.NewServiceUnavailable("policy read unavailable")
	failingReader := &failedProfileRead{Reader: reader, err: transient, policyOnly: true}
	if _, err := applyExposureProfile(ctx, failingReader, exposure.DeepCopy(), ""); !errors.Is(err, transient) || errors.Is(err, errInvalidProfile) {
		t.Fatalf("transient Access policy read returned %v, want the API error", err)
	}
	if err := reader.Delete(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if _, err := applyExposureProfile(ctx, reader, exposure.DeepCopy(), ""); !errors.Is(err, errInvalidProfile) || !errors.Is(err, errPolicyNotReady) {
		t.Fatalf("deleting Access policy returned %v, want invalid profile and policy not ready", err)
	}
}

func TestEffectiveProfileHealthClassifiesReadFailures(t *testing.T) {
	exposure, profile := resolverProfileObjects()
	exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
	other := profile.DeepCopy()
	other.Namespace = "different-apps"
	deleting := profile.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp, deleting.Finalizers = &now, []string{"profile.example.com/hold"}
	resource := schema.GroupResource{Group: cfztv1alpha1.GroupVersion.Group, Resource: "cloudflareexposureprofiles"}
	unavailable := apierrors.NewServiceUnavailable("retry")
	for _, tc := range []struct {
		name        string
		reader      client.Reader
		wantInvalid bool
	}{
		{"profile in other namespace", resolverProfileClient(t, other), true},
		{"deleting profile", resolverProfileClient(t, deleting), true},
		{"forbidden profile", &failedProfileRead{err: apierrors.NewForbidden(resource, profile.Name, errors.New("denied"))}, true},
		{"transient API error", &failedProfileRead{err: unavailable}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := effectiveProfileHealth(t.Context(), tc.reader, exposure)
			if got != nil || err == nil || errors.Is(err, errInvalidProfile) != tc.wantInvalid || errors.Is(err, origin.ErrInvalidOrigin) != tc.wantInvalid {
				t.Fatalf("health check = %#v, %v, want invalid=%t", got, err, tc.wantInvalid)
			}
			if !tc.wantInvalid && !errors.Is(err, unavailable) {
				t.Fatalf("health check lost the underlying API error: %v", err)
			}
		})
	}
}

func TestResolveExposureCAClassifiesProfileFailures(t *testing.T) {
	exposure, profile := resolverProfileObjects()
	profile.Spec.Origin = &cfztv1alpha1.ExposureProfileOrigin{
		TLS: &cfztv1alpha1.ExposureProfileTLS{
			CABundleRef: &cfztv1alpha1.CABundleRef{Name: testProfileResolverCAName},
		},
	}
	// The merge succeeds without the ConfigMap. The CA consumer resolves it once.
	if _, err := applyExposureProfile(t.Context(), resolverProfileClient(t, profile), exposure, ""); err != nil {
		t.Fatal(err)
	}
	configMaps := schema.GroupResource{Resource: "configmaps"}
	forbidden := apierrors.NewForbidden(configMaps, testProfileResolverCAName, errors.New("denied"))
	unavailable := apierrors.NewServiceUnavailable("retry")
	for _, tc := range []struct {
		name        string
		cause       error
		wantInvalid bool
	}{
		{"missing", apierrors.NewNotFound(configMaps, testProfileResolverCAName), true},
		{"forbidden", forbidden, true},
		{"transient", unavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &failedProfileRead{err: tc.cause}
			_, _, err := resolveExposureCA(t.Context(), reader, exposure)
			if reader.reads != 1 || !errors.Is(err, tc.cause) || errors.Is(err, errInvalidProfile) != tc.wantInvalid ||
				errors.Is(err, origin.ErrInvalidOrigin) != tc.wantInvalid {
				t.Fatalf("resolved CA with %d reads and error %v, want invalid=%t", reader.reads, err, tc.wantInvalid)
			}
		})
	}
	if err := classifyProfileCAError(nil); err != nil {
		t.Fatalf("successful profile CA resolution produced %v", err)
	}
	exposure.Spec.ProfileRef = nil
	if _, _, err := resolveExposureCA(t.Context(), &failedProfileRead{err: forbidden}, exposure); !errors.Is(err, forbidden) || errors.Is(err, origin.ErrInvalidOrigin) {
		t.Fatalf("legacy forbidden CA read returned %v", err)
	}
}

func resolverProfileObjects() (*cfztv1alpha1.CloudflareExposure, *cfztv1alpha1.CloudflareExposureProfile) {
	exposure := &cfztv1alpha1.CloudflareExposure{
		Name: "site", Namespace: "apps",
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname:   testProfileResolverHostname,
			Origin:     &cfztv1alpha1.OriginSpec{Protocol: testHTTPSProtocol, Host: "origin.apps.svc.cluster.local", Port: 8443},
			ProfileRef: &cfztv1alpha1.ExposureProfileRef{Name: "defaults"},
		},
	}
	profile := &cfztv1alpha1.CloudflareExposureProfile{
		Namespace: exposure.Namespace, Name: exposure.Spec.ProfileRef.Name, UID: "defaults-uid", Generation: 1,
		Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
			HealthCheck: &cfztv1alpha1.ExposureProfileHealthCheck{},
		},
	}
	return exposure, profile
}

func resolverProfileClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := cfztv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

type failedProfileRead struct {
	client.Reader
	err        error
	reads      int
	policyOnly bool
}

func (r *failedProfileRead) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, policy := object.(*cfztv1alpha1.CloudflareAccessPolicy); r.policyOnly && !policy {
		return r.Reader.Get(ctx, key, object, opts...)
	}
	r.reads++
	return r.err
}

func TestApplyExposureProfileToNativeRoutes(t *testing.T) {
	exposure, profile := resolverProfileObjects()
	exposure.Spec.Origin = nil
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{PromotionPolicy: cfztv1alpha1.PromotionHealthAware}
	exposure.Spec.Routes = []cfztv1alpha1.ExposureRoute{
		pathAdmissionRoute(testNativePathAPIName, cfztv1alpha1.RouteMatch{PathPrefix: testNativePathAPIMatch}),
		pathAdmissionRoute("root", cfztv1alpha1.RouteMatch{ExactPath: "/"}),
	}
	exposure.Spec.Routes[1].HealthCheck = &cfztv1alpha1.HealthCheckSpec{HTTPGet: cfztv1alpha1.HTTPGetHealthCheck{Path: "/inline-root"}}
	profile.Spec.Origin = &cfztv1alpha1.ExposureProfileOrigin{Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: 4 * time.Second}}}
	profile.Spec.HealthCheck = &cfztv1alpha1.ExposureProfileHealthCheck{HTTPGet: cfztv1alpha1.HTTPGetHealthCheck{Path: "/profile-check"}}

	withoutDefaultProbe := profile.DeepCopy()
	withoutDefaultProbe.Spec.HealthCheck = nil
	withoutDefaultReader := resolverProfileClient(t, withoutDefaultProbe)
	missing := exposure.DeepCopy()
	if _, err := applyExposureProfile(t.Context(), withoutDefaultReader, missing, ""); !errors.Is(err, errInvalidProfile) || !strings.Contains(err.Error(), "for route") {
		t.Fatalf("missing participating route probe returned %v", err)
	}
	missing.Spec.Routes[0].RequiredForFailover = new(false)
	if _, err := applyExposureProfile(t.Context(), withoutDefaultReader, missing, ""); err != nil {
		t.Fatalf("optional route without a probe invalidated the profile: %v", err)
	}
	missing.Spec.Origin = missing.Spec.Routes[0].Origin.DeepCopy()
	if _, err := applyExposureProfile(t.Context(), withoutDefaultReader, missing, ""); !errors.Is(err, errInvalidProfile) || !strings.Contains(err.Error(), "fallback origin") {
		t.Fatalf("missing fallback probe returned %v", err)
	}

	if _, err := applyExposureProfile(t.Context(), resolverProfileClient(t, profile), exposure, ""); err != nil {
		t.Fatal(err)
	}
	if exposure.Spec.Origin != nil || exposure.Spec.HealthCheck != nil {
		t.Fatal("profile synthesized a fallback origin or health check")
	}
	for i, want := range []string{"/profile-check", "/inline-root"} {
		route := &exposure.Spec.Routes[i]
		if route.HealthCheck.HTTPGet.Path != want || route.Origin.Timeouts.Connect.Duration != 4*time.Second {
			t.Fatalf("profile produced unexpected effective origin or probe for %s", route.Name)
		}
	}

	profile.Spec.RequireAccess = true
	exposure.Spec.Access = pathAdmissionAccess()
	exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Public: true}
	if _, err := applyExposureProfile(t.Context(), resolverProfileClient(t, profile), exposure, ""); !errors.Is(err, errInvalidProfile) || !strings.Contains(err.Error(), "requires Access for route") {
		t.Fatalf("profile requiring Access admitted a public route: %v", err)
	}
}
