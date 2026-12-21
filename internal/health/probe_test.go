package health

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	publicName     = "app.example.test"
	dialName       = "backend.internal.test"
	tlsName        = "certificate.internal.test"
	testCAName     = "private-ca"
	hostOverride   = "virtual.internal.test:8443"
	wildcardName   = "*.example.test"
	testPath       = "/ready%2Fcheck/%23"
	privateAddress = "10.0.0.10"
	dialPort       = 8443
)

func testProbeRequest(protocol string) Request {
	return Request{
		Origin:   v1alpha1.OriginSpec{Protocol: protocol, Host: dialName, Port: dialPort},
		Hostname: publicName,
	}
}

func localProbeNetwork(t *testing.T, address string, requests *atomic.Int32) probeNetwork {
	t.Helper()
	return probeNetwork{
		lookup: func(_ context.Context, network, hostname string) ([]netip.Addr, error) {
			if network != "ip" || hostname != dialName {
				t.Errorf("unexpected lookup of %q %q", network, hostname)
			}
			return []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1"), netip.MustParseAddr(privateAddress)}, nil
		},
		dial: func(ctx context.Context, network, target string) (net.Conn, error) {
			if network != "tcp" || target != net.JoinHostPort(privateAddress, "8443") {
				t.Errorf("unexpected dial of %q %q", network, target)
			}
			requests.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}
}

func TestProbeHTTPPreservesAuthorityAndPathWithoutRedirects(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:80")
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:80")
	var requests, dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Host != publicName || r.RequestURI != testPath {
			t.Errorf("unexpected request %s %s %s", r.Method, r.Host, r.RequestURI)
		}
		w.Header().Set("Location", "/followed-redirect")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	req := testProbeRequest("http")
	req.Check.HTTPGet.Path = testPath
	req.Check.HTTPGet.ExpectedStatusCodes = []int32{http.StatusFound}
	network := localProbeNetwork(t, server.Listener.Addr().String(), &dials)
	for range 2 {
		result := probe(t.Context(), req, "", network)
		want := Result{
			Resolved: metav1.ConditionTrue, Reachable: metav1.ConditionTrue, TLSValid: metav1.ConditionUnknown,
			Healthy: metav1.ConditionTrue, Reason: ReasonExpectedStatusCode, StatusCode: http.StatusFound,
		}
		if result != want {
			t.Fatalf("probe result %+v, want %+v", result, want)
		}
	}
	if got := dials.Load(); got != 2 {
		t.Errorf("fresh connections = %d, want 2", got)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("origin requests = %d, want 2", got)
	}
}

func TestProbeWildcardNeedsHostOverride(t *testing.T) {
	var dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != hostOverride || r.Header.Get("X-Forwarded-Host") != "" || r.URL.Path != "/" {
			t.Errorf("unexpected wildcard request %+v", r)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	req := testProbeRequest("http")
	req.Hostname = wildcardName
	network := localProbeNetwork(t, server.Listener.Addr().String(), &dials)
	result := probe(t.Context(), req, "", network)
	if result.Healthy != metav1.ConditionUnknown || result.Reason != ReasonWildcardHostUnavailable || dials.Load() != 0 {
		t.Fatalf("no override produced %+v with %d dials", result, dials.Load())
	}
	req.Origin.HTTP = &v1alpha1.OriginHTTP{HostHeader: hostOverride}
	result = probe(t.Context(), req, "", network)
	if result.Healthy != metav1.ConditionTrue || result.StatusCode != http.StatusOK || dials.Load() != 1 {
		t.Fatalf("override produced %+v with %d dials", result, dials.Load())
	}
}

func TestProbeObservesHeadersWithoutWaitingForBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	req := testProbeRequest("http")
	req.Check.Timeout.Duration = time.Second
	var dials atomic.Int32
	result := probe(t.Context(), req, "", localProbeNetwork(t, server.Listener.Addr().String(), &dials))
	if result.Healthy != metav1.ConditionFalse || result.Reason != ReasonUnexpectedStatusCode ||
		result.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("unexpected status produced %+v", result)
	}
}

