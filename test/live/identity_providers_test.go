//go:build live

package live

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	cf "github.com/cloudflare/cloudflare-go/v4"
	cfdns "github.com/cloudflare/cloudflare-go/v4/dns"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/cloudflare/cloudflare-go/v4/shared"
	"github.com/google/uuid"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const reasonIdentityProvidersUnresolved = "IdentityProvidersUnresolved"

func runIdentityProviderLifecycle(h *smokeHarness, tunnelID string) {
	h.t.Helper()
	name := "idp-" + h.cfg.runSuffix
	hostname := name + "." + strings.ToLower(strings.TrimSuffix(h.cfg.testZone, "."))
	h.cfg.accessPolicy = name
	sdk := cf.NewClient(option.WithEnvironmentProduction(), option.WithAPIToken(h.cfg.apiToken))
	accessPath := "accounts/" + h.cfg.accountID + "/access/"

	h.t.Log("checking a managed Access policy with an MFA authenticationMethod rule")
	h.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupWaitTimeout)
		defer cancel()
		h.waitAccessPolicyAbsent(ctx, cleanupWaitTimeout)
	})
	policy := h.accessPolicyObject()
	policy.Spec.Rules.Require = []cfztv1alpha1.AccessRule{{AuthenticationMethod: "mfa"}}
	createFeatureObject(h, policy)
	mfa := h.waitAccessPolicyReady(resourceReadyTimeout)
	assertIdentitySmokePolicy(h, sdk, accessPath, mfa.Status.PolicyId, "mfa", "")

	provider, readable, err := discoverSmokeIdentityProvider(h.ctx, sdk, accessPath)
	must(h.t, err, "discover an existing identity provider")
	var profile *cfztv1alpha1.CloudflareExposureProfile
	var origin *appsv1.Deployment
	exposure := h.exposureObject(name, hostname, true)
	if provider.ID != "" {
		profile = &cfztv1alpha1.CloudflareExposureProfile{
			Name: name,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
				Access: &cfztv1alpha1.ExposureProfileAccess{
					Authentication: smokeAccessAuthentication(cfztv1alpha1.IdentityProviderRef{Name: provider.Name}, true),
				},
			},
		}
		createFeatureObject(h, profile)
		origin = createIdentitySmokeOrigin(h, echoName+"-"+name)
		exposure.Spec.SourceRef.Name = origin.Name
	}

	h.t.Log("checking that an unknown identity provider prevents Access and DNS publication")
	assertIdentitySmokeUnpublished(h, sdk, hostname)
	h.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupWaitTimeout)
		defer cancel()
		h.waitDNSAbsent(ctx, "identity provider smoke CNAME", hostname, cleanupWaitTimeout)
		h.waitAccessApplicationsAbsentFor(ctx, hostname, cleanupWaitTimeout)
	})
	exposure.Spec.Access.Authentication = smokeAccessAuthentication(cfztv1alpha1.IdentityProviderRef{UUID: uuid.NewString()}, false)
	createFeatureObject(h, exposure)
	waitIdentitySmokeRejected(h, exposure, readable)
	assertIdentitySmokeUnpublished(h, sdk, hostname)
	if profile == nil {
		if readable {
			h.t.Log("positive loginMethod and application authentication coverage unavailable because the test account has no eligible uniquely named identity provider")
		} else {
			h.t.Log("positive loginMethod and application authentication coverage unavailable because the smoke token cannot read identity providers")
		}
		return
	}

	h.t.Log("checking loginMethod, inherited authentication and explicit application authentication")
	updateFeatureObject(h, policy, func() {
		policy.Spec.Rules.Require = []cfztv1alpha1.AccessRule{{LoginMethod: &cfztv1alpha1.IdentityProviderRef{Name: provider.Name}}}
	})
	login := h.waitAccessPolicyReady(resourceReadyTimeout)
	assertEqual(h.t, "managed allow policy ID across rule updates", mfa.Status.PolicyId, login.Status.PolicyId)
	if login.Status.ObservedRulesHash == "" || login.Status.ObservedRulesHash == mfa.Status.ObservedRulesHash {
		h.t.Fatal("expected the observed policy rules hash to change after the loginMethod update")
	}
	assertIdentitySmokePolicy(h, sdk, accessPath, login.Status.PolicyId, "", provider.ID)
	updateFeatureObject(h, exposure, func() {
		exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
		exposure.Spec.Access.Authentication = nil
		exposure.Spec.Access.Applications[1].Authentication = smokeAccessAuthentication(cfztv1alpha1.IdentityProviderRef{UUID: provider.ID}, false)
	})
	stagedID := h.waitAccessPublicationPending(name, hostname, resourceReadyTimeout)
	ready := h.waitExposureReady(name, accessHTTPTimeout)
	activeTarget := tunnelID + ".cfargotunnel.com"
	active := h.waitDNSCNAME(h.ctx, "active identity provider smoke CNAME", hostname, activeTarget, resourceReadyTimeout)
	assertEqual(h.t, "CNAME ID across protected publication", stagedID, active.ID)
	assertEqual(h.t, "published CNAME status ID", active.ID, ready.Status.Cloudflare.DnsRecordId)
	assertEqual(h.t, "published CNAME proxied", true, active.Proxied)

	apps := readIdentitySmokeApps(h, sdk, accessPath, hostname, login.Status.PolicyId, provider.ID, ready.Status.Cloudflare.AccessApplications)
	challenges := []pathChallenge{{"/hostname", ""}, {"/admin/hostname", "/admin"}}
	waitPathChallenges(h, hostname, apps, challenges)

	h.t.Log("stopping the dedicated origin before removing profile and application authentication")
	updateFeatureObject(h, origin, func() { origin.Spec.Replicas = ptr(int32(0)) })
	waitIdentitySmokeOrigin(h, origin, false)
	updateFeatureObject(h, exposure, func() {
		exposure.Spec.ProfileRef = nil
		exposure.Spec.Access.Applications[1].Authentication = nil
	})
	restored := h.waitExposureReady(name, resourceReadyTimeout)
	assertEqual(h.t, "CNAME ID after restoring account defaults", active.ID, restored.Status.Cloudflare.DnsRecordId)
	current := h.waitDNSCNAME(h.ctx, "identity provider smoke CNAME after authentication reset", hostname, activeTarget, resourceReadyTimeout)
	assertEqual(h.t, "active CNAME ID after authentication reset", active.ID, current.ID)
	assertEqual(h.t, "active CNAME proxied after authentication reset", true, current.Proxied)
	defaults := readIdentitySmokeApps(h, sdk, accessPath, hostname, login.Status.PolicyId, "", restored.Status.Cloudflare.AccessApplications)
	for prefix, app := range apps {
		assertEqual(h.t, "Access application ID after restoring account defaults", app.id, defaults[prefix].id)
	}
	// Use the same propagation floor as protected DNS publication. The origin
	// stays offline until the edge proves both expected applications again.
	select {
	case <-time.After(30 * time.Second):
	case <-h.ctx.Done():
		h.t.Fatalf("waiting for Access authentication reset to propagate: %v", h.ctx.Err())
	}
	waitPathChallenges(h, hostname, defaults, challenges)

	h.t.Log("restoring the dedicated origin and checking both Access challenges")
	updateFeatureObject(h, origin, func() { origin.Spec.Replicas = ptr(int32(1)) })
	waitIdentitySmokeOrigin(h, origin, true)
	waitPathChallenges(h, hostname, defaults, challenges)
}

