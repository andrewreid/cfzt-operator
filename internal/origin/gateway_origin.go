package origin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

// GatewayNameLabel associates a Service with a Gateway of that name in the same namespace.
const GatewayNameLabel = "gateway.networking.k8s.io/gateway-name"

// ResolveGateway resolves a native Gateway API origin and fingerprints its source dependencies.
func ResolveGateway(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, source *unstructured.Unstructured) (string, *cfztv1alpha1.OriginSpec, string, error) {
	if err := validateGatewayOriginIntent(exposure); err != nil {
		return "", nil, "", err
	}
	selected, err := SelectGateway(ctx, reader, exposure, source)
	if err != nil {
		return "", nil, "", err
	}
	resolved := exposure.Spec.Origin.DeepCopy()
	var svc *corev1.Service
	if resolved.RoutingMode == cfztv1alpha1.RoutingModeGateway {
		svc, err = resolveGatewayOrigin(ctx, reader, resolved, selected)
	} else {
		svc, err = resolveBackendOrigin(ctx, reader, resolved, source)
	}
	if err != nil {
		return "", nil, "", err
	}
	if resolved.Protocol == httpsProtocol {
		if resolved.TLS == nil {
			resolved.TLS = &cfztv1alpha1.OriginTLS{}
		}
		if resolved.TLS.ServerName == "" {
			resolved.TLS.ServerName = selected.Hostname
		}
	}
	if err := Validate(resolved); err != nil {
		return "", nil, "", fmt.Errorf("%w: %w", ErrInvalidOrigin, err)
	}
	sourceHash, err := gatewayOriginSourceHash(source, selected, svc)
	if err != nil {
		return "", nil, "", err
	}
	resolved.RoutingMode = ""
	return selected.Hostname, resolved, sourceHash, nil
}

func gatewayOriginSourceHash(source *unstructured.Unstructured, selected *GatewaySelection, svc *corev1.Service) (string, error) {
	revisions := appendGatewaySourceRevision(nil, source.GroupVersionKind().String(), source)
	revisions = appendGatewaySourceRevision(revisions, selected.Gateway.GroupVersionKind().String(), selected.Gateway)
	revisions = fmt.Appendf(revisions, "%q %d %q\n", selected.SectionName, selected.Port, selected.Protocol)
	if svc != nil {
		revisions = appendGatewaySourceRevision(revisions, corev1.SchemeGroupVersion.WithKind(ServiceKind).String(), svc)
		// Core Services can change spec without increasing metadata.generation.
		spec, err := json.Marshal(svc.Spec)
		if err != nil {
			return "", gatewayInvalidf("cannot fingerprint Service %s: %v", client.ObjectKeyFromObject(svc), err)
		}
		revisions = append(revisions, spec...)
	}
	digest := sha256.Sum256(revisions)
	return hex.EncodeToString(digest[:]), nil
}

func appendGatewaySourceRevision(revisions []byte, kind string, obj client.Object) []byte {
	return fmt.Appendf(revisions, "%q %q %q %q %d\n", kind, obj.GetNamespace(), obj.GetName(), obj.GetUID(), obj.GetGeneration())
}

func validateGatewayOriginIntent(exposure *cfztv1alpha1.CloudflareExposure) error {
	ref, spec := exposure.Spec.SourceRef, exposure.Spec.Origin
	if ref == nil || spec == nil {
		return gatewayInvalidf("native Gateway API origins require sourceRef and origin")
	}
	if ref.Kind != GatewayKind && ref.Kind != HTTPRouteKind && ref.Kind != TLSRouteKind {
		return gatewayInvalidf("origin.routingMode requires a Gateway, HTTPRoute, or TLSRoute sourceRef")
	}
	if spec.Protocol != DefaultProtocol && spec.Protocol != httpsProtocol {
		return gatewayInvalidf("origin.protocol must explicitly specify http or https with origin.routingMode")
	}
	if ref.Kind == TLSRouteKind && spec.Protocol != httpsProtocol {
		return gatewayInvalidf("TLSRoute sources require origin.protocol https")
	}
	switch spec.RoutingMode {
	case cfztv1alpha1.RoutingModeGateway:
		return nil
	case cfztv1alpha1.RoutingModeBackend:
		if ref.Kind == GatewayKind {
			return gatewayInvalidf("origin.routingMode Backend requires an HTTPRoute or TLSRoute sourceRef")
		}
		if (spec.Host == "") != (spec.Port == 0) {
			return gatewayInvalidf("origin.routingMode Backend requires both origin.host and origin.port when overriding the backend")
		}
		return nil
	default:
		return gatewayInvalidf("origin.routingMode must be Gateway or Backend for native Gateway API origins")
	}
}

