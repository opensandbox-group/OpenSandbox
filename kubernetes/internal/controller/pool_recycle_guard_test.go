// Copyright 2025 The OpenSandbox Authors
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

package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

func TestPoolRecycleGuardDefersRestartUntilTaskCleanup(t *testing.T) {
	const restartRecord = "sandbox.opensandbox.io/restart-record"
	for _, tc := range []struct {
		name             string
		missingFinalizer bool
		missingSandbox   bool
		explicitHandoff  bool
	}{
		{name: "cache missing finalizer", missingFinalizer: true},
		{name: "cache missing sandbox", missingSandbox: true},
		{name: "explicit alloc-release", explicitHandoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
			pod := recycleGuardTestPod(t, pool, "task-pod")
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:        "task-executor",
				ContainerID: "containerd://before",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}
			now := metav1.Now()
			sandbox := terminatingPoolSandbox("task-sandbox", pool.Name, &now)
			sandbox.Finalizers = append(sandbox.Finalizers, finalizerTaskCleanup)
			sandbox.Spec.TaskTemplate = &sandboxv1alpha1.TaskTemplateSpec{}
			setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{pod.Name}})
			if tc.explicitHandoff {
				sandbox.Annotations[annoAllocReleaseKey] = `{"pods":["task-pod"]}`
			}
			var cachedSandboxes []*sandboxv1alpha1.BatchSandbox
			if !tc.missingSandbox {
				cached := sandbox.DeepCopy()
				if tc.missingFinalizer {
					controllerutil.RemoveFinalizer(cached, finalizerTaskCleanup)
				}
				cachedSandboxes = append(cachedSandboxes, cached)
			}

			r := newRecycleGuardTestReconciler(pool, sandbox, pod)
			var execCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodPost && req.URL.Path == "/api/v1/namespaces/default/pods/task-pod/exec" {
					execCalls.Add(1)
				}
				http.Error(w, "exec stub", http.StatusNotImplemented)
			}))
			t.Cleanup(server.Close)
			r.RestConfig = &rest.Config{Host: server.URL}
			podKey, sandboxKey := client.ObjectKeyFromObject(pod), client.ObjectKeyFromObject(sandbox)
			reconcile := func() ctrl.Result {
				t.Helper()
				require.NoError(t, r.Get(ctx, podKey, pod))
				result, err := r.reconcilePool(ctx, pool, cachedSandboxes, []*corev1.Pod{pod}, 1)
				require.NoError(t, err)
				return result
			}

			result := reconcile()
			assert.Equal(t, defaultRetryTime, result.RequeueAfter)
			assert.Zero(t, execCalls.Load(), "task cleanup still needs the executor")
			require.NoError(t, r.Get(ctx, podKey, pod))
			assert.NotContains(t, pod.Annotations, restartRecord)
			assert.True(t, pod.DeletionTimestamp.IsZero())
			require.NoError(t, r.Get(ctx, sandboxKey, sandbox))
			assert.NotContains(t, sandbox.Annotations, annoAllocReleasedKey)
			allocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{pod.Name: sandbox.Name}, allocation)
			if t.Failed() {
				return
			}

			controllerutil.RemoveFinalizer(sandbox, finalizerTaskCleanup)
			require.NoError(t, r.Update(ctx, sandbox))
			reconcile()
			require.EqualValues(t, 1, execCalls.Load())
			require.NoError(t, r.Get(ctx, podKey, pod))
			require.Contains(t, pod.Annotations, restartRecord)

			pod.Status.ContainerStatuses[0].ContainerID = "containerd://after"
			require.NoError(t, r.Status().Update(ctx, pod))
			reconcile()
			allocation, err = r.Allocator.GetPoolAllocation(ctx, pool)
			require.NoError(t, err)
			require.Empty(t, allocation, "recycling completes after observing the restarted container")
			require.True(t, apierrors.IsNotFound(r.Get(ctx, sandboxKey, sandbox)))
		})
	}
}

