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
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// A Pool reconcile can list a BatchSandbox from before the previous reconcile wrote
// its alloc-status. The Pods it was given must neither be replaced nor dropped.
func TestStaleSandboxListKeepsItsPods(t *testing.T) {
	for _, tt := range []struct {
		name        string
		replicas    int32
		first, then int // ready Pods in the first and the second reconcile
		want        []string
	}{
		{name: "satisfied", replicas: 1, first: 3, then: 3, want: []string{"pod-0"}},
		{name: "partly satisfied", replicas: 2, first: 1, then: 3, want: []string{"pod-0", "pod-1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
			sandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default", UID: "sandbox-uid"},
				Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name, Replicas: ptr.To(tt.replicas)},
			}
			objects := []client.Object{pool, sandbox.DeepCopy()}
			var pods []*corev1.Pod
			for i := range tt.then {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("pod-%d", i), Namespace: "default", UID: types.UID(fmt.Sprintf("uid-%d", i)),
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.GroupVersion.WithKind("Pool"))},
					},
					Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
				}
				pods = append(pods, pod)
				objects = append(objects, pod)
			}
			c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(objects...).Build()
			r := &PoolReconciler{Client: c, APIReader: c, Allocator: NewDefaultAllocator(c, c), Recorder: record.NewFakeRecorder(10)}

			for _, ready := range []int{tt.first, tt.then} {
				stale := []*sandboxv1alpha1.BatchSandbox{sandbox.DeepCopy()}
				_, err := r.scheduleSandbox(t.Context(), pool, stale, pods[:ready])
				require.NoError(t, err)
			}

			got := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sandbox), got))
			allocation, err := parseSandboxAllocation(got)
			require.NoError(t, err)
			require.ElementsMatch(t, tt.want, allocation.Pods)
			reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
			require.NoError(t, err)
			require.Len(t, reserved, len(tt.want))
		})
	}
}

// staleListFixture has a sandbox that was given pod-0, and returns it as listed before that.
func staleListFixture(t *testing.T) (*PoolReconciler, *failingPatches, *sandboxv1alpha1.Pool, *sandboxv1alpha1.BatchSandbox, []*corev1.Pod) {
	t.Helper()
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default", UID: "sandbox-uid"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name, Replicas: ptr.To[int32](1)},
	}
	objects := []client.Object{pool, sandbox.DeepCopy()}
	var pods []*corev1.Pod
	for i := range 2 {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("pod-%d", i), Namespace: "default", UID: types.UID(fmt.Sprintf("uid-%d", i)),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.GroupVersion.WithKind("Pool"))},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
		pods = append(pods, pod)
		objects = append(objects, pod)
	}
	failing := &failingPatches{}
	c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if failing.afterCommit {
				return errors.Join(c.Patch(ctx, obj, patch, opts...), errors.New("timed out"))
			}
			if failing.on {
				return errors.New("API server unavailable")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r := &PoolReconciler{Client: c, APIReader: c, Allocator: NewDefaultAllocator(c, c), Recorder: record.NewFakeRecorder(20)}
	_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{sandbox.DeepCopy()}, pods)
	require.NoError(t, err)
	return r, failing, pool, sandbox, pods
}

type failingPatches struct{ on, afterCommit bool }

// An alloc-status that was really lost is written again instead of leaving the sandbox without its Pod.
func TestLostAllocStatusIsRestoredFromTheStore(t *testing.T) {
	r, _, pool, sandbox, pods := staleListFixture(t)
	got := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sandbox), got))
	delete(got.Annotations, annoAllocStatusKey)
	require.NoError(t, r.Update(t.Context(), got))

	_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{got.DeepCopy()}, pods)
	require.NoError(t, err)
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sandbox), got))
	allocation, err := parseSandboxAllocation(got)
	require.NoError(t, err)
	require.Equal(t, []string{"pod-0"}, allocation.Pods)
}

