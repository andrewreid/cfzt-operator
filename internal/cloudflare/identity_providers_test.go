package cloudflare

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	cf "github.com/cloudflare/cloudflare-go/v4"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/cloudflare/cloudflare-go/v4/zero_trust"
	"golang.org/x/time/rate"
)

const (
	testProviderA = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	testProviderB = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
)

func TestFakeIdentityProviderRefResolution(t *testing.T) {
	fake := NewFake()
	fake.AddIdentityProvider(testProviderA, "kanidm")
	fake.AddIdentityProvider(testProviderB, "other")
	resolver := fake.IdentityProviders()
	refs := []IdentityProviderRef{{Name: "other"}, {UUID: strings.ToUpper(testProviderA)}, {Name: "kanidm"}}
	got, err := resolver.Resolve(t.Context(), refs)
	if err != nil || !slices.Equal(got, []string{testProviderB, testProviderA, testProviderA}) {
		t.Fatalf("Resolve returned %v, %v", got, err)
	}
	if _, err := resolver.Resolve(t.Context(), []IdentityProviderRef{{Name: "Kanidm"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Resolve case mismatch: %v, want ErrNotFound", err)
	}
	fake.AddIdentityProvider(testProviderB, "kanidm")
	if _, err := resolver.Resolve(t.Context(), refs[1:]); !errors.Is(err, ErrConflict) {
		t.Fatalf("Resolve ambiguous name: %v, want ErrConflict", err)
	}
	fake.RemoveIdentityProvider(testProviderA)
	if _, err := resolver.Resolve(t.Context(), refs[1:2]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Resolve missing UUID: %v, want ErrNotFound", err)
	}
}

func TestSDKIdentityProviderRefResolution(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/accounts/account/access/identity_providers" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"result":[{"id":"`+testProviderA+`","name":"One-time PIN","type":"onetimepin"},{"id":"`+testProviderB+`","name":"kanidm","type":"oidc","config":{"client_id":"unused"}}]}`)
	}))
	t.Cleanup(server.Close)
	client := &RealClient{
		api: cf.NewClient(option.WithBaseURL(server.URL), option.WithAPIToken("test-token")), accountID: "account", limiter: rate.NewLimiter(rate.Inf, 1),
	}
	if got, err := client.IdentityProviders().Resolve(t.Context(), nil); err != nil || len(got) != 0 || calls.Load() != 0 {
		t.Fatalf("empty Resolve returned %v, %v after %d requests", got, err, calls.Load())
	}
	got, err := client.IdentityProviders().Resolve(t.Context(), []IdentityProviderRef{{Name: "One-time PIN"}, {UUID: testProviderB}})
	if err != nil || !slices.Equal(got, []string{testProviderA, testProviderB}) || calls.Load() != 1 {
		t.Fatalf("Resolve returned %v, %v after %d requests", got, err, calls.Load())
	}
}

func TestCoordinatorIdentityProviderResolutionWire(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		err  error
	}{
		{"ordered IDs", `{"Result":["` + testProviderA + `","` + testProviderB + `"]}`, nil},
		{"mismatched UUID", `{"Result":["` + testProviderB + `","` + testProviderA + `"]}`, ErrUnavailable},
		{"missing ID", `{"Result":["` + testProviderA + `"]}`, ErrUnavailable},
		{"invalid ID", `{"Result":["` + testProviderA + `","invalid"]}`, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs := []IdentityProviderRef{{UUID: testProviderA}, {Name: "kanidm"}}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Op    string
					Scope Scope
					Input struct{ Refs []IdentityProviderRef }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				} else if req.Op != identityProvidersResolveOp || req.Scope.Kind != scopeKindAccessPolicy || !slices.Equal(req.Input.Refs, refs) {
					t.Errorf("unexpected request: %+v", req)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)
			client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
			ctx := WithScope(t.Context(), Scope{Kind: scopeKindAccessPolicy, UID: "policy-uid"})
			got, err := client.IdentityProviders().Resolve(ctx, refs)
			if !errors.Is(err, tc.err) || tc.err == nil && !slices.Equal(got, []string{testProviderA, testProviderB}) {
				t.Fatalf("Resolve returned %v, %v, want error %v", got, err, tc.err)
			}
		})
	}
}

