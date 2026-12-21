package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const httpRouteCRDName = "httproutes.gateway.networking.k8s.io"

// GatewayAPIAvailability records the Gateway API resources that serve v1 at startup.
type GatewayAPIAvailability struct {
	Gateway      bool
	GatewayClass bool
	HTTPRoute    bool
	TLSRoute     bool
}

// SupportsKind reports whether the named Gateway API kind serves v1.
func (a GatewayAPIAvailability) SupportsKind(kind string) bool {
	switch kind {
	case origin.GatewayKind:
		return a.Gateway
	case origin.GatewayClassKind:
		return a.GatewayClass
	case origin.HTTPRouteKind:
		return a.HTTPRoute
	case origin.TLSRouteKind:
		return a.TLSRoute
	default:
		return false
	}
}

func (a GatewayAPIAvailability) routeKinds() []string {
	var kinds []string
	if a.HTTPRoute {
		kinds = append(kinds, origin.HTTPRouteKind)
	}
	if a.TLSRoute {
		kinds = append(kinds, origin.TLSRouteKind)
	}
	return kinds
}

// DiscoverGatewayAPI uses unstructured CRD reads to keep Gateway API optional.
func DiscoverGatewayAPI(ctx context.Context, reader client.Reader) (GatewayAPIAvailability, error) {
	var available GatewayAPIAvailability
	for _, resource := range []struct {
		name    string
		present *bool
	}{
		{"gateways.gateway.networking.k8s.io", &available.Gateway},
		{"gatewayclasses.gateway.networking.k8s.io", &available.GatewayClass},
		{httpRouteCRDName, &available.HTTPRoute},
		{"tlsroutes.gateway.networking.k8s.io", &available.TLSRoute},
	} {
		present, err := gatewayCRDServesV1(ctx, reader, resource.name)
		if err != nil {
			return GatewayAPIAvailability{}, err
		}
		*resource.present = present
	}
	return available, nil
}

// HTTPRouteCRDPresent checks whether the optional HTTPRoute API serves v1.
func HTTPRouteCRDPresent(ctx context.Context, reader client.Reader) (bool, error) {
	return gatewayCRDServesV1(ctx, reader, httpRouteCRDName)
}

func gatewayCRDServesV1(ctx context.Context, reader client.Reader, name string) (bool, error) {
	crd := &unstructured.Unstructured{}
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	if err := reader.Get(ctx, types.NamespacedName{Name: name}, crd); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("read Gateway API CRD %q: %w", name, err)
	}
	if !crd.GetDeletionTimestamp().IsZero() {
		return false, nil
	}
	versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil {
		return false, fmt.Errorf("read CRD %q versions: %w", name, err)
	}
	for _, value := range versions {
		version, ok := value.(map[string]any)
		if ok && version["name"] == "v1" && version["served"] == true {
			return true, nil
		}
	}
	return false, nil
}
