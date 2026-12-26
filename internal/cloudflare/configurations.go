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
	updateConfigurationV3Op = "Configurations.UpdateV3"
	catchAllService         = "http_status:404"
	httpsScheme             = "https"
	maxIngressPaths         = 8
	maxIngressPathLength    = 128
	ingressPrefixSuffix     = `(?:/[\s\S]*)?$`

	// UnavailableService rejects new requests to an origin awaiting configuration.
	UnavailableService = "http_status:503"
)

var (
	ingressDNSLabel = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	originDNSLetter = regexp.MustCompile(`[a-zA-Z]`)
	originPort      = regexp.MustCompile(`^[0-9]{1,5}$`)
	originCAPath    = regexp.MustCompile(`^/etc/cfzt/ca/[0-9a-f]{64}\.pem$`)
	ingressSegment  = regexp.MustCompile(`^[a-zA-Z0-9._~-]+$`)
)

type IngressRule struct {
	Hostname      string
	Path          string `json:",omitempty"`
	Service       string
	AccessAppID   string         `json:",omitempty"`
	AccessBypass  bool           `json:",omitempty"`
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
	if catchAll.Hostname != "" || catchAll.Path != "" || catchAll.Service != catchAllService ||
		catchAll.OriginRequest != nil || catchAll.AccessAppID != "" || catchAll.AccessBypass {
		return fmt.Errorf("ingress catch-all must be http_status:404 without origin options: %w", ErrInvalid)
	}
	return validateIngressHostRules(c.Ingress[:last])
}

type ingressPathGroup struct {
	hostname      string
	previous      string
	previousExact bool
	count         int
}

func validateIngressHostRules(rules []IngressRule) error {
	closed := make(map[string]struct{}, len(rules))
	var group ingressPathGroup
	for index, rule := range rules {
		hostname := strings.TrimSuffix(rule.Hostname, ".")
		domain := strings.TrimPrefix(hostname, "*.")
		if len(hostname) > 253 || !strings.Contains(domain, ".") || !validDNSName(domain) {
			return fmt.Errorf("ingress rule %d has an invalid hostname: %w", index, ErrInvalid)
		}
		hostname = strings.ToLower(hostname)
		if _, duplicate := closed[hostname]; duplicate {
			return fmt.Errorf("ingress rule %d repeats a hostname: %w", index, ErrInvalid)
		}
		if group.hostname != "" && group.hostname != hostname {
			return fmt.Errorf("ingress rule %d interrupts the path group for %s: %w", index, group.hostname, ErrInvalid)
		}
		if rule.Path != "" {
			if !group.addPath(hostname, rule.Path) {
				return fmt.Errorf("ingress rule %d has an invalid, repeated, or out-of-order path: %w", index, ErrInvalid)
			}
		}
		if !rule.validAccessApplication(group.count > 0) {
			return fmt.Errorf("ingress rule %d has an invalid Access application: %w", index, ErrInvalid)
		}
		notFoundFallback := rule.Path == "" && group.count > 0 && rule.Service == catchAllService && rule.OriginRequest == nil
		if !notFoundFallback && !rule.validService() {
			return fmt.Errorf("ingress rule %d has an invalid service or origin options: %w", index, ErrInvalid)
		}
		if rule.Path == "" {
			closed[hostname] = struct{}{}
			group = ingressPathGroup{}
		}
	}
	if group.hostname != "" {
		return fmt.Errorf("ingress path group for %s requires a fallback: %w", group.hostname, ErrInvalid)
	}
	return nil
}

func (group *ingressPathGroup) addPath(hostname, path string) bool {
	literal, exact, valid := ingressPathLiteral(path)
	if !valid || strings.HasPrefix(hostname, "*.") || group.count == maxIngressPaths ||
		(group.count > 0 && !ingressPathFollows(literal, exact, group.previous, group.previousExact)) {
		return false
	}
	group.hostname, group.previous, group.previousExact = hostname, literal, exact
	group.count++
	return true
}

func (rule IngressRule) validAccessApplication(routed bool) bool {
	if rule.AccessAppID == "" {
		return !rule.AccessBypass
	}
	return routed && coordinatorIdentifier.MatchString(rule.AccessAppID) &&
		rule.Service != catchAllService && rule.Service != UnavailableService
}

// IngressPath builds the canonical cloudflared match for a literal HTTP path.
// A prefix covers the base and descendants starting with a slash. Invalid paths
// return an empty string.
func IngressPath(path string, exact bool) string {
	if !strings.HasPrefix(path, "/") || len(path) > maxIngressPathLength {
		return ""
	}
	if path == "/" {
		if !exact {
			return ""
		}
	} else {
		for part := range strings.SplitSeq(path[1:], "/") {
			if part == "." || part == ".." || !ingressSegment.MatchString(part) {
				return ""
			}
		}
	}
	suffix := "$"
	if !exact {
		suffix = ingressPrefixSuffix
	}
	return "^" + regexp.QuoteMeta(path) + suffix
}

func ingressPathLiteral(path string) (string, bool, bool) {
	body, anchored := strings.CutPrefix(path, "^")
	if !anchored {
		return "", false, false
	}
	literal, prefix := strings.CutSuffix(body, ingressPrefixSuffix)
	if !prefix {
		literal, _ = strings.CutSuffix(body, "$")
	}
	literal = strings.ReplaceAll(literal, `\.`, ".")
	return literal, !prefix, IngressPath(literal, !prefix) == path
}

func ingressPathFollows(path string, exact bool, previous string, previousExact bool) bool {
	if len(path) != len(previous) {
		return len(path) < len(previous)
	}
	if path != previous {
		return path > previous
	}
	return previousExact && !exact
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
