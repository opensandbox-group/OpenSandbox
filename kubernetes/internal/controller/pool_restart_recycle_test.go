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

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	controllerutils "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/controller"
)

func TestPoolRestartRecycleRequeuesWhileInProgress(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
	pool.Name = "restart-requeue-pool"
	pool.UID = "restart-requeue-pool-uid"
	pool.Annotations = map[string]string{
		"sandbox.opensandbox.io/restart-config": `{"retryInterval":"30s","maxRetries":2}`,
	}
	t.Cleanup(func() {
		poolScaleExpectations.DeleteExpectations(controllerutils.GetControllerKey(pool))
	})

	pod := recycleGuardTestPod(t, pool, "restart-pod")
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:        "task-executor",
		ContainerID: "containerd://before",
		State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	now := metav1.Now()
	sandbox := terminatingPoolSandbox("restart-sbx", pool.Name, &now)
	setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{pod.Name}, PoolRef: pool.Name})

	r := newRecycleGuardTestReconciler(pool, sandbox, pod)
	var execCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && req.URL.Path == "/api/v1/namespaces/default/pods/restart-pod/exec" {
			execCalls.Add(1)
		}
		http.Error(w, "container not running", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	r.RestConfig = &rest.Config{Host: server.URL}

	podKey := client.ObjectKeyFromObject(pod)

	// Pass 1: first restart attempt fails exec and records retry metadata.
	require.NoError(t, r.Get(ctx, podKey, pod))
	res, err := r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 1, execCalls.Load())
	assert.Equal(t, defaultRetryTime, res.RequeueAfter,
		"reconcilePool must requeue while restart recycling is in progress")

	// Pass 2: within retryInterval, TryRestart returns StateRestarting without
	// mutating the Pod. reconcilePool must still requeue so retries eventually run.
	require.NoError(t, r.Get(ctx, podKey, pod))
	res, err = r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 1, execCalls.Load(), "exec must be skipped while retryInterval has not elapsed")
	assert.Equal(t, defaultRetryTime, res.RequeueAfter,
		"reconcilePool must keep requeuing during retryInterval backoff so maxRetries can converge")

	// Pass 3: once the container restarts (new ContainerID), recycling succeeds and requeue clears.
	require.NoError(t, r.Get(ctx, podKey, pod))
	pod.Status.ContainerStatuses[0].ContainerID = "containerd://after"
	require.NoError(t, r.Status().Update(ctx, pod))
	res, err = r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter, "reconcilePool must not requeue after restart recycling succeeds")
}

func TestPoolRestartRecycleExhaustedRetriesDeletesPodAndClearsFinalizer(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
	pool.Name = "restart-exhaust-pool"
	pool.UID = "restart-exhaust-pool-uid"
	pool.Annotations = map[string]string{
		"sandbox.opensandbox.io/restart-config": `{"retryInterval":"1ms","maxRetries":2}`,
	}
	t.Cleanup(func() {
		poolScaleExpectations.DeleteExpectations(controllerutils.GetControllerKey(pool))
	})

	pod := recycleGuardTestPod(t, pool, "exhaust-pod")
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:        "task-executor",
		ContainerID: "containerd://stuck",
		State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	now := metav1.Now()
	sandbox := terminatingPoolSandbox("exhaust-sbx", pool.Name, &now)
	setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{pod.Name}, PoolRef: pool.Name})

	r := newRecycleGuardTestReconciler(pool, sandbox, pod)
	var execCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && req.URL.Path == "/api/v1/namespaces/default/pods/exhaust-pod/exec" {
			execCalls.Add(1)
		}
		http.Error(w, "container not running", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	r.RestConfig = &rest.Config{Host: server.URL}

	podKey := client.ObjectKeyFromObject(pod)
	sandboxKey := client.ObjectKeyFromObject(sandbox)

	// Retry 1
	require.NoError(t, r.Get(ctx, podKey, pod))
	res, err := r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
	require.NoError(t, err)
	assert.Equal(t, defaultRetryTime, res.RequeueAfter)
	assert.EqualValues(t, 1, execCalls.Load())

	// Retry 2 (Wait > 1s because LastRetryTime is serialized in RFC3339 seconds.)
	// Backdate LastRetryTime to avoid sleeping in unit tests.
	require.NoError(t, r.Get(ctx, podKey, pod))
	pod.Annotations["sandbox.opensandbox.io/restart-record"] = `{"id":"exhaust-sbx","startTime":"2026-01-01T00:00:00Z","containers":{"task-executor":"containerd://stuck"},"lastRetryTime":"2026-01-01T00:00:00Z","retryCount":1}`
	require.NoError(t, r.Update(ctx, pod))

	res, err = r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
	require.NoError(t, err)
	assert.Equal(t, defaultRetryTime, res.RequeueAfter)
	assert.EqualValues(t, 2, execCalls.Load())

	// Pass 3: RetryCount == maxRetries (2) -> StateFailed + NeedDelete -> scalePool deletes Pod.
	require.NoError(t, r.Get(ctx, podKey, pod))
	res, err = r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
	require.NoError(t, err)
	assert.Equal(t, defaultRetryTime, res.RequeueAfter)
	assert.EqualValues(t, 2, execCalls.Load(), "must not exec again once maxRetries is reached")
	assert.True(t, apierrors.IsNotFound(r.Get(ctx, podKey, pod)),
		"exhausted Restart recycle must delete the stuck Pod via scalePool")

	// Observe deletion so poolScaleExpectations does not block subsequent scale checks.
	observeDeletedPods(controllerutils.GetControllerKey(pool), map[string]struct{}{})

	// Pass 4: Pod is gone -> restartRecycler returns StateSucceeded -> pool-allocation finalizer clears.
	res, err = r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, nil, 0)
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)
	assert.True(t, apierrors.IsNotFound(r.Get(ctx, sandboxKey, sandbox)),
		"terminating BatchSandbox must be finalized once the failed Pod is gone")
	allocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
	require.NoError(t, err)
	assert.Empty(t, allocation)
}

