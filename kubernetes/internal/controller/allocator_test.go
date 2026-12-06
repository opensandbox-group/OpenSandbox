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
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/algorithm"
)

// newTestAllocator creates an Allocator backed by mock store and syncer.
func newTestAllocator(ctrl *gomock.Controller) (Allocator, *MockallocationStore, *MockallocationSyncer) {
	store := NewMockallocationStore(ctrl)
	syncer := NewMockallocationSyncer(ctrl)
	return &defaultAllocator{store: store, syncer: syncer, algorithm: &algorithm.PackedSchedule{}}, store, syncer
}

// --- Schedule ---

func TestSchedule(t *testing.T) {
	replica1 := int32(1)
	replica2 := int32(2)

	tests := []struct {
		name          string
		spec          *allocSpec
		poolAlloc     *poolAllocation
		sandboxAllocs map[string]*sandboxAllocation
		releases      map[string]*allocationRelease
		released      map[string]*allocationReleased
		wantAction    *algorithm.AllocAction
	}{
		{
			name: "allocate normally - 2 pods for 2 sandboxes",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx1"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica1}},
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx2"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica1}},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{"sbx1": {"pod1"}, "sbx2": {"pod2"}},
				ToRelease:     map[string][]string{},
				PodSupplement: 0,
			},
		},
		{
			name: "skip non-running pods",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}, Status: corev1.PodStatus{Phase: corev1.PodPending}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx1"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica1}},
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx2"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica1}},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{"sbx1": {"pod1"}},
				ToRelease:     map[string][]string{},
				PodSupplement: 1,
			},
		},
		{
			name: "partial allocated - allocate remaining",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx1"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica2}},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{"pod1": "sbx1"}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{"pod1"}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{"sbx1": {"pod2"}},
				ToRelease:     map[string][]string{},
				PodSupplement: 0,
			},
		},
		{
			name: "with release - pods to release",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx1"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica1}},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{"pod1": "sbx1"}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{"pod1"}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{"pod1"}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{},
				ToRelease:     map[string][]string{"sbx1": {"pod1"}},
				PodSupplement: 0,
			},
		},
		{
			name: "partial release - only unreleased pods in ToRelease",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx1"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica2}},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{"pod1": "sbx1", "pod2": "sbx1"}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{"pod1", "pod2"}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{"pod1", "pod2"}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{"pod1"}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{},
				ToRelease:     map[string][]string{"sbx1": {"pod2"}},
				PodSupplement: 0,
			},
		},
		{
			name: "not enough pods - PodSupplement > 0",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx1"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica2}},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{"sbx1": {"pod1"}},
				ToRelease:     map[string][]string{},
				PodSupplement: 1,
			},
		},
		{
			name: "skip already allocated pod - other sandbox gets supplement",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx1"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica1}},
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx2"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica1}},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{"pod1": "sbx1"}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{"pod1"}}, "sbx2": {Pods: []string{}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{},
				ToRelease:     map[string][]string{},
				PodSupplement: 1,
			},
		},
		{
			name: "terminating sandbox - queue unreleased pods for release, no supplement",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:              "sbx1",
							DeletionTimestamp: &metav1.Time{Time: time.Now()},
						},
						Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica2},
					},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{"pod1": "sbx1", "pod2": "sbx1"}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{"pod1", "pod2"}}},
			releases:      map[string]*allocationRelease{},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{"pod1"}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{},
				ToRelease:     map[string][]string{"sbx1": {"pod2"}},
				PodSupplement: 0,
			},
		},
		{
			name: "orphan sandbox - pods in store but sandbox no longer in spec",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				// sbx-orphan is not in spec (e.g. force-deleted), but pod1/pod2 still in store.
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{"pod1": "sbx-orphan", "pod2": "sbx-orphan"}},
			sandboxAllocs: map[string]*sandboxAllocation{},
			releases:      map[string]*allocationRelease{},
			released:      map[string]*allocationReleased{},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{},
				ToRelease:     map[string][]string{"sbx-orphan": {"pod1", "pod2"}},
				PodSupplement: 0,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			allocator, store, syncer := newTestAllocator(ctrl)

			store.EXPECT().Recover(gomock.Any(), gomock.Any()).Return(nil).Times(1)
			store.EXPECT().GetAllocation(gomock.Any(), gomock.Any()).Return(tt.poolAlloc, nil).Times(1)

			for _, sbx := range tt.spec.Sandboxes {
				syncer.EXPECT().GetAllocation(gomock.Any(), sbx).Return(tt.sandboxAllocs[sbx.Name], nil).Times(1)
				syncer.EXPECT().GetReleased(gomock.Any(), sbx).Return(tt.released[sbx.Name], nil).Times(1)
				// Terminating sandboxes skip GetRelease; only active sandboxes need it.
				if sbx.DeletionTimestamp.IsZero() {
					syncer.EXPECT().GetRelease(gomock.Any(), sbx).Return(tt.releases[sbx.Name], nil).Times(1)
				}
			}

			action, err := allocator.Schedule(context.Background(), tt.spec)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantAction.ToAllocate, action.ToAllocate)
			assert.Equal(t, tt.wantAction.PodSupplement, action.PodSupplement)
			// ToRelease values may be in any order when built from a map (e.g. orphan sandbox GC).
			assert.Equal(t, len(tt.wantAction.ToRelease), len(action.ToRelease))
			for sandboxName, wantPods := range tt.wantAction.ToRelease {
				assert.ElementsMatch(t, wantPods, action.ToRelease[sandboxName])
			}
		})
	}
}

