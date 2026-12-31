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
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/algorithm"
)

func TestPoolScheduleFailureRefreshesOnlyCapacity(t *testing.T) {
	ctx := context.Background()
	pool := stabilityTestPool(intstr.FromInt(1))
	pool.Generation = 3
	allocated := recycleGuardTestPod(t, pool, "allocated")
	idle := recycleGuardTestPod(t, pool, "idle")
	pool.Status = sandboxv1alpha1.PoolStatus{ObservedGeneration: 2, Revision: allocated.Labels[labelPoolRevision]}
	idle.Labels[labelPoolRevision] = "old"
	sandbox := terminatingPoolSandbox("tenant", pool.Name, nil)
	setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{allocated.Name, idle.Name}, PoolRef: pool.Name})
	sandbox.Annotations[annoAllocReleasedKey] = `{"pods":["idle"]}`
	r := newRecycleGuardTestReconciler(pool, sandbox, allocated, idle)
	allocator := NewMockAllocator(gomock.NewController(t))
	r.Allocator = allocator
	scheduleErr := errors.New("schedule failed")
	allocator.EXPECT().GetPoolAllocation(ctx, gomock.Any()).Return(map[string]string{allocated.Name: sandbox.Name}, nil).AnyTimes()
	allocator.EXPECT().Schedule(ctx, gomock.Any()).Return(nil, scheduleErr).Times(2)

	// The idle Pod is both out of revision and above BufferMax. Neither
	// rolling update nor scale-in may act on a failed schedule.
	want := pool.Status
	want.Total, want.Allocated, want.Available, want.Updated = 2, 1, 1, 1
	var version string
	for range 2 {
		result, err := r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{allocated, idle}, 2)
		require.ErrorIs(t, err, scheduleErr)
		require.Zero(t, result)
		latest := &sandboxv1alpha1.Pool{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pool), latest))
		require.Equal(t, want, latest.Status)
		if version != "" {
			require.Equal(t, version, latest.ResourceVersion, "unchanged status must not be written again")
		}
		version = latest.ResourceVersion
	}
	pods := &corev1.PodList{}
	require.NoError(t, r.List(ctx, pods))
	require.Len(t, pods.Items, 2)
	for _, pod := range pods.Items {
		require.Contains(t, []string{allocated.Name, idle.Name}, pod.Name)
		require.Nil(t, pod.DeletionTimestamp)
	}
}

func TestPoolScheduleFailureSkipsUncertainCapacity(t *testing.T) {
	ctx := context.Background()
	scheduleErr := errors.New("schedule failed")
	for _, tc := range []struct {
		name     string
		snapshot map[string]string
		readErr  error
	}{
		{name: "failed read", readErr: errors.New("snapshot unavailable")},
		{name: "nil snapshot"},
		{name: "missing allocation", snapshot: map[string]string{}},
		{name: "wrong owner", snapshot: map[string]string{"allocated": "other"}},
		{name: "unlisted reservation", snapshot: map[string]string{"allocated": "tenant", "unknown": "tenant"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := stabilityTestPool(intstr.FromInt(1))
			pod := recycleGuardTestPod(t, pool, "allocated")
			pool.Status.Revision = pod.Labels[labelPoolRevision]
			sandbox := terminatingPoolSandbox("tenant", pool.Name, nil)
			setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{pod.Name}, PoolRef: pool.Name})
			r := newRecycleGuardTestReconciler(pool, sandbox, pod)
			allocator := NewMockAllocator(gomock.NewController(t))
			r.Allocator = allocator
			gomock.InOrder(
				allocator.EXPECT().GetPoolAllocation(ctx, gomock.Any()).Return(map[string]string{pod.Name: sandbox.Name}, nil),
				allocator.EXPECT().Schedule(ctx, gomock.Any()).Return(nil, scheduleErr),
				allocator.EXPECT().GetPoolAllocation(ctx, gomock.Any()).Return(tc.snapshot, tc.readErr),
			)

			result, err := r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
			require.ErrorIs(t, err, scheduleErr)
			require.Zero(t, result)
			latest := &sandboxv1alpha1.Pool{}
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pool), latest))
			require.Equal(t, pool.Status, latest.Status)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}))
		})
	}
}