func resolveGatewayOrigin(ctx context.Context, reader client.Reader, resolved *cfztv1alpha1.OriginSpec, selected *GatewaySelection) (*corev1.Service, error) {
	if resolved.Port != 0 && resolved.Port != selected.Port {
		return nil, gatewayInvalidf("origin.port must equal Gateway listener %q port %d", selected.SectionName, selected.Port)
	}
	if resolved.TLS != nil && resolved.TLS.ServerName != "" && !strings.EqualFold(resolved.TLS.ServerName, selected.Hostname) {
		return nil, gatewayInvalidf("origin.tls.serverName must match the selected public hostname %q", selected.Hostname)
	}
	if resolved.HTTP == nil {
		resolved.HTTP = &cfztv1alpha1.OriginHTTP{}
	}
	if resolved.HTTP.HostHeader == "" {
		resolved.HTTP.HostHeader = selected.Hostname
	} else if !gatewayHostHeaderMatches(resolved.HTTP.HostHeader, selected) {
		return nil, gatewayInvalidf("origin.http.hostHeader must match the selected public hostname %q and, if specified, listener port %d", selected.Hostname, selected.Port)
	}
	resolved.Port = selected.Port
	if resolved.Host != "" {
		return nil, nil
	}
	svc, err := gatewayService(ctx, reader, selected)
	if err != nil {
		return nil, err
	}
	resolved.Host = serviceDNSName(svc)
	return svc, nil
}

func gatewayHostHeaderMatches(authority string, selected *GatewaySelection) bool {
	host, port, hasPort := strings.Cut(authority, ":")
	if !strings.EqualFold(host, selected.Hostname) {
		return false
	}
	if !hasPort {
		return true
	}
	parsedPort, err := strconv.ParseUint(port, 10, 16)
	return err == nil && parsedPort == uint64(selected.Port)
}

func gatewayService(ctx context.Context, reader client.Reader, selected *GatewaySelection) (*corev1.Service, error) {
	gateway := selected.Gateway
	key := client.ObjectKeyFromObject(gateway)
	var services corev1.ServiceList
	if err := reader.List(ctx, &services, client.InNamespace(key.Namespace)); err != nil {
		return nil, gatewayServiceReadError(fmt.Sprintf("list Services for Gateway %s", key), err)
	}
	var match *corev1.Service
	for i := range services.Items {
		svc := &services.Items[i]
		if !serviceAllowsOrigin(svc, selected.Port) {
			continue
		}
		associated, conflict := gatewayServiceAssociation(svc, gateway)
		if conflict {
			return nil, gatewayInvalidf("Service %s has conflicting ownership for Gateway %s. Specify origin.host", client.ObjectKeyFromObject(svc), key)
		}
		if !associated {
			continue
		}
		if match != nil {
			return nil, gatewayInvalidf("multiple Services match Gateway %s listener %q on TCP port %d. Specify origin.host", key, selected.SectionName, selected.Port)
		}
		match = svc
	}
	if match == nil {
		return nil, gatewayInvalidf("no Service matches Gateway %s listener %q on TCP port %d. Specify origin.host", key, selected.SectionName, selected.Port)
	}
	return match, nil
}

func gatewayServiceAssociation(svc *corev1.Service, gateway *unstructured.Unstructured) (associated, conflict bool) {
	label, hasLabel := svc.Labels[GatewayNameLabel]
	labelMatch := hasLabel && label == gateway.GetName()
	var ownerMatches, otherOwner bool
	for _, owner := range svc.OwnerReferences {
		group, version, _ := strings.Cut(owner.APIVersion, "/")
		if owner.Kind != GatewayKind || group != GatewayAPIGroup {
			continue
		}
		if gateway.GetUID() != "" && owner.UID == gateway.GetUID() {
			ownerMatches = true
			otherOwner = otherOwner || owner.Name != gateway.GetName() || version == ""
		} else {
			otherOwner = true
		}
	}
	if labelMatch || ownerMatches {
		return true, otherOwner || (hasLabel && !labelMatch)
	}
	return false, false
}

func serviceAllowsOrigin(svc *corev1.Service, port int32) bool {
	if !svc.DeletionTimestamp.IsZero() || svc.Spec.Type == corev1.ServiceTypeExternalName {
		return false
	}
	for _, candidate := range svc.Spec.Ports {
		if candidate.Port == port && (candidate.Protocol == "" || candidate.Protocol == corev1.ProtocolTCP) {
			return true
		}
	}
	return false
}

func gatewayServiceReadError(operation string, err error) error {
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || meta.IsNoMatchError(err) {
		return fmt.Errorf("%w: %s: %w", ErrInvalidOrigin, operation, err)
	}
	return fmt.Errorf("%s: %w", operation, err)
}