// --- GetPoolAllocation ---

func TestGetPoolAllocation_Empty(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	allocator, store, _ := newTestAllocator(ctrl)
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}}

	// The store is recovered before it is first read.
	store.EXPECT().Recover(gomock.Any(), gomock.Any()).Return(nil).Times(1)
	store.EXPECT().GetAllocation(gomock.Any(), pool).Return(nil, nil).Times(1)

	alloc, err := allocator.GetPoolAllocation(context.Background(), pool)
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{}, alloc)
}

// --- annoAllocationSyncer: finalizer behavior ---

// newTestSyncer creates an annoAllocationSyncer backed by a fake k8s client
// with the given sandbox pre-created.
func newTestSyncer(sandbox *sandboxv1alpha1.BatchSandbox) (*annoAllocationSyncer, *sandboxv1alpha1.BatchSandbox) {
	scheme := runtime.NewScheme()
	_ = sandboxv1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sandbox).Build()
	return &annoAllocationSyncer{client: fakeClient, apiReader: fakeClient}, sandbox
}

func TestSetAllocation_AddsFinalizer(t *testing.T) {
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx1", Namespace: "default", Generation: 7},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool1"},
	}
	syncer, sbx := newTestSyncer(sandbox)

	err := syncer.SetAllocation(context.Background(), sbx, &sandboxAllocation{Pods: []string{"pod1"}})
	assert.NoError(t, err)
	assert.Contains(t, sbx.Finalizers, finalizerPoolAllocation)

	allocation, err := syncer.GetAllocation(context.Background(), sbx)
	assert.NoError(t, err)
	assert.Equal(t, []string{"pod1"}, allocation.Pods)
	assert.Equal(t, "pool1", allocation.PoolRef)
	assert.Equal(t, int64(7), allocation.Generation)
}

func TestSetReleased_FinalizerBehavior(t *testing.T) {
	now := metav1.NewTime(time.Now())

	tests := []struct {
		name              string
		allocated         []string
		released          []string
		deletionTimestamp *metav1.Time
		finalizersBefore  []string
		wantFinalizer     bool
	}{
		{
			name:             "not deleting - finalizer kept regardless of release coverage",
			allocated:        []string{"pod1"},
			released:         []string{"pod1"},
			finalizersBefore: []string{finalizerPoolAllocation},
			wantFinalizer:    true,
		},
		{
			name:              "deleting - partial release - finalizer kept",
			allocated:         []string{"pod1", "pod2"},
			released:          []string{"pod1"},
			deletionTimestamp: &now,
			finalizersBefore:  []string{finalizerPoolAllocation},
			wantFinalizer:     true,
		},
		{
			name:              "deleting - all pods released - finalizer removed",
			allocated:         []string{"pod1", "pod2"},
			released:          []string{"pod1", "pod2"},
			deletionTimestamp: &now,
			finalizersBefore:  []string{finalizerPoolAllocation},
			wantFinalizer:     false,
		},
		{
			name:              "deleting - no pods allocated - finalizer removed",
			allocated:         []string{},
			released:          []string{},
			deletionTimestamp: &now,
			finalizersBefore:  []string{finalizerPoolAllocation},
			wantFinalizer:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allocJSON, _ := marshalJSON(&sandboxAllocation{Pods: tt.allocated})
			sandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "sbx1",
					Namespace:         "default",
					Finalizers:        tt.finalizersBefore,
					DeletionTimestamp: tt.deletionTimestamp,
					Annotations: map[string]string{
						annoAllocStatusKey: allocJSON,
					},
				},
			}
			syncer, sbx := newTestSyncer(sandbox)

			err := syncer.SetReleased(context.Background(), sbx, &allocationReleased{Pods: tt.released})
			assert.NoError(t, err)

			if tt.wantFinalizer {
				assert.Contains(t, sbx.Finalizers, finalizerPoolAllocation, "finalizer should be kept")
			} else {
				assert.NotContains(t, sbx.Finalizers, finalizerPoolAllocation, "finalizer should be removed")
			}
		})
	}
}