func TestPoolScheduleFailurePreservesLastKnownStatus(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(*sandboxv1alpha1.Pool, *corev1.Pod)
	}{
		{"unknown revision", func(p *sandboxv1alpha1.Pool, _ *corev1.Pod) { p.Status.Revision = "" }},
		{"new template", func(p *sandboxv1alpha1.Pool, _ *corev1.Pod) { p.Spec.Template = &corev1.PodTemplateSpec{} }},
		{"lost reservation", func(p *sandboxv1alpha1.Pool, _ *corev1.Pod) { p.Status.Allocated = 1 }},
		{"non-controller owner", func(_ *sandboxv1alpha1.Pool, pod *corev1.Pod) { pod.OwnerReferences[0].Controller = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := stabilityTestPool(intstr.FromInt(1))
			pod := recycleGuardTestPod(t, pool, "ready")
			pool.Status.Revision = pod.Labels[labelPoolRevision]
			pool.Status.Total = 1
			tc.change(pool, pod)
			sandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: pool.Namespace},
				Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name},
			}
			r := newRecycleGuardTestReconciler(pool, sandbox, pod)
			allocator := r.Allocator.(*defaultAllocator)
			scheduleErr := errors.New("release read failed")
			allocator.syncer = failingReleaseSyncer{allocationSyncer: allocator.syncer, err: scheduleErr}
			_, err := r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
			require.ErrorIs(t, err, scheduleErr)
			latest := &sandboxv1alpha1.Pool{}
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pool), latest))
			require.Equal(t, pool.Status, latest.Status)
		})
	}
}

func TestPoolScheduleFailurePreservesStatusAfterReservationLoss(t *testing.T) {
	ctx := t.Context()
	pool := stabilityTestPool(intstr.FromInt(1))
	pod := recycleGuardTestPod(t, pool, "held")
	pool.Status = sandboxv1alpha1.PoolStatus{Revision: pod.Labels[labelPoolRevision], Total: 1, Allocated: 1, Updated: 1}
	sandbox := terminatingPoolSandbox("tenant", pool.Name, nil)
	setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{pod.Name}, PoolRef: pool.Name})
	sandbox.Annotations[annoAllocReleaseKey] = "{"
	r := newRecycleGuardTestReconciler(pool, sandbox, pod)
	recovered, err := r.Allocator.GetPoolAllocation(ctx, pool)
	require.NoError(t, err)
	require.Equal(t, sandbox.Name, recovered[pod.Name])
	r.Allocator.ReleasePodsAllocation(ctx, pool.Namespace, pool.Name, []string{pod.Name})

	_, err = r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
	require.ErrorContains(t, err, "cannot verify reservation")
	latest := &sandboxv1alpha1.Pool{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pool), latest))
	require.Equal(t, pool.Status, latest.Status, "a missing reservation must not turn a held Pod into available capacity")
}

func TestPoolScheduleFailureStatusConflictDoesNotReplayScheduling(t *testing.T) {
	ctx := context.Background()
	pool := stabilityTestPool(intstr.FromInt(1))
	pod := recycleGuardTestPod(t, pool, "idle")
	pool.Status.Revision = pod.Labels[labelPoolRevision]
	r := newRecycleGuardTestReconciler(pool, pod)
	allocator := NewMockAllocator(gomock.NewController(t))
	r.Allocator = allocator
	scheduleErr := errors.New("schedule failed")
	allocator.EXPECT().GetPoolAllocation(ctx, gomock.Any()).Return(map[string]string{}, nil).AnyTimes()
	allocator.EXPECT().Schedule(ctx, gomock.Any()).Return(nil, scheduleErr).Times(1)
	writes := 0
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			writes++
			return apierrors.NewConflict(sandboxv1alpha1.GroupVersion.WithResource("pools").GroupResource(), pool.Name, errors.New("stale"))
		},
	})
	result, err := r.reconcilePool(ctx, pool, nil, []*corev1.Pod{pod}, 1)
	require.ErrorIs(t, err, scheduleErr)
	require.Zero(t, result)
	require.Equal(t, 1, writes)
}

