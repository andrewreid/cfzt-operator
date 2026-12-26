//go:build live

package live

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/cloudflare/cloudflare-go/v4/zero_trust"
	"k8s.io/apimachinery/pkg/util/wait"
)

func verifyConditionalBypassPaths(h *smokeHarness, reader *zero_trust.TunnelCloudflaredConfigurationService,
	tunnelID string, version int64, publicHost, tlsBody, defaultPolicyID string,
	plainRoute, sibling cfztv1alpha1.ExposureRoute, plainIngress, tlsIngress pathIngressRule,
	wantIngress map[string][]pathIngressRule,
) {
	h.t.Helper()
	const australia = "AU"
	name := "path-bypass-" + h.cfg.runSuffix
	hostname := name + "." + strings.ToLower(strings.TrimSuffix(h.cfg.testZone, "."))
	checkUnusedPathHost(h, hostname)

	httpClient := smokeHTTPClient(false)
	httpClient.Timeout = 5 * time.Second
	defer httpClient.CloseIdleConnections()
	runnerCountry := waitPathRunnerCountry(h, httpClient, publicHost)
	// An Australian runner already proves a matching rule in the AU-only phase.
	// In that case use a different country in the mixed phase to exercise Allow.
	mixedCountry := runnerCountry
	if runnerCountry == australia {
		mixedCountry = "NZ"
	}
	auID := createPathCountryBypassPolicy(h, name+"-au", australia)
	mixedID := createPathCountryBypassPolicy(h, name+"-mixed", mixedCountry)
	siblingID := createPathAllowPolicy(h, name+"-sibling")
	sibling.Access = &cfztv1alpha1.RouteAccessSpec{Policies: pathPolicyBinding(siblingID)}
	report := cfztv1alpha1.ExposureRoute{
		Name:   "report",
		Match:  cfztv1alpha1.RouteMatch{ExactPath: testPrefix + protectedReport},
		Origin: *sibling.Origin.DeepCopy(),
	}
	exposure := &cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: h.cfg.smokeNamespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname: hostname, TunnelRef: cfztv1alpha1.TunnelRef{Name: h.cfg.tunnelName},
			Access: cfztv1alpha1.AccessSpec{Enabled: true, Policies: pathPolicyBinding(defaultPolicyID)},
			Routes: []cfztv1alpha1.ExposureRoute{plainRoute, sibling, report},
		},
	}
	appReader := zero_trust.NewAccessApplicationService(option.WithEnvironmentProduction(), option.WithAPIToken(h.cfg.apiToken))
	var previousAccessHash, dnsID string
	var siblingApp pathAccessApp
	for _, phase := range []struct {
		name, country, bypassID string
		mixed                   bool
	}{
		{"AU-only Bypass", australia, auID, false},
		{"mixed Bypass and Allow", mixedCountry, mixedID, true},
	} {
		h.t.Logf("verifying %s on %s for a runner in %s", phase.name, hostname, runnerCountry)
		bindings := pathPolicyBinding(phase.bypassID)
		bindings[0].Bypass = true
		policyIDs := []string{phase.bypassID}
		if phase.mixed {
			bindings = append(bindings, pathPolicyBinding(defaultPolicyID)...)
			policyIDs = append(policyIDs, defaultPolicyID)
		}
		setBindings := func() {
			exposure.Spec.Routes[0].Access = &cfztv1alpha1.RouteAccessSpec{Policies: bindings}
		}
		if phase.mixed {
			updateFeatureObject(h, exposure, setBindings)
		} else {
			setBindings()
			createFeatureObject(h, exposure)
		}

		ready := h.waitExposureReady(name, accessHTTPTimeout)
		status := ready.Status.Cloudflare
		if !status.RoutesAccessReady || status.RoutesAccessHash == "" || status.RoutesAccessHash == previousAccessHash {
			h.t.Fatalf("expected freshly verified route Access for %s, got %+v", phase.name, status)
		}
		previousAccessHash = status.RoutesAccessHash
		assertEqual(h.t, "conditional Bypass route Access tunnel", tunnelID, status.RoutesAccessTunnelID)
		record := h.waitDNSCNAME(h.ctx, "conditional Bypass path CNAME", hostname, tunnelID+".cfargotunnel.com", resourceReadyTimeout)
		assertEqual(h.t, "conditional Bypass CNAME status ID", record.ID, status.DnsRecordId)
		assertEqual(h.t, "conditional Bypass CNAME proxied", true, record.Proxied)

		apps := readPathAccessApps(h, appReader, hostname, map[string]pathAccessAppExpectation{
			"":         {policies: []string{defaultPolicyID}},
			testPrefix: {policies: policyIDs, audienceOptional: !phase.mixed},
			poopPrefix: {policies: []string{siblingID}},
		}, status.AccessApplications)
		checkPathCountryBypassPolicy(h, phase.bypassID, phase.country)
		if !phase.mixed {
			dnsID, siblingApp = record.ID, apps[poopPrefix]
		}
		assertEqual(h.t, "active CNAME ID across Bypass policy change", dnsID, record.ID)
		assertEqual(h.t, "sibling Access application across Bypass policy change", siblingApp, apps[poopPrefix])
		team := waitPathChallenges(h, hostname, apps, []pathChallenge{
			{"/", ""}, {pathLookalike, ""}, {poopPrefix, poopPrefix}, {poopPrefix + "/child", poopPrefix},
		})
		wantIngress[hostname] = []pathIngressRule{
			tlsIngress.withPath(testPrefix+protectedReport, true),
			tlsIngress.withPath(poopPrefix, false).withAccess(team, apps[poopPrefix].audience),
			plainIngress.withPath(testPrefix, false),
			{Service: pathFallback},
		}
		version = waitPathIngress(h, reader, tunnelID, version, wantIngress)
		waitConditionalBypassResponses(h, httpClient, hostname, tlsBody, apps[testPrefix].audience,
			runnerCountry == phase.country, phase.mixed)
	}
}

