package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

var _ = Describe("Origin CA ConfigMap mapping", func() {
	It("enqueues referencing exposures and unique tunnels in the ConfigMap namespace", func() {
		ctx := context.Background()
		const secondNamespace = "ca-watch-secondary"
		const caName = "ca-watch-root"
		const sharedTunnel = "ca-watch-tunnel-a"
		ensureNamespace(ctx, exposureTestNamespace)
		ensureNamespace(ctx, secondNamespace)
		for _, entry := range []struct {
			name, namespace, tunnel string
		}{
			{"ca-watch-a", exposureTestNamespace, sharedTunnel},
			{"ca-watch-b", exposureTestNamespace, sharedTunnel},
			{"ca-watch-c", exposureTestNamespace, "ca-watch-tunnel-b"},
			{"ca-watch-d", secondNamespace, "ca-watch-tunnel-c"},
		} {
			exposure := &cfztv1alpha1.CloudflareExposure{
				Name: entry.name, Namespace: entry.namespace,
				Spec: cfztv1alpha1.CloudflareExposureSpec{
					Hostname:  entry.name + ".example.com",
					TunnelRef: cfztv1alpha1.TunnelRef{Name: entry.tunnel},
					Origin: &cfztv1alpha1.OriginSpec{
						Protocol: testHTTPSProtocol, Host: "origin.example.com", Port: 443,
						TLS: &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: caName}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		}
		createExposure(ctx, "ca-watch-unrelated", "ca-watch-tunnel-d", "ca-watch-unrelated.example.com", false)

		cm := &corev1.ConfigMap{Name: caName, Namespace: exposureTestNamespace}
		otherCM := &corev1.ConfigMap{Name: caName, Namespace: secondNamespace}
		exposureReconciler := &CloudflareExposureReconciler{Client: indexedClient}
		tunnelReconciler := &CloudflareTunnelReconciler{Client: indexedClient}
		Eventually(func() []reconcile.Request {
			return exposureReconciler.requestsForCAConfigMap(ctx, otherCM)
		}).Should(ConsistOf(reconcile.Request{Namespace: secondNamespace, Name: "ca-watch-d"}))
		Eventually(func() []reconcile.Request {
			return exposureReconciler.requestsForCAConfigMap(ctx, cm)
		}).Should(ConsistOf(
			reconcile.Request{Namespace: exposureTestNamespace, Name: "ca-watch-a"},
			reconcile.Request{Namespace: exposureTestNamespace, Name: "ca-watch-b"},
			reconcile.Request{Namespace: exposureTestNamespace, Name: "ca-watch-c"},
		))
		Expect(tunnelReconciler.requestsForCAConfigMap(ctx, cm)).To(ConsistOf(
			reconcile.Request{Name: sharedTunnel},
			reconcile.Request{Name: "ca-watch-tunnel-b"},
		))
	})
})
