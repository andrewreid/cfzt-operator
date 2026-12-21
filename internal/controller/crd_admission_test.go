package controller

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const testHTTPSProtocol = "https"

var _ = Describe("CRD admission", func() {
	const initialFailoverGroup = "original"
	const immutableFailoverMembership = "failover membership is immutable"
	const httpsRequired = "require HTTPS"

	BeforeEach(func() {
		ensureNamespace(ctx, testDefaultNamespace)
	})

	for _, tc := range []struct {
		name    string
		object  client.Object
		wantErr string
		check   func(client.Object)
	}{
		{"accepts a valid CloudflareTunnel", validAdmissionTunnel("valid-tunnel"), "", nil},
		{"accepts registry ports in cloudflared.image", tunnelWith("valid-registry-port-image", func(t *cfztv1alpha1.CloudflareTunnel) {
			t.Spec.Cloudflared.Image = "registry.local:5000/cloudflared:2025.1.0"
		}), "", nil},
		{"rejects cloudflared.image latest tag", tunnelWith("cel-latest-image", func(t *cfztv1alpha1.CloudflareTunnel) {
			t.Spec.Cloudflared.Image = "cloudflare/cloudflared:latest"
		}), "cloudflared.image must not use the :latest tag", nil},
		{"defaults typed CloudflareTunnel nested settings", tunnelWith("defaulted-tunnel", func(t *cfztv1alpha1.CloudflareTunnel) {
			t.Spec.Cloudflared = cfztv1alpha1.CloudflaredSpec{}
		}), "", func(obj client.Object) {
			t := obj.(*cfztv1alpha1.CloudflareTunnel)
			Expect(t.Spec.Cloudflared.Namespace).To(Equal(testCredsNamespace))
			Expect(t.Spec.Dns.Manage).To(BeTrue())
			Expect(t.Spec.CredentialsSecretRef.Keys.AccountId).To(Equal(testAccountIDKey))
			Expect(t.Spec.CredentialsSecretRef.Keys.CoordinatorToken).To(Equal(testCoordinatorTokenKey))
		}},
		{"defaults YAML-shaped CloudflareTunnel nested settings", yamlDefaultedTunnel("yaml-defaulted-tunnel"), "", func(client.Object) {
			created := &cfztv1alpha1.CloudflareTunnel{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "yaml-defaulted-tunnel"}, created)).To(Succeed())
			Expect(created.Spec.Cloudflared.Namespace).To(Equal(testCredsNamespace))
			Expect(created.Spec.Dns.Manage).To(BeTrue())
			Expect(created.Spec.CredentialsSecretRef.Keys.AccountId).To(Equal(testAccountIDKey))
			Expect(created.Spec.CredentialsSecretRef.Keys.CoordinatorToken).To(Equal(testCoordinatorTokenKey))
		}},
		{"accepts a valid CloudflareExposure", validAdmissionExposure("valid-exposure"), "", nil},
		{"rejects invalid exposure hostname", exposureWith("bad-hostname", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Hostname = "Bad_Host"
		}), exposureIndexHostname, nil},
		// Wildcard hostname accept/reject truth-table (issue #13). Access is
		// disabled so only spec.hostname pattern/length validation is exercised.
		{"accepts plain two-label hostname", wildcardHostnameExposure("wc-plain", testZoneName), "", assertExposureHostname("wc-plain", testZoneName)},
		{"accepts single-leading-label wildcard", wildcardHostnameExposure("wc-leading", testWildcardHostname), "", assertExposureHostname("wc-leading", testWildcardHostname)},
		{"accepts deep wildcard hostname", wildcardHostnameExposure("wc-deep", "*.foo.example.com"), "", assertExposureHostname("wc-deep", "*.foo.example.com")},
		{"accepts 63-char label hostname", wildcardHostnameExposure("wc-label63", label63Hostname()), "", assertExposureHostname("wc-label63", label63Hostname())},
		{"rejects bare wildcard", wildcardHostnameExposure("wc-bare", "*"), exposureIndexHostname, nil},
		{"rejects wildcard single-label domain", wildcardHostnameExposure("wc-tld", "*.com"), exposureIndexHostname, nil},
		{"rejects wildcard without dot separator", wildcardHostnameExposure("wc-nodot", "*example.com"), exposureIndexHostname, nil},
		{"rejects mid-label wildcard", wildcardHostnameExposure("wc-mid", "foo.*.example.com"), exposureIndexHostname, nil},
		{"rejects trailing wildcard label", wildcardHostnameExposure("wc-trailing", "foo.*"), exposureIndexHostname, nil},
		{"rejects double wildcard", wildcardHostnameExposure("wc-double", "**.example.com"), exposureIndexHostname, nil},
		{"rejects uppercase hostname", wildcardHostnameExposure("wc-upper", "Example.com"), exposureIndexHostname, nil},
		{"rejects trailing-dot hostname", wildcardHostnameExposure("wc-dot", "example.com."), exposureIndexHostname, nil},
		{"rejects 64-char label hostname", wildcardHostnameExposure("wc-label64", label64Hostname()), exposureIndexHostname, nil},
		{"rejects exposure origin port out of range", exposureWith("bad-port", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Port = 70000
		}), "spec.origin.port", nil},
		{"accepts HTTPS origin settings and defaults the CA bundle key", exposureWith("https-origin-settings", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin = &cfztv1alpha1.OriginSpec{
				Protocol: testHTTPSProtocol, Host: "2001:db8::10", Port: 443,
				TLS: &cfztv1alpha1.OriginTLS{
					ServerName: "gateway.internal", CABundleRef: &cfztv1alpha1.CABundleRef{Name: "origin-roots"},
				},
				HTTP: &cfztv1alpha1.OriginHTTP{HostHeader: "[2001:db8::10]:443", HTTP2: true},
				Timeouts: &cfztv1alpha1.OriginTimeouts{
					Connect: &metav1.Duration{Duration: time.Second}, TLSHandshake: &metav1.Duration{Duration: time.Hour},
				},
			}
		}), "", func(obj client.Object) {
			created := obj.(*cfztv1alpha1.CloudflareExposure)
			Expect(created.Spec.Origin.TLS.CABundleRef.Key).To(Equal("ca.crt"))
			Expect(created.Spec.Origin.TLS.Verify).To(BeNil())
		}},
		{"accepts origin options on a Service exposure with missing defaults", exposureWith("service-origin-options", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "v1", Kind: testKindService, Name: testJellyfinName}
			e.Spec.Origin = &cfztv1alpha1.OriginSpec{
				HTTP:     &cfztv1alpha1.OriginHTTP{HostHeader: "backend.internal:8080"},
				Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: 3 * time.Second}},
			}
		}), "", nil},
		{"rejects TLS settings when the Service origin protocol defaults to HTTP", exposureWith("service-implicit-http-tls", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "v1", Kind: testKindService, Name: testJellyfinName}
			e.Spec.Origin = &cfztv1alpha1.OriginSpec{TLS: &cfztv1alpha1.OriginTLS{ServerName: "backend.internal"}}
		}), httpsRequired, nil},
		{"rejects a URL in origin.host", exposureWith("origin-url", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Host = "http://backend.internal"
		}), "spec.origin.host", nil},
		{"rejects a hostname with a port in origin.host", exposureWith("origin-host-port", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Host = "backend.internal:443"
		}), "spec.origin.host", nil},
		{"rejects HTTP2 for an HTTP origin", exposureWith("http2-over-http", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.HTTP = &cfztv1alpha1.OriginHTTP{HTTP2: true}
		}), httpsRequired, nil},
		{"rejects a TLS handshake timeout for an HTTP origin", exposureWith("tls-handshake-over-http", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Timeouts = &cfztv1alpha1.OriginTimeouts{TLSHandshake: &metav1.Duration{Duration: time.Second}}
		}), httpsRequired, nil},
		{"rejects a CA reference with verification disabled", exposureWith("ca-without-verification", func(e *cfztv1alpha1.CloudflareExposure) {
			verify := false
			e.Spec.Origin.Protocol = testHTTPSProtocol
			e.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{
				Verify: &verify, CABundleRef: &cfztv1alpha1.CABundleRef{Name: "origin-roots"},
			}
		}), "origin.tls.caBundleRef requires TLS verification", nil},
		{"rejects an IP address as TLS server name", exposureWith("origin-sni-ip", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Protocol = testHTTPSProtocol
			e.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{ServerName: "192.0.2.1"}
		}), "origin.tls.serverName must be a DNS hostname", nil},
		{"rejects a fractional origin timeout", exposureWith("fractional-origin-timeout", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Timeouts = &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: time.Second + time.Nanosecond}}
		}), "origin.timeouts.connect must be a whole number", nil},
		{"rejects an origin timeout exceeding one hour", exposureWith("long-origin-timeout", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Origin.Timeouts = &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: time.Hour + time.Second}}
		}), "origin.timeouts.connect must be a whole number", nil},
		{"rejects access enabled without applications", exposureWith("missing-apps", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.Applications = nil
		}), "access.enabled=true requires spec.hostname and access.applications[]", nil},
		{"rejects removed top-level access policyRef", exposureWith("policyref-removed", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.PolicyRef = &cfztv1alpha1.AccessPolicyRef{UUID: testUUID2}
		}), "access.policyRef was removed in v1alpha1; use access.applications[]", nil},
		{"accepts nested applications without removed top-level policyRef", exposureWith("policyref-absent", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.PolicyRef = nil
		}), "", func(obj client.Object) {
			created := obj.(*cfztv1alpha1.CloudflareExposure)
			Expect(created.Spec.Access.PolicyRef).To(BeNil())
			Expect(created.Spec.Access.Applications).To(HaveLen(1))
		}},
		{"accepts access policy UUID alone", exposureWith("policyref-uuid-alone", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.Applications[0].Policies[0].PolicyRef = cfztv1alpha1.AccessPolicyRef{UUID: testUUID2}
		}), "", nil},
		{"accepts access policy name alone", exposureWith("policyref-name-alone", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.Applications[0].Policies[0].PolicyRef = cfztv1alpha1.AccessPolicyRef{Name: "family-only"}
		}), "", nil},
		{"rejects access policy UUID and name together", exposureWith("policyref-both", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.Applications[0].Policies[0].PolicyRef = cfztv1alpha1.AccessPolicyRef{UUID: "00000000-0000-4000-8000-000000000003", Name: "family-only"}
		}), "policyRef requires exactly one of uuid or name", nil},
		{"rejects empty access policy reference when enabled", exposureWith("policyref-neither", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.Applications[0].Policies[0].PolicyRef = cfztv1alpha1.AccessPolicyRef{}
		}), "policyRef requires exactly one of uuid or name", nil},
		{"rejects access application domain outside hostname", exposureWith("bad-app-domain", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.Applications[0].Domains = []cfztv1alpha1.AccessApplicationDomain{"other.example.com"}
		}), "access.applications[].domains", nil},
		{"accepts duplicate canonical access coverage within one app for controller-side validation", exposureWith("same-app-canonical-duplicate", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.Applications[0].Domains = append(e.Spec.Access.Applications[0].Domains, cfztv1alpha1.AccessApplicationDomain(e.Spec.Hostname+"/*"))
		}), "", nil},
		{"accepts duplicate canonical access coverage across apps for controller-side validation", exposureWith("cross-app-canonical-duplicate", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.Applications = append(e.Spec.Access.Applications, cfztv1alpha1.AccessApplicationTarget{
				Name:    "wildcard",
				Domains: []cfztv1alpha1.AccessApplicationDomain{cfztv1alpha1.AccessApplicationDomain(e.Spec.Hostname + "/*")},
				Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
					PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1},
				}},
			})
		}), "", nil},
		{"accepts root and specific path access coverage", exposureWith("path-access-coverage", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Access.Applications = append(e.Spec.Access.Applications, cfztv1alpha1.AccessApplicationTarget{
				Name:    "path",
				Domains: []cfztv1alpha1.AccessApplicationDomain{cfztv1alpha1.AccessApplicationDomain(e.Spec.Hostname + "/alerts-*")},
				Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
					PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1},
				}},
			})
		}), "", nil},
		{"accepts Service sourceRef without origin", exposureWith("service-source", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "v1", Kind: testKindService, Name: testJellyfinName}
			e.Spec.Origin = nil
		}), "", nil},
		{"accepts HTTPRoute sourceRef without hostname", exposureWith("httproute-source", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "gateway.networking.k8s.io/v1", Kind: testKindHTTPRoute, Name: testJellyfinName}
			e.Spec.Hostname = ""
			e.Spec.Access.Enabled = false
			e.Spec.Access.Applications = nil
		}), "", nil},
		{"rejects missing hostname without HTTPRoute sourceRef", exposureWith("missing-hostname", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Hostname = ""
		}), "hostname is required", nil},
		{"rejects unsupported Service sourceRef apiVersion", exposureWith("bad-service-apiversion", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "apps/v1", Kind: testKindService, Name: testJellyfinName}
			e.Spec.Origin = nil
		}), "sourceRef.apiVersion", nil},
		{"rejects unsupported HTTPRoute sourceRef apiVersion", exposureWith("bad-httproute-apiversion", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "gateway.networking.k8s.io/v1beta1", Kind: testKindHTTPRoute, Name: testJellyfinName}
			e.Spec.Hostname = ""
		}), "sourceRef.apiVersion", nil},
		{"accepts a valid CloudflareAccessPolicy", validAdmissionPolicy("valid-policy"), "", nil},
		{"rejects invalid Access policy decision", policyWith("bad-decision", func(p *cfztv1alpha1.CloudflareAccessPolicy) {
			p.Spec.Decision = "maybe"
		}), "spec.decision", nil},
		{"rejects Access rule with two fields set", policyWith("two-fields", func(p *cfztv1alpha1.CloudflareAccessPolicy) {
			p.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{Email: testEmail, EmailDomain: testZoneName}}
		}), testExactlyOneOf, nil},
		{"rejects Access rule with zero fields set", policyWith("zero-fields", func(p *cfztv1alpha1.CloudflareAccessPolicy) {
			p.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{}}
		}), testExactlyOneOf, nil},
		{"rejects Access rule everyone false", everyoneFalsePolicy("everyone-false"), testExactlyOneOf, nil},
		{"rejects empty Access policy rules", policyWith("empty-rules", func(p *cfztv1alpha1.CloudflareAccessPolicy) {
			p.Spec.Rules = cfztv1alpha1.AccessRules{}
		}), "at least one item", nil},
		{"rejects invalid sessionDuration", policyWith("bad-session", func(p *cfztv1alpha1.CloudflareAccessPolicy) {
			p.Spec.SessionDuration = "24hr"
		}), "spec.sessionDuration", nil},
		{"rejects missing Access policy credentials namespace", policyWith("missing-ns", func(p *cfztv1alpha1.CloudflareAccessPolicy) {
			p.Spec.CredentialsSecretRef.Namespace = ""
		}), "credentialsSecretRef.namespace", nil},
		{"rejects missing Access policy decision", policyWith("missing-decision", func(p *cfztv1alpha1.CloudflareAccessPolicy) {
			p.Spec.Decision = ""
		}), "spec.decision", nil},
		{"accepts valid CloudflareTunnelRoute IPv4", validAdmissionRoute("valid-route-v4"), "", nil},
		{"accepts valid CloudflareTunnelRoute IPv6", routeWith("valid-route-v6", func(r *cfztv1alpha1.CloudflareTunnelRoute) {
			r.Spec.Network = "fd00::/64"
			r.Spec.VirtualNetworkId = ""
		}), "", nil},
		{"accepts CloudflareTunnelRoute explicit empty VNet", routeWith("valid-route-empty-vnet", func(r *cfztv1alpha1.CloudflareTunnelRoute) {
			r.Spec.VirtualNetworkId = ""
		}), "", nil},
		{"rejects invalid CloudflareTunnelRoute CIDR", routeWith("bad-route-ipv6", func(r *cfztv1alpha1.CloudflareTunnelRoute) {
			r.Spec.Network = "not-a-cidr"
		}), "spec.network", nil},
		{"rejects invalid CloudflareTunnelRoute VNet UUID", routeWith("bad-route-vnet", func(r *cfztv1alpha1.CloudflareTunnelRoute) {
			r.Spec.VirtualNetworkId = "not-a-uuid"
		}), "virtualNetworkId", nil},
		{"rejects overlong CloudflareTunnelRoute comment", routeWith("bad-route-comment", func(r *cfztv1alpha1.CloudflareTunnelRoute) {
			r.Spec.Comment = "12345678901234567890123456789012345"
		}), "comment", nil},
		{"accepts a valid CloudflareExposure failover block", exposureWith("failover-valid", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: testFailoverExposureName, LeaseSeconds: 60}
		}), "", nil},
		{"defaults failover.leaseSeconds when omitted", failoverYAMLExposure("failover-default-lease", testFailoverExposureName), "", func(client.Object) {
			created := &cfztv1alpha1.CloudflareExposure{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "failover-default-lease", Namespace: testDefaultNamespace}, created)).To(Succeed())
			Expect(created.Spec.Failover).NotTo(BeNil())
			Expect(created.Spec.Failover.LeaseSeconds).To(Equal(int32(60)))
		}},
		{"rejects failover.group below MinLength", exposureWith("failover-short-group", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: "ab"}
		}), exposureIndexFailoverGroup, nil},
		{"rejects failover.group with invalid characters", exposureWith("failover-bad-group", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: "Jelly_Fin"}
		}), exposureIndexFailoverGroup, nil},
		{"rejects failover block missing group", failoverYAMLExposure("failover-missing-group", ""), exposureIndexFailoverGroup, nil},
		{"rejects failover.leaseSeconds below minimum", exposureWith("failover-lease-low", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: testFailoverExposureName, LeaseSeconds: 10}
		}), "spec.failover.leaseSeconds", nil},
		{"rejects failover.leaseSeconds above maximum", exposureWith("failover-lease-high", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: testFailoverExposureName, LeaseSeconds: 601}
		}), "spec.failover.leaseSeconds", nil},
	} {
		It(tc.name, func() {
			err := k8sClient.Create(ctx, tc.object)
			if tc.wantErr != "" {
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(tc.wantErr))
				return
			}
			Expect(err).NotTo(HaveOccurred())
			if tc.check != nil {
				tc.check(tc.object)
			}
			Expect(k8sClient.Delete(ctx, tc.object)).To(Succeed())
		})
	}

	for _, tc := range []struct {
		name    string
		object  client.Object
		mutate  func(client.Object)
		wantErr string
	}{
		{"rejects CloudflareTunnel tunnelName update", validAdmissionTunnel("immutable-tunnel-name"), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareTunnel).Spec.TunnelName = "renamed-tunnel"
		}, "tunnelName is immutable"},
		{"allows first HTTPRoute-derived hostname write", exposureWith("httproute-hostname-default", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "gateway.networking.k8s.io/v1", Kind: testKindHTTPRoute, Name: testJellyfinName}
			e.Spec.Hostname = ""
			e.Spec.Access.Enabled = false
			e.Spec.Access.Applications = nil
		}), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareExposure).Spec.Hostname = "derived.example.com"
		}, ""},
		{"rejects CloudflareExposure hostname update", validAdmissionExposure("immutable-hostname"), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareExposure).Spec.Hostname = testChangedHostname
		}, "hostname is immutable"},
		{"rejects adding failover membership", validAdmissionExposure("immutable-failover-add"), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareExposure).Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: initialFailoverGroup}
		}, immutableFailoverMembership},
		{"rejects removing failover membership", exposureWith("immutable-failover-remove", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: initialFailoverGroup}
		}), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareExposure).Spec.Failover = nil
		}, immutableFailoverMembership},
		{"rejects changing failover group", exposureWith("immutable-failover-group", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: initialFailoverGroup}
		}), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareExposure).Spec.Failover.Group = "updated"
		}, immutableFailoverMembership},
		{"allows changes to failover lease and policy", exposureWith("mutable-failover-settings", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.Failover = &cfztv1alpha1.FailoverSpec{Group: initialFailoverGroup, LeaseSeconds: 60}
		}), func(obj client.Object) {
			settings := obj.(*cfztv1alpha1.CloudflareExposure).Spec.Failover
			settings.LeaseSeconds = 90
			settings.PromotionPolicy = cfztv1alpha1.PromotionManual
		}, ""},
		{"rejects CloudflareExposure tunnelRef update", validAdmissionExposure("immutable-tunnelref"), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareExposure).Spec.TunnelRef.Name = "other-tunnel"
		}, "tunnelRef.name is immutable"},
		{"rejects CloudflareExposure sourceRef update", exposureWith("immutable-sourceref", func(e *cfztv1alpha1.CloudflareExposure) {
			e.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: "v1", Kind: testKindService, Name: testJellyfinName}
			e.Spec.Origin = nil
		}), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareExposure).Spec.SourceRef.Name = "other-service"
		}, "sourceRef is immutable"},
		{"rejects CloudflareAccessPolicy policyName update", policyWith("immutable-policy-name", func(p *cfztv1alpha1.CloudflareAccessPolicy) {
			p.Spec.PolicyName = "family-only-cfzt"
		}), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareAccessPolicy).Spec.PolicyName = "other-family-cfzt"
		}, "policyName is immutable"},
		{"rejects CloudflareTunnelRoute tunnelRef update", validAdmissionRoute("immutable-route-tunnel"), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareTunnelRoute).Spec.TunnelRef.Name = "other"
		}, "tunnelRef.name is immutable"},
		{"rejects CloudflareTunnelRoute VNet clearing", validAdmissionRoute("immutable-route-vnet-clear"), func(obj client.Object) {
			obj.(*cfztv1alpha1.CloudflareTunnelRoute).Spec.VirtualNetworkId = ""
		}, "virtualNetworkId cannot be cleared once set"},
	} {
		It(tc.name, func() {
			Expect(k8sClient.Create(ctx, tc.object)).To(Succeed())
			tc.mutate(tc.object)
			err := k8sClient.Update(ctx, tc.object)
			if tc.wantErr == "" {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(tc.wantErr))
			}
			Expect(k8sClient.Delete(ctx, tc.object)).To(Succeed())
		})
	}
})

