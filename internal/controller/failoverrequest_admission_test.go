package controller

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

var _ = Describe("CloudflareFailoverRequest admission", func() {
	const (
		exposureField  = "exposureRef"
		operationField = "operation"
		targetField    = "targetSite"
		timeoutField   = "timeout"
		namespaceField = "namespace"
		targetPath     = testKeySpec + "." + targetField
		timeoutPath    = testKeySpec + "." + timeoutField
		nameRequired   = "exposureRef.name is required"
		verified       = "DestinationVerified"
		namePrefix     = "admission-switchover-"
	)

	BeforeEach(func() {
		ensureNamespace(ctx, testDefaultNamespace)
	})

	newRequest := func() *cfztv1alpha1.CloudflareFailoverRequest {
		return &cfztv1alpha1.CloudflareFailoverRequest{
			GenerateName: namePrefix,
			Namespace:    testDefaultNamespace,
			Spec: cfztv1alpha1.CloudflareFailoverRequestSpec{
				ExposureRef: corev1.LocalObjectReference{Name: "source"},
				Operation:   cfztv1alpha1.FailoverOperationSwitchover,
				TargetSite:  "site.B_2-west",
			},
		}
	}

	newUnstructuredRequest := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			testKeyAPIVersion: cfztv1alpha1.GroupVersion.String(),
			testKeyKind:       "CloudflareFailoverRequest",
			testKeyMetadata: map[string]any{
				"generateName": namePrefix,
				namespaceField: testDefaultNamespace,
			},
			testKeySpec: map[string]any{
				exposureField:  map[string]any{testKeyName: "source"},
				operationField: cfztv1alpha1.FailoverOperationSwitchover,
				targetField:    "site.B_2-west",
			},
		}}
	}

	It("defaults timeout and accepts metadata and status updates", func() {
		request := newRequest()
		Expect(k8sClient.Create(ctx, request)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, request)).To(Succeed()) })
		Expect(request.Spec.Timeout.Duration).To(Equal(5 * time.Minute))

		request.Labels = map[string]string{"test": "metadata-edit"}
		Expect(k8sClient.Update(ctx, request)).To(Succeed())

		deadline := metav1.NewTime(time.Unix(1_800_000_300, 0))
		completed := metav1.NewTime(time.Unix(1_800_000_060, 0))
		status := cfztv1alpha1.CloudflareFailoverRequestStatus{
			ObservedGeneration:       request.Generation,
			Phase:                    cfztv1alpha1.FailoverRequestSucceeded,
			Reason:                   verified,
			SourceSite:               "source-site",
			ExposureUID:              "source-uid",
			Group:                    "switch-group",
			Hostname:                 testZoneName,
			SourceTunnelName:         "source-tunnel",
			SourceTunnelID:           "source-id",
			SourceGeneration:         7,
			ConfigurationFingerprint: "fingerprint",
			TargetTunnelID:           "target-id",
			TargetGeneration:         8,
			Deadline:                 &deadline,
			CompletedAt:              &completed,
			Conditions: []metav1.Condition{{
				Type: "Ready", Status: metav1.ConditionTrue, Reason: verified,
				ObservedGeneration: request.Generation, LastTransitionTime: completed,
			}},
		}
		request.Status = status
		Expect(k8sClient.Status().Update(ctx, request)).To(Succeed())
		persisted := &cfztv1alpha1.CloudflareFailoverRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(request), persisted)).To(Succeed())
		Expect(persisted.Status).To(Equal(status))
	})

	DescribeTable("accepts timeout boundaries and coordinator identifiers",
		func(timeout time.Duration, site string) {
			request := newRequest()
			request.Spec.Timeout.Duration = timeout
			request.Spec.TargetSite = site
			Expect(k8sClient.Create(ctx, request)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, request)).To(Succeed()) })
			Expect(request.Spec.Timeout.Duration).To(Equal(timeout))
		},
		Entry("minimum timeout and shortest site ID", 30*time.Second, "A"),
		Entry("maximum timeout and longest site ID", time.Hour, strings.Repeat("z", 128)),
	)

	DescribeTable("rejects an invalid request specification",
		func(field string, value any, message string) {
			request := newUnstructuredRequest()
			if value == nil {
				unstructured.RemoveNestedField(request.Object, testKeySpec, field)
			} else {
				Expect(unstructured.SetNestedField(request.Object, value, testKeySpec, field)).To(Succeed())
			}
			err := k8sClient.Create(ctx, request)
			Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
			Expect(err).To(MatchError(ContainSubstring(message)))
		},
		Entry("no reference", exposureField, nil, "spec.exposureRef"),
		Entry("empty reference name", exposureField, map[string]any{testKeyName: ""}, nameRequired),
		Entry("omitted reference name", exposureField, map[string]any{}, nameRequired),
		Entry("no operation", operationField, nil, "spec.operation"),
		Entry("unknown operation", operationField, "Failback", "spec.operation"),
		Entry("no target site", targetField, nil, targetPath),
		Entry("empty target site", targetField, "", targetPath),
		Entry("target site starts with punctuation", targetField, "-standby", targetPath),
		Entry("target site contains whitespace", targetField, "site B", targetPath),
		Entry("target site is too long", targetField, strings.Repeat("z", 129), targetPath),
		Entry("timeout is too short", timeoutField, "29s", timeoutPath),
		Entry("timeout is too long", timeoutField, "1h1s", timeoutPath),
		Entry("timeout is a fractional second", timeoutField, "30.000000001s", timeoutPath),
		Entry("timeout is malformed", timeoutField, "soon", timeoutPath),
	)

	It("rejects a cross-namespace reference with strict field validation", func() {
		request := newUnstructuredRequest()
		Expect(unstructured.SetNestedField(request.Object, "other", testKeySpec, exposureField, namespaceField)).To(Succeed())
		err := k8sClient.Create(ctx, request, client.FieldValidation(metav1.FieldValidationStrict))
		Expect(err).To(MatchError(apierrors.IsBadRequest, "unrecognized Kubernetes field"))
		Expect(err).To(MatchError(ContainSubstring("spec.exposureRef.namespace")))
	})

	DescribeTable("keeps request inputs immutable",
		func(change func(*cfztv1alpha1.CloudflareFailoverRequestSpec)) {
			request := newRequest()
			Expect(k8sClient.Create(ctx, request)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, request)).To(Succeed()) })
			change(&request.Spec)
			err := k8sClient.Update(ctx, request)
			Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
			Expect(err).To(MatchError(ContainSubstring("spec is immutable")))
		},
		Entry("exposure", func(spec *cfztv1alpha1.CloudflareFailoverRequestSpec) { spec.ExposureRef.Name = "another-exposure" }),
		Entry("target site", func(spec *cfztv1alpha1.CloudflareFailoverRequestSpec) { spec.TargetSite = "another-site" }),
		Entry("timeout", func(spec *cfztv1alpha1.CloudflareFailoverRequestSpec) { spec.Timeout.Duration = time.Minute }),
	)
})
