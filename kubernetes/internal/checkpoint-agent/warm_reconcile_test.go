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
	"testing"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/stretchr/testify/require"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Failure to run the executor, periodically revalidate Ready, or reconcile
// deletion leaves observable runtime assets or stale Ready behind.
func TestWarmAgentReconcileRunsReadyRevalidationAndOwnedDeletion(t *testing.T) {
	w, m, store := warmExecutorFixture(t)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}
	result, err := w.Reconcile(context.Background(), request)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	ready := executorMapping(t, w, request.NamespacedName)
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
	delete(store.images, ready.Status.ImageRef)
	_, err = w.Reconcile(context.Background(), request)
	require.Error(t, err)
	failed := executorMapping(t, w, request.NamespacedName)
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, failed.Status.Phase)
	require.True(t, failed.Status.CleanupPending)
	require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), failed))
	_, err = w.Reconcile(context.Background(), request)
	require.NoError(t, err)
	require.Empty(t, store.images)
	require.NotContains(t, store.leases, ready.Status.LeaseID)
	require.Contains(t, store.leases, "source-retention", "warm deletion must preserve independent source retention")
	_, err = w.Reconcile(context.Background(), request)
	require.NoError(t, err, "removed mapping must not be retried as an error")
}

func TestWarmAgentSourceWatchIncludesOldBindingOnItsOwnerNode(t *testing.T) {
	w, m, _ := warmExecutorFixture(t)
	m.Spec.SnapshotName = "new-source"
	m.Spec.NodeName = "other-node"
	require.NoError(t, w.Checkpoint.Client.Update(context.Background(), m))
	m.Status.NodeName = w.Checkpoint.NodeName
	m.Status.Binding = &sandboxv1alpha1.WarmSnapshotBinding{SnapshotName: "old-source"}
	require.NoError(t, w.Checkpoint.Client.Status().Update(context.Background(), m))
	source := &sandboxv1alpha1.SandboxSnapshot{}
	source.Namespace, source.Name = m.Namespace, "old-source"
	require.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(m)}}, w.requestsForSnapshot(context.Background(), source))
	source.Name = "new-source"
	require.Len(t, w.requestsForSnapshot(context.Background(), source), 1)
	source.Name = "unrelated"
	require.Empty(t, w.requestsForSnapshot(context.Background(), source))
}

func TestWarmAgentSettledFailureDoesNotEmitStatusUpdateLoop(t *testing.T) {
	w, m, store := warmExecutorFixture(t)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}
	_, err := w.Reconcile(context.Background(), request)
	require.NoError(t, err)
	ready := executorMapping(t, w, request.NamespacedName)
	delete(store.images, ready.Status.ImageRef)
	_, err = w.Reconcile(context.Background(), request)
	require.Error(t, err)
	_, err = w.Reconcile(context.Background(), request)
	require.NoError(t, err)
	settled := executorMapping(t, w, request.NamespacedName)
	require.False(t, settled.Status.CleanupPending)
	_, err = w.Reconcile(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, settled.ResourceVersion, executorMapping(t, w, request.NamespacedName).ResourceVersion,
		"settled cleanup emits another status event on every reconciliation")
}
