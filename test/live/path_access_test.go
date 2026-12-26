//go:build live

package live

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	cf "github.com/cloudflare/cloudflare-go/v4"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/cloudflare/cloudflare-go/v4/zero_trust"
	"k8s.io/apimachinery/pkg/util/wait"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

const (
	renamedTestPrefix = "/checks"
	protectedReport   = "/report"
)

type pathAccessApp struct {
	id, audience string
}

type pathAccessAppExpectation struct {
	policies         []string
	audienceOptional bool
}

type pathChallenge struct {
	path, appPrefix string
}

func verifyProtectedPaths(h *smokeHarness, reader *zero_trust.TunnelCloudflaredConfigurationService,
	tunnelID string, version int64, name, hostname, defaultPolicyID string, test, poop cfztv1alpha1.ExposureRoute,
	plainIngress, tlsIngress pathIngressRule, wantIngress map[string][]pathIngressRule,
) int64 {
	h.t.Helper()
	testPolicyID := createPathAllowPolicy(h, name+"-test")
	poopPolicyID := createPathAllowPolicy(h, name+"-poop")
	test.Access = &cfztv1alpha1.RouteAccessSpec{Policies: pathPolicyBinding(testPolicyID)}
	poop.Access = &cfztv1alpha1.RouteAccessSpec{Policies: pathPolicyBinding(poopPolicyID)}
	report := cfztv1alpha1.ExposureRoute{
		Name:   "report",
		Match:  cfztv1alpha1.RouteMatch{ExactPath: testPrefix + protectedReport},
		Origin: *poop.Origin.DeepCopy(),
	}
	exposure := &cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: h.cfg.smokeNamespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname: hostname, TunnelRef: cfztv1alpha1.TunnelRef{Name: h.cfg.tunnelName},
			Access: cfztv1alpha1.AccessSpec{Enabled: true, Policies: pathPolicyBinding(defaultPolicyID)},
			Routes: []cfztv1alpha1.ExposureRoute{test, poop, report},
		},
	}
	h.t.Log("publishing a protected hostname with two independently bound Access prefixes")
	createFeatureObject(h, exposure)
	sdk := zero_trust.NewAccessApplicationService(option.WithEnvironmentProduction(), option.WithAPIToken(h.cfg.apiToken))
	var previousAccessHash, dnsID string
	var siblingApp, defaultApp pathAccessApp
	for _, phase := range []struct {
		name, testPath string
		removedPaths   []string
	}{
		{"initial publication", testPrefix, []string{pathLookalike}},
		{"prefix rename", renamedTestPrefix, []string{pathLookalike, testPrefix, testPrefix + protectedReport}},
		{"prefix removal", "", []string{testPrefix, renamedTestPrefix, renamedTestPrefix + protectedReport}},
	} {
		if phase.testPath != testPrefix {
			h.t.Logf("updating the published protected hostname for %s", phase.name)
			updateFeatureObject(h, exposure, func() {
				exposure.Spec.Routes = []cfztv1alpha1.ExposureRoute{poop}
				if phase.testPath != "" {
					test.Match.PathPrefix, report.Match.ExactPath = phase.testPath, phase.testPath+protectedReport
					exposure.Spec.Routes = []cfztv1alpha1.ExposureRoute{test, poop, report}
				}
			})
		}
		ready := h.waitExposureReady(exposure.Name, accessHTTPTimeout)
		status := ready.Status.Cloudflare
		if !status.RoutesAccessReady || status.RoutesAccessHash == "" || status.RoutesAccessHash == previousAccessHash {
			h.t.Fatalf("expected freshly verified route Access after %s, got %+v", phase.name, status)
		}
		previousAccessHash = status.RoutesAccessHash
		assertEqual(h.t, "verified route Access tunnel", tunnelID, status.RoutesAccessTunnelID)
		record := h.waitDNSCNAME(h.ctx, "protected path CNAME", hostname, tunnelID+".cfargotunnel.com", resourceReadyTimeout)
		assertEqual(h.t, "protected path CNAME status ID", record.ID, status.DnsRecordId)
		assertEqual(h.t, "protected path CNAME proxied", true, record.Proxied)
		if dnsID == "" {
			dnsID = record.ID
		}
		assertEqual(h.t, "active CNAME ID across protected path changes", dnsID, record.ID)

		policies := map[string]pathAccessAppExpectation{
			"":         {policies: []string{defaultPolicyID}},
			poopPrefix: {policies: []string{poopPolicyID}},
		}
		challenges := []pathChallenge{{"/", ""}, {poopPrefix, poopPrefix}, {poopPrefix + "/child", poopPrefix}}
		if phase.testPath != "" {
			policies[phase.testPath] = pathAccessAppExpectation{policies: []string{testPolicyID}}
			challenges = append(challenges, pathChallenge{phase.testPath, phase.testPath},
				pathChallenge{phase.testPath + "/child", phase.testPath},
				pathChallenge{phase.testPath + protectedReport, phase.testPath})
		}
		for _, path := range phase.removedPaths {
			challenges = append(challenges, pathChallenge{path, ""})
		}
		apps := readPathAccessApps(h, sdk, hostname, policies, status.AccessApplications)
		if phase.testPath == testPrefix {
			siblingApp, defaultApp = apps[poopPrefix], apps[""]
		}
		assertEqual(h.t, "sibling prefix Access application after "+phase.name, siblingApp, apps[poopPrefix])
		assertEqual(h.t, "hostname default Access application after "+phase.name, defaultApp, apps[""])
		team := waitPathChallenges(h, hostname, apps, challenges)
		wantIngress[hostname] = protectedPathIngress(phase.testPath, team, apps, plainIngress, tlsIngress)
		version = waitPathIngress(h, reader, tunnelID, version, wantIngress)
	}
	return version
}

