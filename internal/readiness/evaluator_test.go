package readiness

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

var (
	testGVK = schema.GroupVersionKind{Group: "replication.example.org", Version: "v1", Kind: "ReplicationStatus"}
	testGVR = testGVK.GroupVersion().WithResource("replicationstatuses")
	testNow = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
)

const (
	testNamespace  = "applications"
	testName       = "database"
	readyCondition = "ReplicationReady"
)

type testReader struct {
	client.Reader
	get func(context.Context, client.ObjectKey, client.Object) error
}

func (r testReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	return r.get(ctx, key, obj)
}

func testResource() AllowedResource {
	return AllowedResource{APIVersion: testGVK.GroupVersion().String(), Kind: testGVK.Kind, Resource: testGVR.Resource, Namespaces: []string{testNamespace}}
}

func testGate() cfztv1alpha1.ReadinessGate {
	return cfztv1alpha1.ReadinessGate{APIVersion: testGVK.GroupVersion().String(), Kind: testGVK.Kind, Name: testName, Condition: readyCondition}
}

func gateObject() (*unstructured.Unstructured, map[string]any, map[string]any) {
	condition := map[string]any{
		"type":               readyCondition,
		"status":             "True",
		"observedGeneration": int64(3),
		"lastProbeTime":      testNow.Add(-time.Minute).Format(time.RFC3339),
	}
	status := map[string]any{"conditions": []any{condition}}
	obj := &unstructured.Unstructured{Object: map[string]any{"status": status}}
	obj.SetGroupVersionKind(testGVK)
	obj.SetNamespace(testNamespace)
	obj.SetName(testName)
	obj.SetGeneration(3)
	return obj, status, condition
}

func newTestEvaluator(t *testing.T, reader client.Reader, gvr schema.GroupVersionResource, scope meta.RESTScope) *Evaluator {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{testGVK.GroupVersion()})
	mapper.AddSpecific(testGVK, gvr, gvr.GroupVersion().WithResource("replicationstatus"), scope)
	ev, err := NewEvaluator(reader, mapper, []AllowedResource{testResource()})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestEvaluateReadinessGateEvidence(t *testing.T) {
	tests := []struct {
		name       string
		change     func(*cfztv1alpha1.ReadinessGate, *unstructured.Unstructured, map[string]any, map[string]any)
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{name: "defaults", wantStatus: metav1.ConditionTrue, wantReason: gateSatisfiedReason},
		{
			name: "heartbeat and status observed generation",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, status, condition map[string]any) {
				condition["lastHeartbeatTime"] = condition["lastProbeTime"]
				delete(condition, "lastProbeTime")
				status["observedGeneration"] = condition["observedGeneration"]
				delete(condition, "observedGeneration")
			},
			wantStatus: metav1.ConditionTrue, wantReason: gateSatisfiedReason,
		},
		{
			name: "fresh False required",
			change: func(gate *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				gate.Status = string(metav1.ConditionFalse)
				condition["status"] = string(metav1.ConditionFalse)
			},
			wantStatus: metav1.ConditionTrue, wantReason: gateSatisfiedReason,
		},
		{
			name: "fresh opposite status",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				condition["status"] = string(metav1.ConditionFalse)
			},
			wantStatus: metav1.ConditionFalse, wantReason: "UnexpectedStatus",
		},
		{
			name: "unknown status",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				condition["status"] = "Unknown"
			},
			wantReason: "ConditionUnknown",
		},
		{
			name: "malformed status",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				condition["status"] = true
			},
			wantReason: "ConditionMalformed",
		},
		{
			name: "transition time cannot establish freshness",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				condition["lastTransitionTime"] = condition["lastProbeTime"]
				delete(condition, "lastProbeTime")
			},
			wantReason: "AssessmentTimeMissing",
		},
		{
			name: "conflicting assessment times",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				condition["lastHeartbeatTime"] = testNow.Format(time.RFC3339)
			},
			wantReason: "AssessmentTimeAmbiguous",
		},
		{
			name: "identical assessment times",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				condition["lastHeartbeatTime"] = testNow.Add(-time.Minute).In(time.FixedZone("one hour east", 3600)).Format(time.RFC3339)
			},
			wantStatus: metav1.ConditionTrue, wantReason: gateSatisfiedReason,
		},
		{
			name: "future assessment",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				condition["lastProbeTime"] = testNow.Add(time.Second).Format(time.RFC3339)
			},
			wantReason: "AssessmentTimeFuture",
		},
		{
			name: "stale assessment",
			change: func(gate *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, _ map[string]any) {
				gate.MaxAge.Duration = 59 * time.Second
			},
			wantReason: "AssessmentTimeStale",
		},
		{
			name: "missing observed generation",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				delete(condition, "observedGeneration")
			},
			wantReason: "GenerationMissing",
		},
		{
			name: "generation unsupported",
			change: func(_ *cfztv1alpha1.ReadinessGate, obj *unstructured.Unstructured, _, condition map[string]any) {
				unstructured.RemoveNestedField(obj.Object, "metadata", "generation")
				delete(condition, "observedGeneration")
			},
			wantStatus: metav1.ConditionTrue, wantReason: gateSatisfiedReason,
		},
		{
			name: "fresh status generation cannot hide stale condition generation",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, status, condition map[string]any) {
				status["observedGeneration"] = condition["observedGeneration"]
				condition["observedGeneration"] = int64(2)
			},
			wantReason: "GenerationStale",
		},
		{
			name: "malformed observed generation",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, _, condition map[string]any) {
				condition["observedGeneration"] = "3"
			},
			wantReason: "GenerationMalformed",
		},
		{
			name: "malformed condition array",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, status, condition map[string]any) {
				status["conditions"] = condition
			},
			wantReason: "ConditionMalformed",
		},
		{
			name: "duplicate condition type",
			change: func(_ *cfztv1alpha1.ReadinessGate, _ *unstructured.Unstructured, status, condition map[string]any) {
				status["conditions"] = []any{condition, condition}
			},
			wantReason: "ConditionAmbiguous",
		},
		{
			name: "deleting gate object",
			change: func(_ *cfztv1alpha1.ReadinessGate, obj *unstructured.Unstructured, _, _ map[string]any) {
				stamp := metav1.NewTime(testNow)
				obj.SetDeletionTimestamp(&stamp)
			},
			wantReason: "ResourceDeleting",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gate := testGate()
			obj, status, condition := gateObject()
			if tc.change != nil {
				tc.change(&gate, obj, status, condition)
			}
			reader := testReader{get: func(_ context.Context, key client.ObjectKey, out client.Object) error {
				if key != (client.ObjectKey{Namespace: testNamespace, Name: testName}) || out.GetObjectKind().GroupVersionKind() != testGVK {
					t.Fatalf("unexpected GET of %v %v", key, out.GetObjectKind().GroupVersionKind())
				}
				out.(*unstructured.Unstructured).Object = obj.Object
				return nil
			}}
			result := newTestEvaluator(t, reader, testGVR, meta.RESTScopeNamespace).
				Evaluate(t.Context(), testNamespace, []cfztv1alpha1.ReadinessGate{gate}, testNow)[0]
			wantStatus := tc.wantStatus
			if wantStatus == "" {
				wantStatus = metav1.ConditionUnknown
			}
			if result.Status != wantStatus || result.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want %s/%s", result.Status, result.Reason, wantStatus, tc.wantReason)
			}
		})
	}
}

