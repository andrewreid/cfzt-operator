package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/origin"
)

const boundSourceRefreshInterval = time.Minute

func refreshBoundSource(result ctrl.Result) ctrl.Result {
	if result.RequeueAfter == 0 || result.RequeueAfter > boundSourceRefreshInterval {
		result.RequeueAfter = boundSourceRefreshInterval
	}
	return result
}

func nativeGatewaySource(exposure *cfztv1alpha1.CloudflareExposure) bool {
	if exposure.Spec.Origin != nil && exposure.Spec.Origin.RoutingMode != "" {
		return true
	}
	ref := exposure.Spec.SourceRef
	return ref != nil && (ref.SectionName != "" || ref.Kind == origin.GatewayKind || ref.Kind == origin.TLSRouteKind)
}

func (r *CloudflareExposureReconciler) defaultFromSourceRef(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (*cfztv1alpha1.OriginSpec, string, bool, error) {
	reader := client.Reader(r.Client)
	if ref := exposure.Spec.SourceRef; ref != nil && ref.Kind == origin.HTTPRouteKind && !r.HTTPRouteSourceEnabled && !nativeGatewaySource(exposure) {
		return nil, "", false, fmt.Errorf("%w: HTTPRoute CRD not found, controller disabled", origin.ErrInvalidOrigin)
	}
	if boundExposureSource(exposure) {
		reader = r.exposureReader()
	}
	before := exposure.DeepCopy()
	resolved, sourceHash, err := resolveExposureSource(ctx, reader, r.GatewayAPI, exposure)
	if err != nil {
		return nil, "", false, err
	}
	if equality.Semantic.DeepEqual(before.Spec, exposure.Spec) && equality.Semantic.DeepEqual(before.OwnerReferences, exposure.OwnerReferences) {
		return resolved, sourceHash, false, nil
	}
	return resolved, sourceHash, true, r.Update(ctx, exposure)
}

var errExposureSourceDefaultsPending = errors.New("waiting for exposure source defaults")

// currentExposureOrigin returns the effective routing settings once the
// Exposure reconciler has persisted defaults. Native destinations and profile
// settings are applied only to this in-memory copy.
func currentExposureOrigin(ctx context.Context, reader client.Reader, available GatewayAPIAvailability, exposure *cfztv1alpha1.CloudflareExposure) (*cfztv1alpha1.CloudflareExposure, string, error) {
	resolved := exposure.DeepCopy()
	effective, sourceHash, err := resolveExposureSource(ctx, reader, available, resolved)
	if err != nil {
		return nil, "", err
	}
	if !equality.Semantic.DeepEqual(exposure.Spec, resolved.Spec) ||
		(nativeGatewaySource(exposure) && !equality.Semantic.DeepEqual(exposure.OwnerReferences, resolved.OwnerReferences)) {
		return nil, "", errExposureSourceDefaultsPending
	}
	resolved.Spec.Origin = effective
	sourceHash, err = applyExposureProfile(ctx, reader, resolved, sourceHash)
	if err != nil {
		return nil, "", err
	}
	return resolved, sourceHash, nil
}

// resolveExposureSource fills only persistable defaults and returns the
// effective origin separately.
func resolveExposureSource(ctx context.Context, reader client.Reader, available GatewayAPIAvailability, exposure *cfztv1alpha1.CloudflareExposure) (*cfztv1alpha1.OriginSpec, string, error) {
	ref := exposure.Spec.SourceRef
	if nativeGatewaySource(exposure) {
		return resolveGatewayExposureSource(ctx, reader, available, exposure)
	}
	if ref == nil {
		return exposure.Spec.Origin, "", nil
	}
	key := types.NamespacedName{Namespace: exposure.Namespace, Name: ref.Name}
	switch ref.Kind {
	case origin.ServiceKind:
		if ref.ApiVersion != "v1" {
			return nil, "", fmt.Errorf("%w: sourceRef.apiVersion must be v1 for Service", origin.ErrInvalidOrigin)
		}
		svc := &corev1.Service{}
		if err := readExposureSource(ctx, reader, key, ref.Kind, svc); err != nil {
			return nil, "", err
		}
		resolved, err := origin.FromService(exposure, svc)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %w", origin.ErrInvalidOrigin, err)
		}
		exposure.Spec.Origin = resolved
		ensureOwnerReference(exposure, "v1", origin.ServiceKind, svc.Name, svc.UID)
	case origin.HTTPRouteKind:
		if ref.ApiVersion != origin.HTTPRouteAPIVersion {
			return nil, "", fmt.Errorf("%w: sourceRef.apiVersion must be %s for HTTPRoute", origin.ErrInvalidOrigin, origin.HTTPRouteAPIVersion)
		}
		route := gatewayAPIObject(origin.HTTPRouteKind)
		if err := readExposureSource(ctx, reader, key, ref.Kind, route); err != nil {
			return nil, "", err
		}
		if exposure.Spec.Hostname == "" {
			hostname, err := origin.HostnameFromHTTPRoute(route)
			if err != nil {
				return nil, "", fmt.Errorf("%w: %w", origin.ErrInvalidOrigin, err)
			}
			exposure.Spec.Hostname = hostname
		}
		ensureOwnerReference(exposure, origin.HTTPRouteAPIVersion, origin.HTTPRouteKind, route.GetName(), route.GetUID())
	default:
		return nil, "", fmt.Errorf("%w: unsupported sourceRef kind %q", origin.ErrInvalidOrigin, ref.Kind)
	}
	return exposure.Spec.Origin, "", nil
}

