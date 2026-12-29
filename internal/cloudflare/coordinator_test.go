package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
)

func TestCoordinatorURL(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		valid    bool
	}{
		{"https://coordinator.example.com", true},
		{"https://coordinator.example.com/", true},
		{"https://coordinator.example.com/v1/execute", true},
		{"https://[::1]:8443", true},
		{"http://coordinator.example.com", false},
		{"coordinator.example.com", false},
		{"https:///v1/execute", false},
		{"https://site:credential@coordinator.example.com", false},
		{"https://coordinator.example.com/v1/execute?secret=credential", false},
		{"https://coordinator.example.com/#credential", false},
		{"https://coordinator.example.com/v1/%65xecute", false},
		{"https://coordinator.example.com/other", false},
	} {
		err := ValidateCoordinatorURL(tc.endpoint)
		if (err == nil) != tc.valid || err != nil && strings.Contains(err.Error(), "credential") {
			t.Errorf("ValidateCoordinatorURL(%q) = %v", tc.endpoint, err)
		}
	}
}

const (
	wireTestCredential  = "wire-test-credential-fixture-0123456789ABCDE"
	wireInvalidResponse = `{"Code":"Invalid"}`
	testWireTunnelID    = "tunnel-id"
	testWireZoneID      = "zone"
	testWireAppID       = "app-id"
	testWireCNAME       = testWireTunnelID + ".cfargotunnel.com"
	testWireDNSComment  = "owner"
)

func TestCoordinatorRoutedAccessVerificationWire(t *testing.T) {
	const appID = "path-app"
	const expectedBase = `{"Applications":[{"ID":"path-app","Domains":["path.example.com/api"],"PolicyUUIDs":["allow-id","bypass-id"]}]}`
	const expectedRecheck = `{"Applications":[{"ID":"path-app","Domains":["path.example.com/api"],"PolicyUUIDs":["allow-id","bypass-id"],"BypassPolicyUUIDs":["bypass-id"]}],"RecheckBypass":true}`
	requests := make(chan json.RawMessage, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Op    string
			Input json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Op != "AccessApplications.Verify" {
			t.Errorf("verification request = %#v, %v", request, err)
		}
		requests <- request.Input
		_, _ = io.WriteString(w, `{"Result":null}`)
	}))
	t.Cleanup(server.Close)
	client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
	ctx := WithScope(t.Context(), Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, Hostname: "path.example.com", TunnelID: testWireTunnelID})
	request := AccessApplicationVerification{Applications: []AccessApplicationExpectation{{
		ID: appID, Domains: []string{"path.example.com/api"}, PolicyUUIDs: []string{"allow-id", "bypass-id"},
	}}}
	if err := client.AccessApplications().Verify(ctx, request); err != nil {
		t.Fatal(err)
	}
	if wire := string(<-requests); wire != expectedBase {
		t.Fatalf("unmarked verification = %s, want %s", wire, expectedBase)
	}
	request.Applications[0].BypassPolicyUUIDs = []string{"bypass-id"}
	request.RecheckBypass = true
	if err := client.AccessApplications().Verify(ctx, request); err != nil {
		t.Fatal(err)
	}
	if wire := string(<-requests); wire != expectedRecheck {
		t.Fatalf("conditional recheck = %s, want %s", wire, expectedRecheck)
	}
}

func TestCoordinatorOriginRequestRequiresVersionedOperation(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Op    string
			Input TunnelConfiguration
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Op != updateConfigurationV2Op || request.Input.Ingress[0].OriginRequest == nil {
			t.Errorf("request lost configured origin options: %#v", request)
		}
		// A Worker that predates the versioned operation rejects unknown operations.
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, wireInvalidResponse)
	}))
	t.Cleanup(server.Close)
	client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
	ctx := WithScope(t.Context(), Scope{Kind: scopeKindTunnel, UID: testTunnelUID})
	config := TunnelConfiguration{Ingress: []IngressRule{
		{Hostname: testFailoverHostname, Service: "https://origin:443", OriginRequest: &OriginRequest{OriginServerName: testOriginServerName}},
		{Service: catchAllService},
	}}
	if err := client.Configurations().Update(ctx, testWireTunnelID, config); !errors.Is(err, ErrInvalid) {
		t.Fatalf("versioned update against older Worker = %v, want ErrInvalid", err)
	}
	config.Ingress[0].Service = "http://origin:80"
	if err := client.Configurations().Update(ctx, testWireTunnelID, config); !errors.Is(err, ErrInvalid) {
		t.Fatalf("TLS options for an HTTP origin = %v, want ErrInvalid", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1 versioned request", got)
	}
}