func createIdentitySmokeOrigin(h *smokeHarness, name string) *appsv1.Deployment {
	h.t.Helper()
	deployment, service := echoOriginFixtures(h.cfg.smokeNamespace, name)
	readiness := &corev1.HTTPGetAction{Path: "/hostname", Port: intstr.FromInt32(service.Spec.Ports[0].Port)}
	deployment.Spec.Template.Spec.Containers[0].ReadinessProbe = &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{HTTPGet: readiness},
		PeriodSeconds: 1,
	}
	createFeatureObject(h, deployment)
	createFeatureObject(h, service)
	waitIdentitySmokeOrigin(h, deployment, true)
	return deployment
}

func waitIdentitySmokeOrigin(h *smokeHarness, deployment *appsv1.Deployment, available bool) {
	h.t.Helper()
	inNamespace := client.InNamespace(deployment.Namespace)
	h.waitFor(fmt.Sprintf("identity provider smoke origin availability=%t", available), echoReadyTimeout, func() (bool, error) {
		var endpointSlices discoveryv1.EndpointSliceList
		serviceLabel := client.MatchingLabels{discoveryv1.LabelServiceName: deployment.Name}
		if err := h.k8s.List(h.ctx, &endpointSlices, inNamespace, serviceLabel); err != nil {
			return false, h.fixtureError(err)
		}
		for _, slice := range endpointSlices.Items {
			for _, endpoint := range slice.Endpoints {
				if !available {
					return false, nil
				}
				if endpoint.Conditions.Ready != nil && *endpoint.Conditions.Ready {
					return true, nil
				}
			}
		}
		if available {
			return false, nil
		}
		// A terminating Pod can still serve an established connection after its
		// endpoint disappears. Wait for the Pods to be gone, too.
		var pods corev1.PodList
		err := h.k8s.List(h.ctx, &pods, inNamespace, client.MatchingLabels(deployment.Spec.Selector.MatchLabels))
		return len(pods.Items) == 0, h.fixtureError(err)
	})
}