func TestProbeAddressPolicy(t *testing.T) {
	for _, address := range []string{
		"127.255.0.1", "::1", "::ffff:127.0.0.1", "0.0.0.0", "0.0.0.1", "::",
		"169.254.169.254", "fe80::1", "224.0.0.1", "ff02::1", "255.255.255.255",
	} {
		t.Run(address, func(t *testing.T) {
			ip := netip.MustParseAddr(address)
			network := probeNetwork{
				lookup: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{ip}, nil
				},
				dial: func(context.Context, string, string) (net.Conn, error) {
					t.Fatal("blocked address reached dial")
					return nil, net.ErrClosed
				},
			}
			req := testProbeRequest("http")
			want := Result{
				Resolved: metav1.ConditionTrue, Reachable: metav1.ConditionFalse, TLSValid: metav1.ConditionUnknown,
				Healthy: metav1.ConditionFalse, Reason: ReasonOriginAddressBlocked,
			}
			if result := probe(t.Context(), req, "", network); result != want {
				t.Errorf("resolved address produced %+v, want %+v", result, want)
			}
			req.Origin.Host = address
			network.lookup = nil
			if result := probe(t.Context(), req, "", network); result != want {
				t.Errorf("literal address produced %+v, want %+v", result, want)
			}
		})
	}
}

func TestProbeSeparatesResolutionAndConnectionFailures(t *testing.T) {
	network := probeNetwork{
		lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return nil, errors.New("private origin DNS details")
		},
		dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("private origin connection details")
		},
	}
	req := testProbeRequest("http")
	result := probe(t.Context(), req, "", network)
	if result.Resolved != metav1.ConditionFalse || result.Reachable != metav1.ConditionUnknown ||
		result.Healthy != metav1.ConditionFalse || result.Reason != ReasonOriginResolutionFailed {
		t.Fatalf("resolution failure produced %+v", result)
	}
	req.Origin.Host = privateAddress
	result = probe(t.Context(), req, "", network)
	if result.Resolved != metav1.ConditionTrue || result.Reachable != metav1.ConditionFalse ||
		result.Healthy != metav1.ConditionFalse || result.Reason != ReasonOriginConnectionFailed {
		t.Fatalf("connection failure produced %+v", result)
	}
}

func TestProbeRejectsInvalidPaths(t *testing.T) {
	for _, path := range []string{
		"https://example.test", "//example.test", "/health?query", "/health#fragment",
		"/health\\check", "/health check", "/health\ncheck", "/health%", "/health%GG", "/" + strings.Repeat("k", 2048),
	} {
		req := testProbeRequest("http")
		req.Check.HTTPGet.Path = path
		result := probe(t.Context(), req, "", probeNetwork{})
		if result.Healthy != metav1.ConditionUnknown || result.Reason != ReasonOriginConfigUnavailable {
			t.Errorf("invalid path %q produced %+v", path, result)
		}
	}
}

