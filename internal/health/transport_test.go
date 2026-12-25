package health

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

func TestProbeCredentialLifecycle(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	credentials := probeTestCredentials(t, now)
	other := probeTestCredentials(t, now)
	if len(credentials) != 5 || bytes.Equal(credentials[probeCAFile], other[probeCAFile]) {
		t.Fatal("expected five credential files and a separate CA per tunnel")
	}
	for _, tc := range []struct {
		name      string
		when      time.Time
		wantValid bool
		wantUse   bool
	}{
		{name: "current", when: now, wantValid: true, wantUse: true},
		{name: "before clock skew", when: now.Add(-6 * time.Minute)},
		{name: "before renewal", when: now.Add(probeCertLifetime - probeCertRenewal - time.Second), wantValid: true, wantUse: true},
		{name: "renewal", when: now.Add(probeCertLifetime - probeCertRenewal), wantUse: true},
		{name: "seconds before expiry", when: now.Add(probeCertLifetime - time.Second), wantUse: true},
		{name: "expired", when: now.Add(probeCertLifetime + time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CredentialsValid(credentials, tc.when); got != tc.wantValid {
				t.Errorf("CredentialsValid() = %v, want %v", got, tc.wantValid)
			}
			if got := CredentialsUsable(credentials, tc.when); got != tc.wantUse {
				t.Errorf("CredentialsUsable() = %v, want %v", got, tc.wantUse)
			}
		})
	}
	for name, change := range map[string]func(map[string][]byte){
		"missing key": func(data map[string][]byte) { delete(data, probeServerKey) },
		"wrong key":   func(data map[string][]byte) { data[probeClientKey] = data[probeServerKey] },
		"wrong CA":    func(data map[string][]byte) { data[probeCAFile] = other[probeCAFile] },
		"two CAs": func(data map[string][]byte) {
			data[probeCAFile] = bytes.Join([][]byte{data[probeCAFile], other[probeCAFile]}, nil)
		},
		"wrong leaf usage": func(data map[string][]byte) {
			data[probeClientCert], data[probeServerCert] = data[probeServerCert], data[probeClientCert]
			data[probeClientKey], data[probeServerKey] = data[probeServerKey], data[probeClientKey]
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := maps.Clone(credentials)
			change(changed)
			if CredentialsValid(changed, now) {
				t.Error("accepted invalid credentials")
			}
		})
	}
}

func TestQueryLiveOrigin(t *testing.T) {
	origin := newTransportTestOrigin(t)
	credentials := probeTestCredentials(t, time.Now())
	startFixedProbe(t, credentials)

	host, port, err := net.SplitHostPort(origin.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{
		Origin:   v1alpha1.OriginSpec{Protocol: "http", Host: host, Port: int32(portNumber)},
		Hostname: "application.example",
		Check: v1alpha1.HealthCheckSpec{HTTPGet: v1alpha1.HTTPGetHealthCheck{
			Path: "/ready", ExpectedStatusCodes: []int32{http.StatusNoContent},
		}},
	}
	result, err := Query(t.Context(), "127.0.0.1", credentials, req)
	if err != nil {
		t.Fatalf("query running probe: %v", err)
	}
	if result.Healthy != metav1.ConditionTrue || result.StatusCode != http.StatusNoContent ||
		result.Resolved != metav1.ConditionTrue || result.Reachable != metav1.ConditionTrue || result.TLSValid != metav1.ConditionUnknown {
		t.Fatalf("unexpected live origin result %+v", result)
	}
}

func newTransportTestOrigin(t *testing.T) *httptest.Server {
	t.Helper()
	networks, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range networks {
		prefix, err := netip.ParsePrefix(network.String())
		if err != nil || !prefix.Addr().IsGlobalUnicast() {
			continue
		}
		listener, err := net.Listen("tcp", net.JoinHostPort(prefix.Addr().String(), "0"))
		if err != nil {
			continue
		}
		origin := &httptest.Server{
			Listener: listener,
			Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/ready" && r.Host == "application.example" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			})},
		}
		origin.Start()
		t.Cleanup(origin.Close)
		return origin
	}
	t.Skip("no non-loopback address for origin")
	return nil
}

func startFixedProbe(t *testing.T, data map[string][]byte) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{probeCAFile, probeServerCert, probeServerKey} {
		if err := os.WriteFile(filepath.Join(dir, name), data[name], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var serveErr error
	go func() {
		serveErr = Serve(ctx, dir, dir)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
			if serveErr != nil {
				t.Errorf("serve probe: %v", serveErr)
			}
		case <-time.After(5 * time.Second):
			t.Error("probe did not shut down on cancellation")
		}
	})
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(Port)), 100*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				return
			}
		case <-done:
			t.Fatalf("probe stopped before it was ready: %v", serveErr)
		case <-deadline:
			t.Fatal("probe did not start")
		}
	}
}

