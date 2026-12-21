//go:build live

package live

import (
	"net/http"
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
}