func TestCoordinatorAccessBypassUsesRoutedOperation(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Op    string
			Input TunnelConfiguration
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		} else if request.Op != updateConfigurationV3Op || len(request.Input.Ingress) != 3 ||
			!request.Input.Ingress[0].AccessBypass || request.Input.Ingress[0].AccessAppID != testWireAppID {
			t.Errorf("request lost verified Bypass application: %#v", request)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"Result":null}`)
	}))
	t.Cleanup(server.Close)
	client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
	ctx := WithScope(t.Context(), Scope{Kind: scopeKindTunnel, UID: testTunnelUID})
	config := TunnelConfiguration{Ingress: []IngressRule{
		{Hostname: testFailoverHostname, Path: IngressPath("/api", false), Service: "http://origin:80", AccessAppID: testWireAppID, AccessBypass: true},
		{Hostname: testFailoverHostname, Service: catchAllService},
		{Service: catchAllService},
	}}
	if err := client.Configurations().Update(ctx, testWireTunnelID, config); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1 routed request", got)
	}
}

func TestCoordinatorProtectedDNSRequiresProtectedOperation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"legacy worker", http.StatusBadRequest, wireInvalidResponse, ErrInvalid},
		{"waiting for enforcement", http.StatusConflict, `{"Code":"AccessPending"}`, ErrAccessPending},
		{"staged record", http.StatusOK, `{"Result":{"ID":"record-id","ZoneID":"zone","Name":"app.example.com","Type":"CNAME","Content":"00000000-0000-0000-0000-000000000000.cfargotunnel.com","Proxied":true,"Comment":"owner"}}`, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var request coordinatorRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Op != "DNSRecords.CreateProtected" {
					t.Errorf("expected a protected DNS request, got %q with decode error %v", request.Op, err)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
			ctx := WithScope(t.Context(), Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, Hostname: testFailoverHostname, TunnelID: testWireTunnelID})
			in := DNSRecordInput{ZoneID: testWireZoneID, Name: testFailoverHostname, Type: dnsTypeCNAME, Content: testWireCNAME,
				Proxied: true, Comment: testWireDNSComment, AccessAppIDs: []string{testWireAppID}}
			record, err := client.DNSRecords().Create(ctx, in)
			if record != nil || !errors.Is(err, tc.want) || requests.Load() != 1 {
				t.Fatalf("protected DNS create = %#v, %v after %d requests, want %v after one request", record, err, requests.Load(), tc.want)
			}
		})
	}
}

func TestCoordinatorFailoverRenewalWire(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var request struct {
			Op    string
			Scope Scope
			Input json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		wantInput := `{"LeaseSeconds":60,"ConfigurationFingerprint":"` + evidenceA + `"}`
		if request.Op != "Failover.Renew" || request.Scope.Generation != 8 ||
			request.Scope.ConfigurationFingerprint != "" || string(request.Input) != wantInput {
			t.Errorf("renewal request = %#v with input %s", request, request.Input)
		}
		_, _ = io.WriteString(w, `{"Result":{"Owner":"home","TunnelID":"tunnel-id","Generation":8,"Action":"Renew","RenewedAt":140,"ExpiresAt":200}}`)
	}))
	defer server.Close()
	client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
	scope := Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, Hostname: testFailoverHostname,
		Group: testFailoverGroup, TunnelID: testWireTunnelID, Generation: 8}
	ctx := WithScope(t.Context(), scope)
	input := FailoverRenewalInput{SiteID: testSiteHome, LeaseSeconds: 60, ConfigurationFingerprint: evidenceA}
	state, err := client.Failover().Renew(ctx, input)
	if err != nil || state.Action != FailoverRenew || state.ExpiresAt != 200 {
		t.Fatalf("renewal = %#v, %v", state, err)
	}
	input.ConfigurationFingerprint = ""
	if _, err := client.Failover().Renew(ctx, input); !errors.Is(err, ErrInvalid) || requests.Load() != 1 {
		t.Fatalf("renewal without a confirmed fingerprint = %v after %d requests", err, requests.Load())
	}
}

func TestCoordinatorFailoverEvidenceRequiresVersionedResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"unsupported operation", http.StatusBadRequest, wireInvalidResponse, ErrInvalid},
		{"legacy response", http.StatusOK, `{"Result":{"Action":"Acquire"}}`, ErrUnavailable},
		{"missing match requirement", http.StatusOK, `{"Result":{"Action":"Acquire","ConfigurationResult":"Match"}}`, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var request coordinatorRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Op != decideFailoverV2Op {
					t.Errorf("expected a V2 decision request, got operation %q with decode error %v", request.Op, err)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
			ctx := WithScope(t.Context(), Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, Hostname: testFailoverHostname,
				Group: testFailoverGroup, TunnelID: testWireTunnelID})
			state, err := client.Failover().Decide(ctx, FailoverInput{Evidence: true, ConfigurationFingerprint: evidenceA})
			if state != nil || !errors.Is(err, tc.want) || requests.Load() != 1 {
				t.Fatalf("V2 decision = %#v, %v after %d requests, want %v after one request", state, err, requests.Load(), tc.want)
			}
		})
	}
}

func TestCoordinatorHealthAwareRequiresVersionedResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"unsupported operation", http.StatusBadRequest, wireInvalidResponse, ErrInvalid},
		{"V2 response", http.StatusOK, `{"Result":{"Action":"Hold","ConfigurationResult":"Match","MatchRequired":true}}`, ErrUnavailable},
		{"inconsistent decision", http.StatusOK, `{"Result":{"Action":"Hold","ConfigurationResult":"Match","MatchRequired":true,"HealthDecision":"Draining"}}`, ErrUnavailable},
		{"missing cutover status", http.StatusOK, `{"Result":{"Action":"Acquire","ConfigurationResult":"Match","MatchRequired":true,"HealthDecision":"Serving"}}`, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var request coordinatorRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Op != decideFailoverV3Op {
					t.Errorf("expected V3 decision request, got operation %q with decode error %v", request.Op, err)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
			ctx := WithScope(t.Context(), Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, Hostname: testFailoverHostname,
				Group: testFailoverGroup, TunnelID: testWireTunnelID})
			in := FailoverInput{Policy: failoverPolicyHealthAware, RequireMatch: true, ConfigurationFingerprint: evidenceA, CooldownSeconds: 60}
			if state, err := client.Failover().Decide(ctx, in); state != nil || !errors.Is(err, ErrInvalid) || requests.Load() != 0 {
				t.Fatalf("HealthAware without evidence sent %d requests and got %#v, %v", requests.Load(), state, err)
			}
			in.Evidence = true
			state, err := client.Failover().Decide(ctx, in)
			if state != nil || !errors.Is(err, tc.want) || requests.Load() != 1 {
				t.Fatalf("V3 decision = %#v, %v after %d requests, want %v after one request", state, err, requests.Load(), tc.want)
			}
		})
	}
}

func TestCoordinatorWireFormat(t *testing.T) {
	scope := Scope{Kind: scopeKindExposure, UID: "exposure-uid", Hostname: testFailoverHostname, Group: testFailoverGroup, TunnelID: testWireTunnelID, Generation: 7}
	ctx := WithScope(t.Context(), scope)
	switchoverScope := scope
	switchoverScope.ConfigurationFingerprint = evidenceA
	for _, tc := range []struct {
		op             string
		scope          Scope
		requestFields  string
		responseResult string
		call           func(Client) error
	}{
		{
			op: "Tunnels.Get", scope: Scope{Kind: scopeKindTunnel, UID: testTunnelUID},
			requestFields:  `{"ID":"tunnel-id"}`,
			responseResult: `{"ID":"tunnel-id","Name":"home"}`,
			call: func(client Client) error {
				tunnel, err := client.Tunnels().Get(WithScope(ctx, Scope{Kind: scopeKindTunnel, UID: testTunnelUID}), testWireTunnelID)
				if err == nil && (tunnel.ID != testWireTunnelID || tunnel.Name != testSiteHome) {
					t.Errorf("decoded tunnel %#v", tunnel)
				}
				return err
			},
		},
		{
			op:            "DNSRecords.List",
			requestFields: `{"ZoneID":"zone","Name":"app.example.com","Type":"CNAME"}`, responseResult: testNullResult,
			call: func(client Client) error {
				records, err := client.DNSRecords().List(ctx, testWireZoneID, testFailoverHostname, dnsTypeCNAME)
				if err == nil && len(records) != 0 {
					t.Errorf("decoded record list %#v", records)
				}
				return err
			},
		},
		{
			op:             "DNSRecords.Update",
			requestFields:  `{"ID":"record-id","Input":{"ZoneID":"zone","Name":"app.example.com","Type":"CNAME","Content":"tunnel-id.cfargotunnel.com","Proxied":true,"Comment":"owner"}}`,
			responseResult: `{"ID":"record-id"}`,
			call: func(client Client) error {
				_, err := client.DNSRecords().Update(ctx, "record-id", DNSRecordInput{
					ZoneID: testWireZoneID, Name: testFailoverHostname, Type: dnsTypeCNAME, Content: testWireCNAME, Proxied: true, Comment: testWireDNSComment,
				})
				return err
			},
		},
		{
			op:             "DNSRecords.CreateProtected",
			requestFields:  `{"Input":{"ZoneID":"zone","Name":"app.example.com","Type":"CNAME","Content":"tunnel-id.cfargotunnel.com","Proxied":true,"Comment":"owner","AccessAppIDs":["app-id","path-app-id"]}}`,
			responseResult: `{"ID":"record-id","ZoneID":"zone","Name":"app.example.com","Type":"CNAME","Content":"tunnel-id.cfargotunnel.com","Proxied":true,"Comment":"owner"}`,
			call: func(client Client) error {
				_, err := client.DNSRecords().Create(ctx, DNSRecordInput{
					ZoneID: testWireZoneID, Name: testFailoverHostname, Type: dnsTypeCNAME, Content: testWireCNAME, Proxied: true, Comment: testWireDNSComment,
					AccessAppIDs: []string{testWireAppID, "path-app-id"},
				})
				return err
			},
		},
		{
			op:             "DNSRecords.UpdateProtected",
			requestFields:  `{"ID":"record-id","Input":{"ZoneID":"zone","Name":"app.example.com","Type":"CNAME","Content":"tunnel-id.cfargotunnel.com","Proxied":true,"Comment":"owner","AccessAppIDs":["app-id","path-app-id"]}}`,
			responseResult: `{"ID":"record-id","ZoneID":"zone","Name":"app.example.com","Type":"CNAME","Content":"tunnel-id.cfargotunnel.com","Proxied":true,"Comment":"owner"}`,
			call: func(client Client) error {
				_, err := client.DNSRecords().Update(ctx, "record-id", DNSRecordInput{
					ZoneID: testWireZoneID, Name: testFailoverHostname, Type: dnsTypeCNAME, Content: testWireCNAME, Proxied: true, Comment: testWireDNSComment,
					AccessAppIDs: []string{testWireAppID, "path-app-id"},
				})
				return err
			},
		},
		{
			op:             "AccessApplications.Update",
			requestFields:  `{"ID":"app-id","Input":{"Name":"app","Domains":["app.example.com/path"],"PolicyUUIDs":["policy-id"],"Tags":["tag"]}}`,
			responseResult: `{"ID":"app-id","PolicyUUIDs":["policy-id"]}`,
			call: func(client Client) error {
				app, err := client.AccessApplications().Update(ctx, testWireAppID, AccessApplicationInput{
					Name: "app", Domains: []string{"app.example.com/path"}, PolicyUUIDs: []string{"policy-id"}, Tags: []string{"tag"},
				})
				if err == nil && !reflect.DeepEqual(app.PolicyUUIDs, []string{"policy-id"}) {
					t.Errorf("decoded app %#v", app)
				}
				return err
			},
		},
		{
			op: "AccessTags.Delete", requestFields: `{"Name":"tag"}`, responseResult: testNullResult,
			call: func(client Client) error { return client.AccessTags().Delete(ctx, "tag") },
		},
		{
			op:             "Failover.Decide",
			requestFields:  `{"Input":{"Policy":"Manual","LeaseSeconds":90,"ForceToken":"promote"}}`,
			responseResult: `{"Owner":"home","TunnelID":"tunnel-id","Generation":8,"RenewedAt":100,"ExpiresAt":190,"Action":"Acquire","RetryAfterSeconds":45,"DNSClaimed":true,"AccessClaimed":true}`,
			call: func(client Client) error {
				state, err := client.Failover().Decide(ctx, FailoverInput{
					Policy: failoverPolicyManual, LeaseSeconds: 90, ForceToken: "promote", SiteID: testLocalSite,
					ConfigurationFingerprint: evidenceA, RequireMatch: true, BlockAcquisition: true, CheckDNS: true,
				})
				want := FailoverState{Owner: testSiteHome, TunnelID: testWireTunnelID, Generation: 8, RenewedAt: 100, ExpiresAt: 190, Action: FailoverAcquire, RetryAfterSeconds: 45, DNSClaimed: true, AccessClaimed: true}
				return checkWireFailoverResult(t, state, err, want)
			},
		},
		{
			op:             decideFailoverV2Op,
			requestFields:  `{"Input":{"Policy":"Automatic","LeaseSeconds":60,"ForceToken":"","ConfigurationFingerprint":"` + evidenceA + `","RequireMatch":false,"BlockAcquisition":false}}`,
			responseResult: `{"Action":"Acquire","ConfigurationResult":"Pending","MatchRequired":false}`,
			call: func(client Client) error {
				state, err := client.Failover().Decide(ctx, FailoverInput{
					Policy: failoverPolicyAutomatic, LeaseSeconds: 60, SiteID: testLocalSite,
					Evidence: true, ConfigurationFingerprint: evidenceA, CheckAccess: true,
				})
				if err == nil && (state.Action != FailoverAcquire || state.ConfigurationResult != ConfigurationPending || state.MatchRequired) {
					t.Errorf("decoded V2 decision %#v", state)
				}
				return err
			},
		},
		{
			op: decideFailoverV3Op,
			requestFields: `{"Input":{"Policy":"HealthAware","LeaseSeconds":60,"ForceToken":"","ConfigurationFingerprint":"` + evidenceA +
				`","RequireMatch":true,"BlockAcquisition":false,"EvidenceExpiresAtMillis":1005000,"HealthState":"Healthy",` +
				`"HealthExpiresAtMillis":1010000,"Priority":42,"CooldownSeconds":600,"Maintenance":true}}`,
			responseResult: `{"Action":"Blocked","ConfigurationResult":"Match","MatchRequired":true,"HealthDecision":"Ineligible","CooldownUntil":1030}`,
			call: func(client Client) error {
				state, err := client.Failover().Decide(ctx, FailoverInput{
					Policy: failoverPolicyHealthAware, LeaseSeconds: 60, SiteID: testLocalSite, Evidence: true, RequireMatch: true,
					ConfigurationFingerprint: evidenceA, HealthState: FailoverHealthHealthy, HealthExpiresAtMillis: 1010000,
					EvidenceExpiresAtMillis: 1005000, Priority: 42, CooldownSeconds: 600, Maintenance: true, CheckAccess: true,
				})
				want := FailoverState{Action: FailoverBlocked, ConfigurationResult: ConfigurationMatch, MatchRequired: true,
					HealthDecision: HealthDecisionIneligible, CooldownUntil: 1030}
				return checkWireFailoverResult(t, state, err, want)
			},
		},
		{
			op:             confirmFailoverOp,
			requestFields:  `{"Input":{"ConfigurationFingerprint":"` + evidenceA + `"}}`,
			responseResult: `{"Action":"Hold","ConfigurationResult":"Match","MatchRequired":true}`,
			call: func(client Client) error {
				state, err := client.Failover().Confirm(ctx, FailoverInput{
					ConfigurationFingerprint: evidenceA, Evidence: true, RequireMatch: true, SiteID: testLocalSite,
				})
				if err == nil && (state.ConfigurationResult != ConfigurationMatch || !state.MatchRequired) {
					t.Errorf("decoded confirmation %#v", state)
				}
				return err
			},
		},
		{
			op: "Failover.Inspect", requestFields: `{}`, responseResult: `{"Action":"Wait"}`,
			call: func(client Client) error {
				_, err := client.Failover().Inspect(ctx, FailoverInput{SiteID: testLocalSite})
				return err
			},
		},
		{
			op: "Failover.Release", requestFields: `{"Input":{"CheckDNS":true,"CheckAccess":false}}`, responseResult: `{"Action":"Released"}`,
			call: func(client Client) error {
				_, err := client.Failover().Release(ctx, FailoverInput{CheckDNS: true, SiteID: testLocalSite})
				return err
			},
		},
		{
			op: switchoverOp, scope: switchoverScope,
			requestFields:  `{"Input":{"Action":"Poll","RequestID":"request-1","TargetSite":"peer","DeadlineMillis":1030000}}`,
			responseResult: `{"Phase":"Verifying","Reason":"WaitingForConfirmation","TargetTunnelID":"peer-tunnel","TargetGeneration":8}`,
			call: func(client Client) error {
				state, err := client.Failover().Switchover(WithScope(ctx, switchoverScope), SwitchoverInput{
					Action: SwitchoverPoll, RequestID: "request-1", TargetSite: testSitePeer, DeadlineMillis: 1030000, SiteID: testLocalSite,
				})
				want := SwitchoverState{Phase: SwitchoverVerifying, Reason: "WaitingForConfirmation", TargetTunnelID: testPeerTunnelID, TargetGeneration: 8}
				if err == nil && *state != want {
					t.Errorf("decoded switchover %#v, want %#v", state, want)
				}
				return err
			},
		},
		{
			op: "TunnelRoutes.CleanupPending", scope: Scope{Kind: scopeKindTunnelRoute, UID: testRouteUID},
			requestFields: `{}`, responseResult: testNullResult,
			call: func(client Client) error {
				return CleanupPending(WithScope(ctx, Scope{Kind: scopeKindTunnelRoute, UID: testRouteUID}), client)
			},
		},
	} {
		t.Run(tc.op, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.RequestURI() != "/v1/execute" ||
					r.Header.Get("Authorization") != "Bearer "+wireTestCredential ||
					r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" ||
					r.Header.Get("Cache-Control") != "no-store" {
					t.Error("coordinator request has incorrect method, path or headers")
				}
				var got map[string]any
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				var want map[string]any
				if err := json.Unmarshal([]byte(tc.requestFields), &want); err != nil {
					t.Error(err)
				}
				want["AccountID"], want["SiteID"], want["Op"] = "account", testSiteHome, tc.op
				wantScope := tc.scope
				if wantScope.Kind == "" {
					wantScope = scope
				}
				body, _ := json.Marshal(wantScope)
				var scopeFields map[string]any
				_ = json.Unmarshal(body, &scopeFields)
				want["Scope"] = scopeFields
				if !reflect.DeepEqual(got, want) {
					t.Errorf("request = %#v, want %#v", got, want)
				}
				_, _ = io.WriteString(w, `{"Result":`+tc.responseResult+`}`)
			}))
			defer server.Close()
			client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
			if err := tc.call(client); err != nil {
				t.Fatalf("%s: %v", tc.op, err)
			}
		})
	}
}