func validAdmissionTunnel(name string) *cfztv1alpha1.CloudflareTunnel {
	return &cfztv1alpha1.CloudflareTunnel{
		Name: name,
		Spec: cfztv1alpha1.CloudflareTunnelSpec{
			CredentialsSecretRef: cfztv1alpha1.CredentialsSecretRef{Name: testCredsSecretName},
			TunnelName:           "homelab-rke2",
			Dns:                  cfztv1alpha1.DnsSpec{Manage: true},
			Cloudflared:          cfztv1alpha1.CloudflaredSpec{Namespace: testCredsNamespace, Image: "cloudflare/cloudflared:2025.1.0"},
		},
	}
}

func tunnelWith(name string, mutate func(*cfztv1alpha1.CloudflareTunnel)) *cfztv1alpha1.CloudflareTunnel {
	obj := validAdmissionTunnel(name)
	mutate(obj)
	return obj
}

func yamlDefaultedTunnel(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		testKeyAPIVersion: testCfztAPIVersion,
		testKeyKind:       "CloudflareTunnel",
		testKeyMetadata:   map[string]any{testKeyName: name},
		testKeySpec: map[string]any{
			"credentialsSecretRef": map[string]any{testKeyName: testCredsSecretName},
			"tunnelName":           "homelab-rke2",
		},
	}}
}