func resolveGatewayExposureSource(ctx context.Context, reader client.Reader, available GatewayAPIAvailability, exposure *cfztv1alpha1.CloudflareExposure) (*cfztv1alpha1.OriginSpec, string, error) {
	ref := exposure.Spec.SourceRef
	if ref == nil || ref.ApiVersion != origin.HTTPRouteAPIVersion || (ref.Kind != origin.GatewayKind && ref.Kind != origin.HTTPRouteKind && ref.Kind != origin.TLSRouteKind) {
		return nil, "", fmt.Errorf("%w: routing mode requires a v1 Gateway, HTTPRoute, or TLSRoute sourceRef", origin.ErrInvalidOrigin)
	}
	if exposure.Spec.Origin == nil || exposure.Spec.Origin.RoutingMode == "" {
		return nil, "", fmt.Errorf("%w: sourceRef requires origin.routingMode", origin.ErrInvalidOrigin)
	}
	if exposure.Spec.Access.Enabled && exposure.Spec.Hostname == "" {
		return nil, "", fmt.Errorf("%w: Access requires an explicit hostname", origin.ErrInvalidOrigin)
	}
	if !available.SupportsKind(ref.Kind) {
		return nil, "", fmt.Errorf("%w: Gateway API %s v1 is unavailable", origin.ErrInvalidOrigin, ref.Kind)
	}
	if !available.Gateway || (ref.Kind != origin.GatewayKind && !available.GatewayClass) {
		return nil, "", fmt.Errorf("%w: Gateway API requires served v1 Gateway and, for routes, GatewayClass resources", origin.ErrInvalidOrigin)
	}

	source := gatewayAPIObject(ref.Kind)
	key := types.NamespacedName{Namespace: exposure.Namespace, Name: ref.Name}
	if err := readExposureSource(ctx, reader, key, ref.Kind, source); err != nil {
		if apierrors.IsForbidden(err) {
			return nil, "", fmt.Errorf("%w: %w", origin.ErrInvalidOrigin, err)
		}
		return nil, "", err
	}
	for _, owner := range exposure.OwnerReferences {
		if owner.APIVersion == ref.ApiVersion && owner.Kind == ref.Kind && owner.Name == ref.Name && owner.UID != source.GetUID() {
			return nil, "", fmt.Errorf("%w: sourceRef %s %s has been replaced", origin.ErrInvalidOrigin, ref.Kind, key)
		}
	}
	hostname, resolved, sourceHash, err := origin.ResolveGateway(ctx, reader, exposure, source)
	if err != nil {
		return nil, "", err
	}
	exposure.Spec.Hostname = hostname
	ensureOwnerReference(exposure, ref.ApiVersion, ref.Kind, source.GetName(), source.GetUID())
	return resolved, sourceHash, nil
}

func gatewayAPIObject(kind string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(schema.FromAPIVersionAndKind(origin.HTTPRouteAPIVersion, kind))
	return object
}

func readExposureSource(ctx context.Context, reader client.Reader, key types.NamespacedName, kind string, source client.Object) error {
	if err := reader.Get(ctx, key, source); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return fmt.Errorf("%w: sourceRef %s %s not readable: %w", origin.ErrInvalidOrigin, kind, key, err)
		}
		return fmt.Errorf("sourceRef %s %s not readable: %w", kind, key, err)
	}
	if !source.GetDeletionTimestamp().IsZero() {
		return fmt.Errorf("%w: sourceRef %s %s is being deleted", origin.ErrInvalidOrigin, kind, key)
	}
	return nil
}

func ensureOwnerReference(exposure *cfztv1alpha1.CloudflareExposure, apiVersion, kind, name string, uid types.UID) {
	blockOwnerDeletion := false
	ref := metav1.OwnerReference{
		APIVersion:         apiVersion,
		Kind:               kind,
		Name:               name,
		UID:                uid,
		BlockOwnerDeletion: &blockOwnerDeletion,
	}
	refs := exposure.OwnerReferences
	for i := range refs {
		if refs[i].UID == uid {
			refs[i] = ref
			exposure.OwnerReferences = refs
			return
		}
	}
	exposure.OwnerReferences = append(refs, ref)
}