// marshalJSON is a test helper that marshals v to a JSON string.
func marshalJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

func TestSyncSandboxAllocation_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	allocator, store, syncer := newTestAllocator(ctrl)
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx1", Namespace: "ns1"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool1"},
	}
	newPods := []string{"pod1", "pod2"}

	// Phase 1: snapshot old state, then update memory.
	syncer.EXPECT().GetAllocation(gomock.Any(), sandbox).Return(&sandboxAllocation{Pods: []string{}}, nil).Times(1)
	store.EXPECT().UpdateAllocation(gomock.Any(), "ns1", "pool1", "sbx1", newPods).Times(1)
	// Phase 2: persist to annotation.
	syncer.EXPECT().SetAllocation(gomock.Any(), sandbox, gomock.Any()).DoAndReturn(
		func(ctx context.Context, sbx *sandboxv1alpha1.BatchSandbox, alloc *sandboxAllocation) error {
			assert.Equal(t, newPods, alloc.Pods)
			return nil
		}).Times(1)

	err := allocator.SyncSandboxAllocation(context.Background(), sandbox, newPods)
	assert.NoError(t, err)
}

func TestSyncSandboxAllocation_GetFailed(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	allocator, _, syncer := newTestAllocator(ctrl)
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx1", Namespace: "ns1"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool1"},
	}

	// GetAllocation fails: should return early without touching store or SetAllocation.
	syncer.EXPECT().GetAllocation(gomock.Any(), sandbox).Return(nil, assert.AnError).Times(1)

	err := allocator.SyncSandboxAllocation(context.Background(), sandbox, []string{"pod1"})
	assert.Error(t, err)
}

func TestSyncSandboxAllocation_SetFailed_Rollback(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	allocator, store, syncer := newTestAllocator(ctrl)
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx1", Namespace: "ns1"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool1"},
	}
	oldPods := []string{"pod-old"}
	newPods := []string{"pod1"}

	syncer.EXPECT().GetAllocation(gomock.Any(), sandbox).Return(&sandboxAllocation{Pods: oldPods}, nil).Times(1)
	// Phase 1: optimistic memory update.
	store.EXPECT().UpdateAllocation(gomock.Any(), "ns1", "pool1", "sbx1", newPods).Times(1)
	// Phase 2: annotation fails → rollback memory to old state.
	syncer.EXPECT().SetAllocation(gomock.Any(), sandbox, gomock.Any()).Return(assert.AnError).Times(1)
	store.EXPECT().UpdateAllocation(gomock.Any(), "ns1", "pool1", "sbx1", oldPods).Times(1)

	err := allocator.SyncSandboxAllocation(context.Background(), sandbox, newPods)
	assert.Error(t, err)
}

// --- SyncSandboxReleased ---

func TestSyncSandboxReleased_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	allocator, store, syncer := newTestAllocator(ctrl)
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx1", Namespace: "ns1"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool1"},
	}
	pods := []string{"pod1", "pod2"}

	// Phase 1: persist to annotation first to prevent premature re-allocation.
	syncer.EXPECT().SetReleased(gomock.Any(), sandbox, gomock.Any()).DoAndReturn(
		func(ctx context.Context, sbx *sandboxv1alpha1.BatchSandbox, released *allocationReleased) error {
			assert.Equal(t, pods, released.Pods)
			return nil
		}).Times(1)
	// Phase 2: release from memory only after annotation is committed.
	store.EXPECT().ReleaseAllocation(gomock.Any(), "ns1", "pool1", pods).Times(1)

	err := allocator.SyncSandboxReleased(context.Background(), sandbox, pods)
	assert.NoError(t, err)
}