func TestCoordinatorIdentityChangesRequireAwareOperations(t *testing.T) {
	expected := []string{
		"AccessApplications.CreateAuthenticated", "AccessApplications.UpdateAuthenticated", "AccessApplications.VerifyAuthentication",
		"DNSRecords.CreateAuthenticated", "AccessPolicies.CreateWithIdentity", "AccessPolicies.UpdateWithIdentity",
	}
	var requests []string
	var requestMu sync.Mutex
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req coordinatorRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		requestMu.Lock()
		requests = append(requests, req.Op)
		requestMu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, wireInvalidResponse)
	}))
	t.Cleanup(server.Close)
	client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
	exposure := WithScope(t.Context(), Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, Hostname: testFailoverHostname})
	policy := WithScope(t.Context(), Scope{Kind: scopeKindAccessPolicy, UID: "policy-uid"})
	auth := &AccessAuthentication{AllowedIdPs: []string{testProviderA}, InstantAuth: true}
	_, createErr := client.AccessApplications().Create(exposure, AccessApplicationInput{Authentication: auth})
	_, resetErr := client.AccessApplications().Update(exposure, testWireAppID, AccessApplicationInput{UpdateAuthentication: true})
	verifyErr := client.AccessApplications().Verify(exposure, AccessApplicationVerification{
		Applications: []AccessApplicationExpectation{{ID: testWireAppID, Authentication: defaultAccessAuthentication()}},
	})
	_, dnsErr := client.DNSRecords().Create(exposure, DNSRecordInput{
		Type: dnsTypeCNAME, Proxied: true, AccessAppIDs: []string{testWireAppID},
		AccessAppAuthentication: []AccessApplicationAuthenticationExpectation{{ID: testWireAppID, Authentication: auth}},
	})
	_, policyCreateErr := client.AccessPolicies().Create(policy, AccessPolicyInput{Decision: "allow", Require: []AccessRule{{AuthenticationMethod: "mfa"}}})
	_, policyResetErr := client.AccessPolicies().Update(policy, "policy", AccessPolicyInput{Decision: "allow", UpdateIdentity: true})
	for _, err := range []error{createErr, resetErr, verifyErr, dnsErr, policyCreateErr, policyResetErr} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("old coordinator returned %v, want ErrInvalid", err)
		}
	}
	requestMu.Lock()
	defer requestMu.Unlock()
	if !slices.Equal(requests, expected) {
		t.Fatalf("operations = %v, want %v", requests, expected)
	}
}

func TestSDKAccessIdentityFields(t *testing.T) {
	auth := &AccessAuthentication{AllowedIdPs: []string{testProviderA}, InstantAuth: true}
	const selectedProvider = `["` + testProviderA + `"]`
	for _, tc := range []struct {
		body       any
		allowedIDs string
		redirect   string
	}{
		{accessNewBody(AccessApplicationInput{Authentication: auth}), selectedProvider, "true"},
		{accessUpdateBody(AccessApplicationInput{Authentication: auth}), selectedProvider, "true"},
		{accessUpdateBody(AccessApplicationInput{UpdateAuthentication: true}), "[]", "false"},
		{accessUpdateBody(AccessApplicationInput{}), "", ""},
	} {
		data, err := json.Marshal(tc.body)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		if string(fields["allowed_idps"]) != tc.allowedIDs || string(fields["auto_redirect_to_identity"]) != tc.redirect {
			t.Errorf("SDK fields = %s, want allowed_idps %q and auto_redirect_to_identity %q", data, tc.allowedIDs, tc.redirect)
		}
	}

	var response zero_trust.AccessApplicationListResponse
	if err := json.Unmarshal([]byte(`{"type":"self_hosted","allowed_idps":["`+testProviderA+`"],"auto_redirect_to_identity":true}`), &response); err != nil {
		t.Fatal(err)
	}
	if got := accessAppFromListResponse(response).Authentication; !reflect.DeepEqual(got, auth) {
		t.Fatalf("SDK read authentication = %#v, want %#v", got, auth)
	}

	rules := []AccessRule{{LoginMethod: testProviderA}, {AuthenticationMethod: "mfa"}}
	data, err := json.Marshal(toAccessRuleParams(rules))
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"login_method":{"id":"` + testProviderA + `"}},{"auth_method":{"auth_method":"mfa"}}]`; string(data) != want {
		t.Fatalf("SDK policy rule wire = %s, want %s", data, want)
	}
	var returned []zero_trust.AccessRule
	if err := json.Unmarshal(data, &returned); err != nil {
		t.Fatal(err)
	}
	if got, err := fromAccessRules(returned); err != nil || !slices.Equal(got, rules) {
		t.Fatalf("SDK read policy rules = %v, %v", got, err)
	}
}
