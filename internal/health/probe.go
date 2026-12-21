// Package health observes origin health from the connector pod.
package health

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

// Request describes the effective origin route and HTTP health check.
type Request struct {
	Origin   v1alpha1.OriginSpec      `json:"origin"`
	Hostname string                   `json:"hostname"`
	CAHash   string                   `json:"caHash,omitempty"`
	Check    v1alpha1.HealthCheckSpec `json:"check"`
}

// Result reports bounded observations from an individual connector.
type Result struct {
	Resolved   metav1.ConditionStatus `json:"resolved"`
	Reachable  metav1.ConditionStatus `json:"reachable"`
	TLSValid   metav1.ConditionStatus `json:"tlsValid"`
	Healthy    metav1.ConditionStatus `json:"healthy"`
	Reason     string                 `json:"reason"`
	StatusCode int                    `json:"statusCode,omitempty"`
	TLSExpiry  time.Time              `json:"tlsExpiry,omitzero"`
}

// Probe reasons describe the stage that determined the result.
const (
	ReasonProbeUnavailable        = "ProbeUnavailable"
	ReasonOriginConfigUnavailable = "OriginConfigUnavailable"
	ReasonOriginCAUnavailable     = "OriginCAUnavailable"
	ReasonWildcardHostUnavailable = "WildcardHostUnavailable"
	ReasonOriginResolutionFailed  = "OriginResolutionFailed"
	ReasonOriginAddressBlocked    = "OriginAddressBlocked"
	ReasonOriginConnectionFailed  = "OriginConnectionFailed"
	ReasonOriginTLSFailed         = "OriginTLSFailed"
	ReasonOriginResponseFailed    = "OriginResponseFailed"
	ReasonOriginProbeTimeout      = "OriginProbeTimeout"
	ReasonUnexpectedStatusCode    = "UnexpectedStatusCode"
	ReasonExpectedStatusCode      = "ExpectedStatusCode"
)

func isProbeReason(reason string) bool {
	switch reason {
	case ReasonProbeUnavailable, ReasonOriginConfigUnavailable, ReasonOriginCAUnavailable, ReasonWildcardHostUnavailable,
		ReasonOriginResolutionFailed, ReasonOriginAddressBlocked, ReasonOriginConnectionFailed, ReasonOriginTLSFailed,
		ReasonOriginResponseFailed, ReasonOriginProbeTimeout, ReasonUnexpectedStatusCode, ReasonExpectedStatusCode:
		return true
	}
	return false
}

const (
	defaultConnectTimeout      = 30 * time.Second // cloudflared default
	defaultTLSHandshakeTimeout = 10 * time.Second // cloudflared default
	maxProbeResponseHeaders    = 64 * 1024
	minHTTPStatusCode          = 100
	maxHTTPStatusCode          = 599
)

// Keep this aligned with the HTTPGetHealthCheck admission schema.
var originProbePath = regexp.MustCompile(`^(/|/(?:[A-Za-z0-9._~!$&'()*+,;=:@-]|%[0-9A-Fa-f]{2})(?:[A-Za-z0-9._~!$&'()*+,;=:@/-]|%[0-9A-Fa-f]{2})*)$`)

type probeNetwork struct {
	lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)
	dial   func(ctx context.Context, network, address string) (net.Conn, error)
}

// Probe checks one origin using the connector pod's network and mounted roots.
func Probe(ctx context.Context, req Request, caDir string) Result {
	return probe(ctx, req, caDir, probeNetwork{
		lookup: net.DefaultResolver.LookupNetIP,
		dial:   (&net.Dialer{}).DialContext,
	})
}