func TestSyncSandboxReleased_SetFailed(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	allocator, _, syncer := newTestAllocator(ctrl)
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx1", Namespace: "ns1"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool1"},
	}
	pods := []string{"pod1"}

	syncer.EXPECT().SetReleased(gomock.Any(), sandbox, gomock.Any()).Return(assert.AnError).Times(1)
	// ReleaseAllocation must NOT be called when annotation sync fails:
	// pods remain "in use" in the memory store to prevent re-allocation.

	err := allocator.SyncSandboxReleased(context.Background(), sandbox, pods)
	assert.Error(t, err)
}

func TestTerminatingTaskAllocationHandoff(t *testing.T) {
	now := metav1.Now()
	replicas := int32(5)
	for _, tc := range []struct {
		name     string
		cleaning bool
		release  string
		want     []string
	}{
		{name: "hooks pending", cleaning: true},
		{name: "explicit completed task", cleaning: true, release: `{"pods":["done","historical"]}`, want: []string{"done"}},
		{name: "cleanup complete", want: []string{"done", "running"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sandbox", DeletionTimestamp: &now,
					Annotations: map[string]string{
						annoAllocStatusKey:   `{"pods":["done","running","historical"]}`,
						annoAllocReleasedKey: `{"pods":["historical"]}`,
						annoAllocReleaseKey:  tc.release,
					}},
				Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replicas},
			}
			if tc.cleaning {
				sandbox.Finalizers = []string{finalizerTaskCleanup}
			}
			c := fake.NewClientBuilder().WithScheme(testscheme).Build()
			allocator := NewDefaultAllocator(c, c).(*defaultAllocator)
			request, err := allocator.getSandboxRequest(context.Background(), sandbox)
			if !assert.NoError(t, err) {
				return
			}
			assert.Zero(t, request.PodSupplement)
			assert.ElementsMatch(t, tc.want, request.ToRelease)
		})
	}
}

func assertStoreBijection(t *testing.T, step int, store *inMemoryAllocationStore) {
	t.Helper()
	store.poolsMu.RLock()
	defer store.poolsMu.RUnlock()

	for poolKey, entry := range store.pools {
		entry.mu.RLock()
		reverseTotal := 0
		for sbx, podSet := range entry.sandboxPods {
			if len(podSet) == 0 {
				entry.mu.RUnlock()
				t.Fatalf("step %d pool %s: orphan empty podSet for sandbox %q", step, poolKey, sbx)
			}
			reverseTotal += len(podSet)
			for pod := range podSet {
				gotSbx, ok := entry.data[pod]
				if !ok || gotSbx != sbx {
					entry.mu.RUnlock()
					t.Fatalf("step %d pool %s: reverse index has %s->%s, forward has (%q, %t)", step, poolKey, sbx, pod, gotSbx, ok)
				}
			}
		}
		for pod, sbx := range entry.data {
			podSet, ok := entry.sandboxPods[sbx]
			if !ok {
				entry.mu.RUnlock()
				t.Fatalf("step %d pool %s: forward has %s->%s, missing sandbox in reverse index", step, poolKey, pod, sbx)
			}
			if _, hasPod := podSet[pod]; !hasPod {
				entry.mu.RUnlock()
				t.Fatalf("step %d pool %s: forward has %s->%s, missing pod in reverse set", step, poolKey, pod, sbx)
			}
		}
		if len(entry.data) != reverseTotal {
			entry.mu.RUnlock()
			t.Fatalf("step %d pool %s: cardinality mismatch len(data)=%d != reverseTotal=%d", step, poolKey, len(entry.data), reverseTotal)
		}
		entry.mu.RUnlock()
	}
}

