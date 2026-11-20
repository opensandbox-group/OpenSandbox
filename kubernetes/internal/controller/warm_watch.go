package controller

import (
	"context"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func (r *WarmMappingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1alpha1.WarmMapping{}).
		Watches(&sandboxv1alpha1.SandboxSnapshot{}, handler.EnqueueRequestsFromMapFunc(r.requestsForSnapshot)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.requestsForNode)).
		Named("warmmapping-control-plane").Complete(r)
}

func (r *WarmMappingReconciler) requestsForSnapshot(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.warmRequests(ctx, client.InNamespace(obj.GetNamespace()), func(m *sandboxv1alpha1.WarmMapping) bool {
		return m.Spec.SnapshotName == obj.GetName() || m.Status.Binding != nil && m.Status.Binding.SnapshotName == obj.GetName()
	})
}

func (r *WarmMappingReconciler) requestsForNode(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.warmRequests(ctx, nil, func(m *sandboxv1alpha1.WarmMapping) bool {
		return m.Spec.NodeName == obj.GetName() || m.Status.NodeName == obj.GetName()
	})
}

func (r *WarmMappingReconciler) warmRequests(ctx context.Context, option client.ListOption, matches func(*sandboxv1alpha1.WarmMapping) bool) []reconcile.Request {
	mappings := &sandboxv1alpha1.WarmMappingList{}
	var options []client.ListOption
	if option != nil {
		options = append(options, option)
	}
	if err := r.reader().List(ctx, mappings, options...); err != nil {
		log.FromContext(ctx).Error(err, "Unable to enqueue snapshot preparation requests")
		return nil
	}
	var requests []reconcile.Request
	for i := range mappings.Items {
		m := &mappings.Items[i]
		if matches(m) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(m)})
		}
	}
	return requests
}