func TestCoordinatorSwitchoverRejectsSuccessWithoutNewEpoch(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Result":{"Phase":"Succeeded","Reason":"SwitchoverVerified","TargetTunnelID":"peer-tunnel","TargetGeneration":7}}`)
	}))
	t.Cleanup(server.Close)
	client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
	ctx := WithScope(t.Context(), Scope{
		Kind: scopeKindExposure, UID: testHomeExposureUID, Hostname: testFailoverHostname, Group: testFailoverGroup,
		TunnelID: testHomeTunnelID, Generation: 7, ConfigurationFingerprint: evidenceA,
	})
	state, err := client.Failover().Switchover(ctx, SwitchoverInput{
		Action: SwitchoverPoll, RequestID: testSwitchoverID, TargetSite: testSitePeer, DeadlineMillis: testSwitchoverDeadlineMS,
	})
	if state != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Switchover = %#v, %v, want ErrUnavailable", state, err)
	}
}

func checkWireFailoverResult(t *testing.T, state *FailoverState, err error, want FailoverState) error {
	t.Helper()
	if err == nil && *state != want {
		t.Errorf("decoded state %#v, want %#v", state, want)
	}
	return err
}

func TestCoordinatorSanitizesErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"NotFound", 404, `{"Code":"NotFound","Message":"sensitive"}`, ErrNotFound},
		{"Conflict", 409, `{"Code":"Conflict","Message":"sensitive"}`, ErrConflict},
		{"UnsupportedAccessRule", 422, `{"Code":"UnsupportedAccessRule"}`, ErrUnsupportedAccessRule},
		{"Forbidden", 403, `{"Code":"Forbidden"}`, ErrForbidden},
		{"Invalid", 400, `{"Code":"Invalid"}`, ErrInvalid},
		{"RateLimited", 429, `{"Code":"RateLimited"}`, ErrRateLimited},
		{"Unavailable", 503, `{"Code":"Unavailable"}`, ErrUnavailable},
		{"unknown", 500, `{"Code":"sensitive"}`, ErrUnavailable},
		{"malformed JSON", 200, `{"Result":"sensitive"`, ErrUnavailable},
		{"wrong result type", 200, `{"Result":"sensitive"}`, ErrUnavailable},
		{"null object", 200, `{"Result":null}`, ErrUnavailable},
		{"missing result", 200, `{"Other":"sensitive"}`, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
			ctx := WithScope(t.Context(), Scope{Kind: scopeKindTunnel, UID: testTunnelUID})
			result, err := client.Tunnels().Get(ctx, testWireTunnelID)
			if result != nil || !errors.Is(err, tc.want) || strings.Contains(err.Error(), "sensitive") || strings.Contains(err.Error(), wireTestCredential) {
				t.Fatalf("Get = %#v, %v, want %v without response details", result, err, tc.want)
			}
		})
	}
}