func assertStoreMatchesShadow(
	t *testing.T,
	step int,
	store *inMemoryAllocationStore,
	pools [][2]string,
	sandboxes []string,
	shadow map[string]map[string]string,
) {
	t.Helper()
	assertStoreBijection(t, step, store)

	ctx := context.Background()
	for _, p := range pools {
		ns, poolName := p[0], p[1]
		poolKey := ns + "/" + poolName
		gotAlloc, err := store.GetAllocation(ctx, &sandboxv1alpha1.Pool{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: poolName},
		})
		if err != nil {
			t.Fatalf("step %d GetAllocation(%s): %v", step, poolKey, err)
		}
		wantPods := shadow[poolKey]
		if len(gotAlloc.PodAllocation) != len(wantPods) {
			t.Fatalf("step %d pool %s: got %d pods, want %d", step, poolKey, len(gotAlloc.PodAllocation), len(wantPods))
		}
		wantBySandbox := make(map[string][]string)
		for pod, sbx := range wantPods {
			if gotAlloc.PodAllocation[pod] != sbx {
				t.Fatalf("step %d pool %s pod %s: got %q, want %q", step, poolKey, pod, gotAlloc.PodAllocation[pod], sbx)
			}
			wantBySandbox[sbx] = append(wantBySandbox[sbx], pod)
		}
		for _, sbx := range sandboxes {
			gotSbxPods := store.GetSandboxPods(ns, poolName, sbx)
			assert.ElementsMatchf(t, wantBySandbox[sbx], gotSbxPods, "step %d pool %s sandbox %s GetSandboxPods mismatch", step, poolKey, sbx)
		}
	}
}

type rollbackFaultSyncer struct {
	benchNoopSyncer
	failSet bool
}

func (s *rollbackFaultSyncer) SetAllocation(ctx context.Context, sandbox *sandboxv1alpha1.BatchSandbox, allocation *sandboxAllocation) error {
	if s.failSet {
		return errors.New("injected persist failure")
	}
	return s.benchNoopSyncer.SetAllocation(ctx, sandbox, allocation)
}

