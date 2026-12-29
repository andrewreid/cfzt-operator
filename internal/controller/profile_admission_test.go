/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const testProfileCAKey = "ca.crt"

var _ = Describe("Exposure profile admission", func() {
	const (
		kind          = "CloudflareExposureProfile"
		originField   = "origin"
		tlsField      = "tls"
		timeoutsField = "timeouts"
		accessField   = "requireAccess"
		healthField   = "healthCheck"
		mustConfigure = "spec must configure origin, healthCheck, access, or requireAccess"
		originTimeout = "must be a whole number of seconds between 1 and 3600"
		bundleName    = "profile-admission-ca"
	)

	BeforeEach(func() {
		ensureNamespace(ctx, testDefaultNamespace)
	})

	It("defaults verified HTTPS, the CA key, and HTTP GET health settings", func() {
		profile := &unstructured.Unstructured{}
		profile.SetAPIVersion(testCfztAPIVersion)
		profile.SetKind(kind)
		profile.SetName("profile-admission-defaults")
		profile.Object[testKeySpec] = map[string]any{
			originField: map[string]any{tlsField: map[string]any{"caBundleRef": map[string]any{"name": bundleName}}},
			healthField: map[string]any{},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, profile)).To(Succeed()) })

		persisted := &cfztv1alpha1.CloudflareExposureProfile{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: profile.GetName()}, persisted)).To(Succeed())
		Expect(persisted.Namespace).To(BeEmpty())
		Expect(persisted.Spec.Origin.TLS.Verify).To(HaveValue(BeTrue()))
		Expect(persisted.Spec.Origin.TLS.CABundleRef).To(Equal(&cfztv1alpha1.CABundleRef{Name: bundleName, Key: testProfileCAKey}))
		Expect(persisted.Spec.HealthCheck).To(Equal(&cfztv1alpha1.ExposureProfileHealthCheck{
			HTTPGet:          cfztv1alpha1.HTTPGetHealthCheck{Path: "/", ExpectedStatusCodes: []int32{200}},
			Interval:         metav1.Duration{Duration: 15 * time.Second},
			Timeout:          metav1.Duration{Duration: 5 * time.Second},
			FailureThreshold: 3,
			SuccessThreshold: 3,
		}))
	})

	DescribeTable("rejects invalid and empty profiles",
		func(spec map[string]any, reason string) {
			profile := &unstructured.Unstructured{}
			profile.SetAPIVersion(testCfztAPIVersion)
			profile.SetKind(kind)
			profile.SetName("profile-admission-invalid")
			profile.Object[testKeySpec] = spec
			err := k8sClient.Create(ctx, profile, &client.CreateOptions{Raw: &metav1.CreateOptions{FieldValidation: metav1.FieldValidationIgnore}})
			Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
			Expect(err).To(MatchError(ContainSubstring(reason)))
		},
		Entry("empty spec", map[string]any{}, mustConfigure),
		Entry("false-only access requirement", map[string]any{accessField: false}, mustConfigure),
		Entry("pruned unsupported settings", map[string]any{"waf": true}, mustConfigure),
		Entry("empty origin", map[string]any{originField: map[string]any{}}, "origin must configure tls or timeouts"),
		Entry("empty timeouts", map[string]any{originField: map[string]any{timeoutsField: map[string]any{}}}, "timeouts must configure connect or tlsHandshake"),
		Entry("disabled TLS verification", map[string]any{originField: map[string]any{tlsField: map[string]any{"verify": false}}}, "tls.verify must be true"),
		Entry("invalid CA key", map[string]any{originField: map[string]any{tlsField: map[string]any{"caBundleRef": map[string]any{"name": bundleName, "key": "..bad"}}}}, "tls.caBundleRef.key must be a valid ConfigMap key"),
		Entry("fractional connect timeout", map[string]any{originField: map[string]any{timeoutsField: map[string]any{"connect": "1.5s"}}}, "connect "+originTimeout),
		Entry("oversized TLS handshake timeout", map[string]any{originField: map[string]any{timeoutsField: map[string]any{"tlsHandshake": "3601s"}}}, "tlsHandshake "+originTimeout),
		Entry("probe timeout exceeds interval", map[string]any{healthField: map[string]any{"timeout": "16s"}}, "timeout must not exceed interval"),
	)

	It("admits HealthAware and failover health with a mutable cluster profile reference", func() {
		exposure := validAdmissionExposure("profile-admission-reference")
		exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
			Group:           "profile-admission",
			PromotionPolicy: cfztv1alpha1.PromotionHealthAware,
			Health:          &cfztv1alpha1.FailoverHealthSpec{},
		}
		exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: "profile.first"}
		Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, exposure)).To(Succeed()) })
		Expect(exposure.Spec.HealthCheck).To(BeNil())

		exposure.Spec.ProfileRef.Name = "profile.second"
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		Expect(exposure.Spec.HealthCheck).To(BeNil())
	})

	It("rejects a namespace field on profileRef with strict validation", func() {
		const namespaceField = "namespace"
		exposure := failoverYAMLExposure("profile-admission-namespace", "profile-admission")
		ref := map[string]any{testKeyName: "profile.first", namespaceField: testDefaultNamespace}
		Expect(unstructured.SetNestedMap(exposure.Object, ref, testKeySpec, "profileRef")).To(Succeed())
		err := k8sClient.Create(ctx, exposure, client.FieldValidation(metav1.FieldValidationStrict))
		Expect(err).To(MatchError(apierrors.IsBadRequest, "unknown field"))
		Expect(err).To(MatchError(ContainSubstring("spec.profileRef.namespace")))
	})

	DescribeTable("rejects invalid profile reference names",
		func(name string) {
			exposure := validAdmissionExposure("profile-admission-invalid-reference")
			exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: name}
			err := k8sClient.Create(ctx, exposure)
			Expect(err).To(MatchError(apierrors.IsInvalid, "invalid Kubernetes resource"))
			Expect(err).To(MatchError(ContainSubstring("spec.profileRef.name")))
		},
		Entry("empty", ""),
		Entry("qualified by namespace", "other/profile"),
		Entry("invalid DNS subdomain", "-profile"),
		Entry("too long", strings.Repeat("a", 254)),
	)
})
