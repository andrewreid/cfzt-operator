package cloudflare

import (
	"errors"
	"testing"
)

func TestIngressPath(t *testing.T) {
	for _, tc := range []struct {
		path  string
		exact bool
		want  string
	}{
		{path: "/", exact: true, want: `^/$`},
		{path: "/"},
		{path: "/API-1/v2_~.json", exact: true, want: `^/API-1/v2_~\.json$`},
		{path: "/api", want: `^/api(?:/[\s\S]*)?$`},
		{path: "/api/"},
		{path: "/api//list"},
		{path: "/api/../list"},
		{path: "/api/./list"},
		{path: "/api/(list)"},
		{path: "/café"},
	} {
		if got := IngressPath(tc.path, tc.exact); got != tc.want {
			t.Errorf("IngressPath(%q, %t) = %q, want %q", tc.path, tc.exact, got, tc.want)
		}
	}
}

func TestRoutedConfigurationValidation(t *testing.T) {
	nested := IngressRule{Hostname: testFailoverHostname, Path: IngressPath("/api/v1.json", true), Service: "http://api-v1:8080", AccessAppID: testWireAppID}
	parent := IngressRule{Hostname: testFailoverHostname, Path: IngressPath("/api", false), Service: UnavailableService}
	fallback := IngressRule{Hostname: testFailoverHostname, Service: catchAllService}
	global := IngressRule{Service: catchAllService}
	other := IngressRule{Hostname: "other.example.com", Service: "http://other:8080"}
	regex := parent
	regex.Path = `^/.*$`
	wildcard := parent
	wildcard.Hostname = "*.example.com"
	bypassPath := nested
	bypassPath.AccessBypass = true
	bypassFallback := IngressRule{Hostname: testFailoverHostname, Service: "http://other:8080", AccessAppID: testWireAppID, AccessBypass: true}
	bypassWithoutApp := bypassPath
	bypassWithoutApp.AccessAppID = ""
	bypassUnavailable := bypassPath
	bypassUnavailable.Service = UnavailableService
	bypassNotFound := bypassFallback
	bypassNotFound.Service = catchAllService
	bypassGlobal := global
	bypassGlobal.AccessBypass = true
	for _, tc := range []struct {
		name  string
		rules []IngressRule
		valid bool
	}{
		{"valid", []IngressRule{other, nested, parent, fallback, global}, true},
		{"valid Bypass", []IngressRule{other, bypassPath, parent, bypassFallback, global}, true},
		{"Bypass without application", []IngressRule{bypassWithoutApp, fallback, global}, false},
		{"Bypass on 503", []IngressRule{bypassUnavailable, fallback, global}, false},
		{"Bypass on hostname 404", []IngressRule{nested, bypassNotFound, global}, false},
		{"Bypass on catch-all 404", []IngressRule{nested, fallback, bypassGlobal}, false},
		{"Bypass in single origin mode", []IngressRule{bypassFallback, global}, false},
		{"missing fallback", []IngressRule{parent, global}, false},
		{"extra fallback", []IngressRule{parent, fallback, fallback, global}, false},
		{"legacy host status 404", []IngressRule{fallback, global}, false},
		{"unsorted", []IngressRule{parent, nested, fallback, global}, false},
		{"interleaved", []IngressRule{parent, other, fallback, global}, false},
		{"duplicate", []IngressRule{parent, parent, fallback, global}, false},
		{"arbitrary regex", []IngressRule{regex, fallback, global}, false},
		{"wildcard", []IngressRule{wildcard, fallback, global}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (TunnelConfiguration{Ingress: tc.rules}).validate()
			if tc.valid && err != nil || !tc.valid && !errors.Is(err, ErrInvalid) {
				t.Fatalf("validate() = %v, want valid %t", err, tc.valid)
			}
		})
	}
}
