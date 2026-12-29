// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package checkpointagent

import (
	"context"
	"errors"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func (w *WarmAgent) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1alpha1.WarmMapping{}).
		Watches(&sandboxv1alpha1.SandboxSnapshot{}, handler.EnqueueRequestsFromMapFunc(w.requestsForSnapshot)).
		WithEventFilter(w.foregroundEvents()).
		Named("warmmapping-agent").Complete(w)
}

func (w *WarmAgent) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if w == nil || w.Checkpoint == nil || w.Checkpoint.APIReader == nil {
		return ctrl.Result{}, errors.New("warm reconciler requires an authoritative node agent")
	}
	m := &sandboxv1alpha1.WarmMapping{}
	if err := w.Checkpoint.APIReader.Get(ctx, req.NamespacedName, m); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !w.ownsMapping(m) {
		return ctrl.Result{}, nil
	}
	// The control plane settles never-claimed failures/deletions without
	// fabricating node receipts. Existing operations still run owned cleanup.
	if m.Status.OperationID == "" && m.Status.Phase == sandboxv1alpha1.WarmMappingPhaseFailed {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	if err := w.ProcessMapping(ctx, m); err != nil {
		if errors.Is(err, errWarmRetainedYield) {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

func (w *WarmAgent) ownsMapping(m *sandboxv1alpha1.WarmMapping) bool {
	node := m.Status.NodeName
	if node == "" {
		node = m.Spec.NodeName
	}
	return node == w.Checkpoint.NodeName && (w.Checkpoint.Namespace == "" || w.Checkpoint.Namespace == m.Namespace)
}

func (w *WarmAgent) requestsForSnapshot(ctx context.Context, obj client.Object) []reconcile.Request {
	mappings := &sandboxv1alpha1.WarmMappingList{}
	if err := w.Checkpoint.APIReader.List(ctx, mappings, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "Unable to enqueue snapshot preparation consumers")
		return nil
	}
	var requests []reconcile.Request
	for i := range mappings.Items {
		m := &mappings.Items[i]
		if w.ownsMapping(m) && (m.Spec.SnapshotName == obj.GetName() || m.Status.Binding != nil && m.Status.Binding.SnapshotName == obj.GetName()) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(m)})
		}
	}
	return requests
}
