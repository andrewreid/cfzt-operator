//go:build live

package live

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAccessChallenge(t *testing.T) {
	const (
		hostname   = "access-smoke.example.com"
		teamHost   = "test-team.cloudflareaccess.com"
		loginPath  = "/cdn-cgi/access/login/" + hostname
		loginURL   = "https://" + teamHost + loginPath
		audience   = "?kid=app-audience"
		validLogin = loginURL + audience + "&state=opaque"
	)

	for _, tc := range []struct {
		name       string
		status     int
		location   string
		challenged bool
		terminal   bool
	}{
		{name: "login redirect", status: http.StatusFound, location: validLogin, challenged: true},
		{name: "OK", status: http.StatusOK, terminal: true},
		{name: "no content", status: http.StatusNoContent, terminal: true},
		{name: "unauthorized", status: http.StatusUnauthorized},
		{name: "forbidden with login location", status: http.StatusForbidden, location: validLogin},
		{name: "other redirect status", status: http.StatusTemporaryRedirect, location: validLogin},
		{name: "missing location", status: http.StatusFound},
		{name: "malformed location", status: http.StatusFound, location: validLogin + "\n"},
		{name: "relative location", status: http.StatusFound, location: loginPath + audience},
		{name: "insecure scheme", status: http.StatusFound, location: "http://" + teamHost + loginPath + audience},
		{
			name:     "foreign domain",
			status:   http.StatusFound,
			location: "https://" + teamHost + ".example.com" + loginPath + audience,
		},
		{
			name:     "bare Access domain",
			status:   http.StatusFound,
			location: "https://cloudflareaccess.com" + loginPath + audience,
		},
		{name: "URL userinfo", status: http.StatusFound, location: "https://user@" + teamHost + loginPath + audience},
		{name: "wrong path", status: http.StatusFound, location: "https://" + teamHost + "/login/" + hostname + audience},
		{name: "wrong fixture", status: http.StatusFound, location: loginURL + ".example.com" + audience},
		{name: "missing kid", status: http.StatusFound, location: loginURL + "?state=opaque"},
		{name: "empty kid", status: http.StatusFound, location: loginURL + "?kid="},
		{name: "duplicate kid", status: http.StatusFound, location: validLogin + "&kid=another-audience"},
		{name: "fragment", status: http.StatusFound, location: validLogin + "#fragment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := accessChallengeAudience(hostname, tc.status, tc.location)
			challenged := result != ""
			if challenged != tc.challenged || (err != nil) != tc.terminal {
				t.Errorf("got challenged=%t terminal=%t, want challenged=%t terminal=%t",
					challenged, err != nil, tc.challenged, tc.terminal)
			}
		})
	}

	t.Run("redacted response diagnostics", func(t *testing.T) {
		for _, tc := range []struct {
			name, contentType, mitigated, body, diagnostic string
			status                                         int
		}{
			{
				name: "echo origin", status: http.StatusOK, contentType: "text/plain; charset=utf-8",
				body: "smoke-echo-sensitive-pod\n", diagnostic: "content=text/plain, body=echo workload hostname, cf-mitigated challenge=false",
			},
			{
				name: "Cloudflare challenge", status: http.StatusOK, contentType: "text/html; charset=utf-8",
				mitigated: "challenge", body: "<html>sensitive challenge</html>",
				diagnostic: "content=text/html, body=other, cf-mitigated challenge=true",
			},
			{
				name: "unknown content type", status: http.StatusNoContent, contentType: "application/sensitive",
				diagnostic: "content=other, body=empty, cf-mitigated challenge=false",
			},
			{
				name: "large response", status: http.StatusPartialContent, body: strings.Repeat("sensitive", 1024),
				diagnostic: "content=other, body=over limit, cf-mitigated challenge=false",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := strings.NewReader(tc.body)
				response := &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(body)}
				response.Header.Set("Content-Type", tc.contentType)
				response.Header.Set("Cf-Mitigated", tc.mitigated)
				response.Header.Set("Location", validLogin+"&extra=sensitive")
				result, err := checkAccessChallengeResponse(hostname, response)
				if result != "" || err == nil || !strings.Contains(err.Error(), tc.diagnostic) || strings.Contains(err.Error(), "sensitive") {
					t.Fatalf("unexpected response classification: challenged=%t error=%v", result != "", err)
				}
				if consumed := len(tc.body) - body.Len(); consumed > 1025 {
					t.Fatalf("response diagnostics consumed %d bytes, want at most 1025", consumed)
				}
			})
		}
	})
}
