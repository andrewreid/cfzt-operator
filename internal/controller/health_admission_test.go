package controller

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

var _ = Describe("Health check admission", func() {
	const (
		httpGetField     = "httpGet"
		pathField        = "path"
		statusCodesField = "expectedStatusCodes"
		intervalField    = "interval"
		timeoutField     = "timeout"
		pathError        = "httpGet.path"
		intervalError    = "interval must be a whole number"
		timeoutError     = "timeout must be a whole number"
	)

	BeforeEach(func() {
		ensureNamespace(ctx, testDefaultNamespace)
	})

	It("leaves monitoring disabled until an HTTP GET check is configured", func() {
		exposure := validAdmissionExposure("health-check-opt-in")
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })
		Expect(exposure.Spec.HealthCheck).To(BeNil())

		exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		Expect(exposure.Spec.HealthCheck).To(Equal(&cfztv1alpha1.HealthCheckSpec{
			HTTPGet:          cfztv1alpha1.HTTPGetHealthCheck{Path: "/", ExpectedStatusCodes: []int32{200}},
			Interval:         metav1.Duration{Duration: 15 * time.Second},
			Timeout:          metav1.Duration{Duration: 5 * time.Second},
			FailureThreshold: 3,
			SuccessThreshold: 3,
		}))

		exposure.Spec.HealthCheck = nil
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		Expect(exposure.Spec.HealthCheck).To(BeNil())
	})

	It("persists custom settings and health status through the API", func() {
		exposure := validAdmissionExposure("health-check-status")
		settings := cfztv1alpha1.HealthCheckSpec{
			HTTPGet:          cfztv1alpha1.HTTPGetHealthCheck{Path: "/health/ready%2Ev1", ExpectedStatusCodes: []int32{200, 204}},
			Interval:         metav1.Duration{Duration: time.Hour},
			Timeout:          metav1.Duration{Duration: 30 * time.Second},
			FailureThreshold: 20,
			SuccessThreshold: 1,
		}
		exposure.Spec.HealthCheck = settings.DeepCopy()
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })

		probeTime := metav1.NewTime(time.Unix(1_800_000_000, 0))
		tlsExpiry := metav1.NewTime(probeTime.Add(24 * time.Hour))
		status := cfztv1alpha1.HealthCheckStatus{
			ObservedGeneration:   exposure.Generation,
			RouteHash:            "accepted-route-hash",
			LastProbeTime:        &probeTime,
			ConsecutiveSuccesses: 2,
			ReadyConnectors:      3,
			RespondingConnectors: 3,
			HealthyConnectors:    3,
			TLSExpiryTime:        &tlsExpiry,
			DurationMillis:       50,
		}
		exposure.Status.HealthCheck = status.DeepCopy()
		Expect(k8sClient.Status().Update(ctx, exposure)).To(Succeed())

		persisted := &cfztv1alpha1.CloudflareExposure{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(exposure), persisted)).To(Succeed())
		Expect(persisted.Spec.HealthCheck).To(Equal(&settings))
		Expect(persisted.Status.HealthCheck).To(Equal(&status))
	})

	for _, tc := range []struct {
		name    string
		field   string
		value   any
		wantErr string
	}{
		{"no-method", "", nil, httpGetField},
		{"relative-path", pathField, "health", pathError},
		{"authority-path", pathField, "//backend.invalid/health", pathError},
		{"full-url", pathField, "https://backend.invalid/health", pathError},
		{"query-path", pathField, "/health?debug", pathError},
		{"fragment-path", pathField, "/health#check", pathError},
		{"backslash-path", pathField, `/\health`, pathError},
		{"space-path", pathField, "/health check", pathError},
		{"control-path", pathField, "/health\x00check", pathError},
		{"bad-escape-path", pathField, "/health%zz", pathError},
		{"empty-codes", statusCodesField, []any{}, statusCodesField},
		{"duplicate-codes", statusCodesField, []any{int64(200), int64(200)}, statusCodesField},
		{"low-code", statusCodesField, []any{int64(99)}, statusCodesField},
		{"high-code", statusCodesField, []any{int64(600)}, statusCodesField},
		{"too-many-codes", statusCodesField, healthAdmissionStatusCodes(), statusCodesField},
		{"interval-too-short", intervalField, "4s", intervalError},
		{"interval-too-long", intervalField, "3601s", intervalError},
		{"interval-fractional", intervalField, "5.5s", intervalError},
		{"timeout-fractional", timeoutField, "1.5s", timeoutError},
		{"timeout-too-short", timeoutField, "0s", timeoutError},
		{"timeout-too-long", timeoutField, "31s", timeoutError},
		{"timeout-exceeds-interval", timeoutField, "16s", "timeout must not exceed interval"},
		{"failure-threshold-too-low", "failureThreshold", int64(0), "failureThreshold"},
		{"success-threshold-too-high", "successThreshold", int64(21), "successThreshold"},
	} {
		It("rejects "+tc.name, func() {
			exposure := validAdmissionExposure("health-" + tc.name)
			object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(exposure)
			Expect(err).NotTo(HaveOccurred())
			resource := &unstructured.Unstructured{Object: object}
			resource.SetAPIVersion(testCfztAPIVersion)
			resource.SetKind("CloudflareExposure")

			httpGet := map[string]any{}
			healthCheck := map[string]any{httpGetField: httpGet}
			switch tc.field {
			case "":
				delete(healthCheck, httpGetField)
			case pathField, statusCodesField:
				httpGet[tc.field] = tc.value
			default:
				healthCheck[tc.field] = tc.value
			}
			Expect(unstructured.SetNestedMap(resource.Object, healthCheck, testKeySpec, "healthCheck")).To(Succeed())
			err = k8sClient.Create(ctx, resource)
			Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
			Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
		})
	}
})

func healthAdmissionStatusCodes() []any {
	codes := make([]any, 33)
	for i := range codes {
		codes[i] = int64(200 + i)
	}
	return codes
}