// A failed write rolls the store back. From a stale list that must not free the Pod the sandbox is using.
func TestFailedWriteFromAStaleListKeepsTheReservation(t *testing.T) {
	r, failing, pool, sandbox, pods := staleListFixture(t)
	grown := liveSandbox(t, r, sandbox.Name)
	grown.Spec.Replicas = ptr.To[int32](2)
	require.NoError(t, r.Update(t.Context(), grown))
	sandbox.Spec.Replicas = grown.Spec.Replicas

	failing.on = true
	_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{sandbox.DeepCopy()}, pods)
	require.Error(t, err)
	reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"pod-0": "sandbox"}, reserved)
}

// A write can be committed although it returned an error. Its Pod is in use then.
func TestCommittedWriteThatReturnedAnErrorKeepsItsPod(t *testing.T) {
	r, failing, pool, sandbox, pods := staleListFixture(t)
	grown := liveSandbox(t, r, sandbox.Name)
	grown.Spec.Replicas = ptr.To[int32](2)
	require.NoError(t, r.Update(t.Context(), grown))

	failing.afterCommit = true
	_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{grown.DeepCopy()}, pods)
	require.Error(t, err)
	reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"pod-0": "sandbox", "pod-1": "sandbox"}, reserved)
}

// A Pod that the sandbox lost from its alloc-status is still in use when writing it again fails.
func TestFailedRepairKeepsTheLostPodReserved(t *testing.T) {
	r, failing, pool, sandbox, pods := staleListFixture(t)
	live := liveSandbox(t, r, sandbox.Name)
	live.Spec.Replicas = ptr.To[int32](2)
	require.NoError(t, r.Update(t.Context(), live))
	_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{live.DeepCopy()}, pods)
	require.NoError(t, err)
	live = liveSandbox(t, r, sandbox.Name)
	live.Annotations[annoAllocStatusKey] = `{"pods":["pod-0"],"poolRef":"pool"}`
	require.NoError(t, r.Update(t.Context(), live))

	failing.on = true
	_, err = r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{live.DeepCopy()}, pods)
	require.Error(t, err)
	reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"pod-0": "sandbox", "pod-1": "sandbox"}, reserved)
}

// When the write was rejected, the new Pods are free again even if the sandbox cannot be read.
// The next reconcile would otherwise write them as if their alloc-status had been lost.
func TestRejectedWriteDoesNotKeepItsPods(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	r, pods := withPods(t, pool, []string{"pod-0"}, pooled("sandbox", 1))
	listed := liveSandbox(t, r, "sandbox")
	live := listed.DeepCopy()
	live.Spec.Replicas = ptr.To[int32](0)
	require.NoError(t, r.Update(t.Context(), live))
	for _, readable := range []int{0, 1} { // reads of the sandbox that work after the conflict
		reads := 0
		c := interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok {
					if reads++; reads > readable {
						return errors.New("API server unavailable")
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		r.Allocator = NewDefaultAllocator(c, c)
		_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{listed.DeepCopy()}, pods)
		require.Error(t, err)
		reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
		require.NoError(t, err)
		require.Empty(t, reserved, "%d readable", readable)
	}
}

// If the sandbox is gone right after such a write, its Pod is recycled and not idle as it is.
func TestCommittedWriteOfADeletedSandboxRecyclesItsPod(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	r, pods := withPods(t, pool, []string{"pod-0"}, pooled("sandbox", 1))
	listed := liveSandbox(t, r, "sandbox")
	c := interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			require.NoError(t, c.Patch(ctx, obj, patch, opts...))
			live := liveSandbox(t, r, "sandbox")
			live.Finalizers = nil
			require.NoError(t, c.Update(ctx, live))
			require.NoError(t, c.Delete(ctx, live))
			return errors.New("timed out")
		},
	})
	r.Allocator = NewDefaultAllocator(c, c)
	_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{listed}, pods)
	require.Error(t, err)

	result, err := r.scheduleSandbox(t.Context(), pool, nil, pods)
	require.NoError(t, err)
	require.Equal(t, []string{"pod-0"}, result.ToDelete)
}

