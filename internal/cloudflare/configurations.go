package cloudflare

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

const (
	updateConfigurationOp   = "Configurations.Update"
	updateConfigurationV2Op = "Configurations.UpdateV2"
	catchAllService         = "http_status:404"
	httpsScheme             = "https"

	// UnavailableService rejects new requests to an origin awaiting configuration.
	UnavailableService = "http_status:503"
)

var (
	ingressDNSLabel = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	originDNSLetter = regexp.MustCompile(`[a-zA-Z]`)
	originPort      = regexp.MustCompile(`^[0-9]{1,5}$`)
	originCAPath    = regexp.MustCompile(`^/etc/cfzt/ca/[0-9a-f]{64}\.pem$`)
)

type IngressRule struct {
	Hostname      string
	Service       string
	OriginRequest *OriginRequest `json:"OriginRequest,omitempty"`
}

// OriginRequest controls how cloudflared connects to one origin. Timeouts are in seconds.
type OriginRequest struct {
	OriginServerName string `json:",omitempty"`
	NoTLSVerify      bool   `json:",omitempty"`
	CAPool           string `json:",omitempty"`
	HTTPHostHeader   string `json:",omitempty"`
	HTTP2Origin      bool   `json:",omitempty"`
	ConnectTimeout   int64  `json:",omitempty"`
	TLSTimeout       int64  `json:",omitempty"`
}

type TunnelConfiguration struct {
	Ingress []IngressRule
}

type Configurations interface {
	Update(ctx context.Context, tunnelID string, config TunnelConfiguration) error
}

func (c TunnelConfiguration) validate() error {
	if len(c.Ingress) == 0 {
		return fmt.Errorf("empty ingress document: %w", ErrInvalid)
	}
	last := len(c.Ingress) - 1
	catchAll := c.Ingress[last]
	if catchAll.Hostname != "" || catchAll.Service != catchAllService || catchAll.OriginRequest != nil {
		return fmt.Errorf("ingress catch-all must be http_status:404 without origin options: %w", ErrInvalid)
	}
	hostnames := make(map[string]struct{}, last)
	for index, rule := range c.Ingress[:last] {
		hostname := strings.TrimSuffix(rule.Hostname, ".")
		domain := strings.TrimPrefix(hostname, "*.")
		if len(hostname) > 253 || !strings.Contains(domain, ".") || !validDNSName(domain) {
			return fmt.Errorf("ingress rule %d has an invalid hostname: %w", index, ErrInvalid)
		}
		hostname = strings.ToLower(hostname)
		if _, duplicate := hostnames[hostname]; duplicate {
			return fmt.Errorf("ingress rule %d repeats a hostname: %w", index, ErrInvalid)
		}
		hostnames[hostname] = struct{}{}
		if !rule.validService() {
			return fmt.Errorf("ingress rule %d has an invalid service or origin options: %w", index, ErrInvalid)
		}
	}
	return nil
}

func canonicalIngressHostname(hostname string) string {
	return strings.ToLower(strings.TrimSuffix(hostname, "."))
}

func validDNSName(name string) bool {
	if len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if !ingressDNSLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func validOriginDNSName(name string) bool {
	return originDNSLetter.MatchString(name) && validDNSName(name)
}

func validOriginAuthority(authority string) bool {
	host, port, hasPort := strings.Cut(authority, ":")
	if strings.HasPrefix(authority, "[") {
		ipv6, suffix, closed := strings.Cut(authority[1:], "]")
		address, err := netip.ParseAddr(ipv6)
		if !closed || err != nil || !address.Is6() || address.Zone() != "" {
			return false
		}
		if suffix == "" {
			return true
		}
		port, hasPort = strings.CutPrefix(suffix, ":")
		if !hasPort {
			return false
		}
	} else {
		address, err := netip.ParseAddr(host)
		if (err != nil || !address.Is4()) && !validOriginDNSName(strings.TrimSuffix(host, ".")) {
			return false
		}
	}
	if !hasPort {
		return true
	}
	value, err := strconv.ParseUint(port, 10, 16)
	return originPort.MatchString(port) && err == nil && value > 0
}

func (rule IngressRule) validService() bool {
	if rule.Service == UnavailableService {
		return rule.OriginRequest == nil
	}
	scheme, authority, found := strings.Cut(rule.Service, "://")
	if !found || (scheme != "http" && scheme != httpsScheme) || !validOriginAuthority(authority) {
		return false
	}
	options := rule.OriginRequest
	if options == nil {
		return true
	}
	if scheme != httpsScheme && (options.OriginServerName != "" || options.NoTLSVerify || options.CAPool != "" || options.HTTP2Origin || options.TLSTimeout != 0) {
		return false
	}
	return (options.OriginServerName == "" || validOriginDNSName(options.OriginServerName)) &&
		(options.CAPool == "" || (!options.NoTLSVerify && originCAPath.MatchString(options.CAPool))) &&
		(options.HTTPHostHeader == "" || validOriginAuthority(options.HTTPHostHeader)) &&
		options.ConnectTimeout >= 0 && options.ConnectTimeout <= 3600 &&
		options.TLSTimeout >= 0 && options.TLSTimeout <= 3600
}
