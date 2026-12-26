package controller

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	testNativePathAPIName  = "api"
	testNativePathAPIMatch = "/api"
)

var _ = Describe("Native path admission", func() {
	BeforeEach(func() {
		ensureNamespace(ctx, testDefaultNamespace)
	})

	It("defaults route health participation and admits nested literal paths", func() {
		exposure := pathAdmissionExposure("native-paths")
		exposure.Spec.Access = pathAdmissionAccess()
		exposure.Spec.Routes = append(exposure.Spec.Routes,
			pathAdmissionRoute("nested", cfztv1alpha1.RouteMatch{PathPrefix: "/api/.well-known/a~b-7_0.json"}),
			pathAdmissionRoute("exact", cfztv1alpha1.RouteMatch{ExactPath: "/api/v1"}),
			pathAdmissionRoute("root", cfztv1alpha1.RouteMatch{ExactPath: "/"}),
		)
		exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Policies: exposure.Spec.Access.Policies}
		exposure.Spec.Routes[1].HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		exposure.Spec.Routes[1].RequiredForFailover = new(false)
		Expect(k8sClient.Create(ctx, exposure, client.DryRunAll)).To(Succeed())
		Expect(exposure.Spec.Origin).To(BeNil())
		Expect(exposure.Spec.Routes[0].RequiredForFailover).To(HaveValue(BeTrue()))
		Expect(exposure.Spec.Routes[1].RequiredForFailover).To(HaveValue(BeFalse()))
		Expect(exposure.Spec.Routes[1].HealthCheck.Interval.Duration).To(Equal(15 * time.Second))
	})

	It("admits a complete fallback with its own health check", func() {
		exposure := pathAdmissionExposure("native-path-fallback")
		exposure.Spec.Origin = exposure.Spec.Routes[0].Origin.DeepCopy()
		exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		exposure.Spec.Routes[0].Origin.Protocol = testHTTPSProtocol
		exposure.Spec.Routes[0].Origin.TLS = &cfztv1alpha1.OriginTLS{
			CABundleRef: &cfztv1alpha1.CABundleRef{Name: "origin-ca"},
		}
		Expect(k8sClient.Create(ctx, exposure, client.DryRunAll)).To(Succeed())
		Expect(exposure.Spec.Routes[0].Origin.TLS.CABundleRef.Key).To(Equal(testProfileCAKey))
	})

	It("admits Bypass bindings in routed defaults and prefix policy lists", func() {
		exposure := pathAdmissionExposure("native-path-bypass")
		exposure.Spec.Access = pathAdmissionAccess()
		exposure.Spec.Access.Policies = append(exposure.Spec.Access.Policies, cfztv1alpha1.AccessApplicationPolicyBinding{
			PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: "australia"}, Bypass: true,
		})
		exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Policies: exposure.Spec.Access.Policies}
		Expect(k8sClient.Create(ctx, exposure, client.DryRunAll)).To(Succeed())
		Expect(exposure.Spec.Access.Policies[1].Bypass).To(BeTrue())
		Expect(exposure.Spec.Routes[0].Access.Policies[1].Bypass).To(BeTrue())
	})

	It("rejects Bypass bindings on legacy applications", func() {
		exposure := validAdmissionExposure("legacy-bypass")
		exposure.Spec.Access.Applications[0].Policies[0].Bypass = true
		expectInvalidPathAdmission(exposure, "bypass is only supported in routed Access policies")
	})

	DescribeTable("rejects nonliteral or noncanonical paths", func(match cfztv1alpha1.RouteMatch, want string) {
		exposure := pathAdmissionExposure("invalid-path")
		exposure.Spec.Routes[0].Match = match
		expectInvalidPathAdmission(exposure, want)
	},
		Entry("both match forms", cfztv1alpha1.RouteMatch{PathPrefix: testNativePathAPIMatch, ExactPath: testNativePathAPIMatch}, "exactly one"),
		Entry("neither match form", cfztv1alpha1.RouteMatch{}, "exactly one"),
		Entry("root prefix", cfztv1alpha1.RouteMatch{PathPrefix: "/"}, "pathPrefix"),
		Entry("relative", cfztv1alpha1.RouteMatch{PathPrefix: testNativePathAPIName}, "pathPrefix"),
		Entry("empty segment", cfztv1alpha1.RouteMatch{PathPrefix: "/api//v1"}, "pathPrefix"),
		Entry("trailing slash", cfztv1alpha1.RouteMatch{ExactPath: "/api/"}, "exactPath"),
		Entry("one dot", cfztv1alpha1.RouteMatch{PathPrefix: "/api/./v1"}, "dot segments"),
		Entry("two dots", cfztv1alpha1.RouteMatch{ExactPath: "/api/.."}, "dot segments"),
		Entry("regex", cfztv1alpha1.RouteMatch{PathPrefix: "/api/(.*)"}, "pathPrefix"),
		Entry("query string", cfztv1alpha1.RouteMatch{ExactPath: "/api?version=1"}, "exactPath"),
		Entry("fragment", cfztv1alpha1.RouteMatch{ExactPath: "/api#version"}, "exactPath"),
		Entry("percent escape", cfztv1alpha1.RouteMatch{PathPrefix: "/api%2Fv1"}, "pathPrefix"),
		Entry("non-ASCII", cfztv1alpha1.RouteMatch{PathPrefix: "/café"}, "pathPrefix"),
		Entry("over 128 characters", cfztv1alpha1.RouteMatch{PathPrefix: "/" + strings.Repeat("a", 128)}, "pathPrefix"),
	)

	DescribeTable("rejects conflicting or incomplete routed configurations",
		func(change func(*cfztv1alpha1.CloudflareExposureSpec), want string) {
			exposure := pathAdmissionExposure("invalid-path-exposure")
			change(&exposure.Spec)
			expectInvalidPathAdmission(exposure, want)
		},
		Entry("duplicate route name", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Routes = append(spec.Routes, pathAdmissionRoute(testNativePathAPIName, cfztv1alpha1.RouteMatch{PathPrefix: "/other"}))
		}, "Duplicate value"),
		Entry("duplicate literal path with different match type", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Routes = append(spec.Routes, pathAdmissionRoute("exact", cfztv1alpha1.RouteMatch{ExactPath: testNativePathAPIMatch}))
		}, "route match paths must be unique"),
		Entry("above eight routes", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			for i := range 8 {
				name := fmt.Sprintf("route-%d", i)
				spec.Routes = append(spec.Routes, pathAdmissionRoute(name, cfztv1alpha1.RouteMatch{ExactPath: "/" + name}))
			}
		}, "at most 8 items"),
		Entry("reserved fallback name", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Routes[0].Name = fallbackHealthName
		}, "default is reserved"),
		Entry("wildcard hostname", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Hostname = testWildcardHostname
		}, "routes require a concrete hostname"),
		Entry("Service source", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "v1", Kind: testKindService, Name: "backend"}
		}, "routes and sourceRef are mutually exclusive"),
		Entry("incomplete origin", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Routes[0].Origin.Host = ""
		}, "route origin requires protocol, host, and port"),
		Entry("incomplete fallback", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Origin = &cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP}
		}, "origin protocol, host, and port are required"),
		Entry("fallback health without a fallback", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		}, "spec.healthCheck requires the fallback origin"),
		Entry("route origin routingMode", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Routes[0].Origin.RoutingMode = cfztv1alpha1.RoutingModeGateway
		}, "forbids routingMode"),
		Entry("TLS on an HTTP origin", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Routes[0].Origin.TLS = &cfztv1alpha1.OriginTLS{}
		}, "require HTTPS"),
		Entry("fractional origin timeout", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Routes[0].Origin.Timeouts = &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: 1500 * time.Millisecond}}
		}, "origin.timeouts.connect must be a whole number"),
		Entry("probe timeout above interval", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Routes[0].HealthCheck = &cfztv1alpha1.HealthCheckSpec{Timeout: metav1.Duration{Duration: 16 * time.Second}}
		}, "timeout must not exceed interval"),
		Entry("no Access defaults", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Access.Enabled = true
		}, "requires access.policies"),
		Entry("Access applications", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Access = validAdmissionExposure("old-access-shape").Spec.Access
		}, "routes and access.applications are mutually exclusive"),
		Entry("route overrides with Access disabled", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Public: true}
		}, "overrides require access.enabled=true"),
		Entry("Access override on an exact route", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Access = pathAdmissionAccess()
			spec.Routes[0].Match = cfztv1alpha1.RouteMatch{ExactPath: testNativePathAPIMatch}
			spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Policies: spec.Access.Policies}
		}, "exactPath routes must inherit Access"),
		Entry("Bypass binding without a policy reference", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Access = pathAdmissionAccess()
			spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{Bypass: true}}}
		}, "policyRef requires exactly one"),
		Entry("empty Access override", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Access = pathAdmissionAccess()
			spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{}
		}, "requires either public: true or policies"),
		Entry("ambiguous Access override", func(spec *cfztv1alpha1.CloudflareExposureSpec) {
			spec.Access = pathAdmissionAccess()
			spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Public: true, Policies: spec.Access.Policies}
		}, "requires either public: true or policies"),
	)

	DescribeTable("requires probes on each participating origin for health-based failover", func(failover cfztv1alpha1.FailoverSpec) {
		exposure := pathAdmissionExposure("native-path-failover")
		exposure.Spec.Failover = &failover
		exposure.Spec.Routes[0].HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		exposure.Spec.Routes[0].RequiredForFailover = new(false)
		expectInvalidPathAdmission(exposure, "require at least one participating route or a fallback origin")

		exposure.Spec.Routes[0].RequiredForFailover = nil
		exposure.Spec.Routes = append(exposure.Spec.Routes, pathAdmissionRoute("sibling", cfztv1alpha1.RouteMatch{ExactPath: "/sibling"}))
		expectInvalidPathAdmission(exposure, "require health checks for every participating route and the fallback origin")
		exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: "probe-defaults"}
		Expect(k8sClient.Create(ctx, exposure.DeepCopy(), client.DryRunAll)).To(Succeed())
		exposure.Spec.ProfileRef = nil

		exposure.Spec.Routes[1].RequiredForFailover = new(false)
		Expect(k8sClient.Create(ctx, exposure.DeepCopy(), client.DryRunAll)).To(Succeed())
		exposure.Spec.Origin = exposure.Spec.Routes[0].Origin.DeepCopy()
		expectInvalidPathAdmission(exposure, "require health checks for every participating route and the fallback origin")
		exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		exposure.Spec.Routes[0].RequiredForFailover = new(false)
		Expect(k8sClient.Create(ctx, exposure, client.DryRunAll)).To(Succeed())
	},
		Entry("HealthAware", cfztv1alpha1.FailoverSpec{Group: "path-healthaware", PromotionPolicy: cfztv1alpha1.PromotionHealthAware}),
		Entry("failover health enabled", cfztv1alpha1.FailoverSpec{Group: "path-failover-health", Health: &cfztv1alpha1.FailoverHealthSpec{}}),
	)

	It("allows route edits while retaining routed mode and Access enablement", func() {
		exposure := pathAdmissionExposure("native-path-updates")
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })

		exposure.Spec.Routes[0].Match.PathPrefix = "/v2"
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())

		enabled := exposure.DeepCopy()
		enabled.Spec.Access = pathAdmissionAccess()
		Expect(k8sClient.Update(ctx, enabled, client.DryRunAll)).To(MatchError(ContainSubstring("access.enabled is immutable")))

		single := exposure.DeepCopy()
		single.Spec.Origin = exposure.Spec.Routes[0].Origin.DeepCopy()
		single.Spec.Routes = nil
		Expect(k8sClient.Update(ctx, single, client.DryRunAll)).To(MatchError(ContainSubstring("routes mode is immutable")))
	})
})

func pathAdmissionExposure(name string) *cfztv1alpha1.CloudflareExposure {
	exposure := validAdmissionExposure(name)
	exposure.Spec.Origin = nil
	exposure.Spec.Access = cfztv1alpha1.AccessSpec{}
	exposure.Spec.Routes = []cfztv1alpha1.ExposureRoute{pathAdmissionRoute(testNativePathAPIName, cfztv1alpha1.RouteMatch{PathPrefix: testNativePathAPIMatch})}
	return exposure
}

func pathAdmissionRoute(name string, match cfztv1alpha1.RouteMatch) cfztv1alpha1.ExposureRoute {
	return cfztv1alpha1.ExposureRoute{
		Name:   name,
		Match:  match,
		Origin: cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "backend.internal", Port: 8080},
	}
}

func pathAdmissionAccess() cfztv1alpha1.AccessSpec {
	return cfztv1alpha1.AccessSpec{
		Enabled: true,
		Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
			PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: "trusted-users"},
		}},
	}
}

func expectInvalidPathAdmission(exposure *cfztv1alpha1.CloudflareExposure, want string) {
	err := k8sClient.Create(ctx, exposure, client.DryRunAll)
	Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
	Expect(err).To(MatchError(ContainSubstring(want)))
}