func TestPoolRestartRecycleTerminatingPodDoesNotExecAndClearsOnRemoval(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodRunning, corev1.PodFailed} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := context.Background()
			pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
			phaseName := strings.ToLower(string(phase))
			pool.Name = "restart-terminating-" + phaseName
			pool.UID = types.UID("restart-terminating-uid-" + phaseName)
			t.Cleanup(func() {
				poolScaleExpectations.DeleteExpectations(controllerutils.GetControllerKey(pool))
			})

			now := metav1.Now()
			pod := recycleGuardTestPod(t, pool, "terminating-pod")
			pod.Finalizers = []string{"test.opensandbox.io/hold-termination"}
			pod.DeletionTimestamp = &now
			pod.Status.Phase = phase
			if phase == corev1.PodRunning {
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name:        "task-executor",
					ContainerID: "containerd://dying",
					State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}}
			}

			sandbox := terminatingPoolSandbox("terminating-sbx", pool.Name, &now)
			setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{pod.Name}, PoolRef: pool.Name})

			r := newRecycleGuardTestReconciler(pool, sandbox, pod)
			var execCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				execCalls.Add(1)
				http.Error(w, "unexpected exec", http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)
			r.RestConfig = &rest.Config{Host: server.URL}

			podKey := client.ObjectKeyFromObject(pod)
			sandboxKey := client.ObjectKeyFromObject(sandbox)

			// Reconcile omits terminating pods from the pod list; runRecycleTasks fetches it via APIReader.
			res, err := r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, nil, 1)
			require.NoError(t, err, "terminating Pod must not cause TryRestart error")
			assert.Zero(t, execCalls.Load(), "must not exec restart command on a terminating Pod")
			assert.Equal(t, defaultRetryTime, res.RequeueAfter)

			// Once the Pod finishes terminating and disappears, recycling succeeds and finalizes the sandbox.
			require.NoError(t, r.Get(ctx, podKey, pod))
			controllerutil.RemoveFinalizer(pod, "test.opensandbox.io/hold-termination")
			require.NoError(t, r.Update(ctx, pod))
			require.True(t, apierrors.IsNotFound(r.Get(ctx, podKey, pod)))

			res, err = r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, nil, 0)
			require.NoError(t, err)
			assert.Zero(t, res.RequeueAfter)
			assert.True(t, apierrors.IsNotFound(r.Get(ctx, sandboxKey, sandbox)))
			allocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
			require.NoError(t, err)
			assert.Empty(t, allocation)
		})
	}
}

