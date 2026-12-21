package origin

import (
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

// The structs below project the fields used in selection from the served v1 API.
type gatewaySpec struct {
	Listeners        []gatewayListener        `json:"listeners"`
	AllowedListeners *gatewayAllowedListeners `json:"allowedListeners"`
}

type gatewayAllowedListeners struct {
	Namespaces *gatewayRouteNamespaces `json:"namespaces"`
}

type gatewayListener struct {
	Name          string                `json:"name"`
	Protocol      string                `json:"protocol"`
	Hostname      *string               `json:"hostname"`
	Port          int64                 `json:"port"`
	TLS           *gatewayListenerTLS   `json:"tls"`
	AllowedRoutes *gatewayAllowedRoutes `json:"allowedRoutes"`
}

type gatewayListenerTLS struct {
	Mode string `json:"mode"`
}

type gatewayAllowedRoutes struct {
	Kinds      []gatewayGroupKind      `json:"kinds"`
	Namespaces *gatewayRouteNamespaces `json:"namespaces"`
}

type gatewayRouteNamespaces struct {
	From     string                `json:"from"`
	Selector *metav1.LabelSelector `json:"selector"`
}

type gatewayListenerStatus struct {
	Name           string             `json:"name"`
	SupportedKinds []gatewayGroupKind `json:"supportedKinds"`
	Conditions     []gatewayCondition `json:"conditions"`
}

type gatewayCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

type gatewayGroupKind struct {
	Group *string `json:"group"`
	Kind  string  `json:"kind"`
}

type gatewayStatus struct {
	Conditions           []gatewayCondition      `json:"conditions"`
	Listeners            []gatewayListenerStatus `json:"listeners"`
	AttachedListenerSets int64                   `json:"attachedListenerSets"`
}

func listenersForGateway(
	ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure,
	source, gateway *unstructured.Unstructured, parent routeParent, hostnames []string,
) ([]gatewayMatches, error) {
	key := client.ObjectKeyFromObject(gateway)
	generation := gateway.GetGeneration()
	if gateway.GetDeletionTimestamp() != nil || generation <= 0 {
		return nil, gatewayInvalidf("Gateway %s is deleting or has no current generation", key)
	}
	var snapshot struct {
		Spec   gatewaySpec   `json:"spec"`
		Status gatewayStatus `json:"status"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(gateway.Object, &snapshot); err != nil {
		return nil, gatewayInvalidf("invalid Gateway %s: %v", key, err)
	}
	if err := checkGatewayConditions("Gateway "+key.String(), generation, snapshot.Status.Conditions, "Accepted", "Programmed"); err != nil {
		return nil, err
	}
	if exposure.Spec.Origin.RoutingMode == cfztv1alpha1.RoutingModeGateway &&
		(snapshot.Spec.AllowedListeners.permitsListenerSets() || snapshot.Status.AttachedListenerSets != 0) {
		return nil, gatewayInvalidf("Gateway %s allows or has attached ListenerSets; Gateway routing mode requires only Gateway-defined listeners", key)
	}
	if len(hostnames) == 0 {
		hostnames = []string{""}
	}

	var matches []gatewayMatches
	var invalid error
	seen := make(map[string]bool, len(snapshot.Spec.Listeners))
	for _, listener := range snapshot.Spec.Listeners {
		if err := listener.validate(key); err != nil {
			return nil, err
		}
		if seen[listener.Name] {
			return nil, gatewayInvalidf("Gateway %s has duplicate listeners named %q", key, listener.Name)
		}
		seen[listener.Name] = true
		if !listener.matches(exposure, source.GetKind(), parent) {
			continue
		}
		intersection := intersectGatewayHostnames(valueOr(listener.Hostname, ""), hostnames, exposure.Spec.Hostname)
		if len(intersection) == 0 {
			continue
		}
		err := listener.checkAttachment(ctx, reader, source, gateway, snapshot.Status.Listeners)
		switch {
		case errors.Is(err, ErrInvalidOrigin):
			if invalid == nil {
				invalid = err
			}
		case err != nil:
			return nil, err
		default:
			matches = append(matches, gatewayMatches{
				selection: GatewaySelection{
					Gateway: gateway, SectionName: listener.Name, Port: int32(listener.Port), Protocol: listener.Protocol,
				},
				intersected: intersection, listener: listener, siblings: snapshot.Spec.Listeners,
			})
		}
	}
	if len(matches) != 0 {
		return matches, nil
	}
	if invalid != nil {
		return nil, fmt.Errorf("no matching ready listener on Gateway %s: %w", key, invalid)
	}
	return nil, gatewayInvalidf("Gateway %s has no listener matching sourceRef, protocol and hostname", key)
}

func (allowed *gatewayAllowedListeners) permitsListenerSets() bool {
	return allowed != nil && allowed.Namespaces != nil &&
		allowed.Namespaces.From != "" && allowed.Namespaces.From != "None"
}

func (listener gatewayListener) validate(key client.ObjectKey) error {
	if len(validation.IsDNS1123Subdomain(listener.Name)) != 0 || !validGatewayPort(listener.Port) || listener.Protocol == "" {
		return gatewayInvalidf("Gateway %s has a listener with invalid name, port or protocol", key)
	}
	if listener.Hostname != nil && !validGatewayHostname(*listener.Hostname) {
		return gatewayInvalidf("Gateway %s listener %q has invalid hostname %q", key, listener.Name, *listener.Hostname)
	}
	return nil
}

func (listener gatewayListener) matches(exposure *cfztv1alpha1.CloudflareExposure, kind string, parent routeParent) bool {
	for _, section := range []string{exposure.Spec.SourceRef.SectionName, parent.SectionName} {
		if section != "" && listener.Name != section {
			return false
		}
	}
	if parent.Port != 0 && listener.Port != parent.Port {
		return false
	}
	switch listener.Protocol {
	case httpListener:
		return kind != TLSRouteKind && listener.TLS == nil && compatibleOriginProtocol(exposure, DefaultProtocol)
	case httpsListener:
		return kind != TLSRouteKind && listener.isTerminatingHTTPS() && compatibleOriginProtocol(exposure, httpsProtocol)
	case tlsListener:
		return kind != HTTPRouteKind && listener.TLS != nil && listener.TLS.Mode == "Passthrough" &&
			exposure.Spec.Origin.Protocol == httpsProtocol
	default:
		return false
	}
}

func (listener gatewayListener) isTerminatingHTTPS() bool {
	// HTTPS defaults to Terminate when the mode is unset.
	return listener.TLS != nil && (listener.TLS.Mode == "" || listener.TLS.Mode == "Terminate")
}

func compatibleOriginProtocol(exposure *cfztv1alpha1.CloudflareExposure, protocol string) bool {
	return exposure.Spec.Origin.RoutingMode == cfztv1alpha1.RoutingModeBackend || exposure.Spec.Origin.Protocol == protocol
}

func (listener gatewayListener) checkAttachment(
	ctx context.Context, reader client.Reader, source, gateway *unstructured.Unstructured, statuses []gatewayListenerStatus,
) error {
	description := fmt.Sprintf("Gateway %s listener %q", client.ObjectKeyFromObject(gateway), listener.Name)
	var matching *gatewayListenerStatus
	for i := range statuses {
		if statuses[i].Name == listener.Name {
			if matching != nil {
				return gatewayInvalidf("%s has duplicate status", description)
			}
			matching = &statuses[i]
		}
	}
	if matching == nil {
		return gatewayInvalidf("%s has no status", description)
	}
	if err := checkGatewayConditions(description, gateway.GetGeneration(), matching.Conditions, "Accepted", "Programmed", "ResolvedRefs"); err != nil {
		return err
	}

	kind := source.GetKind()
	if kind == GatewayKind {
		return nil
	}
	if matching.SupportedKinds != nil && !supportsRouteKind(matching.SupportedKinds, kind) {
		return gatewayInvalidf("%s does not support %s in status.supportedKinds", description, kind)
	}
	allowed, err := listener.allowsRoute(ctx, reader, kind, gateway.GetNamespace(), source.GetNamespace())
	if err != nil {
		return err
	}
	if !allowed {
		return gatewayInvalidf("%s does not allow %s in namespace %s", description, kind, source.GetNamespace())
	}
	return nil
}

func (listener gatewayListener) allowsRoute(ctx context.Context, reader client.Reader, kind, gatewayNamespace, routeNamespace string) (bool, error) {
	allowed := listener.AllowedRoutes
	if allowed == nil {
		return routeNamespace == gatewayNamespace, nil
	}
	if len(allowed.Kinds) != 0 && !supportsRouteKind(allowed.Kinds, kind) {
		return false, nil
	}
	if allowed.Namespaces == nil {
		return routeNamespace == gatewayNamespace, nil
	}
	switch allowed.Namespaces.From {
	case "", "Same":
		return routeNamespace == gatewayNamespace, nil
	case "All":
		return true, nil
	case "None":
		return false, nil
	case "Selector":
		return matchesRouteNamespace(ctx, reader, routeNamespace, allowed.Namespaces.Selector)
	default:
		return false, gatewayInvalidf("listener %q has invalid allowedRoutes.namespaces.from", listener.Name)
	}
}

func matchesRouteNamespace(ctx context.Context, reader client.Reader, name string, selector *metav1.LabelSelector) (bool, error) {
	if selector == nil {
		return false, gatewayInvalidf("listener allowedRoutes.namespaces selector is required")
	}
	match, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return false, gatewayInvalidf("invalid listener allowedRoutes namespace selector: %v", err)
	}
	var namespace corev1.Namespace
	key := client.ObjectKey{Name: name}
	if err := gatewayReadError("Namespace", key, reader.Get(ctx, key, &namespace)); err != nil {
		return false, err
	}
	if namespace.DeletionTimestamp != nil {
		return false, gatewayInvalidf("Namespace %s is being deleted", name)
	}
	return match.Matches(labels.Set(namespace.Labels)), nil
}

func supportsRouteKind(kinds []gatewayGroupKind, kind string) bool {
	return slices.ContainsFunc(kinds, func(entry gatewayGroupKind) bool {
		return valueOr(entry.Group, GatewayAPIGroup) == GatewayAPIGroup && entry.Kind == kind
	})
}

func checkGatewayConditions(description string, generation int64, conditions []gatewayCondition, required ...string) error {
	seen := make(map[string]bool, len(conditions))
	for _, condition := range conditions {
		expected := string(metav1.ConditionTrue)
		if condition.Type == "Conflicted" {
			expected = string(metav1.ConditionFalse)
		} else if !slices.Contains(required, condition.Type) {
			continue
		}
		if seen[condition.Type] {
			return gatewayInvalidf("%s has duplicate %s conditions", description, condition.Type)
		}
		seen[condition.Type] = true
		if generation <= 0 || condition.ObservedGeneration != generation || condition.Status != expected {
			return gatewayInvalidf("%s requires current %s=%s for generation %d", description, condition.Type, expected, generation)
		}
	}
	for _, condition := range required {
		if !seen[condition] {
			return gatewayInvalidf("%s is missing its %s condition", description, condition)
		}
	}
	return nil
}