type smokeIdentityProvider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

func discoverSmokeIdentityProvider(ctx context.Context, sdk *cf.Client, accessPath string) (smokeIdentityProvider, bool, error) {
	// The typed SDK list union omits onetimepin. Decode only the metadata needed for references.
	var response struct {
		Success bool                    `json:"success"`
		Result  []smokeIdentityProvider `json:"result"`
	}
	if err := sdk.Get(ctx, accessPath+"identity_providers", nil, &response); err != nil {
		var apiErr *cf.Error
		if errors.As(err, &apiErr) {
			if apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden ||
				(apiErr.StatusCode == http.StatusBadRequest && slices.ContainsFunc(apiErr.Errors, func(entry shared.ErrorData) bool {
					return entry.Code == 10000 || entry.Code == 9109
				})) {
				return smokeIdentityProvider{}, false, nil
			}
			return smokeIdentityProvider{}, false, fmt.Errorf("Cloudflare returned HTTP %d", apiErr.StatusCode)
		}
		return smokeIdentityProvider{}, false, fmt.Errorf("identity provider list request failed (%T)", err)
	}
	if !response.Success {
		return smokeIdentityProvider{}, false, errors.New("identity provider list did not report success")
	}
	nameCounts := make(map[string]int, len(response.Result))
	for _, provider := range response.Result {
		nameCounts[provider.Name]++
	}
	for _, providerType := range []string{"oidc", "google-apps", "onetimepin"} {
		for _, provider := range response.Result {
			if provider.Type != providerType || nameCounts[provider.Name] != 1 || provider.Name == "" ||
				strings.TrimSpace(provider.Name) != provider.Name || utf8.RuneCountInString(provider.Name) > 253 ||
				strings.ContainsFunc(provider.Name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
				continue
			}
			id, err := uuid.Parse(provider.ID)
			if err == nil && id != uuid.Nil && id.String() == strings.ToLower(provider.ID) {
				provider.ID = id.String()
				return provider, true, nil
			}
		}
	}
	return smokeIdentityProvider{}, true, nil
}