func protectedPathIngress(testPath, team string, apps map[string]pathAccessApp,
	plain, tls pathIngressRule,
) []pathIngressRule {
	sibling := tls.withPath(poopPrefix, false).withAccess(team, apps[poopPrefix].audience)
	fallback := pathIngressRule{Service: pathFallback}
	if testPath == "" {
		return []pathIngressRule{sibling, fallback}
	}
	audience := apps[testPath].audience
	report := tls.withPath(testPath+protectedReport, true).withAccess(team, audience)
	test := plain.withPath(testPath, false).withAccess(team, audience)
	if testPath == testPrefix {
		return []pathIngressRule{report, sibling, test, fallback}
	}
	return []pathIngressRule{report, test, sibling, fallback}
}

func (r pathIngressRule) withAccess(team, audience string) pathIngressRule {
	r.AccessRequired, r.AccessTeam, r.AccessAUDs = true, team, []string{audience}
	return r
}

func pathPolicyBinding(id string) []cfztv1alpha1.AccessApplicationPolicyBinding {
	return []cfztv1alpha1.AccessApplicationPolicyBinding{{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: id}}}
}

func createPathAllowPolicy(h *smokeHarness, name string) string {
	h.t.Helper()
	return createPathPolicy(h, cloudflare.AccessPolicyInput{
		Name: name, Decision: "allow", SessionDuration: "24h",
		Include: []cloudflare.AccessRule{{Email: name + "@" + h.cfg.testZone}},
	})
}

func createPathPolicy(h *smokeHarness, input cloudflare.AccessPolicyInput) string {
	h.t.Helper()
	policy, err := h.cf.AccessPolicies().Create(h.ctx, input)
	must(h.t, err, "create reusable path policy "+input.Name)
	if policy == nil || policy.ID == "" {
		h.t.Fatalf("Cloudflare did not return the path policy ID for %s", input.Name)
	}
	h.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupWaitTimeout)
		defer cancel()
		if err := h.cf.AccessPolicies().Delete(ctx, policy.ID); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			h.t.Errorf("delete reusable path policy %s: %v", input.Name, err)
		}
	})
	return policy.ID
}

