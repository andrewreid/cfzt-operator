package health

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// Port is the authenticated origin probe endpoint in a connector pod.
	Port = 2001

	probeCAFile       = "ca.crt"
	probeServerCert   = "server.crt"
	probeServerKey    = "server.key"
	probeClientCert   = "client.crt"
	probeClientKey    = "client.key"
	probeCertPEMType  = "CERTIFICATE"
	probeServerName   = "cfzt-origin-probe.invalid"
	probeCertLifetime = 365 * 24 * time.Hour
	probeCertRenewal  = 30 * 24 * time.Hour
	probeClockSkew    = 5 * time.Minute

	probePath           = "/probe"
	probeJSON           = "application/json"
	probeMaxBody        = 16 * 1024
	probeMaxHeader      = 8 * 1024
	probeMaxConnections = 32
	probeIOTimeout      = 5 * time.Second
	probeMaxDuration    = 30 * time.Second
)

// ConnectorProbeConcurrency is the maximum number of concurrent probes a sidecar serves.
const ConnectorProbeConcurrency = 8

var errProbeCredentials = errors.New("invalid probe credentials")

// NewCredentials creates an independent tunnel CA and separate TLS identities.
// The CA private key is discarded after signing the leaves.
func NewCredentials(now time.Time) (map[string][]byte, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	ca := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "cfzt origin probe CA"},
		NotBefore:             now.Add(-probeClockSkew),
		NotAfter:              now.Add(probeCertLifetime),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	serverCert, serverKey, err := newProbeLeaf(ca, caKey, x509.ExtKeyUsageServerAuth, []string{probeServerName})
	if err != nil {
		return nil, err
	}
	clientCert, clientKey, err := newProbeLeaf(ca, caKey, x509.ExtKeyUsageClientAuth, nil)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		probeCAFile:     pem.EncodeToMemory(&pem.Block{Type: probeCertPEMType, Bytes: caDER}),
		probeServerCert: serverCert,
		probeServerKey:  serverKey,
		probeClientCert: clientCert,
		probeClientKey:  clientKey,
	}, nil
}

func newProbeLeaf(ca *x509.Certificate, caKey *ecdsa.PrivateKey, usage x509.ExtKeyUsage, names []string) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	leaf := &x509.Certificate{
		NotBefore:   ca.NotBefore,
		NotAfter:    ca.NotAfter,
		DNSNames:    names,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: probeCertPEMType, Bytes: certDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}

// CredentialsValid reports whether the stored identities are valid and outside
// the renewal window.
func CredentialsValid(data map[string][]byte, now time.Time) bool {
	return probeCredentialsValidUntil(data, now, now.Add(probeCertRenewal))
}

// CredentialsUsable reports whether the stored identities can authenticate now.
func CredentialsUsable(data map[string][]byte, now time.Time) bool {
	return probeCredentialsValidUntil(data, now, now)
}

func probeCredentialsValidUntil(data map[string][]byte, now, validUntil time.Time) bool {
	ca, err := parseProbeCA(data[probeCAFile])
	if err != nil || !ca.NotAfter.After(validUntil) {
		return false
	}
	server, err := loadProbeKeyPair(data, probeServerCert, probeServerKey)
	if err != nil {
		return false
	}
	client, err := loadProbeKeyPair(data, probeClientCert, probeClientKey)
	if err != nil || bytes.Equal(server.Leaf.RawSubjectPublicKeyInfo, client.Leaf.RawSubjectPublicKeyInfo) {
		return false
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return verifyProbeLeaf(server.Leaf, roots, now, validUntil, x509.ExtKeyUsageServerAuth, probeServerName) &&
		verifyProbeLeaf(client.Leaf, roots, now, validUntil, x509.ExtKeyUsageClientAuth, "")
}

func verifyProbeLeaf(leaf *x509.Certificate, roots *x509.CertPool, now, validUntil time.Time, usage x509.ExtKeyUsage, name string) bool {
	if leaf.IsCA || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != usage ||
		len(leaf.UnknownExtKeyUsage) != 0 || !leaf.NotAfter.After(validUntil) {
		return false
	}
	_, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{usage}})
	return err == nil
}

func parseProbeCA(data []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != probeCertPEMType || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errProbeCredentials
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !bytes.Equal(ca.RawIssuer, ca.RawSubject) || ca.CheckSignatureFrom(ca) != nil {
		return nil, errProbeCredentials
	}
	return ca, nil
}

func loadProbeKeyPair(data map[string][]byte, certFile, keyFile string) (tls.Certificate, error) {
	pair, err := tls.X509KeyPair(data[certFile], data[keyFile])
	if err != nil || len(pair.Certificate) != 1 {
		return tls.Certificate{}, errProbeCredentials
	}
	return pair, nil
}

func probeIdentity(data map[string][]byte, certFile, keyFile string) (*x509.CertPool, tls.Certificate, error) {
	ca, err := parseProbeCA(data[probeCAFile])
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	pair, err := loadProbeKeyPair(data, certFile, keyFile)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return roots, pair, nil
}