func TestPoolRecycleGuardFailsClosedOnSandboxReadError(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeNoop)
	blockedPod := recycleGuardTestPod(t, pool, "blocked-pod")
	orphanPod := recycleGuardTestPod(t, pool, "orphan-pod")
	sandbox := terminatingPoolSandbox("sandbox", pool.Name, nil)
	setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{blockedPod.Name}})
	orphan := terminatingPoolSandbox("gone", pool.Name, nil)
	setSandboxAllocation(orphan, sandboxAllocation{Pods: []string{orphanPod.Name}})
	r := newRecycleGuardTestReconciler(pool, sandbox, orphan, blockedPod, orphanPod)
	allocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
	require.NoError(t, err)
	require.Len(t, allocation, 2)
	orphan.Finalizers = nil
	require.NoError(t, r.Update(ctx, orphan))
	require.NoError(t, r.Delete(ctx, orphan))

	readErr := apierrors.NewServiceUnavailable("sandbox lookup unavailable")
	r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok && key == client.ObjectKeyFromObject(sandbox) {
				return readErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	_, err = r.reconcilePool(ctx, pool, nil, []*corev1.Pod{blockedPod, orphanPod}, 2)
	assert.ErrorIs(t, err, readErr)
	allocation, err = r.Allocator.GetPoolAllocation(ctx, pool)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{blockedPod.Name: sandbox.Name}, allocation,
		"the unreadable sandbox keeps its reservation while the confirmed orphan is recycled")
}

func TestPoolRecycleGuardOnlyAllowsExplicitHandoffFromActiveSandbox(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeNoop)
	releasedPod := recycleGuardTestPod(t, pool, "released-pod")
	activePod := recycleGuardTestPod(t, pool, "active-pod")
	sandbox := terminatingPoolSandbox("active-sandbox", pool.Name, nil)
	sandbox.Finalizers = append(sandbox.Finalizers, finalizerTaskCleanup)
	setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{releasedPod.Name, activePod.Name}})
	sandbox.Annotations[annoAllocReleaseKey] = `{"pods":["released-pod"]}`
	r := newRecycleGuardTestReconciler(pool, sandbox, releasedPod, activePod)

	// With a cache miss the allocator queues both reservations as orphans.
	result, err := r.reconcilePool(ctx, pool, nil, []*corev1.Pod{releasedPod, activePod}, 2)
	require.NoError(t, err)
	assert.Equal(t, defaultRetryTime, result.RequeueAfter)
	allocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{activePod.Name: sandbox.Name}, allocation)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(sandbox), sandbox))
	released, err := r.Allocator.GetSandboxReleased(ctx, sandbox)
	require.NoError(t, err)
	assert.Equal(t, []string{releasedPod.Name}, released, "the live sandbox records the completed handoff")
}

func TestPoolRecycleGuardTreatsRecreatedSandboxEntriesAsOrphans(t *testing.T) {
	for _, tc := range []struct {
		name           string
		recreatePool   string
		recreatePods   []string
		explicitHanded bool
	}{
		{
			name:         "recreated in different pool with task-cleanup",
			recreatePool: "other-pool",
			recreatePods: []string{"other-pod"},
		},
		{
			name:         "recreated in same pool before allocation",
			recreatePool: "pool",
		},
		{
			name:           "recreated in same pool with new pod and explicit alloc-release",
			recreatePool:   "pool",
			recreatePods:   []string{"new-pod"},
			explicitHanded: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeNoop)
			orphanPod := recycleGuardTestPod(t, pool, "orphan-pod")

			oldSandbox := terminatingPoolSandbox("shared-name", pool.Name, nil)
			setSandboxAllocation(oldSandbox, sandboxAllocation{
				Pods:    []string{orphanPod.Name},
				PoolRef: pool.Name,
			})
			recreated := terminatingPoolSandbox("shared-name", tc.recreatePool, nil)
			recreated.Finalizers = append(recreated.Finalizers, finalizerTaskCleanup)
			if len(tc.recreatePods) > 0 {
				setSandboxAllocation(recreated, sandboxAllocation{
					Pods:    tc.recreatePods,
					PoolRef: tc.recreatePool,
				})
			}
			if tc.explicitHanded {
				recreated.Annotations[annoAllocReleaseKey] = `{"pods":["new-pod"]}`
			}

			r := newRecycleGuardTestReconciler(pool, oldSandbox, orphanPod)
			allocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
			require.NoError(t, err)
			require.Equal(t, map[string]string{orphanPod.Name: oldSandbox.Name}, allocation)

			// Force-delete the old sandbox and replace it with a same-named object.
			oldSandbox.Finalizers = nil
			require.NoError(t, r.Update(ctx, oldSandbox))
			require.NoError(t, r.Delete(ctx, oldSandbox))
			require.NoError(t, r.Create(ctx, recreated))

			result, err := r.reconcilePool(ctx, pool, nil, []*corev1.Pod{orphanPod}, 1)
			require.NoError(t, err)
			assert.Zero(t, result.RequeueAfter, "confirmed orphan should not be deferred by recreated sandbox")

			allocation, err = r.Allocator.GetPoolAllocation(ctx, pool)
			require.NoError(t, err)
			assert.Empty(t, allocation, "orphaned reservation should be cleared from the pool")

			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(recreated), recreated))
			assert.NotContains(t, recreated.Annotations, annoAllocReleasedKey,
				"recreated sandbox must not receive stale alloc-released state from the old sandbox")
		})
	}
}