func TestProbeTLSUsesSNIHostHTTP2AndProjectedCA(t *testing.T) {
	bundle, certificate, expiry := testOriginCA(t)
	var protocol atomic.Int32
	protocol.Store(2)
	var dials atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS.ServerName != tlsName || r.Host != hostOverride || r.Header.Get("X-Forwarded-Host") != publicName ||
			r.ProtoMajor != int(protocol.Load()) {
			t.Errorf("unexpected HTTPS request SNI=%q Host=%q forwarded Host=%q protocol=%s",
				r.TLS.ServerName, r.Host, r.Header.Get("X-Forwarded-Host"), r.Proto)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()

	req := testProbeRequest("https")
	req.Origin.TLS = &v1alpha1.OriginTLS{ServerName: tlsName, CABundleRef: &v1alpha1.CABundleRef{Name: testCAName}}
	req.Origin.HTTP = &v1alpha1.OriginHTTP{HostHeader: hostOverride, HTTP2: true}
	req.Check.HTTPGet.ExpectedStatusCodes = []int32{http.StatusNoContent}
	caDir := t.TempDir()
	req.CAHash = writeCAProjection(t, caDir, bundle)
	network := localProbeNetwork(t, server.Listener.Addr().String(), &dials)

	want := Result{
		Resolved: metav1.ConditionTrue, Reachable: metav1.ConditionTrue, TLSValid: metav1.ConditionTrue,
		Healthy: metav1.ConditionTrue, Reason: ReasonExpectedStatusCode, StatusCode: http.StatusNoContent,
		TLSExpiry: expiry,
	}
	if result := probe(t.Context(), req, caDir, network); result != want {
		t.Fatalf("HTTPS probe produced %+v, want %+v", result, want)
	}
	req.Origin.HTTP.HTTP2 = false
	protocol.Store(1)
	if result := probe(t.Context(), req, caDir, network); result != want {
		t.Fatalf("HTTP/1 probe produced %+v, want %+v", result, want)
	}
	req.Origin.TLS.ServerName = "wrong.internal.test"
	wrongName := probe(t.Context(), req, caDir, network)
	if wrongName.Reachable != metav1.ConditionTrue || wrongName.TLSValid != metav1.ConditionFalse ||
		wrongName.Healthy != metav1.ConditionFalse || wrongName.Reason != ReasonOriginTLSFailed {
		t.Errorf("wrong TLS name produced %+v", wrongName)
	}
	req.Origin.TLS.ServerName = tlsName
	req.Origin.TLS.CABundleRef = nil
	req.CAHash = ""
	untrusted := probe(t.Context(), req, caDir, network)
	if untrusted.Reachable != metav1.ConditionTrue || untrusted.TLSValid != metav1.ConditionFalse ||
		untrusted.Healthy != metav1.ConditionFalse || untrusted.Reason != ReasonOriginTLSFailed {
		t.Errorf("untrusted TLS produced %+v", untrusted)
	}
	verify := false
	req.Origin.TLS.Verify = &verify
	want.TLSValid = metav1.ConditionUnknown
	want.TLSExpiry = time.Time{}
	if result := probe(t.Context(), req, caDir, network); result != want {
		t.Errorf("unverified TLS produced %+v, want %+v", result, want)
	}
}

func TestProbeMissingOrChangedCAIsUnknown(t *testing.T) {
	bundle, _, _ := testOriginCA(t)
	req := testProbeRequest("https")
	req.Origin.TLS = &v1alpha1.OriginTLS{CABundleRef: &v1alpha1.CABundleRef{Name: testCAName}}
	digest := sha256.Sum256(bundle)
	req.CAHash = hex.EncodeToString(digest[:])
	caDir := t.TempDir()
	want := Result{
		Resolved: metav1.ConditionUnknown, Reachable: metav1.ConditionUnknown, TLSValid: metav1.ConditionUnknown,
		Healthy: metav1.ConditionUnknown, Reason: ReasonOriginCAUnavailable,
	}
	if result := probe(t.Context(), req, caDir, probeNetwork{}); result != want {
		t.Fatalf("missing projection produced %+v, want %+v", result, want)
	}
	if err := os.WriteFile(filepath.Join(caDir, req.CAHash+".pem"), append(bundle, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if result := probe(t.Context(), req, caDir, probeNetwork{}); result != want {
		t.Errorf("changed projection produced %+v, want %+v", result, want)
	}
}

func TestProbeTimeoutStages(t *testing.T) {
	t.Run("connect", func(t *testing.T) {
		t.Parallel()
		req := testProbeRequest("http")
		req.Origin.Host = privateAddress
		req.Origin.Timeouts = &v1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: time.Second}}
		network := probeNetwork{dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		want := timeoutResult(metav1.ConditionFalse, metav1.ConditionUnknown)
		if result := probe(t.Context(), req, "", network); result != want {
			t.Errorf("connect timeout produced %+v, want %+v", result, want)
		}
	})
	for _, deadline := range []string{"handshake", "whole probe"} {
		t.Run("TLS/"+deadline, func(t *testing.T) {
			t.Parallel()
			req := testProbeRequest("https")
			req.Origin.Host = privateAddress
			if deadline == "handshake" {
				req.Origin.Timeouts = &v1alpha1.OriginTimeouts{TLSHandshake: &metav1.Duration{Duration: time.Second}}
			} else {
				req.Check.Timeout.Duration = time.Second
			}
			client, server := net.Pipe()
			t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
			network := probeNetwork{dial: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
			want := timeoutResult(metav1.ConditionTrue, metav1.ConditionUnknown)
			if result := probe(t.Context(), req, "", network); result != want {
				t.Errorf("TLS timeout produced %+v, want %+v", result, want)
			}
		})
	}
	t.Run("response", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer server.Close()
		req := testProbeRequest("http")
		req.Check.Timeout.Duration = time.Second
		var dials atomic.Int32
		network := localProbeNetwork(t, server.Listener.Addr().String(), &dials)
		want := timeoutResult(metav1.ConditionTrue, metav1.ConditionUnknown)
		if result := probe(t.Context(), req, "", network); result != want {
			t.Errorf("response timeout produced %+v, want %+v", result, want)
		}
	})
	t.Run("response after verified TLS", func(t *testing.T) {
		t.Parallel()
		bundle, certificate, expiry := testOriginCA(t)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
		server.StartTLS()
		defer server.Close()

		req := testProbeRequest("https")
		req.Origin.TLS = &v1alpha1.OriginTLS{ServerName: tlsName, CABundleRef: &v1alpha1.CABundleRef{Name: testCAName}}
		req.Check.Timeout.Duration = time.Second
		caDir := t.TempDir()
		req.CAHash = writeCAProjection(t, caDir, bundle)
		var dials atomic.Int32
		network := localProbeNetwork(t, server.Listener.Addr().String(), &dials)
		want := timeoutResult(metav1.ConditionTrue, metav1.ConditionTrue)
		want.TLSExpiry = expiry
		if result := probe(t.Context(), req, caDir, network); result != want {
			t.Errorf("HTTPS response timeout produced %+v, want %+v", result, want)
		}
	})
}

func timeoutResult(reachable, tlsValid metav1.ConditionStatus) Result {
	return Result{
		Resolved: metav1.ConditionTrue, Reachable: reachable, TLSValid: tlsValid,
		Healthy: metav1.ConditionFalse, Reason: ReasonOriginProbeTimeout,
	}
}

func TestProbeCanceledContextIsUnknown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := testProbeRequest("http")
	req.Origin.Host = privateAddress
	network := probeNetwork{dial: func(context.Context, string, string) (net.Conn, error) {
		cancel()
		return nil, context.Canceled
	}}
	result := probe(ctx, req, "", network)
	if result.Resolved != metav1.ConditionTrue || result.Reachable != metav1.ConditionUnknown ||
		result.Healthy != metav1.ConditionUnknown || result.Reason != ReasonProbeUnavailable {
		t.Errorf("canceled probe produced %+v", result)
	}
}

func TestCloudflareOriginTrustLoadsPinnedCertificates(t *testing.T) {
	wantFingerprints := []string{
		"aa63697a22764b67b2134ce14cb5690ea336940b93986113f49545917832d80d",
		"d3c7e85c91707fc0a12abc5d88266747aa4fa8e7b162f633ffb3c9d989947620",
		"9a1ac2b4be15f9f27eee20a734cba4e9898f61001b3bd7c84b69b56a3e25a2b9",
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	bundle := cloudflareOriginRoots
	for _, fingerprint := range wantFingerprints {
		var block *pem.Block
		block, bundle = pem.Decode(bundle)
		if block == nil {
			t.Fatal("missing PEM certificate in the Cloudflare roots")
		}
		digest := sha256.Sum256(block.Bytes)
		if hex.EncodeToString(digest[:]) != fingerprint {
			t.Fatalf("unexpected Cloudflare root fingerprint %x", digest)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA {
			t.Fatalf("invalid Cloudflare root certificate: %v", err)
		}
		pool.AddCert(cert)
	}
	if len(bundle) != 0 {
		t.Fatal("extra material in the Cloudflare roots")
	}
	config, err := probeTLSConfig(testProbeRequest("https"), "")
	if err != nil {
		t.Fatal(err)
	}
	if !pool.Equal(config.RootCAs) {
		t.Error("origin verification did not load the system and pinned Cloudflare roots")
	}
}

func writeCAProjection(t *testing.T, dir string, bundle []byte) string {
	t.Helper()
	digest := sha256.Sum256(bundle)
	hash := hex.EncodeToString(digest[:])
	file := hash + ".pem"
	if err := os.Mkdir(filepath.Join(dir, "..projected"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "..projected", file), bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..projected", filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..data", file), filepath.Join(dir, file)); err != nil {
		t.Fatal(err)
	}
	return hash
}

func testOriginCA(t *testing.T) ([]byte, tls.Certificate, time.Time) {
	t.Helper()
	caKey, caPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverKey, serverPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	expiry := now.Add(time.Hour)
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Origin Probe Test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), DNSNames: []string{tlsName},
		NotBefore: now.Add(-time.Hour), NotAfter: expiry,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, root, root, caKey, caPriv)
	if err != nil {
		t.Fatal(err)
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, leaf, root, serverKey, caPriv)
	if err != nil {
		t.Fatal(err)
	}
	bundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	return bundle, tls.Certificate{Certificate: [][]byte{serverDER}, PrivateKey: serverPriv}, expiry
}
