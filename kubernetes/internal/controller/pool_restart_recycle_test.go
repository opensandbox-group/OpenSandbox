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
