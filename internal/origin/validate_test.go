package origin

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	testServiceHost      = "svc"
	testServiceAuthority = testServiceHost + ":443"
	testCAConfigMap      = "roots"
)

func TestValidateOriginHost(t *testing.T) {
	for _, host := range []string{testServiceHost, "Service.internal.", "192.0.2.1", "2001:db8::1", "::ffff:192.0.2.1"} {
		t.Run(host, func(t *testing.T) {
			o := &cfztv1alpha1.OriginSpec{Protocol: DefaultProtocol, Host: host, Port: 80}
			if err := Validate(o); err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, host := range []string{
		"", testServiceAuthority, "https://svc", "user@svc", "*.svc", "svc/bad", "svc?bad", "svc#bad", "svc\r\n",
		"[2001:db8::1]", "fe80::1%eth0", "2001:db8:::1", "192.0.2.256", strings.Repeat("a", 64) + ".svc",
	} {
		t.Run(host, func(t *testing.T) {
			o := &cfztv1alpha1.OriginSpec{Protocol: DefaultProtocol, Host: host, Port: 80}
			expectInvalidField(t, o, "origin.host")
		})
	}
}

func TestValidateHTTPAuthority(t *testing.T) {
	for _, authority := range []string{testServiceHost, testServiceAuthority, "192.0.2.1:65535", "[::1]", "[::1]:443"} {
		t.Run(authority, func(t *testing.T) {
			o := &cfztv1alpha1.OriginSpec{
				Protocol: DefaultProtocol, Host: testServiceHost, Port: 80, HTTP: &cfztv1alpha1.OriginHTTP{HostHeader: authority},
			}
			if err := Validate(o); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, authority := range []string{
		"svc:", "svc:0", "svc:65536", "svc:00000443", "svc:+80", "svc:tls", "svc /bad", "svc\r\nX-Fake: yes", "user@svc",
		"::1", "[svc]", "[192.0.2.1]", "[::1]bad", "[fe80::1%eth0]:443",
	} {
		t.Run(authority, func(t *testing.T) {
			o := &cfztv1alpha1.OriginSpec{
				Protocol: DefaultProtocol, Host: testServiceHost, Port: 80, HTTP: &cfztv1alpha1.OriginHTTP{HostHeader: authority},
			}
			expectInvalidField(t, o, "origin.http.hostHeader")
		})
	}
}

func TestValidateOriginHTTPSSettings(t *testing.T) {
	const serverNameField = "origin.tls.serverName"
	const httpsRequired = "require HTTPS"
	verifyOff := false
	second := &metav1.Duration{Duration: time.Second}
	hour := &metav1.Duration{Duration: time.Hour}
	o := &cfztv1alpha1.OriginSpec{
		Protocol: httpsProtocol, Host: testServiceHost, Port: 443,
		TLS:      &cfztv1alpha1.OriginTLS{ServerName: "Backend.internal", CABundleRef: &cfztv1alpha1.CABundleRef{Name: testCAConfigMap}},
		HTTP:     &cfztv1alpha1.OriginHTTP{HTTP2: true},
		Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: second, TLSHandshake: hour},
	}
	if err := Validate(o); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		edit func(*cfztv1alpha1.OriginSpec)
		want string
	}{
		{"invalid protocol", func(o *cfztv1alpha1.OriginSpec) { o.Protocol = "tcp" }, "origin.protocol"},
		{"missing port", func(o *cfztv1alpha1.OriginSpec) { o.Port = 0 }, "origin.port"},
		{"insecure trust roots", func(o *cfztv1alpha1.OriginSpec) { o.TLS.Verify = &verifyOff }, "requires TLS verification"},
		{"invalid ConfigMap name", func(o *cfztv1alpha1.OriginSpec) { o.TLS.CABundleRef.Name = "other/ns" }, "caBundleRef.name"},
		{"invalid ConfigMap key", func(o *cfztv1alpha1.OriginSpec) { o.TLS.CABundleRef.Key = "..bundle" }, "caBundleRef.key"},
		{"SNI with port", func(o *cfztv1alpha1.OriginSpec) { o.TLS.ServerName = testServiceAuthority }, serverNameField},
		{"SNI with IP", func(o *cfztv1alpha1.OriginSpec) { o.TLS.ServerName = "192.0.2.1" }, serverNameField},
		{"SNI trailing dot", func(o *cfztv1alpha1.OriginSpec) { o.TLS.ServerName = "svc.internal." }, serverNameField},
		{"TLS over HTTP", func(o *cfztv1alpha1.OriginSpec) {
			o.Protocol, o.HTTP, o.Timeouts = DefaultProtocol, nil, nil
		}, httpsRequired},
		{"HTTP2 over HTTP", func(o *cfztv1alpha1.OriginSpec) {
			o.Protocol, o.TLS, o.Timeouts = DefaultProtocol, nil, nil
		}, httpsRequired},
		{"TLS handshake timeout over HTTP", func(o *cfztv1alpha1.OriginSpec) {
			o.Protocol, o.TLS, o.HTTP = DefaultProtocol, nil, nil
		}, httpsRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := o.DeepCopy()
			tc.edit(o)
			expectInvalidField(t, o, tc.want)
		})
	}
}

func TestValidateOriginTimeouts(t *testing.T) {
	for _, d := range []time.Duration{-time.Second, 0, time.Second - 1, time.Second + 1, time.Hour + time.Second} {
		t.Run(d.String(), func(t *testing.T) {
			bad := &metav1.Duration{Duration: d}
			o := &cfztv1alpha1.OriginSpec{Protocol: httpsProtocol, Host: testServiceHost, Port: 443}
			o.Timeouts = &cfztv1alpha1.OriginTimeouts{Connect: bad}
			expectInvalidField(t, o, "origin.timeouts.connect")
			o.Timeouts = &cfztv1alpha1.OriginTimeouts{TLSHandshake: bad}
			expectInvalidField(t, o, "origin.timeouts.tlsHandshake")
		})
	}
}

func TestServiceDefaultsPreserveOriginSettings(t *testing.T) {
	o := &cfztv1alpha1.OriginSpec{
		Protocol: httpsProtocol,
		TLS:      &cfztv1alpha1.OriginTLS{ServerName: "internal.example", CABundleRef: &cfztv1alpha1.CABundleRef{Name: "trusted"}},
		HTTP:     &cfztv1alpha1.OriginHTTP{HostHeader: "app.example", HTTP2: true},
		Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: time.Second}},
	}
	exposure := &cfztv1alpha1.CloudflareExposure{Spec: cfztv1alpha1.CloudflareExposureSpec{Origin: o}}
	service := &corev1.Service{
		Name: "app", Namespace: "media",
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 443}}},
	}
	resolved, err := FromService(exposure, service)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != o.Protocol || resolved.Host != "app.media.svc.cluster.local" || resolved.Port != 443 {
		t.Fatalf("unexpected resolved origin: %v", resolved)
	}
	if resolved.TLS.ServerName != o.TLS.ServerName || *resolved.TLS.CABundleRef != *o.TLS.CABundleRef ||
		*resolved.HTTP != *o.HTTP || *resolved.Timeouts.Connect != *o.Timeouts.Connect {
		t.Fatalf("origin settings changed: %v", resolved)
	}
	resolved.TLS.CABundleRef.Name = "replacement"
	if o.Host != "" || o.Port != 0 || o.TLS.CABundleRef.Name != "trusted" {
		t.Fatalf("source origin mutated: %v", o)
	}
}

func expectInvalidField(t *testing.T, o *cfztv1alpha1.OriginSpec, field string) {
	t.Helper()
	if err := Validate(o); err == nil || !strings.Contains(err.Error(), field) {
		t.Fatalf("Validate(%+v) = %v, want error containing %q", o, err, field)
	}
}