func TestPoolRestartRecycleTerminalPhasePodFallsBackToDelete(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := context.Background()
			pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
			phaseName := strings.ToLower(string(phase))
			pool.Name = "restart-terminal-" + phaseName
			pool.UID = types.UID("restart-terminal-uid-" + phaseName)
			t.Cleanup(func() {
				poolScaleExpectations.DeleteExpectations(controllerutils.GetControllerKey(pool))
			})

			pod := recycleGuardTestPod(t, pool, "dead-pod")
			pod.Status.Phase = phase
			now := metav1.Now()
			sandbox := terminatingPoolSandbox("dead-sbx", pool.Name, &now)
			setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{pod.Name}, PoolRef: pool.Name})

			r := newRecycleGuardTestReconciler(pool, sandbox, pod)
			var execCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				execCalls.Add(1)
				http.Error(w, "unexpected exec", http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)
			r.RestConfig = &rest.Config{Host: server.URL}

			podKey := client.ObjectKeyFromObject(pod)
			sandboxKey := client.ObjectKeyFromObject(sandbox)

			// Pass 1: terminal Pod falls back to NeedDelete -> scalePool deletes it without error.
			res, err := r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
			require.NoError(t, err)
			assert.Zero(t, execCalls.Load())
			assert.Equal(t, defaultRetryTime, res.RequeueAfter)
			assert.True(t, apierrors.IsNotFound(r.Get(ctx, podKey, pod)),
				"terminal Pod must be deleted by scalePool instead of failing TryRestart forever")

			observeDeletedPods(controllerutils.GetControllerKey(pool), map[string]struct{}{})

			// Pass 2: Pod is gone -> sandbox finalizer clears.
			res, err = r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, nil, 0)
			require.NoError(t, err)
			assert.Zero(t, res.RequeueAfter)
			assert.True(t, apierrors.IsNotFound(r.Get(ctx, sandboxKey, sandbox)))
			allocation, err := r.Allocator.GetPoolAllocation(ctx, pool)
			require.NoError(t, err)
			assert.Empty(t, allocation)
		})
	}
}

// A BatchSandbox recreated with the same name gets a new UID. When it reuses a Pod
// whose restart record already completed for the previous instance, it must still
// restart the containers instead of treating the Pod as already recycled.
func TestPoolRestartRecycleRecreatedSandboxWithSameNameRestarts(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
	pod := recycleGuardTestPod(t, pool, "worker")
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:        "app",
		ContainerID: "containerd://one",
		State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	var attempts atomic.Int32
	exec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/exec") {
			attempts.Add(1)
		}
		http.Error(w, "stub", http.StatusNotImplemented)
	}))
	t.Cleanup(exec.Close)

	// Each instance releases the same Pod and can finish only after its own restart.
	for i, next := range []string{"containerd://two", "containerd://three"} {
		now := metav1.Now()
		sbx := terminatingPoolSandbox("work", pool.Name, &now)
		sbx.UID = []types.UID{"first", "second"}[i]
		setSandboxAllocation(sbx, sandboxAllocation{PoolRef: pool.Name, Pods: []string{pod.Name}})
		r := newRecycleGuardTestReconciler(pool, sbx, pod)
		r.RestConfig = &rest.Config{Host: exec.URL}

		release := func() recycleOutcome {
			t.Helper()
			out, err := r.doRecycle(ctx, pool, []*corev1.Pod{pod}, map[string][]string{sbx.Name: {pod.Name}}, nil)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			return out
		}
		result := release()
		require.True(t, result.inProgress, "new BatchSandbox UID %q needs a restart", sbx.UID)
		require.True(t, release().inProgress)
		require.EqualValues(t, i+1, attempts.Load(), "a pending restart must not issue a duplicate exec")

		pod.Status.ContainerStatuses[0].ContainerID = next
		require.NoError(t, r.Status().Update(ctx, pod))
		require.Equal(t, []string{pod.Name}, release().succeeded[sbx.Name])
		require.EqualValues(t, i+1, attempts.Load())
	}
}

// When the BatchSandbox object is already gone, the allocator can still report the
// Pod as an orphan allocation. The restart record it left on the Pod must be
// continued instead of being reset to a new identity, which would restart the Pod
// again after its restart already completed.
func TestPoolRestartRecycleOrphanCleanupContinuesExistingRecord(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
	pod := recycleGuardTestPod(t, pool, "worker")
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:        "app",
		ContainerID: "containerd://two",
		State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	pod.Annotations = map[string]string{
		"sandbox.opensandbox.io/restart-record": `{"id":"first-uid","startTime":"2026-01-01T00:00:00Z","containers":{"app":"containerd://one"},"lastRetryTime":"2026-01-01T00:00:01Z","retryCount":1}`,
	}
	var attempts atomic.Int32
	exec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/exec") {
			attempts.Add(1)
		}
		http.Error(w, "stub", http.StatusNotImplemented)
	}))
	t.Cleanup(exec.Close)

	// No BatchSandbox object in the API: the sandbox disappeared before this reconcile.
	r := newRecycleGuardTestReconciler(pool, pod)
	r.RestConfig = &rest.Config{Host: exec.URL}
	outcome, err := r.doRecycle(ctx, pool, []*corev1.Pod{pod}, map[string][]string{"work": {pod.Name}}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{pod.Name}, outcome.succeeded["work"])
	require.Zero(t, attempts.Load(), "orphan cleanup must continue the stored restart record without another restart")

	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	var record struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(pod.Annotations["sandbox.opensandbox.io/restart-record"]), &record))
	require.Equal(t, "first-uid", record.ID, "the recorded sandbox identity must be preserved")
}