func TestEvaluateReadinessGateVerificationTime(t *testing.T) {
	for _, tc := range []struct {
		name          string
		verified      any
		reason        string
		wantTimestamp bool
	}{
		{name: "recent sync before peer loss", verified: testNow.Add(-time.Hour).Format(time.RFC3339), reason: gateSatisfiedReason, wantTimestamp: true},
		{name: "at loss window boundary", verified: testNow.Add(-2 * time.Hour).Format(time.RFC3339), reason: gateSatisfiedReason, wantTimestamp: true},
		{name: "stale sync with fresh local assessment", verified: testNow.Add(-3 * time.Hour).Format(time.RFC3339), reason: "VerificationTimeStale", wantTimestamp: true},
		{name: "future sync", verified: testNow.Add(time.Second).Format(time.RFC3339), reason: "VerificationTimeFuture"},
		{name: "unparseable sync", verified: true, reason: "VerificationTimeMalformed"},
		{name: "malformed zone offset", verified: "2026-11-01T12:00:00+24:00", reason: "VerificationTimeMalformed"},
		{name: "missing sync", reason: "VerificationTimeMissing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj, _, condition := gateObject()
			if tc.verified != nil {
				condition["lastVerifiedTime"] = tc.verified
			}
			gate := testGate()
			gate.Status = "True"
			gate.MaxAge.Duration = 5 * time.Minute
			gate.MaxDataAge = &metav1.Duration{Duration: 2 * time.Hour}
			st := cfztv1alpha1.ReadinessGateStatus{Status: metav1.ConditionUnknown}
			evaluateCondition(obj, gate, testNow, &st)
			wantStatus := metav1.ConditionUnknown
			if tc.reason == gateSatisfiedReason {
				wantStatus = metav1.ConditionTrue
			}
			if st.Status != wantStatus || st.Reason != tc.reason || st.ObservedAt == nil || (st.LastVerifiedTime != nil) != tc.wantTimestamp {
				t.Fatalf("unexpected result: %+v", st)
			}
			if st.LastVerifiedTime != nil && !st.LastVerifiedTime.Before(st.ObservedAt) {
				t.Fatalf("got verification time %v, should precede observation %v", st.LastVerifiedTime, st.ObservedAt)
			}
		})
	}
}

