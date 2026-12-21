package controller

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

func TestExposureDependencyChanges(t *testing.T) {
	before := &cfztv1alpha1.CloudflareExposure{UID: "exposure-1", Generation: 1}
	after := before.DeepCopy()
	after.Status.Failover.LeaseRenewedAt = new(metav1.Now())
	after.Status.Failover.LeaseExpiresAt = new(metav1.Now())
	if exposureDependencyChanges.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Fatal("lease renewal triggered a tunnel or policy reconcile")
	}
	for _, tc := range []struct {
		name   string
		change func(*cfztv1alpha1.CloudflareExposure)
	}{
		{name: "spec", change: func(e *cfztv1alpha1.CloudflareExposure) { e.Generation++ }},
		{name: "replacement", change: func(e *cfztv1alpha1.CloudflareExposure) { e.UID = "exposure-2" }},
		{name: "deletion", change: func(e *cfztv1alpha1.CloudflareExposure) { e.DeletionTimestamp = new(metav1.Now()) }},
		{name: "finalizer", change: func(e *cfztv1alpha1.CloudflareExposure) { e.Finalizers = []string{"cfzt.reid.ee/finalizer"} }},
		{name: "source owner", change: func(e *cfztv1alpha1.CloudflareExposure) {
			e.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: "web", UID: "source-1"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after := before.DeepCopy()
			tc.change(after)
			if !exposureDependencyChanges.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
				t.Fatal("expected update to trigger a tunnel or policy reconcile")
			}
		})
	}
	if !exposureDependencyChanges.Create(event.CreateEvent{Object: before}) || !exposureDependencyChanges.Delete(event.DeleteEvent{Object: before}) {
		t.Fatal("expected Exposure creation and deletion to trigger a tunnel or policy reconcile")
	}
}

var _ = Describe("Mapper helper", func() {
	It("TestEnqueueNamedExtracts", func() {
		mapFunc := enqueueNamed(func(tunnel *cfztv1alpha1.CloudflareTunnel) []types.NamespacedName {
			return []types.NamespacedName{
				{Name: tunnel.Name},
				{Namespace: "shadow", Name: tunnel.Name + "-shadow"},
			}
		})

		requests := mapFunc(context.Background(), &cfztv1alpha1.CloudflareTunnel{
			Name: testMappedTunnelName,
		})

		Expect(requests).To(ConsistOf(
			reconcile.Request{Name: testMappedTunnelName},
			reconcile.Request{Namespace: "shadow", Name: "mapped-tunnel-shadow"},
		))
	})
})