// reconcilePool retries a conflict with the objects it has. They must not show an allocation
// that was never written.
func TestPoolRetryAfterConflictsStillAllocates(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"},
		Spec:       sandboxv1alpha1.PoolSpec{CapacitySpec: sandboxv1alpha1.CapacitySpec{PoolMin: 2, PoolMax: 2}},
	}
	sandbox := pooled("sandbox", 2)
	sandbox.Annotations = map[string]string{annoAllocStatusKey: `{"pods":["pod-0"]}`}
	r, pods := withPods(t, pool, []string{"pod-0", "pod-1"}, sandbox)
	conflicts := retry.DefaultBackoff.Steps
	c := interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok && conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(sandboxv1alpha1.GroupVersion.WithResource("batchsandboxes").GroupResource(), obj.GetName(), errors.New("modified"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	r.Client, r.APIReader, r.Allocator = c, c, NewDefaultAllocator(c, c)

	_, _ = r.reconcilePool(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{liveSandbox(t, r, "sandbox")}, pods, 2)
	require.Zero(t, conflicts)
	allocation, err := parseSandboxAllocation(liveSandbox(t, r, "sandbox"))
	require.NoError(t, err)
	require.Equal(t, []string{"pod-0", "pod-1"}, allocation.Pods)
}

// A terminating sandbox hands back what it has; it must not be given its Pods again.
func TestTerminatingSandboxIsNotGivenUnseenPods(t *testing.T) {
	r, _, pool, sandbox, pods := staleListFixture(t)
	terminating := liveSandbox(t, r, sandbox.Name)
	delete(terminating.Annotations, annoAllocStatusKey)
	require.NoError(t, r.Update(t.Context(), terminating))
	require.NoError(t, r.Delete(t.Context(), terminating))
	terminating = liveSandbox(t, r, sandbox.Name)
	require.NotNil(t, terminating.DeletionTimestamp)

	action, err := r.Allocator.Schedule(t.Context(), &allocSpec{
		Sandboxes: []*sandboxv1alpha1.BatchSandbox{terminating}, Pool: pool, Pods: pods,
	})
	require.NoError(t, err)
	require.Empty(t, action.ToAllocate)
}

// recreate force-deletes the sandbox, its finalizers included, and makes another of the same name.
func recreate(t *testing.T, r *PoolReconciler, sandbox *sandboxv1alpha1.BatchSandbox) *sandboxv1alpha1.BatchSandbox {
	t.Helper()
	old := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sandbox), old))
	old.Finalizers = nil
	require.NoError(t, r.Update(t.Context(), old))
	require.NoError(t, r.Delete(t.Context(), old))
	recreated := sandbox.DeepCopy()
	recreated.UID = "another-uid"
	require.NoError(t, r.Create(t.Context(), recreated))
	return recreated
}

// A sandbox gets a Pod of its own, and the Pod that an earlier one of the same name used is
// recycled rather than handed on or returned to the idle Pods as it is.
func TestRecreatedSandboxDoesNotInheritPods(t *testing.T) {
	r, _, pool, sandbox, pods := staleListFixture(t)
	recreated := recreate(t, r, sandbox)

	result, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{recreated.DeepCopy()}, pods)
	require.NoError(t, err)
	require.Equal(t, []string{"pod-0"}, result.ToDelete)
	got := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sandbox), got))
	allocation, err := parseSandboxAllocation(got)
	require.NoError(t, err)
	require.Equal(t, []string{"pod-1"}, allocation.Pods)
	require.NotContains(t, got.Annotations, annoAllocReleasedKey)
	reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"pod-0": "sandbox", "pod-1": "sandbox"}, reserved, "pod-0 stays reserved until it is gone")

	require.NoError(t, r.Delete(t.Context(), pods[0]))
	_, err = r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{got.DeepCopy()}, pods[1:])
	require.NoError(t, err)
	reserved, err = r.Allocator.GetPoolAllocation(t.Context(), pool)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"pod-1": "sandbox"}, reserved)
}