func TestPoolRecycleGuardMixedOwnedAndOrphanPods(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeNoop)
	orphanPod := recycleGuardTestPod(t, pool, "orphan-pod")
	ownedPod := recycleGuardTestPod(t, pool, "owned-pod")

	sandbox := terminatingPoolSandbox("shared-name", pool.Name, nil)
	sandbox.Finalizers = append(sandbox.Finalizers, finalizerTaskCleanup)
	setSandboxAllocation(sandbox, sandboxAllocation{
		Pods:    []string{ownedPod.Name},
		PoolRef: pool.Name,
	})
	sandbox.Annotations[annoAllocReleaseKey] = `{"pods":["owned-pod"]}`

	r := newRecycleGuardTestReconciler(pool, sandbox, orphanPod, ownedPod)
	outcome, err := r.doRecycle(ctx, pool, []*corev1.Pod{orphanPod, ownedPod}, map[string][]string{
		sandbox.Name: {orphanPod.Name, ownedPod.Name},
	}, nil)
	require.NoError(t, err)
	assert.False(t, outcome.deferred)
	assert.ElementsMatch(t, []string{orphanPod.Name, ownedPod.Name}, outcome.succeeded[sandbox.Name])
	assert.True(t, outcome.orphans[sandbox.Name].Has(orphanPod.Name))
	assert.False(t, outcome.orphans[sandbox.Name].Has(ownedPod.Name))

	toSyncMap, orphanPods := r.getLatestReleased(ctx, outcome.sandboxes, outcome.succeeded, outcome.orphans)
	assert.Equal(t, []string{orphanPod.Name}, orphanPods)
	assert.Equal(t, map[string][]string{sandbox.Name: {ownedPod.Name}}, toSyncMap)
}

func TestPoolRecycleGuardFailsClosedOnCorruptAllocStatus(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeNoop)
	pod := recycleGuardTestPod(t, pool, "pod")
	sandbox := terminatingPoolSandbox("sandbox", pool.Name, nil)
	sandbox.Annotations = map[string]string{annoAllocStatusKey: "{not-json"}

	r := newRecycleGuardTestReconciler(pool, sandbox, pod)
	outcome, err := r.doRecycle(ctx, pool, []*corev1.Pod{pod}, map[string][]string{sandbox.Name: {pod.Name}}, nil)
	require.Error(t, err)
	assert.Empty(t, outcome.succeeded)
}

func recycleGuardTestPool(strategy sandboxv1alpha1.RecycleType) *sandboxv1alpha1.Pool {
	return &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"},
		Spec: sandboxv1alpha1.PoolSpec{
			CapacitySpec:    sandboxv1alpha1.CapacitySpec{BufferMax: 2, PoolMax: 2},
			RecycleStrategy: &sandboxv1alpha1.RecycleStrategy{Type: strategy},
		},
	}
}

func recycleGuardTestPod(t *testing.T, pool *sandboxv1alpha1.Pool, name string) *corev1.Pod {
	t.Helper()
	r := &PoolReconciler{}
	revision, err := r.calculateRevision(pool)
	require.NoError(t, err)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: pool.Namespace,
			Labels:          map[string]string{labelPoolRevision: revision},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.GroupVersion.WithKind("Pool"))},
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

func newRecycleGuardTestReconciler(objects ...client.Object) *PoolReconciler {
	c := fake.NewClientBuilder().WithScheme(testscheme).
		WithIndex(&sandboxv1alpha1.BatchSandbox{}, fieldindex.IndexNameForPoolRef, fieldindex.PoolRefIndexFunc).
		WithStatusSubresource(&sandboxv1alpha1.Pool{}).WithObjects(objects...).Build()
	return &PoolReconciler{
		Client:    c,
		APIReader: c,
		Allocator: NewDefaultAllocator(c, c),
		Recorder:  record.NewFakeRecorder(20),
	}
}