func TestDiscoverSmokeIdentityProvider(t *testing.T) {
	const (
		oidc       = `{"id":"11111111-1111-4111-8111-111111111111","name":"OIDC fixture","type":"oidc"}`
		google     = `{"id":"22222222-2222-4222-8222-222222222222","name":"Google fixture","type":"google-apps"}`
		pin        = `{"id":"33333333-3333-4333-8333-333333333333","name":"PIN fixture","type":"onetimepin"}`
		unnamedPIN = `{"id":"44444444-4444-4444-8444-444444444444","name":"","type":"onetimepin"}`
	)
	for _, tc := range []struct {
		name, data, wantType string
		status               int
		wantReadable         bool
		wantError            bool
	}{
		{name: "preferred OIDC", data: pin + "," + google + "," + oidc, wantType: "oidc", wantReadable: true},
		{name: "ambiguous name falls back", data: google + "," + oidc + "," + oidc, wantType: "google-apps", wantReadable: true},
		{name: "one-time PIN", data: pin, wantType: "onetimepin", wantReadable: true},
		{name: "unnamed one-time PIN", data: unnamedPIN, wantReadable: true},
		{name: "empty account", wantReadable: true},
		{name: "read denied", status: http.StatusForbidden},
		{name: "retryable error is not an absent fixture", status: http.StatusServiceUnavailable, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/accounts/fixture/access/identity_providers" {
					t.Error("expected a GET of the identity provider list")
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, `{"success":false,"errors":[{"code":10000,"message":"sensitive detail"}]}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"success":true,"result":[%s]}`, tc.data)
			}))
			defer srv.Close()
			sdk := cf.NewClient(option.WithBaseURL(srv.URL), option.WithMaxRetries(0), option.WithAPIToken("fixture"))
			provider, readable, err := discoverSmokeIdentityProvider(t.Context(), sdk, "accounts/fixture/access/")
			if provider.Type != tc.wantType || readable != tc.wantReadable || (err != nil) != tc.wantError {
				t.Fatalf("unexpected discovery outcome: selected=%t readable=%t err=%v", provider.ID != "", readable, err)
			}
			if err != nil && strings.Contains(err.Error(), "sensitive detail") {
				t.Fatal("identity provider discovery exposed response details")
			}
		})
	}
}

func smokeAccessAuthentication(ref cfztv1alpha1.IdentityProviderRef, instantAuth bool) *cfztv1alpha1.AccessAuthentication {
	return &cfztv1alpha1.AccessAuthentication{AllowedIdPs: []cfztv1alpha1.IdentityProviderRef{ref}, InstantAuth: instantAuth}
}

func assertIdentitySmokeUnpublished(h *smokeHarness, sdk *cf.Client, hostname string) {
	h.t.Helper()
	records := sdk.DNS.Records.ListAutoPaging(h.ctx, cfdns.RecordListParams{
		ZoneID: cf.F(h.cfg.zoneID), Name: cf.F(cfdns.RecordListParamsName{Exact: cf.F(hostname)}),
	})
	if records.Next() {
		h.t.Fatal("unexpected DNS record on the unpublished identity provider smoke hostname")
	}
	must(h.t, h.fixtureError(records.Err()), "list DNS records for identity provider smoke hostname")
	apps, err := h.cf.AccessApplications().List(h.ctx, hostname)
	must(h.t, h.fixtureError(err), "list Access applications for identity provider smoke hostname")
	if len(apps) != 0 {
		h.t.Fatalf("unpublished identity provider smoke hostname has %d Access applications, expected none", len(apps))
	}
}

func waitIdentitySmokeRejected(h *smokeHarness, exposure *cfztv1alpha1.CloudflareExposure, providerListReadable bool) {
	h.t.Helper()
	wantCause := cloudflare.ErrNotFound
	if !providerListReadable {
		wantCause = cloudflare.ErrForbidden
	}
	key := client.ObjectKeyFromObject(exposure)
	h.waitFor("the current exposure to report an unresolved identity provider", resourceReadyTimeout, func() (bool, error) {
		var current cfztv1alpha1.CloudflareExposure
		if err := h.k8s.Get(h.ctx, key, &current); err != nil {
			return false, h.fixtureError(client.IgnoreNotFound(err))
		}
		ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
		if ready == nil || ready.ObservedGeneration != current.Generation {
			return false, nil
		}
		if ready.Status == metav1.ConditionTrue {
			return false, errors.New("exposure became Ready with an unknown identity provider")
		}
		if ready.Reason != reasonIdentityProvidersUnresolved {
			return false, nil
		}
		if ready.Status != metav1.ConditionFalse || !strings.Contains(ready.Message, wantCause.Error()) {
			return false, errors.New("unresolved identity provider status did not explain the expected lookup failure")
		}
		if current.Status.Cloudflare.DnsRecordId != "" || len(current.Status.Cloudflare.AccessApplications) != 0 {
			return false, errors.New("the rejected exposure reports published DNS or Access applications")
		}
		return true, nil
	})
}