func validAdmissionExposure(name string) *cfztv1alpha1.CloudflareExposure {
	return &cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: testDefaultNamespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname:  name + ".example.com",
			TunnelRef: cfztv1alpha1.TunnelRef{Name: testTunnelName},
			Origin:    &cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "jellyfin.default.svc.cluster.local", Port: 8096},
			Access: cfztv1alpha1.AccessSpec{
				Enabled: true,
				Applications: []cfztv1alpha1.AccessApplicationTarget{{
					Name:    testRootName,
					Domains: []cfztv1alpha1.AccessApplicationDomain{cfztv1alpha1.AccessApplicationDomain(name + ".example.com")},
					Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
						PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1},
					}},
				}},
			},
		},
	}
}

func exposureWith(name string, mutate func(*cfztv1alpha1.CloudflareExposure)) *cfztv1alpha1.CloudflareExposure {
	obj := validAdmissionExposure(name)
	mutate(obj)
	return obj
}

// wildcardHostnameExposure builds an Access-disabled Exposure with an explicit
// hostname so the create exercises spec.hostname pattern/length validation in
// isolation from the Access domain CEL rules.
func wildcardHostnameExposure(name, hostname string) *cfztv1alpha1.CloudflareExposure {
	return exposureWith(name, func(e *cfztv1alpha1.CloudflareExposure) {
		e.Spec.Hostname = hostname
		e.Spec.Access = cfztv1alpha1.AccessSpec{Enabled: false}
	})
}