func TestPoolScheduleFailureAfterAllocationConflictSkipsStatus(t *testing.T) {
	ctx := context.Background()
	pool := stabilityTestPool(intstr.FromInt(1))
	pod := recycleGuardTestPod(t, pool, "idle")
	pool.Status.Revision = pod.Labels[labelPoolRevision]
	sandbox := terminatingPoolSandbox("tenant", pool.Name, nil)
	r := newRecycleGuardTestReconciler(pool, sandbox, pod)
	allocator := NewMockAllocator(gomock.NewController(t))
	r.Allocator = allocator
	conflict := apierrors.NewConflict(sandboxv1alpha1.GroupVersion.WithResource("batchsandboxes").GroupResource(), sandbox.Name, errors.New("stale"))
	scheduleErr := errors.New("schedule failed on retry")
	action := &algorithm.AllocAction{ToAllocate: map[string][]string{sandbox.Name: {pod.Name}}}
	// The retry can read allocations for eviction, but must not take a status
	// snapshot after an earlier attempt started syncing sandbox annotations.
	gomock.InOrder(
		allocator.EXPECT().GetPoolAllocation(ctx, gomock.Any()).Return(map[string]string{}, nil),
		allocator.EXPECT().Schedule(ctx, gomock.Any()).Return(action, nil),
		allocator.EXPECT().GetSandboxAllocation(ctx, sandbox).Return(nil, nil),
		allocator.EXPECT().SyncSandboxAllocation(ctx, sandbox, []string{pod.Name}).Return(conflict),
		allocator.EXPECT().GetPoolAllocation(ctx, gomock.Any()).Return(map[string]string{}, nil),
		allocator.EXPECT().Schedule(ctx, gomock.Any()).Return(nil, scheduleErr),
	)

	_, err := r.reconcilePool(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{pod}, 1)
	require.ErrorIs(t, err, scheduleErr)
	latest := &sandboxv1alpha1.Pool{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pool), latest))
	require.Equal(t, pool.Status, latest.Status)
}

// A Pool whose buffer died reports the finished pods as capacity: `total`
// stays at the old count and `available` cannot rise, which is exactly the
// status shape an operator sees when the pool stops refilling. Finished idle
// pods hold no capacity and must not count toward total/available/updated. A
// finished pod that is still allocated stays counted — it is owed to its
// sandbox until handback — so `allocated / total` remains a utilization
// fraction.
func TestUpdatePoolStatusExcludesFinishedIdlePodsButKeepsAllocatedOnes(t *testing.T) {
	now := time.Now()

	idleReady := stabilityTestPod("idle-ready", true, now)
	idleReady.Labels = map[string]string{labelPoolRevision: "rev-1"}

	allocatedReady := stabilityTestPod("allocated-ready", true, now)
	allocatedReady.Labels = map[string]string{labelPoolRevision: "rev-1"}

	evictedAllocated := stabilityTestPod("evicted-allocated", false, now)
	evictedAllocated.Status.Phase = corev1.PodFailed
	evictedAllocated.Status.Reason = "Evicted"
	evictedAllocated.Labels = map[string]string{labelPoolRevision: "rev-1"}

	evictedIdle := stabilityTestPod("evicted-idle", false, now)
	evictedIdle.Status.Phase = corev1.PodFailed
	evictedIdle.Status.Reason = "Evicted"
	evictedIdle.Labels = map[string]string{labelPoolRevision: "rev-1"}

	// A completed pod can keep a stale Ready condition; its phase still says
	// it can never serve another sandbox.
	succeeded := stabilityTestPod("succeeded", true, now)
	succeeded.Status.Phase = corev1.PodSucceeded

	pool := stabilityTestPool(intstr.FromInt(1))
	pool.Generation = 7
	pool.Spec.CapacitySpec.BufferMin = 1
	pool.Spec.CapacitySpec.BufferMax = 1

	r := stabilityTestReconciler(t, pool.DeepCopy())
	latest := &sandboxv1alpha1.Pool{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(pool), latest); err != nil {
		t.Fatal(err)
	}

	pods := []*corev1.Pod{idleReady, allocatedReady, evictedAllocated, evictedIdle, succeeded}
	allocation := map[string]string{
		allocatedReady.Name:   "sandbox-a",
		evictedAllocated.Name: "sandbox-b",
	}
	if err := r.updatePoolStatus(context.Background(), "rev-1", latest, pods, pods, allocation); err != nil {
		t.Fatal(err)
	}

	updated := &sandboxv1alpha1.Pool{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: pool.Name, Namespace: pool.Namespace}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Total != 3 {
		t.Fatalf("Status.Total = %d, want 3 (live pods plus the finished pod still allocated)", updated.Status.Total)
	}
	if updated.Status.Updated != 3 {
		t.Fatalf("Status.Updated = %d, want 3 (same pod population as Total)", updated.Status.Updated)
	}
	if updated.Status.Available != 1 {
		t.Fatalf("Status.Available = %d, want 1 (finished and allocated pods are not availability)", updated.Status.Available)
	}
	if updated.Status.Allocated != 2 {
		t.Fatalf("Status.Allocated = %d, want 2", updated.Status.Allocated)
	}
	if updated.Status.Total < updated.Status.Allocated {
		t.Fatalf("Status.Total (%d) < Status.Allocated (%d); allocated/total would exceed 1",
			updated.Status.Total, updated.Status.Allocated)
	}
}

