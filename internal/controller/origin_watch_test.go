package controller

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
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

	It("fans profile events out across namespaces and limits CA events to the ConfigMap namespace", func() {
		ctx := context.Background()
		const namespace = "profile-watch-home"
		const otherNamespace = "profile-watch-other"
		const caName = "shared-ca"
		const profileName = "shared-profile"
		const tunnelName = "profile-watch-tunnel"
		const inheritedName = "profile-watch-inherited"
		const duplicateName = "profile-watch-duplicate"
		const otherTunnelName = "other-profile-tunnel"
		for _, ns := range []string{namespace, otherNamespace} {
			ensureNamespace(ctx, ns)
		}
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: profileName,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{Origin: &cfztv1alpha1.ExposureProfileOrigin{
				TLS: &cfztv1alpha1.ExposureProfileTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: caName}},
			}},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		for _, item := range []struct {
			name, namespace, profile, tunnel string
			inlineCA                         bool
		}{
			{inheritedName, namespace, profileName, tunnelName, false},
			{duplicateName, namespace, profileName, tunnelName, true},
			{inheritedName, otherNamespace, profileName, otherTunnelName, false},
			{"profile-watch-unrelated", namespace, "unrelated", "unrelated-profile-tunnel", false},
		} {
			exposure := &cfztv1alpha1.CloudflareExposure{
				Name: item.name, Namespace: item.namespace,
				Spec: cfztv1alpha1.CloudflareExposureSpec{
					Hostname:   item.name + "." + item.namespace + ".example.com",
					TunnelRef:  cfztv1alpha1.TunnelRef{Name: item.tunnel},
					ProfileRef: &cfztv1alpha1.ExposureProfileRef{Name: item.profile},
					Origin:     &cfztv1alpha1.OriginSpec{Protocol: testHTTPSProtocol, Host: "profile-origin.example.com", Port: 443},
				},
			}
			if item.inlineCA {
				exposure.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: caName}}
			}
			Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
		}

		exposures := &CloudflareExposureReconciler{Client: indexedClient}
		tunnels := &CloudflareTunnelReconciler{Client: indexedClient}
		health := &HealthReconciler{Client: indexedClient}
		cm := &corev1.ConfigMap{Name: caName, Namespace: namespace}
		otherCM := &corev1.ConfigMap{Name: caName, Namespace: otherNamespace}
		inherited := reconcile.Request{Namespace: namespace, Name: inheritedName}
		duplicate := reconcile.Request{Namespace: namespace, Name: duplicateName}
		other := reconcile.Request{Namespace: otherNamespace, Name: inheritedName}
		tunnel := reconcile.Request{Name: tunnelName}
		otherTunnel := reconcile.Request{Name: otherTunnelName}
		Eventually(func() []reconcile.Request {
			return exposures.requestsForProfile(ctx, profile)
		}).Should(ConsistOf(inherited, duplicate, other))
		Expect(tunnels.requestsForProfile(ctx, profile)).To(ConsistOf(tunnel, otherTunnel))
		Expect(health.requestsForHealthProfile(ctx, profile)).To(ConsistOf(inherited, duplicate, other))
		Eventually(func() []reconcile.Request {
			return exposures.requestsForCAConfigMap(ctx, otherCM)
		}).Should(ConsistOf(other))
		Expect(exposures.requestsForCAConfigMap(ctx, cm)).To(ConsistOf(inherited, duplicate))
		Expect(tunnels.requestsForCAConfigMap(ctx, cm)).To(ConsistOf(tunnel))
		Expect(tunnels.requestsForCAConfigMap(ctx, otherCM)).To(ConsistOf(otherTunnel))
		Expect(health.requestsForHealthCA(ctx, cm)).To(ConsistOf(inherited, duplicate))
		Expect(health.requestsForHealthCA(ctx, otherCM)).To(ConsistOf(other))
	})
})

func TestProfileDependencyChanges(t *testing.T) {
	before := &cfztv1alpha1.CloudflareExposureProfile{UID: "profile-1", Generation: 1}
	after := before.DeepCopy()
	setReadinessConditions(&after.Status.Conditions, after.Generation, true, ReasonReconciled, "profile is valid")
	if profileDependencyChanges.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Fatal("profile status update enqueued its consumers")
	}
	after.Generation++
	if !profileDependencyChanges.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Fatal("profile spec update did not enqueue its consumers")
	}
	after = before.DeepCopy()
	after.DeletionTimestamp = new(metav1.Now())
	if !profileDependencyChanges.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Fatal("profile deletion did not enqueue its consumers")
	}
}

func TestProfilePolicyTunnelMapper(t *testing.T) {
	const policyName = "profile-policy"
	const sharedTunnel = "profile-policy-tunnel"
	newExposure := func(name, namespace, tunnel, policy string, profiled bool) *cfztv1alpha1.CloudflareExposure {
		exposure := &cfztv1alpha1.CloudflareExposure{
			Name: name, Namespace: namespace,
			Spec: cfztv1alpha1.CloudflareExposureSpec{
				TunnelRef: cfztv1alpha1.TunnelRef{Name: tunnel},
				Access: cfztv1alpha1.AccessSpec{Enabled: true, Applications: []cfztv1alpha1.AccessApplicationTarget{{
					Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: policy}}},
				}}},
			},
		}
		if profiled {
			exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: "strict"}
		}
		return exposure
	}
	scheme := runtime.NewScheme()
	if err := cfztv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&cfztv1alpha1.CloudflareExposure{}, exposureIndexPolicyRefName, func(obj client.Object) []string {
			return exposurePolicyRefNames(obj.(*cfztv1alpha1.CloudflareExposure))
		}).
		WithObjects(
			newExposure("primary", "team-one", sharedTunnel, policyName, true),
			newExposure("secondary", "team-two", sharedTunnel, policyName, true),
			newExposure("legacy", "team-one", "legacy-tunnel", policyName, false),
			newExposure("policy-watch-unrelated", "team-two", "unrelated-tunnel", "unrelated-policy", true),
		).Build()
	r := &CloudflareTunnelReconciler{Client: kube}
	got := r.requestsForProfilePolicy(t.Context(), &cfztv1alpha1.CloudflareAccessPolicy{Name: policyName})
	if len(got) != 1 || got[0] != (reconcile.Request{Name: sharedTunnel}) {
		t.Fatalf("expected one request for tunnel %q, got %v", sharedTunnel, got)
	}
}