// assertExposureHostname returns a check that the persisted Spec.Hostname equals
// want, proving the accepted value survived admission.
func assertExposureHostname(name, want string) func(client.Object) {
	return func(client.Object) {
		created := &cfztv1alpha1.CloudflareExposure{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: testDefaultNamespace}, created)).To(Succeed())
		Expect(created.Spec.Hostname).To(Equal(want))
	}
}

func label63Hostname() string {
	return strings.Repeat("a", 63) + ".example.com"
}

func label64Hostname() string {
	return strings.Repeat("a", 64) + ".example.com"
}

// failoverYAMLExposure builds an unstructured Exposure with an explicit
// failover block. When group is empty the failover map omits the key, so the
// CRD's required-field check fires. When non-empty leaseSeconds is omitted to
// exercise the +kubebuilder:default tag from the unstructured create path.
func failoverYAMLExposure(name, group string) *unstructured.Unstructured {
	failover := map[string]any{}
	if group != "" {
		failover["group"] = group
	}
	return &unstructured.Unstructured{Object: map[string]any{
		testKeyAPIVersion: testCfztAPIVersion,
		testKeyKind:       "CloudflareExposure",
		testKeyMetadata:   map[string]any{testKeyName: name, "namespace": testDefaultNamespace},
		testKeySpec: map[string]any{
			"hostname":  name + ".example.com",
			"tunnelRef": map[string]any{testKeyName: testTunnelName},
			"origin":    map[string]any{"protocol": testProtocolHTTP, "host": "jellyfin.default.svc.cluster.local", "port": int64(8096)},
			"access": map[string]any{
				"enabled": true,
				"applications": []any{
					map[string]any{
						testKeyName: testRootName,
						"domains":   []any{name + ".example.com"},
						"policies": []any{
							map[string]any{
								"policyRef": map[string]any{"uuid": testUUID1},
							},
						},
					},
				},
			},
			"failover": failover,
		},
	}}
}

