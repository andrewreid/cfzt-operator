package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Exercise the same Worker entry point and account coordinator used in
// deployment. Node supplies in-memory Durable Object storage and a synthetic
// upstream Cloudflare API. The test uses loopback TLS and fixture credentials.
func TestCoordinatorWorkerFailover(t *testing.T) {
	server := startCoordinatorWorker(t)
	home := coordinatorForTest(t, server, testWorkerAccountID, testSiteHome, workerFixtureToken(testSiteHome))
	peer := coordinatorForTest(t, server, testWorkerAccountID, testSitePeer, workerFixtureToken(testSitePeer))

	tunnelCtx := WithScope(t.Context(), Scope{Kind: scopeKindTunnel, UID: "home-tunnel-uid"})
	tunnel, err := home.Tunnels().Get(tunnelCtx, testHomeTunnelID)
	if err != nil || tunnel.ID != testHomeTunnelID || tunnel.Name != testSiteHome {
		t.Fatalf("Get tunnel = %#v, %v", tunnel, err)
	}
	token, err := home.Tunnels().Token(tunnelCtx, tunnel.ID)
	if err != nil || token != "connector-fixture-token" {
		t.Fatalf("Token did not return fixture result, error %v", err)
	}

	hostname := testFailoverHostname
	if err := home.Configurations().Update(tunnelCtx, tunnel.ID, TunnelConfiguration{Ingress: []IngressRule{
		{Hostname: hostname, Service: "http://service:8080"},
		{Service: catchAllService},
	}}); err != nil {
		t.Fatalf("Update configuration: %v", err)
	}

	homeScope := Scope{Kind: scopeKindExposure, UID: testHomeExposureUID, TunnelID: tunnel.ID, Hostname: hostname, Group: testWorkerGroup}
	peerScope := Scope{Kind: scopeKindExposure, UID: testPeerExposureUID, TunnelID: testPeerTunnelID, Hostname: hostname, Group: homeScope.Group}
	homeCtx := WithScope(t.Context(), homeScope)
	peerCtx := WithScope(t.Context(), peerScope)
	decision, err := home.Failover().Decide(homeCtx, FailoverInput{Policy: failoverPolicyAutomatic, LeaseSeconds: 60, SiteID: "local-only"})
	requireFailoverDecision(t, decision, err, FailoverAcquire, 1)
	if decision.Owner != testSiteHome || !decision.DNSClaimed {
		t.Fatalf("acquired home state = %#v, want home owner with DNS claimed", decision)
	}
	homeScope.Generation = decision.Generation
	homeCtx = WithScope(t.Context(), homeScope)
	zone, err := home.Zones().Resolve(homeCtx, hostname)
	if err != nil || zone.ID != testWorkerZoneID {
		t.Fatalf("Resolve = %#v, %v", zone, err)
	}
	input := DNSRecordInput{
		ZoneID: zone.ID, Name: hostname, Type: dnsTypeCNAME, Content: tunnel.ID + ".cfargotunnel.com",
		Proxied: true, Comment: "managed-by=cfzt-operator source-uid=" + homeScope.Group,
	}
	record, err := home.DNSRecords().Create(homeCtx, input)
	if err != nil || record.ID != "fixture-record" || record.Content != input.Content {
		t.Fatalf("Create DNS = %#v, %v", record, err)
	}
	decision, err = peer.Failover().Decide(peerCtx, FailoverInput{Policy: failoverPolicyManual, ForceToken: "promote-peer"})
	requireFailoverDecision(t, decision, err, FailoverAcquire, 2)
	if decision.Owner != testSitePeer {
		t.Fatalf("acquired peer state = %#v, want peer owner", decision)
	}
	peerScope.Generation = decision.Generation
	peerCtx = WithScope(t.Context(), peerScope)
	if err := home.DNSRecords().Delete(homeCtx, zone.ID, record.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("Delete DNS with previous generation = %v, want ErrConflict", err)
	}
	input.Content = peerScope.TunnelID + ".cfargotunnel.com"
	updated, err := peer.DNSRecords().Update(peerCtx, record.ID, input)
	if err != nil || updated.ID != record.ID || updated.Content != input.Content {
		t.Fatalf("Update DNS = %#v, %v", updated, err)
	}
	if _, err := peer.Failover().Release(peerCtx, FailoverInput{CheckDNS: true}); !errors.Is(err, ErrConflict) {
		t.Fatalf("Release before cleanup = %v, want ErrConflict", err)
	}
	if err := peer.DNSRecords().Delete(peerCtx, zone.ID, record.ID); err != nil {
		t.Fatalf("Delete DNS with current generation: %v", err)
	}
	state, err := peer.Failover().Release(peerCtx, FailoverInput{CheckDNS: true})
	requireFailoverDecision(t, state, err, FailoverReleased, peerScope.Generation)

	forged := coordinatorForTest(t, server, testWorkerAccountID, testSitePeer, workerFixtureToken(testSiteHome))
	if _, err := forged.Failover().Inspect(peerCtx, FailoverInput{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Inspect with mismatched credential and site = %v, want ErrForbidden", err)
	}
}

func TestCoordinatorWorkerOriginRequest(t *testing.T) {
	server := startCoordinatorWorker(t)
	home := coordinatorForTest(t, server, testWorkerAccountID, testSiteHome, workerFixtureToken(testSiteHome))
	ctx := WithScope(t.Context(), Scope{Kind: scopeKindTunnel, UID: "home-tunnel-uid"})
	config := TunnelConfiguration{Ingress: []IngressRule{
		{Hostname: "verified.example.com", Service: "https://service:8443", OriginRequest: &OriginRequest{
			OriginServerName: "service.internal", CAPool: "/etc/cfzt/ca/" + strings.Repeat("a", 64) + ".pem",
			HTTPHostHeader: "origin.internal:8443", HTTP2Origin: true, ConnectTimeout: 7, TLSTimeout: 3,
		}},
		{Hostname: "insecure.example.com", Service: "https://[2001:db8::1]:443", OriginRequest: &OriginRequest{NoTLSVerify: true}},
		{Service: catchAllService},
	}}
	if err := home.Configurations().Update(ctx, testHomeTunnelID, config); err != nil {
		t.Fatalf("update configuration with origin requests: %v", err)
	}
}

func workerFixtureToken(site string) string {
	return strings.Repeat(site, 43/len(site)+1)[:43]
}

func startCoordinatorWorker(t *testing.T) *httptest.Server {
	t.Helper()
	return startCoordinatorWorkerWithClock(t, nil)
}

func startCoordinatorWorkerWithClock(t *testing.T, now func() time.Time) *httptest.Server {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js 24 or newer is required for the coordinator integration test")
	}
	version, err := exec.CommandContext(t.Context(), node, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	majorText, _, _ := strings.Cut(strings.TrimPrefix(string(version), "v"), ".")
	major, err := strconv.Atoi(majorText)
	if err != nil || major < 24 {
		t.Skipf("Node.js 24 or newer is required, found %s", strings.TrimSpace(string(version)))
	}

	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, node, "testdata/coordinator.mjs")
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})

	encoder := json.NewEncoder(stdin)
	decoder := json.NewDecoder(stdout)
	var mu sync.Mutex
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		request := map[string]string{
			"url": "https://" + r.Host + r.URL.RequestURI(), "method": r.Method,
			"authorization": r.Header.Get("Authorization"), "contentType": r.Header.Get("Content-Type"),
			"body": string(body),
		}
		if now != nil {
			request["nowMillis"] = strconv.FormatInt(now().UnixMilli(), 10)
		}
		var response struct {
			Status int
			Body   string
		}
		mu.Lock()
		defer mu.Unlock()
		if err := encoder.Encode(request); err != nil {
			t.Errorf("send request to Node coordinator: %v", err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if err := decoder.Decode(&response); err != nil {
			t.Errorf("read response from Node coordinator: %v", err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(response.Status)
		_, _ = io.WriteString(w, response.Body)
	}))
	t.Cleanup(server.Close)
	return server
}