// Serve exposes origin checks on the connector network with mutual TLS.
func Serve(ctx context.Context, certDir, caDir string) error {
	data := make(map[string][]byte, 3)
	for _, name := range []string{probeCAFile, probeServerCert, probeServerKey} {
		content, err := os.ReadFile(filepath.Join(certDir, name))
		if err != nil {
			return fmt.Errorf("read probe credential %s: %w", name, err)
		}
		data[name] = content
	}
	tlsConfig, err := probeServerTLS(data)
	if err != nil {
		return err
	}
	var listen net.ListenConfig
	listener, err := listen.Listen(ctx, "tcp", net.JoinHostPort("", strconv.Itoa(Port)))
	if err != nil {
		return err
	}
	return serveProbe(ctx, listener, tlsConfig, caDir)
}

func probeServerTLS(data map[string][]byte) (*tls.Config, error) {
	roots, cert, err := probeIdentity(data, probeServerCert, probeServerKey)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates:           []tls.Certificate{cert},
		ClientCAs:              roots,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}, nil
}

func serveProbe(ctx context.Context, listener net.Listener, tlsConfig *tls.Config, caDir string) error {
	server := &http.Server{
		TLSConfig:         tlsConfig,
		Protocols:         probeHTTP1(),
		ReadHeaderTimeout: probeIOTimeout,
		ReadTimeout:       probeIOTimeout,
		WriteTimeout:      probeMaxDuration + probeIOTimeout,
		MaxHeaderBytes:    probeMaxHeader,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ConnState:         probeConnState(probeMaxConnections),
		ErrorLog:          log.New(io.Discard, "", 0),
		Handler:           probeHandler(caDir, Probe),
	}
	server.SetKeepAlivesEnabled(false)
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()

	err := server.ServeTLS(listener, "", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func probeHTTP1() *http.Protocols {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return protocols
}

func probeConnState(limit int) func(net.Conn, http.ConnState) {
	slots := make(chan struct{}, limit)
	var connections sync.Map
	return func(conn net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			select {
			case slots <- struct{}{}:
				connections.Store(conn, struct{}{})
			default:
				_ = conn.Close()
			}
		case http.StateClosed:
			if _, tracked := connections.LoadAndDelete(conn); tracked {
				<-slots
			}
		}
	}
}

func probeHandler(caDir string, probe func(context.Context, Request, string) Result) http.Handler {
	active := make(chan struct{}, ConnectorProbeConcurrency)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != probePath || r.URL.RawQuery != "" || r.URL.ForceQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Content-Type") != probeJSON {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		var req *Request
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, probeMaxBody))
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil || json.Unmarshal(body, &req) != nil || req == nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		// Leave room for the probe's own deadline to report the failed stage.
		ctx, cancel := context.WithTimeout(r.Context(), probeMaxDuration+time.Second)
		defer cancel()
		result := probe(ctx, *req, caDir)
		w.Header().Set("Content-Type", probeJSON)
		_ = json.NewEncoder(w).Encode(result)
	})
}

// Query obtains an authenticated probe result from a literal connector pod IP.
func Query(ctx context.Context, ip string, credentials map[string][]byte, req Request) (Result, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Zone() != "" || addr.Unmap().IsUnspecified() || addr.IsMulticast() {
		return Result{}, errors.New("probe address must be a literal pod IP")
	}
	return queryProbe(ctx, net.JoinHostPort(addr.Unmap().String(), strconv.Itoa(Port)), credentials, req)
}

func queryProbe(ctx context.Context, address string, credentials map[string][]byte, req Request) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, min(max(0, req.Check.Effective().Timeout.Duration), probeMaxDuration)+probeIOTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(req)
	if err != nil || len(body) > probeMaxBody {
		return Result{}, errors.New("invalid probe request")
	}
	roots, cert, err := probeIdentity(credentials, probeClientCert, probeClientKey)
	if err != nil {
		return Result{}, err
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+address+probePath, bytes.NewReader(body))
	if err != nil {
		return Result{}, errors.New("invalid probe request")
	}
	httpRequest.Header.Set("Content-Type", probeJSON)
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: probeIOTimeout}).DialContext,
		TLSHandshakeTimeout:    probeIOTimeout,
		MaxResponseHeaderBytes: probeMaxHeader,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		Protocols:              probeHTTP1(),
		TLSClientConfig: &tls.Config{
			RootCAs:      roots,
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS13,
			ServerName:   probeServerName,
		},
	}
	// RoundTrip performs exactly one request, with no redirects or proxy.
	response, err := transport.RoundTrip(httpRequest)
	if err != nil {
		return Result{}, probeQueryError(ctx, "probe connection failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("probe endpoint returned HTTP %d", response.StatusCode)
	}
	message, err := io.ReadAll(io.LimitReader(response.Body, probeMaxBody+1))
	var result Result
	if err != nil || len(message) > probeMaxBody || json.Unmarshal(message, &result) != nil || !validProbeResult(result) {
		return Result{}, probeQueryError(ctx, "invalid probe response")
	}
	return result, nil
}

func probeQueryError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New(message)
}

func validProbeResult(result Result) bool {
	for _, status := range []metav1.ConditionStatus{result.Resolved, result.Reachable, result.TLSValid, result.Healthy} {
		switch status {
		case metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionUnknown:
		default:
			return false
		}
	}
	return isProbeReason(result.Reason) &&
		(result.StatusCode == 0 || result.StatusCode >= minHTTPStatusCode && result.StatusCode <= maxHTTPStatusCode)
}