func validAdmissionPolicy(name string) *cfztv1alpha1.CloudflareAccessPolicy {
	return &cfztv1alpha1.CloudflareAccessPolicy{
		Name: name,
		Spec: cfztv1alpha1.CloudflareAccessPolicySpec{
			CredentialsSecretRef: cfztv1alpha1.AccessPolicyCredentialsSecretRef{Name: testCredsSecretName, Namespace: testCredsNamespace},
			Decision:             testDecisionAllow,
			Rules:                cfztv1alpha1.AccessRules{Include: []cfztv1alpha1.AccessRule{{EmailDomain: testZoneName}}},
		},
	}
}

func policyWith(name string, mutate func(*cfztv1alpha1.CloudflareAccessPolicy)) *cfztv1alpha1.CloudflareAccessPolicy {
	obj := validAdmissionPolicy(name)
	mutate(obj)
	return obj
}

func everyoneFalsePolicy(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		testKeyAPIVersion: testCfztAPIVersion,
		testKeyKind:       "CloudflareAccessPolicy",
		testKeyMetadata:   map[string]any{testKeyName: name},
		testKeySpec: map[string]any{
			"credentialsSecretRef": map[string]any{testKeyName: testCredsSecretName, "namespace": testCredsNamespace},
			"decision":             testDecisionAllow,
			"rules":                map[string]any{"include": []any{map[string]any{"everyone": false}}},
		},
	}}
}

func validAdmissionRoute(name string) *cfztv1alpha1.CloudflareTunnelRoute {
	return &cfztv1alpha1.CloudflareTunnelRoute{
		Name: name,
		Spec: cfztv1alpha1.CloudflareTunnelRouteSpec{
			TunnelRef:        cfztv1alpha1.TunnelRouteTunnelRef{Name: testTunnelName},
			Network:          "172.16.0.0/24",
			VirtualNetworkId: testUUID1,
			Comment:          "homelab LAN",
		},
	}
}

func routeWith(name string, mutate func(*cfztv1alpha1.CloudflareTunnelRoute)) *cfztv1alpha1.CloudflareTunnelRoute {
	obj := validAdmissionRoute(name)
	mutate(obj)
	return obj
}