// withPods makes ready Pods of the pool, and the reconciler with them and the sandboxes in its API server.
func withPods(t *testing.T, pool *sandboxv1alpha1.Pool, names []string, sandboxes ...*sandboxv1alpha1.BatchSandbox) (*PoolReconciler, []*corev1.Pod) {
	t.Helper()
	objects := []client.Object{pool}
	var pods []*corev1.Pod
	for _, name := range names {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: pool.Namespace, UID: types.UID("uid-" + name),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.GroupVersion.WithKind("Pool"))},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
		pods = append(pods, pod)
		objects = append(objects, pod)
	}
	for _, sandbox := range sandboxes {
		objects = append(objects, sandbox.DeepCopy())
	}
	c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(objects...).Build()
	return &PoolReconciler{Client: c, APIReader: c, Allocator: NewDefaultAllocator(c, c), Recorder: record.NewFakeRecorder(50)}, pods
}

func pooled(name string, replicas int32) *sandboxv1alpha1.BatchSandbox {
	return &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool", Replicas: ptr.To(replicas)},
	}
}

func liveSandbox(t *testing.T, r *PoolReconciler, name string) *sandboxv1alpha1.BatchSandbox {
	t.Helper()
	live := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: name}, live))
	return live
}

// The BatchSandbox controller adds its finalizer about when the Pool controller allocates. A
// Pool reconcile that listed the sandbox earlier must not take it away again.
func TestAllocationKeepsConcurrentFinalizers(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	for _, allocated := range []bool{false, true} {
		t.Run(fmt.Sprintf("already allocated %v", allocated), func(t *testing.T) {
			r, pods := withPods(t, pool, []string{"pod-0"}, pooled("sandbox", 1))
			listed := liveSandbox(t, r, "sandbox")
			if allocated {
				_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{listed.DeepCopy()}, pods)
				require.NoError(t, err)
			}
			live := liveSandbox(t, r, "sandbox")
			live.Finalizers = append(live.Finalizers, finalizerTaskCleanup)
			require.NoError(t, r.Update(t.Context(), live))

			_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{listed}, pods)
			require.NoError(t, err)
			live = liveSandbox(t, r, "sandbox")
			require.ElementsMatch(t, []string{finalizerTaskCleanup, finalizerPoolAllocation}, live.Finalizers)
			allocation, err := parseSandboxAllocation(live)
			require.NoError(t, err)
			require.Equal(t, []string{"pod-0"}, allocation.Pods)
		})
	}
}

// alloc-status also lists Pods that were handed back. Those can belong to another sandbox by now.
func TestHandedBackPodStaysWithItsNewSandbox(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	first, second := pooled("first", 3), pooled("second", 1)
	first.Annotations = map[string]string{annoAllocStatusKey: `{"pods":["pod-0"]}`, annoAllocReleasedKey: `{"pods":["pod-0"]}`}
	second.Annotations = map[string]string{annoAllocStatusKey: `{"pods":["pod-0"]}`}
	r, pods := withPods(t, pool, []string{"pod-0", "pod-1", "pod-2"}, first, second)
	for range 2 { // the second time from the same, by then stale, list
		_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{first.DeepCopy(), second.DeepCopy()}, pods)
		require.NoError(t, err)
		reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"pod-0": "second", "pod-1": "first", "pod-2": "first"}, reserved)
	}
}

// The position in alloc-status is the replica's index, which the endpoints follow.
func TestStaleListKeepsTheOrderOfPods(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	sandbox := pooled("sandbox", 3)
	r, pods := withPods(t, pool, []string{"pod-z", "pod-a", "pod-m"}, sandbox)
	for _, ready := range []int{2, 2, 3} {
		_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{sandbox.DeepCopy()}, pods[:ready])
		require.NoError(t, err)
	}
	allocation, err := parseSandboxAllocation(liveSandbox(t, r, "sandbox"))
	require.NoError(t, err)
	require.Equal(t, []string{"pod-z", "pod-a", "pod-m"}, allocation.Pods)
}

