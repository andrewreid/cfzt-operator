package connector_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/cloudflared/ingress"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const accessTeam = "cfzt-fixture"

func TestPinnedRemotePathIngress(t *testing.T) {
	aud := strings.Repeat("a", 64)
	config := remotePathConfig(t, aud)
	for _, tc := range []struct {
		name, target, service string
		protected             bool
	}{
		{"exact dot", "/api/v1.json?query=yes", "http://api-v1:8080", true},
		{"nonliteral dot", "/api/v1Xjson", "http://api:8080", true},
		{"prefix base", "/api", "http://api:8080", true},
		{"prefix child", "/api/v2", "http://api:8080", true},
		{"prefix slash", "/api/", "http://api:8080", true},
		{"decoded separator", "/api%2Fv2", "http://api:8080", true},
		{"unavailable child", "/api/closed/status", "http_status:503", false},
		{"prefix lookalike", "/apiv2", "http_status:404", false},
		{"exact root", "/", "http://home:8080", false},
		{"fallback", "/not-found", "http_status:404", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "https://"+publicName+tc.target, nil)
			rule, _ := config.Ingress.FindMatchingRule(req.Host, req.URL)
			if rule.Service.String() != tc.service || rule.Config.Access.Required != tc.protected {
				t.Fatalf("matched service %q and Access required %t, want %q and %t", rule.Service, rule.Config.Access.Required, tc.service, tc.protected)
			}
		})
	}
	req := httptest.NewRequest(http.MethodGet, "https://other.example.test/api", nil)
	_, ruleIndex := config.Ingress.FindMatchingRule(req.Host, req.URL)
	if ruleIndex != len(config.Ingress.Rules)-1 {
		t.Fatalf("unknown hostname matched rule %d instead of the global catch-all", ruleIndex)
	}
}

func TestPinnedRemoteProtectedPathValidatesAccessToken(t *testing.T) {
	aud := strings.Repeat("a", 64)
	config := remotePathConfig(t, aud)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuer := "https://" + accessTeam + ".cloudflareaccess.com"
	jwks, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Algorithm: "RS256", KeyID: "fixture"}}})
	if err != nil {
		t.Fatal(err)
	}
	original := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: fixtureRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != issuer+"/cdn-cgi/access/certs" {
			return nil, fmt.Errorf("unexpected issuer request %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(jwks)))}, nil
	})}
	t.Cleanup(func() { http.DefaultClient = original })
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "fixture"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, audience, issuer string
		allow                  bool
	}{
		{name: "matching token", audience: aud, issuer: issuer, allow: true},
		{name: "missing token"},
		{name: "different audience", audience: strings.Repeat("b", 64), issuer: issuer},
		{name: "different issuer", audience: aud, issuer: "https://other.cloudflareaccess.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "https://"+publicName+"/api/v2", nil)
			rule, _ := config.Ingress.FindMatchingRule(req.Host, req.URL)
			if len(rule.Handlers) != 1 || rule.Handlers[0].Name() != "AccessJWTValidator" {
				t.Fatalf("protected route did not install an Access JWT validator: %v", rule.Handlers)
			}
			if tc.audience != "" {
				token, err := jwt.Signed(signer).Claims(jwt.Claims{
					Issuer: tc.issuer, Audience: jwt.Audience{tc.audience}, Expiry: jwt.NewNumericDate(time.Now().Add(time.Hour)),
				}).Serialize()
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Cf-Access-Jwt-Assertion", token)
			}
			result, err := rule.Handlers[0].Handle(t.Context(), req)
			if allowed := err == nil && result != nil && !result.ShouldFilterRequest; allowed != tc.allow {
				t.Fatalf("JWT validator returned %#v, %v, want allow %t", result, err, tc.allow)
			}
		})
	}
}

func remotePathConfig(t *testing.T, aud string) ingress.RemoteConfig {
	t.Helper()
	options := map[string]any{"access": map[string]any{"required": true, "teamName": accessTeam, "audTag": []string{aud}}}
	document, err := json.Marshal(map[string]any{"ingress": []map[string]any{
		{"hostname": publicName, "path": `^/api/v1\.json$`, "service": "http://api-v1:8080", "originRequest": options},
		{"hostname": publicName, "path": `^/api/closed(?:/[\s\S]*)?$`, "service": "http_status:503"},
		{"hostname": publicName, "path": `^/api(?:/[\s\S]*)?$`, "service": "http://api:8080", "originRequest": options},
		{"hostname": publicName, "path": `^/$`, "service": "http://home:8080"},
		{"hostname": publicName, "service": "http_status:404"},
		{"service": "http_status:404"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var config ingress.RemoteConfig
	if err := json.Unmarshal(document, &config); err != nil {
		t.Fatalf("decode cloudflared remote config: %v", err)
	}
	return config
}

type fixtureRoundTripper func(*http.Request) (*http.Response, error)

func (f fixtureRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