func TestEvaluateReadinessGateScope(t *testing.T) {
	reader := testReader{get: func(context.Context, client.ObjectKey, client.Object) error {
		t.Error("unsafe reference should be rejected before reading")
		return nil
	}}
	for _, tc := range []struct {
		name, namespace string
		gvr             schema.GroupVersionResource
		scope           meta.RESTScope
		change          func(*cfztv1alpha1.ReadinessGate)
		reason          string
	}{
		{name: "unlisted namespace", namespace: "another", gvr: testGVR, scope: meta.RESTScopeNamespace, reason: resourceNotAllowedReason},
		{name: "empty namespace", gvr: testGVR, scope: meta.RESTScopeNamespace, reason: resourceNotAllowedReason},
		{name: "wrong discovered resource", namespace: testNamespace, gvr: testGVR.GroupVersion().WithResource("other"), scope: meta.RESTScopeNamespace, reason: "ResourceMappingMismatch"},
		{name: "cluster scope", namespace: testNamespace, gvr: testGVR, scope: meta.RESTScopeRoot, reason: "ResourceNotNamespaced"},
		{name: "unlisted version", namespace: testNamespace, gvr: testGVR, scope: meta.RESTScopeNamespace, reason: resourceNotAllowedReason, change: func(gate *cfztv1alpha1.ReadinessGate) {
			gate.APIVersion = testGVK.Group + "/v2"
		}},
		{name: "unlisted kind", namespace: testNamespace, gvr: testGVR, scope: meta.RESTScopeNamespace, reason: resourceNotAllowedReason, change: func(gate *cfztv1alpha1.ReadinessGate) {
			gate.Kind = "AnotherKind"
		}},
		{name: "unsafe resource name", namespace: testNamespace, gvr: testGVR, scope: meta.RESTScopeNamespace, reason: "InvalidGate", change: func(gate *cfztv1alpha1.ReadinessGate) {
			gate.Name = "../other"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := newTestEvaluator(t, reader, tc.gvr, tc.scope)
			gate := testGate()
			if tc.change != nil {
				tc.change(&gate)
			}
			st := ev.Evaluate(t.Context(), tc.namespace, []cfztv1alpha1.ReadinessGate{gate}, testNow)[0]
			if st.Status != metav1.ConditionUnknown || st.Reason != tc.reason {
				t.Fatalf("unexpected result: %+v", st)
			}
		})
	}
}

func TestEvaluateReadinessGateReadErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{apierrors.NewNotFound(testGVR.GroupResource(), testName), "ResourceNotFound"},
		{apierrors.NewForbidden(testGVR.GroupResource(), testName, errors.New("private server detail")), "ReadForbidden"},
		{apierrors.NewTimeoutError("private server detail", 0), "ReadTimeout"},
		{errors.New("private server detail"), "ReadFailed"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			reader := testReader{get: func(context.Context, client.ObjectKey, client.Object) error { return tc.err }}
			ev := newTestEvaluator(t, reader, testGVR, meta.RESTScopeNamespace)
			st := ev.Evaluate(t.Context(), testNamespace, []cfztv1alpha1.ReadinessGate{testGate()}, testNow)[0]
			if st.Status != metav1.ConditionUnknown || st.Reason != tc.reason {
				t.Fatalf("unexpected result: %+v", st)
			}
		})
	}
}

type blockingMapper struct {
	meta.RESTMapper
	started, release chan struct{}
}

func (m blockingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	close(m.started)
	<-m.release
	return nil, errors.New("no mapping")
}

func TestEvaluateReadinessGateCancellationDuringDiscovery(t *testing.T) {
	mapper := blockingMapper{started: make(chan struct{}), release: make(chan struct{})}
	defer close(mapper.release)
	ev, err := NewEvaluator(testReader{}, mapper, []AllowedResource{testResource()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-mapper.started
		cancel()
	}()
	gates := []cfztv1alpha1.ReadinessGate{testGate(), testGate()}
	want := []cfztv1alpha1.ReadinessGateStatus{
		{Index: 0, Status: metav1.ConditionUnknown, Reason: readTimeoutReason},
		{Index: 1, Status: metav1.ConditionUnknown, Reason: readTimeoutReason},
	}
	if got := ev.Evaluate(ctx, testNamespace, gates, testNow); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestEvaluateReadinessGateNilEvaluator(t *testing.T) {
	var ev *Evaluator
	gates := []cfztv1alpha1.ReadinessGate{testGate(), testGate()}
	for i, result := range ev.Evaluate(t.Context(), testNamespace, gates, testNow) {
		if result.Index != int32(i) || result.Status != metav1.ConditionUnknown || result.Reason != "EvaluatorUnavailable" {
			t.Fatalf("unexpected result: %+v", result)
		}
	}
}