func readIdentitySmokeResource[T any](h *smokeHarness, sdk *cf.Client, path, label string) T {
	h.t.Helper()
	var response struct {
		Success bool `json:"success"`
		Result  T    `json:"result"`
	}
	must(h.t, h.fixtureError(sdk.Get(h.ctx, path, nil, &response)), "read "+label+" from Cloudflare")
	if !response.Success {
		h.t.Fatalf("Cloudflare did not report a successful read of %s", label)
	}
	return response.Result
}

func assertIdentitySmokePolicy(h *smokeHarness, sdk *cf.Client, accessPath, policyID, amr, providerID string) {
	h.t.Helper()
	type policyReadback struct {
		ID       string `json:"id"`
		Decision string `json:"decision"`
		Require  []struct {
			AuthMethod struct {
				Method string `json:"auth_method"`
			} `json:"auth_method"`
			LoginMethod struct {
				ID string `json:"id"`
			} `json:"login_method"`
		} `json:"require"`
	}
	actual := readIdentitySmokeResource[policyReadback](h, sdk, accessPath+"policies/"+policyID, "managed reusable Access policy")
	if actual.ID != policyID || actual.Decision != "allow" || len(actual.Require) != 1 ||
		actual.Require[0].AuthMethod.Method != amr || actual.Require[0].LoginMethod.ID != providerID {
		h.t.Fatal("reusable allow policy did not round-trip the expected authentication rule")
	}
}

func readIdentitySmokeApps(h *smokeHarness, sdk *cf.Client, accessPath, hostname, policyID, providerID string,
	statuses []cfztv1alpha1.ExposureAccessApplicationStatus,
) map[string]pathAccessApp {
	h.t.Helper()
	type appReadback struct {
		ID       string   `json:"id"`
		Domain   string   `json:"domain"`
		Audience string   `json:"aud"`
		Allowed  []string `json:"allowed_idps"`
		Instant  bool     `json:"auto_redirect_to_identity"`
		Policies []struct {
			ID string `json:"id"`
		} `json:"policies"`
	}
	if len(statuses) != 2 {
		h.t.Fatalf("expected two tracked identity provider smoke applications, got %d", len(statuses))
	}
	apps := make(map[string]pathAccessApp, len(statuses))
	var allowed []string
	if providerID != "" {
		allowed = []string{providerID}
	}
	for _, target := range []struct{ name, prefix string }{{"root", ""}, {"admin", "/admin"}} {
		status := h.accessApplicationStatus(statuses, target.name)
		if status.AppID == "" || status.PolicyHash == "" || status.CanonicalDomainHash == "" ||
			(providerID != "" && !status.AuthenticationManaged) {
			h.t.Fatalf("incomplete status for the %s Access application", target.name)
		}
		actual := readIdentitySmokeResource[appReadback](h, sdk, accessPath+"apps/"+status.AppID, target.name+" Access application")
		if actual.ID != status.AppID || actual.Domain != hostname+target.prefix || len(actual.Audience) != 64 ||
			len(actual.Policies) != 1 || actual.Policies[0].ID != policyID {
			h.t.Fatalf("incorrect domain, audience or policy binding on the %s Access application", target.name)
		}
		if !slices.Equal(actual.Allowed, allowed) || actual.Instant != (providerID != "" && target.name == "root") {
			h.t.Fatalf("the %s Access application did not round-trip the expected identity provider settings", target.name)
		}
		apps[target.prefix] = pathAccessApp{id: actual.ID, audience: actual.Audience}
	}
	if apps[""].audience == apps["/admin"].audience {
		h.t.Fatal("the root and admin Access applications share an audience")
	}
	return apps
}