func TestProbeRejectsWrongPeerCredentials(t *testing.T) {
	credentials := probeTestCredentials(t, time.Now())
	other := probeTestCredentials(t, time.Now())
	var calls atomic.Int32
	server := newProbeTestRPC(t, credentials, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(probeTestResult())
	}))
	address := server.Listener.Addr().String()
	if _, err := queryProbe(t.Context(), address, credentials, Request{}); err != nil {
		t.Fatalf("query with valid credentials: %v", err)
	}
	for name, data := range map[string]map[string][]byte{
		"reject foreign server": {
			probeCAFile: other[probeCAFile], probeClientCert: credentials[probeClientCert], probeClientKey: credentials[probeClientKey],
		},
		"reject foreign client": {
			probeCAFile: credentials[probeCAFile], probeClientCert: other[probeClientCert], probeClientKey: other[probeClientKey],
		},
		"reject server cert as client": {
			probeCAFile: credentials[probeCAFile], probeClientCert: credentials[probeServerCert], probeClientKey: credentials[probeServerKey],
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := queryProbe(t.Context(), address, data, Request{}); err == nil {
				t.Error("mTLS accepted wrong credentials")
			}
		})
	}
	client := probeTestHTTPClient(t, credentials)
	client.Transport.(*http.Transport).TLSClientConfig.Certificates = nil
	response, err := client.Post(server.URL+probePath, probeJSON, strings.NewReader("{}"))
	if err == nil {
		_ = response.Body.Close()
		t.Error("endpoint accepted an unauthenticated client")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("handler was invoked %d times, want 1", got)
	}
}

func TestProbeRequestLimits(t *testing.T) {
	credentials := probeTestCredentials(t, time.Now())
	var calls atomic.Int32
	handler := probeHandler("", func(context.Context, Request, string) Result {
		calls.Add(1)
		return probeTestResult()
	})
	server := newProbeTestRPC(t, credentials, handler)
	client := probeTestHTTPClient(t, credentials)
	for _, tc := range []struct {
		name, method, path, media, body string
		want                            int
	}{
		{name: "get", method: http.MethodGet, path: probePath, media: probeJSON, want: http.StatusMethodNotAllowed},
		{name: "path", method: http.MethodPost, path: "/other", media: probeJSON, body: "{}", want: http.StatusNotFound},
		{name: "query", method: http.MethodPost, path: probePath + "?abc", media: probeJSON, body: "{}", want: http.StatusNotFound},
		{name: "media type", method: http.MethodPost, path: probePath, media: "text/plain", body: "{}", want: http.StatusUnsupportedMediaType},
		{name: "trailing JSON", method: http.MethodPost, path: probePath, media: probeJSON, body: "{}{}", want: http.StatusBadRequest},
		{name: "null", method: http.MethodPost, path: probePath, media: probeJSON, body: "null", want: http.StatusBadRequest},
		{name: "too large", method: http.MethodPost, path: probePath, media: probeJSON,
			body: "{}" + strings.Repeat(" ", probeMaxBody), want: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, server.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", tc.media)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.want || len(body) != 0 {
				t.Errorf("response status %d (want %d), body length %d, error %v", resp.StatusCode, tc.want, len(body), err)
			}
		})
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("invalid requests made %d origin probes", got)
	}
}