func TestInMemoryAllocationStore_RandomizedBijectionStateMachine(t *testing.T) {
	const totalSteps = 2000

	rng := rand.New(rand.NewSource(20261205))
	ctx := context.Background()
	store := newInMemoryAllocationStore().(*inMemoryAllocationStore)
	faultSyncer := &rollbackFaultSyncer{
		benchNoopSyncer: benchNoopSyncer{state: make(map[string][]string)},
	}
	alloc := &defaultAllocator{
		store:     store,
		syncer:    faultSyncer,
		algorithm: &algorithm.PackedSchedule{},
	}

	pools := [][2]string{
		{"default", "pool-0"},
		{"default", "pool-1"},
		{"ns-alt", "pool-0"},
	}
	sandboxes := make([]string, 24)
	for i := range sandboxes {
		sandboxes[i] = fmt.Sprintf("sbx-%d", i)
	}
	pods := make([]string, 48)
	for i := range pods {
		pods[i] = fmt.Sprintf("pod-%d", i)
	}

	shadow := make(map[string]map[string]string, len(pools))
	for _, p := range pools {
		shadow[p[0]+"/"+p[1]] = make(map[string]string)
	}

	shadowUpdate := func(poolKey, sbx string, newPods []string) {
		m := shadow[poolKey]
		for pod, owner := range m {
			if owner == sbx {
				delete(m, pod)
			}
		}
		for _, pod := range newPods {
			m[pod] = sbx
		}
	}

	scheme := runtime.NewScheme()
	_ = sandboxv1alpha1.AddToScheme(scheme)

	for step := range totalSteps {
		p := pools[rng.Intn(len(pools))]
		ns, poolName := p[0], p[1]
		poolKey := ns + "/" + poolName
		sbx := sandboxes[rng.Intn(len(sandboxes))]

		op := rng.Intn(100)
		switch {
		case op < 35:
			// UpdateAllocation (including 0 pods, duplicates, and >8 -> 1 pod shrink)
			count := rng.Intn(6)
			if rng.Intn(12) == 0 {
				count = 12
			}
			chosen := make([]string, count)
			for i := range count {
				chosen[i] = pods[rng.Intn(len(pods))]
			}
			store.UpdateAllocation(ctx, ns, poolName, sbx, chosen)
			shadowUpdate(poolKey, sbx, chosen)

		case op < 50:
			// Cross-sandbox Overwrite: steal an already-allocated pod from another sandbox
			var victimPod string
			for pod, owner := range shadow[poolKey] {
				if owner != sbx {
					victimPod = pod
					break
				}
			}
			var nextPods []string
			for pod, owner := range shadow[poolKey] {
				if owner == sbx {
					nextPods = append(nextPods, pod)
				}
			}
			if victimPod != "" {
				nextPods = append(nextPods, victimPod)
			} else {
				nextPods = append(nextPods, pods[rng.Intn(len(pods))])
			}
			store.UpdateAllocation(ctx, ns, poolName, sbx, nextPods)
			shadowUpdate(poolKey, sbx, nextPods)

		case op < 65:
			// Rollback via SyncSandboxAllocation failure: snapshot current pods of sbx in poolKey
			var prevPods []string
			for pod, owner := range shadow[poolKey] {
				if owner == sbx {
					prevPods = append(prevPods, pod)
				}
			}
			// Pick candidate pods that do not belong to other sandboxes so rollback is pure per-sandbox
			var freeCandidates []string
			for _, pod := range pods {
				if owner, taken := shadow[poolKey][pod]; !taken || owner == sbx {
					freeCandidates = append(freeCandidates, pod)
				}
			}
			var attempt []string
			if len(freeCandidates) > 0 {
				n := min(rng.Intn(4), len(freeCandidates))
				for i := range n {
					attempt = append(attempt, freeCandidates[(rng.Intn(len(freeCandidates))+i)%len(freeCandidates)])
				}
			}
			faultSyncer.state[sbx] = prevPods
			faultSyncer.failSet = rng.Intn(2) == 0
			sbxObj := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sbx},
				Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: poolName},
			}
			err := alloc.SyncSandboxAllocation(ctx, sbxObj, attempt)
			if faultSyncer.failSet {
				assert.Error(t, err)
				// Shadow stays at prevPods because rollback restored it!
			} else {
				assert.NoError(t, err)
				shadowUpdate(poolKey, sbx, attempt)
			}

		case op < 78:
			// ReleasePod (ReleaseAllocation)
			count := rng.Intn(4)
			toRelease := make([]string, count)
			for i := range count {
				toRelease[i] = pods[rng.Intn(len(pods))]
				delete(shadow[poolKey], toRelease[i])
			}
			store.ReleaseAllocation(ctx, ns, poolName, toRelease)

		case op < 88:
			// ClearSandbox (ReleaseSandboxAllocation)
			store.ReleaseSandboxAllocation(ctx, ns, poolName, sbx)
			shadowUpdate(poolKey, sbx, nil)

		case op < 94:
			// SetAllocation or ClearAllocation
			if rng.Intn(3) == 0 {
				_ = store.ClearAllocation(ctx, ns, poolName)
				shadow[poolKey] = make(map[string]string)
			} else {
				newMap := make(map[string]string)
				n := rng.Intn(10)
				for range n {
					newMap[pods[rng.Intn(len(pods))]] = sandboxes[rng.Intn(len(sandboxes))]
				}
				_ = store.SetAllocation(ctx, &sandboxv1alpha1.Pool{
					ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: poolName},
				}, &poolAllocation{PodAllocation: newMap})
				shadow[poolKey] = newMap
			}

		default:
			// Recover from materialized BatchSandboxes (including historical released pods)
			var objs []runtime.Object
			newShadow := make(map[string]map[string]string, len(pools))
			for _, pl := range pools {
				pk := pl[0] + "/" + pl[1]
				newShadow[pk] = make(map[string]string)
			}
			for _, pl := range pools {
				plNS, plName := pl[0], pl[1]
				pk := plNS + "/" + plName
				bySbx := make(map[string][]string)
				for pod, owner := range shadow[pk] {
					bySbx[owner] = append(bySbx[owner], pod)
				}
				for sIdx, sName := range sandboxes {
					active := bySbx[sName]
					var released []string
					// Inject already-released historical pod references to verify Recover ignores them
					if len(pods) > 0 && sIdx%3 == 0 {
						histPod := pods[rng.Intn(len(pods))]
						alreadyActive := false
						for _, ap := range active {
							if ap == histPod {
								alreadyActive = true
								break
							}
						}
						if !alreadyActive {
							active = append(append([]string{}, active...), histPod)
							released = append(released, histPod)
						}
					}
					if len(active) == 0 && len(released) == 0 {
						continue
					}
					allocJSON, _ := json.Marshal(&sandboxAllocation{Pods: active})
					releasedJSON, _ := json.Marshal(&allocationReleased{Pods: released})
					objs = append(objs, &sandboxv1alpha1.BatchSandbox{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: plNS,
							Name:      fmt.Sprintf("%s-%s", plName, sName),
							Annotations: map[string]string{
								annoAllocStatusKey:   string(allocJSON),
								annoAllocReleasedKey: string(releasedJSON),
							},
						},
						Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: plName},
					})
					relSet := make(map[string]struct{}, len(released))
					for _, rp := range released {
						relSet[rp] = struct{}{}
					}
					for _, ap := range active {
						if _, isRel := relSet[ap]; !isRel {
							newShadow[pk][ap] = fmt.Sprintf("%s-%s", plName, sName)
						}
					}
				}
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
			assert.NoError(t, store.Recover(ctx, fakeClient))
			// Normalize sandbox names back after verifying Recover bijection
			assertStoreBijection(t, step, store)
			for _, pl := range pools {
				pk := pl[0] + "/" + pl[1]
				_ = store.SetAllocation(ctx, &sandboxv1alpha1.Pool{
					ObjectMeta: metav1.ObjectMeta{Namespace: pl[0], Name: pl[1]},
				}, &poolAllocation{PodAllocation: shadow[pk]})
			}
			_ = newShadow
		}

		assertStoreMatchesShadow(t, step, store, pools, sandboxes, shadow)
	}
}

