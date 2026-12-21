package origin

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

var (
	dnsHostname = regexp.MustCompile(`^[a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([-a-zA-Z0-9]{0,61}[a-zA-Z0-9])?)*$`)
	dnsLetter   = regexp.MustCompile(`[a-zA-Z]`)
)

// Validate checks an origin after any source defaults have been applied.
func Validate(o *cfztv1alpha1.OriginSpec) error {
	if o == nil {
		return errors.New("origin is required")
	}
	if o.Protocol != DefaultProtocol && o.Protocol != httpsProtocol {
		return errors.New("origin.protocol must be http or https")
	}
	if !validHost(o.Host) {
		return errors.New("origin.host must be a DNS hostname or bare IP address")
	}
	if o.Port < 1 || o.Port > 65535 {
		return errors.New("origin.port must be between 1 and 65535")
	}
	if o.Protocol != httpsProtocol && usesTLS(o) {
		return errors.New("origin.tls, origin.http.http2, and origin.timeouts.tlsHandshake require HTTPS")
	}
	if o.TLS != nil {
		if err := validateTLS(o.TLS); err != nil {
			return err
		}
	}
	if o.HTTP != nil && o.HTTP.HostHeader != "" && !validHTTPAuthority(o.HTTP.HostHeader) {
		return errors.New("origin.http.hostHeader must be a hostname or IP address with an optional port")
	}
	return ValidateTimeouts(o.Timeouts)
}

// ValidateTimeouts checks the optional connection and TLS handshake durations.
func ValidateTimeouts(timeouts *cfztv1alpha1.OriginTimeouts) error {
	if timeouts == nil {
		return nil
	}
	if err := validateTimeout("connect", timeouts.Connect); err != nil {
		return err
	}
	return validateTimeout("tlsHandshake", timeouts.TLSHandshake)
}

func usesTLS(o *cfztv1alpha1.OriginSpec) bool {
	return o.TLS != nil || (o.HTTP != nil && o.HTTP.HTTP2) || (o.Timeouts != nil && o.Timeouts.TLSHandshake != nil)
}

func validateTLS(tls *cfztv1alpha1.OriginTLS) error {
	if tls.ServerName != "" && !validDNSName(tls.ServerName) {
		return errors.New("origin.tls.serverName must be a DNS hostname")
	}
	if tls.CABundleRef != nil && tls.Verify != nil && !*tls.Verify {
		return errors.New("origin.tls.caBundleRef requires TLS verification")
	}
	return ValidateCABundleRef(tls.CABundleRef)
}

// ValidateCABundleRef checks the name and optional key of a ConfigMap reference.
func ValidateCABundleRef(ref *cfztv1alpha1.CABundleRef) error {
	if ref == nil {
		return nil
	}
	if len(validation.IsDNS1123Subdomain(ref.Name)) != 0 {
		return errors.New("origin.tls.caBundleRef.name must be a valid ConfigMap name")
	}
	if ref.Key != "" && len(validation.IsConfigMapKey(ref.Key)) != 0 {
		return errors.New("origin.tls.caBundleRef.key must be a valid ConfigMap key")
	}
	return nil
}

func validDNSName(name string) bool {
	return len(name) <= 253 && dnsHostname.MatchString(name) && dnsLetter.MatchString(name)
}

func validHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == ""
	}
	return validDNSName(strings.TrimSuffix(host, "."))
}

func validHTTPAuthority(authority string) bool {
	if len(authority) > 260 {
		return false
	}
	if strings.HasPrefix(authority, "[") {
		host, suffix, closed := strings.Cut(authority[1:], "]")
		addr, err := netip.ParseAddr(host)
		if !closed || err != nil || !addr.Is6() || addr.Zone() != "" {
			return false
		}
		return suffix == "" || (strings.HasPrefix(suffix, ":") && validPort(suffix[1:]))
	}

	host, port, hasPort := strings.Cut(authority, ":")
	return validHost(host) && (!hasPort || validPort(port))
}

func validPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n > 0 && len(port) <= 5
}

func validateTimeout(name string, value *metav1.Duration) error {
	if value == nil {
		return nil
	}
	d := value.Duration
	if d < time.Second || d > time.Hour || d%time.Second != 0 {
		return fmt.Errorf("origin.timeouts.%s must be a whole number of seconds between 1 and 3600", name)
	}
	return nil
}
