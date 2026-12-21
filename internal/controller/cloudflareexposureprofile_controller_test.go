package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

var _ = Describe("Exposure profile reconciliation", func() {
	It("retries transient CA reads and reports Ready after reading a valid CA", func() {
		const namespace = "profile-read"
		const caName = "origin-roots"
		ensureNamespace(ctx, namespace)
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: "verified", Namespace: namespace,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{Origin: &cfztv1alpha1.ExposureProfileOrigin{
				TLS: &cfztv1alpha1.ExposureProfileTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: caName}},
			}},
		}
		_, pem := testTunnelCABundle()
		ca := &corev1.ConfigMap{Name: caName, Namespace: namespace, Data: map[string]string{testProfileCAKey: string(pem)}}
		Expect(k8sClient.Create(ctx, ca)).To(Succeed())
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		kube, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		r := &CloudflareExposureProfileReconciler{
			Client: kube,
			APIReader: interceptor.NewClient(kube, interceptor.Funcs{
				Get: func(ctx context.Context, kube client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isCA := obj.(*corev1.ConfigMap); isCA {
						return apierrors.NewServiceUnavailable("CA read unavailable")
					}
					return kube.Get(ctx, key, obj, opts...)
				},
			}),
		}
		key := client.ObjectKeyFromObject(profile)
		req := ctrl.Request{NamespacedName: key}
		_, err = r.Reconcile(ctx, req)
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())
		var current cfztv1alpha1.CloudflareExposureProfile
		Expect(kube.Get(ctx, key, &current)).To(Succeed())
		ready := meta.FindStatusCondition(current.Status.Conditions, ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(reasonProfileValidationPending))
		Expect(ready.ObservedGeneration).To(Equal(profile.Generation))
		r.APIReader = kube
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(kube.Get(ctx, key, &current)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(current.Status.Conditions, ConditionReady)).To(BeTrue())
		Expect(meta.IsStatusConditionFalse(current.Status.Conditions, ConditionProgressing)).To(BeTrue())
		Expect(current.Finalizers).To(BeEmpty())
		Expect(current.OwnerReferences).To(BeEmpty())
	})
})