// A stale release entry for a deleted sandbox can be processed after a same-name
// replacement exists. Its leftover Pod is an orphan: it must continue the identity
// stored in its restart record instead of adopting the replacement's UID.
func TestPoolRestartRecycleOrphanTaskKeepsStoredIdentityWithSameNameReplacement(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
	pod := recycleGuardTestPod(t, pool, "worker")
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:        "app",
		ContainerID: "containerd://two",
		State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	pod.Annotations = map[string]string{
		"sandbox.opensandbox.io/restart-record": `{"id":"first-uid","startTime":"2026-01-01T00:00:00Z","containers":{"app":"containerd://one"},"lastRetryTime":"2026-01-01T00:00:01Z","retryCount":1}`,
	}
	var attempts atomic.Int32
	exec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/exec") {
			attempts.Add(1)
		}
		http.Error(w, "stub", http.StatusNotImplemented)
	}))
	t.Cleanup(exec.Close)

	// The live replacement owns a different pod; worker is an orphan left by the
	// earlier sandbox that had already restarted it.
	now := metav1.Now()
	replacement := terminatingPoolSandbox("work", pool.Name, &now)
	replacement.UID = "second-uid"
	setSandboxAllocation(replacement, sandboxAllocation{PoolRef: pool.Name, Pods: []string{"other-pod"}})
	r := newRecycleGuardTestReconciler(pool, replacement, pod)
	r.RestConfig = &rest.Config{Host: exec.URL}

	outcome, err := r.doRecycle(ctx, pool, []*corev1.Pod{pod}, map[string][]string{replacement.Name: {pod.Name}}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{pod.Name}, outcome.succeeded[replacement.Name])
	require.Zero(t, attempts.Load(), "an orphan pod must continue its stored restart record instead of adopting the replacement UID")

	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	var record struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(pod.Annotations["sandbox.opensandbox.io/restart-record"]), &record))
	require.Equal(t, "first-uid", record.ID, "the orphan's recorded identity must be preserved")
}

// The reverse case: the store knows that another sandbox used the Pod after the one that the
// restart record is from, so that restart does not count as the recycling of this use.
func TestPoolRestartRecycleOrphanDoesNotReuseAnEarlierRecord(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
	pod := recycleGuardTestPod(t, pool, "worker")
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:        "app",
		ContainerID: "containerd://two",
		State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	pod.Annotations = map[string]string{
		"sandbox.opensandbox.io/restart-record": `{"id":"first-uid","startTime":"2026-01-01T00:00:00Z","containers":{"app":"containerd://one"},"lastRetryTime":"2026-01-01T00:00:01Z","retryCount":1}`,
	}
	exec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "stub", http.StatusNotImplemented)
	}))
	t.Cleanup(exec.Close)

	now := metav1.Now()
	replacement := terminatingPoolSandbox("work", pool.Name, &now)
	replacement.UID = "second-uid"
	setSandboxAllocation(replacement, sandboxAllocation{PoolRef: pool.Name, Pods: []string{"other-pod"}})
	r := newRecycleGuardTestReconciler(pool, replacement, pod)
	r.RestConfig = &rest.Config{Host: exec.URL}

	// "first-uid" left the record. Since then "deleted-uid" used the Pod, and is gone as well.
	deleted := terminatingPoolSandbox("work", pool.Name, nil)
	deleted.UID = "deleted-uid"
	r.Allocator.(*defaultAllocator).store.UpdateAllocation(ctx, pool.Namespace, pool.Name, deleted.Name, deleted.UID, []string{pod.Name})

	outcome, err := r.doRecycle(ctx, pool, []*corev1.Pod{pod}, map[string][]string{replacement.Name: {pod.Name}}, nil)
	require.NoError(t, err)
	require.Empty(t, outcome.succeeded, "the restart for an earlier sandbox does not count for this one")
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Contains(t, pod.Annotations["sandbox.opensandbox.io/restart-record"], "deleted-uid")
}
