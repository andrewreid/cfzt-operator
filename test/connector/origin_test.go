package connector_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudflare/cloudflared/ingress"
	"github.com/rs/zerolog"
)

const (
	originName = "origin.example.test"
	publicName = "app.example.test"
	hostHeader = "override.example.test:8443"
)

func TestPinnedRemoteTLSOrigin(t *testing.T) {
	first, firstPEM := makeCertificate(t, 1)
	second, secondPEM := makeCertificate(t, 3)
	caDir := t.TempDir()
	firstPath := writeCA(t, caDir, firstPEM)
	secondPath := writeCA(t, caDir, secondPEM)
	var active atomic.Pointer[tls.Certificate]
	active.Store(&first)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintf(w, "%s|%s|%s|%s", req.TLS.ServerName, req.Host, req.Header.Get("X-Forwarded-Host"), req.Proto)
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{first},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return active.Load(), nil
		},
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	assertResponse(t, remoteProxy(t, server.URL, originName, firstPath, true, false), originName+"|"+hostHeader+"|"+publicName+"|HTTP/2.0")
	assertResponse(t, remoteProxy(t, server.URL, originName, firstPath, false, false), originName+"|"+hostHeader+"|"+publicName+"|HTTP/1.1")
	_, err := request(t, remoteProxy(t, server.URL, "wrong.example.test", firstPath, true, false))
	var nameErr x509.HostnameError
	if !errors.As(err, &nameErr) {
		t.Fatalf("wrong SNI should fail hostname verification, got %v", err)
	}
	assertUnknownAuthority(t, remoteProxy(t, server.URL, originName, "", true, false))
	assertUnknownAuthority(t, remoteProxy(t, server.URL, originName, secondPath, true, false))
	assertResponse(t, remoteProxy(t, server.URL, originName, "", true, true), originName+"|"+hostHeader+"|"+publicName+"|HTTP/2.0")

	// Load the old CA before rotating and save the first handshake for after rotation.
	oldCAProxy := remoteProxy(t, server.URL, originName, firstPath, true, false)
	active.Store(&second)
	assertUnknownAuthority(t, oldCAProxy)
	assertResponse(t, remoteProxy(t, server.URL, originName, secondPath, true, false), originName+"|"+hostHeader+"|"+publicName+"|HTTP/2.0")
}

func makeCertificate(t *testing.T, serial int64) (tls.Certificate, []byte) {
	t.Helper()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: fmt.Sprintf("Local test CA %d", serial)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(serial + 1), DNSNames: []string{originName},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{leafDER, caDER}, PrivateKey: leafKey}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}

func writeCA(t *testing.T, dir string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, fmt.Sprintf("%x.pem", sha256.Sum256(data)))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func remoteProxy(t *testing.T, serviceURL, sni, caPool string, http2, skipVerify bool) ingress.HTTPOriginProxy {
	t.Helper()
	options := map[string]any{
		"originServerName": sni, "httpHostHeader": hostHeader,
		"connectTimeout": 5, "tlsTimeout": 7, "http2Origin": http2,
	}
	if caPool != "" {
		options["caPool"] = caPool
	}
	if skipVerify {
		options["noTLSVerify"] = true
	}
	payload, err := json.Marshal(map[string]any{"ingress": []map[string]any{
		{"hostname": publicName, "service": serviceURL, "originRequest": options},
		{"service": "http_status:404"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var config ingress.RemoteConfig
	if err := json.Unmarshal(payload, &config); err != nil {
		t.Fatalf("decode cloudflared remote config: %v", err)
	}
	log := zerolog.Nop()
	shutdown := make(chan struct{})
	t.Cleanup(func() { close(shutdown) })
	if err := config.Ingress.StartOrigins(&log, shutdown); err != nil {
		t.Fatalf("start cloudflared origins: %v", err)
	}
	rule, _ := config.Ingress.FindMatchingRule(publicName, &url.URL{Path: "/"})
	if rule.Config.ConnectTimeout.Duration != 5*time.Second || rule.Config.TLSTimeout.Duration != 7*time.Second {
		t.Fatalf("unexpected decoded timeout values %+v", rule.Config)
	}
	proxy, ok := rule.Service.(ingress.HTTPOriginProxy)
	if !ok {
		t.Fatalf("unexpected origin service type %T", rule.Service)
	}
	return proxy
}

func assertUnknownAuthority(t *testing.T, proxy ingress.HTTPOriginProxy) {
	t.Helper()
	_, err := request(t, proxy)
	var certErr x509.UnknownAuthorityError
	if !errors.As(err, &certErr) {
		t.Fatalf("expected untrusted CA rejection, got %v", err)
	}
}

func assertResponse(t *testing.T, proxy ingress.HTTPOriginProxy, want string) {
	t.Helper()
	got, err := request(t, proxy)
	if err != nil || got != want {
		t.Fatalf("request returned %q, %v, want %q", got, err, want)
	}
}

func request(t *testing.T, proxy ingress.HTTPOriginProxy) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://"+publicName+"/", nil)
	result, err := proxy.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer result.Body.Close()
	if result.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d", result.StatusCode)
	}
	data, err := io.ReadAll(result.Body)
	return strings.TrimSpace(string(data)), err
}
