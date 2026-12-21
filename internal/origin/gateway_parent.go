package origin

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

type gatewayParentReference struct {
	Group       *string `json:"group"`
	Kind        *string `json:"kind"`
	Namespace   *string `json:"namespace"`
	Name        string  `json:"name"`
	SectionName *string `json:"sectionName"`
	Port        *int64  `json:"port"`
}

type routeParent struct {
	Key         client.ObjectKey
	Group       string
	Kind        string
	SectionName string
	Port        int64
}

type gatewayRoute struct {
	Spec struct {
		ParentRefs []gatewayParentReference `json:"parentRefs"`
		Hostnames  []string                 `json:"hostnames"`
	} `json:"spec"`
	Status struct {
		Parents []gatewayRouteParentStatus `json:"parents"`
	} `json:"status"`
}

type gatewayRouteParentStatus struct {
	ParentRef      gatewayParentReference `json:"parentRef"`
	ControllerName string                 `json:"controllerName"`
	Conditions     []gatewayCondition     `json:"conditions"`
}

func listenersForRoute(
	ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, source *unstructured.Unstructured,
) ([]gatewayMatches, error) {
	var route gatewayRoute
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(source.Object, &route); err != nil {
		return nil, gatewayInvalidf("invalid %s %s: %v", source.GetKind(), client.ObjectKeyFromObject(source), err)
	}
	for _, hostname := range route.Spec.Hostnames {
		if !validGatewayHostname(hostname) {
			return nil, gatewayInvalidf("invalid %s hostname %q", source.GetKind(), hostname)
		}
	}
	if source.GetKind() == TLSRouteKind && len(route.Spec.Hostnames) == 0 {
		return nil, gatewayInvalidf("TLSRoute requires at least one hostname")
	}

	// An absent route or listener hostname matches every hostname.
	hostnames := route.Spec.Hostnames
	if len(hostnames) == 0 {
		hostnames = []string{""}
	}
	var matches []gatewayMatches
	var invalid error
	seen := make(map[routeParent]bool, len(route.Spec.ParentRefs))
	for _, parentRef := range route.Spec.ParentRefs {
		parent, err := parentRef.resolve(source.GetNamespace())
		if err != nil {
			return nil, err
		}
		if parent.Group != GatewayAPIGroup || parent.Kind != GatewayKind {
			continue
		}
		if seen[parent] {
			return nil, gatewayInvalidf("duplicate Gateway parentRef for %s", parent.Key)
		}
		seen[parent] = true
		if section := exposure.Spec.SourceRef.SectionName; section != "" && parent.SectionName != "" && section != parent.SectionName {
			continue
		}
		parentMatches, err := listenersForParent(ctx, reader, exposure, source, &route, parent, hostnames)
		switch {
		case errors.Is(err, ErrInvalidOrigin):
			if invalid == nil {
				invalid = err
			}
		case err != nil:
			return nil, err
		default:
			matches = append(matches, parentMatches...)
		}
	}
	if len(matches) != 0 {
		return matches, nil
	}
	if invalid != nil {
		return nil, fmt.Errorf("no matching Gateway attachment: %w", invalid)
	}
	return nil, gatewayInvalidf("%s %s has no matching Gateway parentRef", source.GetKind(), client.ObjectKeyFromObject(source))
}

func (ref gatewayParentReference) resolve(namespace string) (routeParent, error) {
	parent := routeParent{
		Key:   client.ObjectKey{Namespace: valueOr(ref.Namespace, namespace), Name: ref.Name},
		Group: valueOr(ref.Group, GatewayAPIGroup),
		Kind:  valueOr(ref.Kind, GatewayKind),
	}
	if ref.Name == "" || parent.Kind == "" || len(validation.IsDNS1123Label(parent.Key.Namespace)) != 0 {
		return routeParent{}, gatewayInvalidf("invalid route parentRef name, kind or namespace")
	}
	if parent.Kind == GatewayKind && parent.Group == GatewayAPIGroup && len(validation.IsDNS1123Subdomain(ref.Name)) != 0 {
		return routeParent{}, gatewayInvalidf("invalid route parentRef Gateway name %q", ref.Name)
	}
	if ref.SectionName != nil {
		parent.SectionName = *ref.SectionName
		if len(validation.IsDNS1123Subdomain(parent.SectionName)) != 0 {
			return routeParent{}, gatewayInvalidf("invalid route parentRef sectionName")
		}
	}
	if ref.Port != nil {
		parent.Port = *ref.Port
		if !validGatewayPort(parent.Port) {
			return routeParent{}, gatewayInvalidf("invalid route parentRef port %d", parent.Port)
		}
	}
	return parent, nil
}

func listenersForParent(
	ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure,
	source *unstructured.Unstructured, route *gatewayRoute, parent routeParent, hostnames []string,
) ([]gatewayMatches, error) {
	gateway := newGatewayObject(GatewayKind)
	if err := gatewayReadError(GatewayKind, parent.Key, reader.Get(ctx, parent.Key, gateway)); err != nil {
		return nil, err
	}
	matches, err := listenersForGateway(ctx, reader, exposure, source, gateway, parent, hostnames)
	if err != nil {
		return nil, err
	}
	controllerName, err := gatewayControllerName(ctx, reader, gateway)
	if err != nil {
		return nil, err
	}
	if err := route.checkParent(source, parent, controllerName); err != nil {
		return nil, err
	}
	return matches, nil
}

func gatewayControllerName(ctx context.Context, reader client.Reader, gateway *unstructured.Unstructured) (string, error) {
	className, _, err := unstructured.NestedString(gateway.Object, "spec", "gatewayClassName")
	if err != nil || len(validation.IsDNS1123Subdomain(className)) != 0 {
		return "", gatewayInvalidf("Gateway %s has no valid gatewayClassName", client.ObjectKeyFromObject(gateway))
	}
	key := client.ObjectKey{Name: className}
	class := newGatewayObject(GatewayClassKind)
	if err := gatewayReadError(GatewayClassKind, key, reader.Get(ctx, key, class)); err != nil {
		return "", err
	}
	name, _, err := unstructured.NestedString(class.Object, "spec", "controllerName")
	if err != nil || class.GetDeletionTimestamp() != nil || len(name) > 253 ||
		len(validation.IsDomainPrefixedPath(field.NewPath("spec", "controllerName"), name)) != 0 {
		return "", gatewayInvalidf("GatewayClass %s is deleting or has no valid controllerName", className)
	}
	return name, nil
}

func (route *gatewayRoute) checkParent(source *unstructured.Unstructured, parent routeParent, controllerName string) error {
	var matching *gatewayRouteParentStatus
	for i := range route.Status.Parents {
		status := &route.Status.Parents[i]
		if status.ControllerName != controllerName {
			continue
		}
		ref, err := status.ParentRef.resolve(source.GetNamespace())
		if err != nil {
			return err
		}
		if ref != parent {
			continue
		}
		if matching != nil {
			return gatewayInvalidf("%s %s has duplicate status for parentRef %s", source.GetKind(), client.ObjectKeyFromObject(source), parent.Key)
		}
		matching = status
	}
	description := fmt.Sprintf("%s %s parentRef %s", source.GetKind(), client.ObjectKeyFromObject(source), parent.Key)
	if matching == nil {
		return gatewayInvalidf("%s has no status from GatewayClass controller %q", description, controllerName)
	}
	return checkGatewayConditions(description, source.GetGeneration(), matching.Conditions, "Accepted", "ResolvedRefs")
}