func probe(parent context.Context, req Request, caDir string, network probeNetwork) Result {
	result := Result{
		Resolved: metav1.ConditionUnknown, Reachable: metav1.ConditionUnknown,
		TLSValid: metav1.ConditionUnknown, Healthy: metav1.ConditionUnknown,
		Reason: ReasonOriginConfigUnavailable,
	}
	if parent.Err() != nil {
		result.Reason = ReasonProbeUnavailable
		return result
	}
	check := req.Check.Effective()
	path, err := checkedPath(check)
	if err != nil {
		return result
	}
	if _, err := tunnelconfig.Rule(req.Hostname, &req.Origin, req.CAHash); err != nil {
		return result
	}

	authority := req.Hostname
	wildcard := strings.HasPrefix(req.Hostname, "*.")
	if req.Origin.HTTP != nil && req.Origin.HTTP.HostHeader != "" {
		authority = req.Origin.HTTP.HostHeader
	} else if wildcard {
		result.Reason = ReasonWildcardHostUnavailable
		return result
	}

	ctx, cancel := context.WithTimeout(parent, check.Timeout.Duration)
	defer cancel()
	tlsConfig, err := probeTLSConfig(req, caDir)
	if err != nil {
		result.Reason = ReasonOriginCAUnavailable
		return result
	}

	path.Scheme = req.Origin.Protocol
	path.Host = net.JoinHostPort(req.Origin.Host, strconv.Itoa(int(req.Origin.Port)))
	request := &http.Request{Method: http.MethodGet, URL: path, Host: authority, Header: make(http.Header), Close: true}
	if !wildcard && req.Origin.HTTP != nil && req.Origin.HTTP.HostHeader != "" {
		request.Header.Set("X-Forwarded-Host", req.Hostname)
	}

	return checkOrigin(parent, req.Origin, network, request.WithContext(ctx), tlsConfig, check.HTTPGet.ExpectedStatusCodes, result)
}

func checkedPath(check v1alpha1.HealthCheckSpec) (*url.URL, error) {
	path := check.HTTPGet.Path
	if len(path) > 2048 || !originProbePath.MatchString(path) ||
		check.Timeout.Duration < time.Second || check.Timeout.Duration > 30*time.Second ||
		check.Timeout.Duration%time.Second != 0 {
		return nil, errors.New("invalid probe path or timeout")
	}
	statusCodes := check.HTTPGet.ExpectedStatusCodes
	if len(statusCodes) < 1 || len(statusCodes) > 32 {
		return nil, errors.New("invalid probe status code count")
	}
	seen := make(map[int32]struct{}, len(statusCodes))
	for _, code := range statusCodes {
		if _, exists := seen[code]; exists || code < minHTTPStatusCode || code > maxHTTPStatusCode {
			return nil, errors.New("invalid probe status code")
		}
		seen[code] = struct{}{}
	}
	return url.ParseRequestURI(path)
}

// ValidateCheck verifies a health check with its defaults already applied.
func ValidateCheck(check v1alpha1.HealthCheckSpec) error {
	if _, err := checkedPath(check); err != nil {
		return err
	}
	interval := check.Interval.Duration
	if interval < 5*time.Second || interval > time.Hour || interval%time.Second != 0 {
		return errors.New("healthCheck.interval must be a whole number of seconds between 5 and 3600")
	}
	if check.Timeout.Duration > interval {
		return errors.New("healthCheck.timeout must not exceed interval")
	}
	if check.FailureThreshold < 1 || check.FailureThreshold > 20 {
		return errors.New("healthCheck.failureThreshold must be between 1 and 20")
	}
	if check.SuccessThreshold < 1 || check.SuccessThreshold > 20 {
		return errors.New("healthCheck.successThreshold must be between 1 and 20")
	}
	return nil
}

