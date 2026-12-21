// Package readiness reads namespaced promotion evidence from trusted Kubernetes resources.
package readiness

import (
	"context"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	readTimeout              = 2 * time.Second
	readTimeoutReason        = "ReadTimeout"
	resourceNotAllowedReason = "ResourceNotAllowed"
)

// Evaluator uses an uncached reader and never lists or watches gate objects.
type Evaluator struct {
	reader    client.Reader
	mapper    meta.RESTMapper
	allowed   map[gateTarget]string
	discovery chan struct{}
}

// NewEvaluator configures the exact kinds, resources and namespaces trusted to
// supply readiness evidence. The reader must be uncached and use the same mapper.
func NewEvaluator(reader client.Reader, mapper meta.RESTMapper, resources []AllowedResource) (*Evaluator, error) {
	allowed, err := compileAllowlist(resources)
	if err != nil {
		return nil, err
	}
	if len(allowed) > 0 && (reader == nil || mapper == nil) {
		return nil, errors.New("readiness gates require an API reader and REST mapper")
	}
	return &Evaluator{reader: reader, mapper: mapper, allowed: allowed, discovery: make(chan struct{}, 1)}, nil
}

// NewEvaluatorForConfig constructs a dedicated uncached API reader. The
// discovery transport also has a timeout because RESTMapper has no context API.
func NewEvaluatorForConfig(config *rest.Config, resources []AllowedResource) (*Evaluator, error) {
	if len(resources) == 0 {
		return NewEvaluator(nil, nil, resources)
	}
	if config == nil {
		return nil, errors.New("readiness gates require Kubernetes REST configuration")
	}
	cfg := rest.CopyConfig(config)
	cfg.Timeout = readTimeout
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, err
	}
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
	if err != nil {
		return nil, err
	}
	reader, err := client.New(cfg, client.Options{HTTPClient: httpClient, Mapper: mapper})
	if err != nil {
		return nil, err
	}
	return NewEvaluator(reader, mapper, resources)
}

// Evaluate reports one result per gate using a shared deadline for discovery
// and API reads. A nil evaluator always returns Unknown for configured gates.
func (ev *Evaluator) Evaluate(ctx context.Context, namespace string, gates []cfztv1alpha1.ReadinessGate, now time.Time) []cfztv1alpha1.ReadinessGateStatus {
	if len(gates) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	results := make([]cfztv1alpha1.ReadinessGateStatus, len(gates))
	for i, gate := range gates {
		result := cfztv1alpha1.ReadinessGateStatus{
			Index:  int32(i),
			Status: metav1.ConditionUnknown,
			Reason: "EvaluatorUnavailable",
		}
		if ev != nil {
			ev.evaluateGate(ctx, namespace, gate, now, &result)
		}
		results[i] = result
	}
	return results
}

func (ev *Evaluator) evaluateGate(ctx context.Context, namespace string, gate cfztv1alpha1.ReadinessGate, now time.Time, result *cfztv1alpha1.ReadinessGateStatus) {
	if gate.Status == "" {
		gate.Status = string(metav1.ConditionTrue)
	}
	if gate.MaxAge.Duration == 0 {
		gate.MaxAge.Duration = 5 * time.Minute
	}
	if !validGate(gate) {
		result.Reason = "InvalidGate"
		return
	}
	target := gateTarget{gvk: schema.FromAPIVersionAndKind(gate.APIVersion, gate.Kind), namespace: namespace}
	resource, allowed := ev.allowed[target]
	if !allowed {
		result.Reason = resourceNotAllowedReason
		return
	}
	obj, reason := ev.read(ctx, target, resource, gate.Name)
	if reason != "" {
		result.Reason = reason
		return
	}
	evaluateCondition(obj, gate, now, result)
}

func validGate(gate cfztv1alpha1.ReadinessGate) bool {
	return len(gate.Name) <= 253 && objectNamePattern.MatchString(gate.Name) &&
		len(content.IsLabelKey(gate.Condition)) == 0 &&
		(gate.Status == string(metav1.ConditionTrue) || gate.Status == string(metav1.ConditionFalse)) &&
		gate.MaxAge.Duration >= time.Second && gate.MaxAge.Duration <= 24*time.Hour &&
		(gate.MaxDataAge == nil || (gate.MaxDataAge.Duration >= time.Second && gate.MaxDataAge.Duration <= 30*24*time.Hour))
}

func (ev *Evaluator) read(ctx context.Context, target gateTarget, resource, name string) (*unstructured.Unstructured, string) {
	mapping, reason := ev.resolve(ctx, target)
	if reason != "" {
		return nil, reason
	}
	if mapping.Scope == nil || mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		return nil, "ResourceNotNamespaced"
	}
	if mapping.GroupVersionKind != target.gvk || mapping.Resource != target.gvk.GroupVersion().WithResource(resource) {
		return nil, "ResourceMappingMismatch"
	}
	if ctx.Err() != nil {
		return nil, readTimeoutReason
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(target.gvk)
	key := client.ObjectKey{Namespace: target.namespace, Name: name}
	if err := ev.reader.Get(ctx, key, obj); err != nil {
		return nil, readFailureReason(ctx, err)
	}
	if ctx.Err() != nil {
		return nil, readTimeoutReason
	}
	if client.ObjectKeyFromObject(obj) != key || obj.GroupVersionKind() != target.gvk {
		return nil, "ResourceIdentityMismatch"
	}
	if obj.GetDeletionTimestamp() != nil {
		return nil, "ResourceDeleting"
	}
	return obj, ""
}

func (ev *Evaluator) resolve(ctx context.Context, target gateTarget) (*meta.RESTMapping, string) {
	if ctx.Err() != nil {
		return nil, readTimeoutReason
	}
	// At most one discovery call may outlive its evaluation deadline.
	select {
	case ev.discovery <- struct{}{}:
	case <-ctx.Done():
		return nil, readTimeoutReason
	}
	resolved := make(chan *meta.RESTMapping, 1)
	go func() {
		defer func() { <-ev.discovery }()
		mapping, err := ev.mapper.RESTMapping(target.gvk.GroupKind(), target.gvk.Version)
		if err != nil {
			mapping = nil
		}
		resolved <- mapping
	}()
	select {
	case mapping := <-resolved:
		if mapping == nil {
			return nil, "ResourceDiscoveryFailed"
		}
		return mapping, ""
	case <-ctx.Done():
		return nil, readTimeoutReason
	}
}

func readFailureReason(ctx context.Context, err error) string {
	switch {
	case ctx.Err() != nil, apierrors.IsTimeout(err), apierrors.IsServerTimeout(err):
		return readTimeoutReason
	case apierrors.IsNotFound(err):
		return "ResourceNotFound"
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return "ReadForbidden"
	default:
		return "ReadFailed"
	}
}