func readPathAccessApps(h *smokeHarness, reader *zero_trust.AccessApplicationService,
	hostname string, expected map[string]pathAccessAppExpectation, statuses []cfztv1alpha1.ExposureAccessApplicationStatus,
) map[string]pathAccessApp {
	h.t.Helper()
	tracked := make(map[string]bool, len(statuses))
	for _, status := range statuses {
		tracked[status.AppID] = status.PolicyHash != "" && status.CanonicalDomainHash != ""
	}
	if len(tracked) != len(expected) {
		h.t.Fatalf("expected %d tracked path Access applications, got %+v", len(expected), statuses)
	}
	var observed []cloudflare.AccessApplication
	h.waitFor("Access app domains and policy bindings for "+hostname, resourceReadyTimeout, func() (bool, error) {
		var err error
		observed, err = h.cf.AccessApplications().List(h.ctx, hostname)
		if err != nil || len(observed) != len(expected) {
			return false, err
		}
		seen := make(map[string]bool, len(observed))
		for _, app := range observed {
			prefix, ok := strings.CutPrefix(app.Domain, hostname)
			want, exists := expected[prefix]
			if !ok || !exists || seen[prefix] || !tracked[app.ID] ||
				!slices.Equal(app.Domains, []string{app.Domain}) || !slices.Equal(app.PolicyUUIDs, want.policies) {
				return false, nil
			}
			seen[prefix] = true
		}
		return true, nil
	})
	apps := make(map[string]pathAccessApp, len(observed))
	audiences := make(map[string]bool, len(observed))
	params := zero_trust.AccessApplicationGetParams{AccountID: cf.F(h.cfg.accountID)}
	for _, app := range observed {
		actual, err := reader.Get(h.ctx, app.ID, params)
		if err != nil {
			h.t.Fatalf("independent Cloudflare Access read failed for %s", app.Domain)
		}
		prefix := strings.TrimPrefix(app.Domain, hostname)
		optionalAudience := expected[prefix].audienceOptional && actual.AUD == ""
		if actual.ID != app.ID || (!optionalAudience && (len(actual.AUD) != 64 || audiences[actual.AUD])) {
			h.t.Fatalf("expected a unique Access audience for %s", app.Domain)
		}
		audiences[actual.AUD] = true
		apps[prefix] = pathAccessApp{id: app.ID, audience: actual.AUD}
	}
	return apps
}

func waitPathChallenges(h *smokeHarness, hostname string, apps map[string]pathAccessApp,
	challenges []pathChallenge,
) string {
	h.t.Helper()
	httpClient := smokeHTTPClient(false)
	httpClient.Timeout = 5 * time.Second
	defer httpClient.CloseIdleConnections()
	var teamName, last string
	check := func(ctx context.Context) (bool, error) {
		for _, challenge := range challenges {
			resp, err := requestPath(ctx, httpClient, hostname, challenge.path)
			if err != nil {
				last = fmt.Sprintf("%s request failed", challenge.path)
				return false, nil
			}
			_ = resp.Body.Close()
			rawLocation := resp.Header.Get("Location")
			audience, err := accessChallengeAudience(hostname, resp.StatusCode, rawLocation)
			if err != nil {
				return false, fmt.Errorf("Access path %s: %w", challenge.path, err)
			}
			if audience == "" || audience != apps[challenge.appPrefix].audience {
				last = fmt.Sprintf("%s returned HTTP %d without the expected Access challenge", challenge.path, resp.StatusCode)
				return false, nil
			}
			location, _ := url.Parse(rawLocation)
			team := strings.TrimSuffix(strings.ToLower(location.Hostname()), ".cloudflareaccess.com")
			if teamName != "" && teamName != team {
				return false, errors.New("Access challenge team differs across paths")
			}
			teamName = team
		}
		return true, nil
	}
	err := wait.PollUntilContextTimeout(h.ctx, 3*time.Second, accessHTTPTimeout, true, check)
	if err != nil {
		h.dumpDiagnostics("path Access challenges for " + hostname)
		h.t.Fatalf("verify path Access challenges for %s: %v (%s)", hostname, err, last)
	}
	h.t.Logf("verified %d Access login challenges for %s", len(challenges), hostname)
	return teamName
}