func checkOrigin(parent context.Context, origin v1alpha1.OriginSpec, network probeNetwork, request *http.Request,
	tlsConfig *tls.Config, expected []int32, result Result,
) Result {
	connectTimeout, tlsTimeout := transportTimeouts(origin.Timeouts)
	ctx := request.Context()
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	addresses, err := network.resolve(connectCtx, origin.Host)
	if err != nil {
		return result.failed(parent, &result.Resolved, ReasonOriginResolutionFailed, err)
	}
	result.Resolved = metav1.ConditionTrue

	addresses = slices.DeleteFunc(addresses, func(ip netip.Addr) bool {
		if ip.Zone() != "" {
			return true
		}
		ip = ip.Unmap()
		return !ip.IsGlobalUnicast() || (ip.Is4() && ip.As4()[0] == 0)
	})
	if len(addresses) == 0 {
		return result.failed(parent, &result.Reachable, ReasonOriginAddressBlocked, nil)
	}

	deadline, _ := ctx.Deadline()
	var rawConn net.Conn
	transport := http.Transport{
		TLSClientConfig:        tlsConfig,
		TLSHandshakeTimeout:    tlsTimeout,
		ForceAttemptHTTP2:      origin.HTTP != nil && origin.HTTP.HTTP2,
		DisableCompression:     true,
		MaxResponseHeaderBytes: maxProbeResponseHeaders,
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			conn, err := network.dialOrigin(connectCtx, addresses, strconv.Itoa(int(origin.Port)))
			if err != nil {
				return nil, err
			}
			rawConn = conn
			result.Reachable = metav1.ConditionTrue
			// The connection deadline also covers HTTP/2 setup writes.
			if err := conn.SetDeadline(deadline); err != nil {
				return nil, err
			}
			return conn, nil
		},
	}

	verifyTLS := tlsConfig != nil && !tlsConfig.InsecureSkipVerify
	tlsFailed := false
	dialCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			tlsFailed = err != nil
			if verifyTLS && err == nil && len(state.PeerCertificates) != 0 {
				result.TLSValid = metav1.ConditionTrue
				result.TLSExpiry = state.PeerCertificates[0].NotAfter
			}
		},
	})
	// The transport reports the dial and TLS stages before this call returns.
	// A dedicated ClientConn also rules out pooling and request retries.
	conn, err := transport.NewClientConn(dialCtx, origin.Protocol, request.URL.Host)
	defer func() {
		if rawConn != nil {
			_ = rawConn.Close()
		}
		if conn != nil {
			_ = conn.Close()
		}
	}()
	if err != nil {
		if result.Reachable != metav1.ConditionTrue {
			return result.failed(parent, &result.Reachable, ReasonOriginConnectionFailed, err)
		}
		if tlsFailed {
			result = result.failed(parent, nil, ReasonOriginTLSFailed, err)
			if verifyTLS && result.Reason == ReasonOriginTLSFailed {
				result.TLSValid = metav1.ConditionFalse
			}
			return result
		}
		return result.failed(parent, nil, ReasonOriginResponseFailed, err)
	}
	return checkResponse(parent, conn, request, expected, result)
}

func checkResponse(parent context.Context, conn *http.ClientConn, request *http.Request, expected []int32, result Result) Result {
	response, err := conn.RoundTrip(request)
	if err != nil {
		return result.failed(parent, nil, ReasonOriginResponseFailed, err)
	}
	defer func() { _ = response.Body.Close() }()
	if parent.Err() != nil {
		result.Reason = ReasonProbeUnavailable
		return result
	}
	if response.StatusCode < minHTTPStatusCode || response.StatusCode > maxHTTPStatusCode {
		return result.failed(parent, nil, ReasonOriginResponseFailed, nil)
	}
	result.StatusCode = response.StatusCode
	result.Healthy = metav1.ConditionFalse
	result.Reason = ReasonUnexpectedStatusCode
	if slices.Contains(expected, int32(response.StatusCode)) {
		result.Healthy = metav1.ConditionTrue
		result.Reason = ReasonExpectedStatusCode
	}
	return result
}

func (r *Result) failed(parent context.Context, stage *metav1.ConditionStatus, reason string, err error) Result {
	if parent.Err() != nil {
		r.Reason = ReasonProbeUnavailable
		return *r
	}
	if stage != nil {
		*stage = metav1.ConditionFalse
	}
	r.Healthy = metav1.ConditionFalse
	r.Reason = reason
	var networkError net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout()) {
		r.Reason = ReasonOriginProbeTimeout
	}
	return *r
}

func transportTimeouts(timeouts *v1alpha1.OriginTimeouts) (connect, handshake time.Duration) {
	connect, handshake = defaultConnectTimeout, defaultTLSHandshakeTimeout
	if timeouts != nil {
		if timeouts.Connect != nil {
			connect = timeouts.Connect.Duration
		}
		if timeouts.TLSHandshake != nil {
			handshake = timeouts.TLSHandshake.Duration
		}
	}
	return connect, handshake
}

func (network probeNetwork) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	addresses, err := network.lookup(ctx, "ip", host)
	if err == nil && len(addresses) == 0 {
		err = errors.New("origin resolution returned no addresses")
	}
	return addresses, err
}

func (network probeNetwork) dialOrigin(ctx context.Context, addresses []netip.Addr, port string) (net.Conn, error) {
	var err error
	for i, ip := range addresses {
		// Share the remaining budget so an unreachable address cannot block all fallbacks.
		deadline, _ := ctx.Deadline()
		budget := time.Until(deadline) / time.Duration(len(addresses)-i)
		dialCtx, cancel := context.WithTimeout(ctx, budget)
		var conn net.Conn
		conn, err = network.dial(dialCtx, "tcp", net.JoinHostPort(ip.Unmap().String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, err
}
