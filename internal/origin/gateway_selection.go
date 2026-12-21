package origin

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	GatewayAPIGroup  = "gateway.networking.k8s.io"
	GatewayKind      = "Gateway"
	GatewayClassKind = "GatewayClass"
	TLSRouteKind     = "TLSRoute"

	httpListener  = "HTTP"
	httpsListener = "HTTPS"
	tlsListener   = "TLS"
)

// GatewaySelection describes the selected attachment and its public hostname.
type GatewaySelection struct {
	Gateway     *unstructured.Unstructured
	Hostname    string
	SectionName string
	Port        int32
	Protocol    string
}

type gatewayMatches struct {
	selection   GatewaySelection
	intersected []string
	listener    gatewayListener
	siblings    []gatewayListener
}

// SelectGateway validates the source's current Gateway attachment and selects
// the listener and concrete hostname the exposure can use.
func SelectGateway(
	ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, source *unstructured.Unstructured,
) (*GatewaySelection, error) {
	if err := validateGatewaySource(exposure, source); err != nil {
		return nil, err
	}

	var matches []gatewayMatches
	var err error
	if source.GetKind() == GatewayKind {
		matches, err = listenersForGateway(ctx, reader, exposure, source, source, routeParent{}, nil)
	} else {
		matches, err = listenersForRoute(ctx, reader, exposure, source)
	}
	if err != nil {
		return nil, err
	}
	if len(matches) != 1 {
		return nil, gatewayInvalidf("multiple Gateway attachments match; use sourceRef.sectionName, spec.hostname or a more specific route parentRef")
	}

	match := matches[0]
	hostname := exposure.Spec.Hostname
	if hostname == "" {
		if len(match.intersected) != 1 || !validPublicGatewayHostname(match.intersected[0]) {
			return nil, gatewayInvalidf("Gateway attachment does not imply one concrete public hostname; specify spec.hostname")
		}
		hostname = match.intersected[0]
	}
	if exposure.Spec.Origin.RoutingMode == cfztv1alpha1.RoutingModeGateway {
		if err := match.checkListenerPrecedence(hostname); err != nil {
			return nil, err
		}
	}
	match.selection.Hostname = hostname
	return &match.selection, nil
}

func validateGatewaySource(exposure *cfztv1alpha1.CloudflareExposure, source *unstructured.Unstructured) error {
	ref, spec := exposure.Spec.SourceRef, exposure.Spec.Origin
	if source == nil || ref == nil || spec == nil {
		return gatewayInvalidf("Gateway API origin and source are required")
	}
	if source.GetAPIVersion() != HTTPRouteAPIVersion || source.GetAPIVersion() != ref.ApiVersion ||
		source.GetKind() != ref.Kind || source.GetNamespace() != exposure.Namespace || source.GetName() != ref.Name {
		return gatewayInvalidf("Gateway API source does not match sourceRef")
	}
	switch ref.Kind {
	case GatewayKind, HTTPRouteKind, TLSRouteKind:
	default:
		return gatewayInvalidf("unsupported Gateway API source kind %q", ref.Kind)
	}
	if source.GetDeletionTimestamp() != nil || source.GetGeneration() <= 0 {
		return gatewayInvalidf("%s %s is deleting or has no current generation", ref.Kind, client.ObjectKeyFromObject(source))
	}
	if ref.SectionName != "" && len(validation.IsDNS1123Subdomain(ref.SectionName)) != 0 {
		return gatewayInvalidf("sourceRef.sectionName must be a valid Gateway listener name")
	}
	if exposure.Spec.Hostname != "" && !validPublicGatewayHostname(exposure.Spec.Hostname) {
		return gatewayInvalidf("Gateway API origins require a concrete public spec.hostname")
	}
	if exposure.Spec.Access.Enabled && exposure.Spec.Hostname == "" {
		return gatewayInvalidf("Access requires an explicit spec.hostname")
	}
	return nil
}

func intersectGatewayHostnames(listener string, routeHostnames []string, explicit string) []string {
	if explicit != "" {
		if gatewayHostnameMatches(listener, explicit) && slices.ContainsFunc(routeHostnames, func(hostname string) bool {
			return gatewayHostnameMatches(hostname, explicit)
		}) {
			return []string{explicit}
		}
		return nil
	}

	intersection := make(map[string]struct{}, len(routeHostnames))
	for _, route := range routeHostnames {
		switch {
		case gatewayHostnameMatches(listener, route):
			intersection[route] = struct{}{}
		case gatewayHostnameMatches(route, listener):
			intersection[listener] = struct{}{}
		}
	}
	return slices.Collect(maps.Keys(intersection))
}

// The leading wildcard matches a suffix, including across multiple labels.
// The empty hostname is a catch-all. Match the narrower suffix when both inputs
// are wildcards so their intersection does not become more permissive.
func gatewayHostnameMatches(pattern, hostname string) bool {
	return pattern == "" || pattern == hostname ||
		(strings.HasPrefix(pattern, "*.") && strings.HasSuffix(hostname, pattern[1:]) && len(hostname) > len(pattern)-1)
}

func (match gatewayMatches) checkListenerPrecedence(hostname string) error {
	selected := match.listener
	pattern := valueOr(selected.Hostname, "")
	for _, listener := range match.siblings {
		if listener.Name == selected.Name || listener.Port != selected.Port || !sharesOriginProtocol(listener, selected) {
			continue
		}
		other := valueOr(listener.Hostname, "")
		if gatewayHostnameMatches(other, hostname) && gatewayHostnameMatches(pattern, other) {
			return gatewayInvalidf("Gateway %s listener %q also receives hostname %s on port %d and may take precedence over listener %q",
				client.ObjectKeyFromObject(match.selection.Gateway), listener.Name, hostname, selected.Port, selected.Name)
		}
	}
	return nil
}

func sharesOriginProtocol(left, right gatewayListener) bool {
	return left.Protocol == right.Protocol ||
		(left.Protocol == httpsListener && right.Protocol == tlsListener) ||
		(left.Protocol == tlsListener && right.Protocol == httpsListener)
}

func validPublicGatewayHostname(name string) bool {
	return !strings.Contains(name, "*") && strings.Contains(name, ".") && validGatewayHostname(name)
}

func validGatewayHostname(name string) bool {
	if len(name) > validation.DNS1123SubdomainMaxLength {
		return false
	}
	host := strings.TrimPrefix(name, "*.")
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(validation.IsDNS1123Label(label)) != 0 {
			return false
		}
	}
	return true
}

func validGatewayPort(port int64) bool {
	return port > 0 && port <= 65535
}

func valueOr(value *string, fallback string) string {
	if value == nil {
		return fallback
	}
	return *value
}

func newGatewayObject(kind string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(HTTPRouteAPIVersion)
	obj.SetKind(kind)
	return obj
}

func gatewayReadError(kind string, key client.ObjectKey, err error) error {
	if err == nil {
		return nil
	}
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || meta.IsNoMatchError(err) {
		return fmt.Errorf("%w: read %s %s: %w", ErrInvalidOrigin, kind, key, err)
	}
	return fmt.Errorf("read %s %s: %w", kind, key, err)
}

func gatewayInvalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidOrigin, fmt.Sprintf(format, args...))
}
