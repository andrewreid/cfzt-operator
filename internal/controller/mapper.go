package controller

import (
	"context"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Tunnel and policy dependencies change with the Exposure spec and lifecycle.
// Exposure status updates, including failover lease renewals, do not affect them.
var exposureDependencyChanges = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		old, current := e.ObjectOld, e.ObjectNew
		return old.GetGeneration() != current.GetGeneration() ||
			old.GetUID() != current.GetUID() ||
			!old.GetDeletionTimestamp().Equal(current.GetDeletionTimestamp()) ||
			!slices.Equal(old.GetFinalizers(), current.GetFinalizers()) ||
			!equality.Semantic.DeepEqual(old.GetOwnerReferences(), current.GetOwnerReferences())
	},
}

func enqueueNamed[T client.Object](extract func(T) []types.NamespacedName) handler.MapFunc {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		typed, ok := obj.(T)
		if !ok {
			return nil
		}
		names := extract(typed)
		if len(names) == 0 {
			return nil
		}
		requests := make([]reconcile.Request, 0, len(names))
		for _, name := range names {
			requests = append(requests, reconcile.Request{NamespacedName: name})
		}
		return requests
	}
}