func createPathCountryBypassPolicy(h *smokeHarness, name, country string) string {
	h.t.Helper()
	return createPathPolicy(h, cloudflare.AccessPolicyInput{
		Name: name, Decision: cloudflare.AccessDecisionBypass, SessionDuration: "24h",
		Include: []cloudflare.AccessRule{{GeoCountryCode: country}},
	})
}

func checkPathCountryBypassPolicy(h *smokeHarness, id, country string) {
	h.t.Helper()
	policy, err := h.cf.AccessPolicies().Get(h.ctx, id)
	must(h.t, err, "read bound regional Bypass policy")
	if policy == nil || policy.ID != id || policy.Decision != cloudflare.AccessDecisionBypass ||
		!slices.Equal(policy.Include, []cloudflare.AccessRule{{GeoCountryCode: country}}) ||
		len(policy.Exclude) != 0 || len(policy.Require) != 0 || policy.PurposeJustificationRequired {
		h.t.Fatalf("expected policy %s to be a Bypass policy restricted to %s", id, country)
	}
}

func waitPathRunnerCountry(h *smokeHarness, httpClient *http.Client, publicHost string) string {
	h.t.Helper()
	var country string
	err := wait.PollUntilContextTimeout(h.ctx, 3*time.Second, hostnameHTTPTimeout, true, func(ctx context.Context) (bool, error) {
		resp, err := requestPath(ctx, httpClient, publicHost, "/cdn-cgi/trace")
		if err != nil {
			return false, nil
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false, nil
		}
		// The trace contains the runner's IP. Inspect only the country and
		// keep the response body out of logs and errors.
		lines := bufio.NewScanner(io.LimitReader(resp.Body, 4096))
		for lines.Scan() {
			code, ok := strings.CutPrefix(lines.Text(), "loc=")
			if ok && len(code) == 2 && code[0] >= 'A' && code[0] <= 'Z' && code[1] >= 'A' && code[1] <= 'Z' && code != "XX" {
				country = code
				return true, nil
			}
		}
		return false, nil
	})
	must(h.t, err, "determine runner country from the public hostname's Cloudflare trace")
	return country
}

func waitConditionalBypassResponses(h *smokeHarness, httpClient *http.Client, hostname, tlsBody, audience string, matches, mixed bool) {
	h.t.Helper()
	targets := []struct{ path, body string }{
		{testPrefix, pathHTTPResponse},
		{testPrefix + "/child", pathHTTPResponse},
		{testPrefix + protectedReport, tlsBody},
	}
	var last string
	err := wait.PollUntilContextTimeout(h.ctx, 3*time.Second, accessHTTPTimeout, true, func(ctx context.Context) (bool, error) {
		for _, target := range targets {
			resp, err := requestPath(ctx, httpClient, hostname, target.path)
			if err != nil {
				last = target.path + " request failed"
				return false, nil
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
			_ = resp.Body.Close()
			if matches && err == nil && resp.StatusCode == http.StatusOK && string(body) == target.body {
				continue
			}
			if !matches {
				challenged, _ := accessChallengeAudience(hostname, resp.StatusCode, resp.Header.Get("Location"))
				denied := resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized
				selectedApp := challenged != "" && (audience == "" || challenged == audience)
				if selectedApp || (!mixed && denied) {
					continue
				}
			}
			last = fmt.Sprintf("%s returned HTTP %d, expected origin access=%t", target.path, resp.StatusCode, matches)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		h.dumpDiagnostics("conditional Bypass path responses for " + hostname)
		h.t.Fatalf("verify conditional Bypass path responses for %s: %v (%s)", hostname, err, last)
	}
}