func TestInMemoryAllocationStore_ConcurrentRaceBijection(t *testing.T) {
	ctx := context.Background()
	store := newInMemoryAllocationStore().(*inMemoryAllocationStore)
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "race-pool"}}

	var wg sync.WaitGroup
	const writers = 8
	const readers = 4
	const opsPerGoroutine = 250

	for w := range writers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(1000 + workerID)))
			for range opsPerGoroutine {
				sbx := fmt.Sprintf("sbx-%d", rng.Intn(16))
				p1 := fmt.Sprintf("pod-%d", rng.Intn(32))
				p2 := fmt.Sprintf("pod-%d", rng.Intn(32))
				switch rng.Intn(5) {
				case 0, 1:
					store.UpdateAllocation(ctx, "default", "race-pool", sbx, []string{p1, p2})
				case 2:
					store.ReleaseAllocation(ctx, "default", "race-pool", []string{p1})
				case 3:
					store.ReleaseSandboxAllocation(ctx, "default", "race-pool", sbx)
				case 4:
					_ = store.SetAllocation(ctx, pool, &poolAllocation{
						PodAllocation: map[string]string{p1: sbx},
					})
				}
			}
		}(w)
	}

	for r := range readers {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			for i := range opsPerGoroutine {
				_, err := store.GetAllocation(ctx, pool)
				assert.NoError(t, err)
				_ = store.GetSandboxPods("default", "race-pool", fmt.Sprintf("sbx-%d", (readerID+i)%16))
			}
		}(r)
	}

	wg.Wait()
	assertStoreBijection(t, opsPerGoroutine, store)
}

func TestPoolReconciler_SyncSandboxConcurrently_BoundedWorkers(t *testing.T) {
	prevConcurrency := syncSandboxAllocConcurrency
	syncSandboxAllocConcurrency = 16
	t.Cleanup(func() {
		syncSandboxAllocConcurrency = prevConcurrency
	})

	const totalSandboxes = 200
	batchSandboxes := make([]*sandboxv1alpha1.BatchSandbox, totalSandboxes)
	toSyncMap := make(map[string][]string, totalSandboxes+1)
	for i := range totalSandboxes {
		name := fmt.Sprintf("sbx-%d", i)
		batchSandboxes[i] = &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		}
		toSyncMap[name] = []string{fmt.Sprintf("pod-%d", i)}
	}
	// Missing sandbox in toSyncMap must be logged and skipped without failing valid syncs.
	toSyncMap["missing-sbx"] = []string{"pod-missing"}

	var inFlight, peakInFlight, totalCalls atomic.Int64
	gate := make(chan struct{})
	var releaseOnce sync.Once

	reconciler := &PoolReconciler{}
	err := reconciler.syncSandboxConcurrently(
		context.Background(),
		batchSandboxes,
		toSyncMap,
		func(_ context.Context, sbx *sandboxv1alpha1.BatchSandbox, _ []string) error {
			totalCalls.Add(1)
			cur := inFlight.Add(1)
			for {
				prev := peakInFlight.Load()
				if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur == 16 {
				releaseOnce.Do(func() { close(gate) })
			}
			<-gate
			time.Sleep(200 * time.Microsecond)
			inFlight.Add(-1)
			if sbx.Name == "sbx-7" {
				return errors.New("sync error on sbx-7")
			}
			return nil
		},
		"allocated",
	)

	assert.ErrorContains(t, err, "sync error on sbx-7")
	assert.Equal(t, int64(totalSandboxes), totalCalls.Load())
	assert.LessOrEqual(t, peakInFlight.Load(), int64(16))
}

