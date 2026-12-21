package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

var _ = Describe("Gateway API source admission", func() {
	const (
		gateway         = origin.GatewayKind
		tlsRoute        = origin.TLSRouteKind
		gatewayMode     = cfztv1alpha1.RoutingModeGateway
		backendMode     = cfztv1alpha1.RoutingModeBackend
		http            = testProtocolHTTP
		https           = testHTTPSProtocol
		listenerName    = "public.https"
		backendHostname = "backend.example.com"
		publicHostname  = "public.example.com"
	)

	newExposure := func(kind, mode, protocol string) *cfztv1alpha1.CloudflareExposure {
		exposure := validAdmissionExposure("admission-gateway")
		exposure.Spec.Hostname = ""
		exposure.Spec.Access = cfztv1alpha1.AccessSpec{}
		exposure.Spec.SourceRef = &cfztv1alpha1.SourceRef{
			ApiVersion: origin.HTTPRouteAPIVersion, Kind: kind, Name: "gateway-source",
		}
		exposure.Spec.Origin = &cfztv1alpha1.OriginSpec{Protocol: protocol, RoutingMode: mode}
		return exposure
	}

	BeforeEach(func() {
		ensureNamespace(ctx, testDefaultNamespace)
	})

	DescribeTable("admits supported source and origin combinations", func(kind, mode, protocol string, override func(*cfztv1alpha1.CloudflareExposure)) {
		exposure := newExposure(kind, mode, protocol)
		exposure.Spec.SourceRef.SectionName = listenerName
		if override != nil {
			override(exposure)
		}
		expected := exposure.Spec.DeepCopy()
		Expect(k8sClient.Create(ctx, exposure, client.DryRunAll)).To(Succeed())
		Expect(exposure.Spec.SourceRef).To(Equal(expected.SourceRef))
		Expect(exposure.Spec.Origin).To(Equal(expected.Origin))
		Expect(exposure.Spec.Hostname).To(Equal(expected.Hostname))
	},
		Entry("Gateway listener defaults", gateway, gatewayMode, http, nil),
		Entry("HTTPRoute through a Gateway with an explicit host", testKindHTTPRoute, gatewayMode, https, func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Host = "gateway.example.com"
		}),
		Entry("TLSRoute through a Gateway", tlsRoute, gatewayMode, https, nil),
		Entry("HTTPRoute backend defaults", testKindHTTPRoute, backendMode, http, nil),
		Entry("TLSRoute backend with an explicit target", tlsRoute, backendMode, https, func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Host = backendHostname
			e.Spec.Origin.Port = 8443
		}),
		Entry("Gateway listener with Access and an explicit hostname", gateway, gatewayMode, https, func(e *cfztv1alpha1.CloudflareExposure) {
			initial := validAdmissionExposure(e.Name)
			e.Spec.Hostname = initial.Spec.Hostname
			e.Spec.Access = initial.Spec.Access
		}),
	)

	DescribeTable("rejects unsupported source and origin combinations", func(kind, mode, protocol, wantErr string, override func(*cfztv1alpha1.CloudflareExposure)) {
		exposure := newExposure(kind, mode, protocol)
		if override != nil {
			override(exposure)
		}
		err := k8sClient.Create(ctx, exposure, client.DryRunAll)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring(wantErr)))
	},
		Entry("Gateway without routing mode", gateway, "", http, "require origin.routingMode", nil),
		Entry("TLSRoute without routing mode", tlsRoute, "", https, "require origin.routingMode", nil),
		Entry("Backend with a Gateway", gateway, backendMode, http, "Backend requires an HTTPRoute or TLSRoute", nil),
		Entry("Gateway without protocol", gateway, gatewayMode, "", "origin.protocol is required", nil),
		Entry("Backend without protocol", testKindHTTPRoute, backendMode, "", "origin.protocol is required", nil),
		Entry("TLSRoute with HTTP", tlsRoute, gatewayMode, http, "TLSRoute sources require origin.protocol https", nil),
		Entry("Backend with only origin.host", testKindHTTPRoute, backendMode, http, "requires both origin.host and origin.port", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Host = backendHostname
		}),
		Entry("Backend with only origin.port", tlsRoute, backendMode, https, "requires both origin.host and origin.port", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Port = 8443
		}),
		Entry("Gateway with a wildcard hostname", gateway, gatewayMode, https, "requires a concrete hostname", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Hostname = testWildcardHostname
		}),
		Entry("Gateway with a malformed sectionName", gateway, gatewayMode, https, "spec.sourceRef.sectionName", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef.SectionName = "bad_listener"
		}),
		Entry("Gateway with an unsupported apiVersion", gateway, gatewayMode, https, "sourceRef.apiVersion", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef.ApiVersion = "gateway.networking.k8s.io/v1beta1"
		}),
		Entry("legacy HTTPRoute with a listener sectionName", testKindHTTPRoute, "", http, "require origin.routingMode", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Host = backendHostname
			e.Spec.Origin.Port = 8080
			e.Spec.SourceRef.SectionName = listenerName
		}),
		Entry("legacy HTTPRoute with an incomplete origin", testKindHTTPRoute, "", http, "origin protocol, host, and port are required", nil),
		Entry("standalone origin with a routing mode", "", gatewayMode, http, "requires a Gateway, HTTPRoute, or TLSRoute sourceRef", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef = nil
			e.Spec.Hostname = publicHostname
		}),
		Entry("Service origin with a routing mode", testKindService, gatewayMode, http, "requires a Gateway, HTTPRoute, or TLSRoute sourceRef", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef.ApiVersion = "v1"
			e.Spec.Hostname = publicHostname
		}),
		Entry("Gateway with Access and an omitted hostname", gateway, gatewayMode, https, "access.enabled=true requires spec.hostname", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access = validAdmissionExposure(e.Name).Spec.Access
		}),
	)

	It("allows initial hostname derivation and freezes the hostname and source", func() {
		exposure := newExposure(tlsRoute, gatewayMode, https)
		exposure.Spec.SourceRef.SectionName = listenerName
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, exposure))).To(Succeed()) })

		exposure.Spec.Hostname = publicHostname
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())

		renameHostname := exposure.DeepCopy()
		renameHostname.Spec.Hostname = testChangedHostname
		Expect(k8sClient.Update(ctx, renameHostname)).To(MatchError(ContainSubstring("hostname is immutable")))

		changeListener := exposure.DeepCopy()
		changeListener.Spec.SourceRef.SectionName = "private"
		Expect(k8sClient.Update(ctx, changeListener)).To(MatchError(ContainSubstring("sourceRef is immutable")))
	})
})