// The list can also be the older side: it still has the earlier sandbox while the store, recovered
// since, has the Pod of the one that replaced it.
func TestStaleListOfAnEarlierSandboxDoesNotRecycleTheLiveOne(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	live := pooled("sandbox", 1)
	live.Annotations = map[string]string{annoAllocStatusKey: `{"pods":["pod-0"]}`}
	r, pods := withPods(t, pool, []string{"pod-0", "pod-1"}, live)
	earlier := pooled("sandbox", 1)
	earlier.UID = "earlier-uid"
	result, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{earlier}, pods)
	require.NoError(t, err)
	require.Empty(t, result.ToDelete)
	reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"pod-0": "sandbox"}, reserved)
}

// The list can miss that a Pod was handed back, and given to another sandbox.
func TestStaleListDoesNotTakeAHandedBackPodAgain(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	first, second := pooled("first", 2), pooled("second", 1)
	first.Annotations = map[string]string{annoAllocStatusKey: `{"pods":["pod-0"]}`, annoAllocReleasedKey: `{"pods":["pod-0"]}`}
	second.Annotations = map[string]string{annoAllocStatusKey: `{"pods":["pod-0"]}`}
	r, pods := withPods(t, pool, []string{"pod-0", "pod-1"}, first, second)
	listed := liveSandbox(t, r, "first")
	delete(listed.Annotations, annoAllocReleasedKey)

	_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{listed, liveSandbox(t, r, "second")}, pods)
	require.NoError(t, err)
	reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"pod-0": "second", "pod-1": "first"}, reserved)
}

// When the list misses both the allocation and the handback, the store has nothing to compare it
// with. The write then has to fail, so that a finished sandbox does not get another Pod.
func TestAllocationComputedFromAnOutdatedStatusIsNotWritten(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	r, pods := withPods(t, pool, []string{"pod-0", "pod-1"}, pooled("sandbox", 1))
	listed := liveSandbox(t, r, "sandbox")
	live := listed.DeepCopy()
	live.Annotations = map[string]string{annoAllocStatusKey: `{"pods":["pod-0"]}`, annoAllocReleasedKey: `{"pods":["pod-0"]}`}
	require.NoError(t, r.Update(t.Context(), live))

	_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{listed}, pods)
	require.ErrorContains(t, err, "changed since it was read")
	require.Equal(t, live.Annotations, liveSandbox(t, r, "sandbox").Annotations)
	reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
	require.NoError(t, err)
	require.Empty(t, reserved)
}

// A conflict is only retried while the sandbox still needs the Pods that were chosen for it.
func TestAllocationIsNotRetriedForAChangedSandbox(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"}}
	for name, change := range map[string]func(*PoolReconciler, *sandboxv1alpha1.BatchSandbox) error{
		"another Pool": func(r *PoolReconciler, s *sandboxv1alpha1.BatchSandbox) error {
			s.Spec.PoolRef = "other"
			return r.Update(t.Context(), s)
		},
		"fewer replicas": func(r *PoolReconciler, s *sandboxv1alpha1.BatchSandbox) error {
			s.Spec.Replicas = ptr.To[int32](0)
			return r.Update(t.Context(), s)
		},
		"deleted": func(r *PoolReconciler, s *sandboxv1alpha1.BatchSandbox) error { return r.Delete(t.Context(), s) },
	} {
		t.Run(name, func(t *testing.T) {
			sandbox := pooled("sandbox", 1)
			sandbox.Finalizers = []string{finalizerTaskCleanup}
			r, pods := withPods(t, pool, []string{"pod-0"}, sandbox)
			listed := liveSandbox(t, r, "sandbox")
			require.NoError(t, change(r, listed.DeepCopy()))

			_, err := r.scheduleSandbox(t.Context(), pool, []*sandboxv1alpha1.BatchSandbox{listed}, pods)
			require.ErrorContains(t, err, "needs other Pods")
			require.NotContains(t, liveSandbox(t, r, "sandbox").Annotations, annoAllocStatusKey)
			reserved, err := r.Allocator.GetPoolAllocation(t.Context(), pool)
			require.NoError(t, err)
			require.Empty(t, reserved)
		})
	}
}