func TestCoordinatorRejectsRedirectsAndUnscopedCalls(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/credential-sink", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client := coordinatorForTest(t, server, "account", testSiteHome, wireTestCredential)
	if _, err := client.Tunnels().Get(t.Context(), testWireTunnelID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unscoped Get = %v, want ErrInvalid", err)
	}
	ctx := WithScope(t.Context(), Scope{Kind: scopeKindTunnel, UID: testTunnelUID})
	if _, err := client.Tunnels().Get(ctx, testWireTunnelID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("redirected Get = %v, want ErrUnavailable", err)
	}
	if total := requests.Load(); total != 1 {
		t.Fatalf("made %d requests, want 1", total)
	}
}

func TestLoadRequiresCoordinatorToken(t *testing.T) {
	reader := credentialsTestReader{secret: &corev1.Secret{
		Data: map[string][]byte{defaultAccountIDKey: []byte("account"), "apiToken": []byte("legacy-token")},
	}}
	ref := CredentialsRef{Namespace: "operator", Name: "credentials"}
	account, token, err := Load(t.Context(), reader, ref)
	if err == nil || account != "" || token != "" || !strings.Contains(err.Error(), defaultCoordinatorTokenKey) || strings.Contains(err.Error(), "legacy-token") {
		t.Fatalf("Load returned account %q and error %v, want missing coordinatorToken", account, err)
	}
}

type credentialsTestReader struct {
	k8sclient.Reader
	secret *corev1.Secret
}

func (r credentialsTestReader) Get(_ context.Context, _ k8sclient.ObjectKey, dest k8sclient.Object, _ ...k8sclient.GetOption) error {
	r.secret.DeepCopyInto(dest.(*corev1.Secret))
	return nil
}

func coordinatorForTest(t *testing.T, server *httptest.Server, accountID, siteID, token string) Client {
	t.Helper()
	client, err := NewCoordinator(server.URL, accountID, siteID, token)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := *coordinatorHTTPClient
	httpClient.Transport = server.Client().Transport
	client.(*coordinatorClient).httpClient = &httpClient
	return client
}
