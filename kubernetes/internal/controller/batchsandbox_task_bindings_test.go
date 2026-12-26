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
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// The executor port is fixed, so a dedicated loopback IP avoids collisions.
const taskBindingTestPodIP = "127.0.0.42"

// startFakeTaskExecutor serves an executor that reports every set task as
// running; closing the returned server stops it as an eviction would.
func startFakeTaskExecutor(t *testing.T) *http.Server {
	t.Helper()
	var mu sync.Mutex
	var tasks []map[string]any
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/setTasks" {
			_ = json.NewDecoder(r.Body).Decode(&tasks)
			for _, task := range tasks {
				task["processStatus"] = map[string]any{"running": map[string]any{"startedAt": time.Now()}}
			}
		}
		_ = json.NewEncoder(w).Encode(tasks)
	})}
	ln, err := net.Listen("tcp", net.JoinHostPort(taskBindingTestPodIP, "5758"))
	require.NoError(t, err)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

// runThenEvictTask starts the sandbox's task, then evicts its Pod the way the
// kubelet does: the executor stops and the Pod turns terminal but keeps its IP
// and gets no deletionTimestamp. restart drops the in-memory scheduler.
func runThenEvictTask(t *testing.T, sandbox *sandboxv1alpha1.BatchSandbox, pod *corev1.Pod, restart bool) (*BatchSandboxReconciler, ctrl.Request) {
	t.Helper()
	ctx := context.Background()
	executor := startFakeTaskExecutor(t)
	r := newTestReconciler(sandbox, pod)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sandbox)}
	for i := 0; i < 2; i++ { // dispatch, then observe the task running
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	got := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(ctx, req.NamespacedName, got))
	require.Equal(t, int32(1), got.Status.TaskRunning)
	bindings, err := parseTaskBindings(got)
	require.NoError(t, err)
	require.Equal(t, map[string]string{sandbox.Name + "-0": pod.Name}, bindings)

	require.NoError(t, executor.Close())
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	pod.Status.Phase = corev1.PodSucceeded
	require.NoError(t, r.Status().Update(ctx, pod))
	if restart {
		r.taskSchedulers.Delete(req.String())
	}
	return r, req
}

func taskBindingTestSandbox(name string) (*sandboxv1alpha1.BatchSandbox, *corev1.Pod) {
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name),
			Finalizers: []string{finalizerTaskCleanup}},
		Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: ptr.To(int32(1)),
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "img"}}}},
			TaskTemplate: &sandboxv1alpha1.TaskTemplateSpec{
				Spec: sandboxv1alpha1.TaskSpec{Process: &sandboxv1alpha1.ProcessTask{Command: []string{"sleep", "3600"}}},
			}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: "default", UID: types.UID(name + "-0"),
			Labels: map[string]string{labelBatchSandboxNameKey: name, labelBatchSandboxPodIndexKey: "0"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "sandbox.opensandbox.io/v1alpha1", Kind: "BatchSandbox",
				Name: name, UID: sandbox.UID, Controller: ptr.To(true)}}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "img"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: taskBindingTestPodIP,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	return sandbox, pod
}

// A task sandbox whose Pod is evicted must stay deletable, with and without a
// controller restart in between.
func TestDeletingTaskSandboxWithEvictedPod(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			ctx := context.Background()
			sandbox, pod := taskBindingTestSandbox("evicted")
			r, req := runThenEvictTask(t, sandbox, pod, restart)
			got := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, r.Get(ctx, req.NamespacedName, got))
			require.NoError(t, r.Delete(ctx, got))

			for i := 0; i < 6; i++ {
				_, err := r.Reconcile(ctx, req)
				require.NoError(t, err)
				if apierrors.IsNotFound(r.Get(ctx, req.NamespacedName, got)) {
					return
				}
			}
			t.Fatalf("sandbox still terminating with finalizers %v", got.Finalizers)
		})
	}
}

// After a restart, a pooled Release sandbox must fail the task on an evicted
// Pod and hand that Pod back, instead of failing recovery forever.
func TestPooledTaskOnEvictedPodIsReleasedAfterRestart(t *testing.T) {
	sandbox, pod := taskBindingTestSandbox("pooled")
	sandbox.Spec.Template = nil
	sandbox.Spec.PoolRef = "pool-a"
	sandbox.Spec.TaskResourcePolicyWhenCompleted = ptr.To(sandboxv1alpha1.TaskResourcePolicyRelease)
	setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{pod.Name}})
	pod.OwnerReferences = nil
	pod.Labels = map[string]string{labelPoolName: "pool-a"}
	r, req := runThenEvictTask(t, sandbox, pod, true)

	ctx := context.Background()
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	got := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(ctx, req.NamespacedName, got))
	require.Equal(t, int32(1), got.Status.TaskFailed)
	release, err := parseSandboxReleased(got)
	require.NoError(t, err)
	require.Equal(t, []string{pod.Name}, release.Pods)
}