// Graceful termination leaves a pod with a DeletionTimestamp while its phase
// is still Running, and the reconcile loop pre-filters such pods out of the
// list handed to updatePoolStatus. The allocator keeps the reservation until
// handback, so the pod must stay counted in Total (but not Updated) until it
// is released — otherwise Allocated could exceed Total and push the rebalance
// scorer's Allocated/Total ratio above 1 through the termination window.
func TestUpdatePoolStatusKeepsTerminatingAllocatedPodsInTotal(t *testing.T) {
	now := time.Now()

	live := stabilityTestPod("live-ready", true, now)
	live.Labels = map[string]string{labelPoolRevision: "rev-1"}

	terminatingAllocated := stabilityTestPod("terminating-allocated", true, now)
	terminatingAllocated.Labels = map[string]string{labelPoolRevision: "rev-1"}
	deletionTimestamp := metav1.Now()
	terminatingAllocated.DeletionTimestamp = &deletionTimestamp

	pool := stabilityTestPool(intstr.FromInt(1))
	pool.Generation = 7
	pool.Spec.CapacitySpec.BufferMin = 1
	pool.Spec.CapacitySpec.BufferMax = 1

	r := stabilityTestReconciler(t, pool.DeepCopy())
	latest := &sandboxv1alpha1.Pool{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(pool), latest); err != nil {
		t.Fatal(err)
	}

	// The reconcile loop drops the terminating pod before calling
	// updatePoolStatus, so it is absent from the slice here.
	pods := []*corev1.Pod{live}
	allocation := map[string]string{
		live.Name:                 "sandbox-a",
		terminatingAllocated.Name: "sandbox-b",
	}
	if err := r.updatePoolStatus(context.Background(), "rev-1", latest, pods, pods, allocation); err != nil {
		t.Fatal(err)
	}

	updated := &sandboxv1alpha1.Pool{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: pool.Name, Namespace: pool.Namespace}, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Total != 2 {
		t.Fatalf("Status.Total = %d, want 2 (live pod plus the terminating pod still allocated)", updated.Status.Total)
	}
	if updated.Status.Updated != 1 {
		t.Fatalf("Status.Updated = %d, want 1 (the terminating pod no longer counts as up-to-date capacity)", updated.Status.Updated)
	}
	if updated.Status.Allocated != 2 {
		t.Fatalf("Status.Allocated = %d, want 2", updated.Status.Allocated)
	}
	if updated.Status.Total < updated.Status.Allocated {
		t.Fatalf("Status.Total (%d) < Status.Allocated (%d); allocated/total would exceed 1",
			updated.Status.Total, updated.Status.Allocated)
	}
}