func TestProbeConcurrencyLimit(t *testing.T) {
	credentials := probeTestCredentials(t, time.Now())
	started := make(chan struct{}, ConnectorProbeConcurrency)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handler := probeHandler("", func(context.Context, Request, string) Result {
		started <- struct{}{}
		<-ctx.Done()
		return probeTestResult()
	})
	server := newProbeTestRPC(t, credentials, handler)
	done := make(chan error, ConnectorProbeConcurrency)
	for range ConnectorProbeConcurrency {
		go func() {
			_, err := queryProbe(t.Context(), server.Listener.Addr().String(), credentials, Request{})
			done <- err
		}()
	}
	deadline := time.After(5 * time.Second)
	for range ConnectorProbeConcurrency {
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("probe finished before reaching the origin: %v", err)
		case <-deadline:
			t.Fatal("probe handlers did not start")
		}
	}
	_, err := queryProbe(t.Context(), server.Listener.Addr().String(), credentials, Request{})
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("overload error = %v, want HTTP 503", err)
	}
	cancel()
	for range ConnectorProbeConcurrency {
		if err := <-done; err != nil {
			t.Errorf("query failed after acquiring a slot: %v", err)
		}
	}
}

func TestQueryResponseLimits(t *testing.T) {
	credentials := probeTestCredentials(t, time.Now())
	var redirected atomic.Bool
	server := newProbeTestRPC(t, credentials, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			redirected.Store(true)
			return
		}
		var req Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Hostname {
		case "redirect":
			w.Header().Set("Location", "/redirect")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = io.WriteString(w, "private-origin-data")
		case "oversized":
			_ = json.NewEncoder(w).Encode(probeTestResult())
			_, _ = io.WriteString(w, strings.Repeat(" ", probeMaxBody))
		case "malformed":
			_, _ = io.WriteString(w, "{}")
		case "delay":
			<-r.Context().Done()
		}
	}))
	address := server.Listener.Addr().String()
	for _, name := range []string{"redirect", "oversized", "malformed"} {
		t.Run(name, func(t *testing.T) {
			if _, err := queryProbe(t.Context(), address, credentials, Request{Hostname: name}); err == nil || strings.Contains(err.Error(), "private-origin-data") {
				t.Errorf("query should return a sanitized error, got %v", err)
			}
		})
	}
	if redirected.Load() {
		t.Error("query followed a redirect")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := queryProbe(ctx, address, credentials, Request{Hostname: "delay"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("blocking query error = %v, want deadline exceeded", err)
	}
	for _, ip := range []string{"service.namespace", "127.0.0.1:2001", "fe80::1%eth0", "0.0.0.0", "::ffff:0.0.0.0", "ff02::1"} {
		if _, err := Query(t.Context(), ip, credentials, Request{}); err == nil || strings.Contains(err.Error(), ip) {
			t.Errorf("query should reject %q before dialing, got %v", ip, err)
		}
	}
}

func probeTestCredentials(t *testing.T, now time.Time) map[string][]byte {
	t.Helper()
	data, err := NewCredentials(now)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newProbeTestRPC(t *testing.T, credentials map[string][]byte, handler http.Handler) *httptest.Server {
	t.Helper()
	config, err := probeServerTLS(credentials)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = config
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func probeTestHTTPClient(t *testing.T, credentials map[string][]byte) *http.Client {
	t.Helper()
	cert, err := tls.X509KeyPair(credentials[probeClientCert], credentials[probeClientKey])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(credentials[probeCAFile]) {
		t.Fatal("read test server CA")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs:      roots,
		ServerName:   probeServerName,
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: probeIOTimeout}
}

func probeTestResult() Result {
	return Result{
		Resolved:   metav1.ConditionTrue,
		Reachable:  metav1.ConditionTrue,
		TLSValid:   metav1.ConditionUnknown,
		Healthy:    metav1.ConditionTrue,
		Reason:     ReasonExpectedStatusCode,
		StatusCode: http.StatusOK,
	}
}