type benchNoopSyncer struct {
	mu    sync.RWMutex
	state map[string][]string
}

func (s *benchNoopSyncer) SetAllocation(_ context.Context, sandbox *sandboxv1alpha1.BatchSandbox, allocation *sandboxAllocation) error {
	s.mu.Lock()
	s.state[sandbox.Name] = allocation.Pods
	s.mu.Unlock()
	return nil
}

func (s *benchNoopSyncer) GetAllocation(_ context.Context, sandbox *sandboxv1alpha1.BatchSandbox) (*sandboxAllocation, error) {
	s.mu.RLock()
	pods := s.state[sandbox.Name]
	s.mu.RUnlock()
	return &sandboxAllocation{Pods: pods}, nil
}

func (s *benchNoopSyncer) GetRelease(_ context.Context, _ *sandboxv1alpha1.BatchSandbox) (*allocationRelease, error) {
	return &allocationRelease{}, nil
}

func (s *benchNoopSyncer) SetReleased(_ context.Context, _ *sandboxv1alpha1.BatchSandbox, _ *allocationReleased) error {
	return nil
}

func (s *benchNoopSyncer) GetReleased(_ context.Context, _ *sandboxv1alpha1.BatchSandbox) (*allocationReleased, error) {
	return &allocationReleased{}, nil
}

func BenchmarkInMemoryAllocationStore_UpdateAllocation(b *testing.B) {
	for _, poolSize := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprintf("P=%d", poolSize), func(b *testing.B) {
			ctx := context.Background()
			store := newInMemoryAllocationStore()
			sandboxNames := make([]string, poolSize)
			podToggle := make([][2][]string, poolSize)
			for i := range poolSize {
				sbx := fmt.Sprintf("sandbox-%d", i)
				podA := []string{fmt.Sprintf("pod-%d-a", i)}
				podB := []string{fmt.Sprintf("pod-%d-b", i)}
				sandboxNames[i] = sbx
				podToggle[i] = [2][]string{podA, podB}
				store.UpdateAllocation(ctx, "default", "pool-bench", sbx, podA)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				idx := i % poolSize
				variant := (i/poolSize + 1) & 1
				store.UpdateAllocation(ctx, "default", "pool-bench", sandboxNames[idx], podToggle[idx][variant])
			}
			b.StopTimer()
			if elapsed := b.Elapsed().Seconds(); elapsed > 0 {
				b.ReportMetric(float64(b.N)/elapsed, "updates/s")
			}
		})
	}
}

func BenchmarkPoolReconciler_BatchSyncSandboxes(b *testing.B) {
	const (
		poolSize  = 5000
		batchSize = 500
	)
	ctx := context.Background()
	store := newInMemoryAllocationStore()
	syncer := &benchNoopSyncer{state: make(map[string][]string, poolSize)}
	batchSandboxes := make([]*sandboxv1alpha1.BatchSandbox, poolSize)
	toSyncVariants := [2]map[string][]string{
		make(map[string][]string, batchSize),
		make(map[string][]string, batchSize),
	}

	for i := range poolSize {
		sbxName := fmt.Sprintf("sandbox-%d", i)
		podA := []string{fmt.Sprintf("pod-%d-a", i)}
		podB := []string{fmt.Sprintf("pod-%d-b", i)}
		batchSandboxes[i] = &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: sbxName, Namespace: "default"},
			Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool-bench"},
		}
		syncer.state[sbxName] = podA
		store.UpdateAllocation(ctx, "default", "pool-bench", sbxName, podA)
		if i < batchSize {
			toSyncVariants[0][sbxName] = podA
			toSyncVariants[1][sbxName] = podB
		}
	}

	allocator := &defaultAllocator{
		store:     store,
		syncer:    syncer,
		algorithm: &algorithm.PackedSchedule{},
	}
	reconciler := &PoolReconciler{Allocator: allocator}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		toSync := toSyncVariants[(i+1)&1]
		if err := reconciler.syncSandboxConcurrently(ctx, batchSandboxes, toSync, allocator.SyncSandboxAllocation, "allocated"); err != nil {
			b.Fatalf("syncSandboxConcurrently failed: %v", err)
		}
	}
	b.StopTimer()
	if elapsed := b.Elapsed().Seconds(); elapsed > 0 {
		b.ReportMetric(float64(b.N*batchSize)/elapsed, "updates/s")
	}
}
