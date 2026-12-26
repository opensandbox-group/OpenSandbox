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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	replica4 := int32(4)
	minAvailable2 := int32(2)
	minAvailable4 := int32(4)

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
		{
			name: "gang allocation deferred - other sandbox uses available pods",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "sbx1"},
						Spec: sandboxv1alpha1.BatchSandboxSpec{
							Replicas:         &replica4,
							AllocationPolicy: &sandboxv1alpha1.BatchSandboxAllocationPolicy{MinAvailable: &minAvailable4},
						},
					},
					{ObjectMeta: metav1.ObjectMeta{Name: "sbx2"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Replicas: &replica2}},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{}}, "sbx2": {Pods: []string{}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{"sbx2": {"pod1", "pod2"}},
				ToRelease:     map[string][]string{},
				PodSupplement: 4,
			},
		},
		{
			name: "gang allocation starts when enough pods are available",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod3"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod4"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "sbx1"},
						Spec: sandboxv1alpha1.BatchSandboxSpec{
							Replicas:         &replica4,
							AllocationPolicy: &sandboxv1alpha1.BatchSandboxAllocationPolicy{MinAvailable: &minAvailable4},
						},
					},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{"sbx1": {"pod1", "pod2", "pod3", "pod4"}},
				ToRelease:     map[string][]string{},
				PodSupplement: 0,
			},
		},
		{
			name: "gang allocation starts with partial pods once minAvailable is met",
			spec: &allocSpec{
				Pods: []*corev1.Pod{
					{ObjectMeta: metav1.ObjectMeta{Name: "pod1"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod2"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
					{ObjectMeta: metav1.ObjectMeta{Name: "pod3"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}},
				},
				Pool: &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool1"}},
				Sandboxes: []*sandboxv1alpha1.BatchSandbox{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "sbx1"},
						Spec: sandboxv1alpha1.BatchSandboxSpec{
							Replicas:         &replica4,
							AllocationPolicy: &sandboxv1alpha1.BatchSandboxAllocationPolicy{MinAvailable: &minAvailable2},
						},
					},
				},
			},
			poolAlloc:     &poolAllocation{PodAllocation: map[string]string{}},
			sandboxAllocs: map[string]*sandboxAllocation{"sbx1": {Pods: []string{}}},
			releases:      map[string]*allocationRelease{"sbx1": {Pods: []string{}}},
			released:      map[string]*allocationReleased{"sbx1": {Pods: []string{}}},
			wantAction: &algorithm.AllocAction{
				ToAllocate:    map[string][]string{"sbx1": {"pod1", "pod2", "pod3"}},
				ToRelease:     map[string][]string{},
				PodSupplement: 1,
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
	store.EXPECT().ReleaseAllocation(gomock.Any(), "ns1", "pool1", "sbx1", pods).Times(1)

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

type failingReleaseSyncer struct {
	allocationSyncer
	err error
}

func (s failingReleaseSyncer) GetRelease(context.Context, *sandboxv1alpha1.BatchSandbox) (*allocationRelease, error) {
	return nil, s.err
}

func TestSandboxRequestIsolatesWrappedReleaseErrors(t *testing.T) {
	sandbox := terminatingPoolSandbox("affected", "pool", nil)
	sandbox.Spec.Replicas = ptr.To(int32(1))
	for _, raw := range []string{"{", `{"pods":[42]}`} {
		t.Run(raw, func(t *testing.T) {
			var release allocationRelease
			err := json.Unmarshal([]byte(raw), &release)
			require.Error(t, err)
			allocator := &defaultAllocator{syncer: failingReleaseSyncer{
				allocationSyncer: &annoAllocationSyncer{},
				err:              fmt.Errorf("decode release: %w", err),
			}}
			request, err := allocator.getSandboxRequest(t.Context(), sandbox, nil)
			require.NoError(t, err)
			require.Zero(t, request.PodSupplement)
			require.Empty(t, request.ToRelease)
		})
	}
}

func TestScheduleIsolatesMalformedRelease(t *testing.T) {
	ctx := context.Background()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeNoop)
	held := recycleGuardTestPod(t, pool, "held")
	free := recycleGuardTestPod(t, pool, "free")
	affected := terminatingPoolSandbox("affected", pool.Name, nil)
	affected.Spec.Replicas = ptr.To(int32(3))
	affected.Annotations = map[string]string{
		annoAllocStatusKey:   `{"pods":["held","free"]}`,
		annoAllocReleasedKey: `{"pods":["free"]}`,
		annoAllocReleaseKey:  `{"pods":["held",42]}`,
	}
	healthy := terminatingPoolSandbox("healthy", pool.Name, nil)
	healthy.Spec.Replicas = ptr.To(int32(1))
	r := newRecycleGuardTestReconciler(pool, affected, healthy, held, free)
	spec := &allocSpec{
		Pool:      pool,
		Pods:      []*corev1.Pod{held, free},
		Sandboxes: []*sandboxv1alpha1.BatchSandbox{affected, healthy},
	}
	action, err := r.Allocator.Schedule(ctx, spec)
	require.NoError(t, err)
	require.Equal(t, map[string][]string{healthy.Name: {free.Name}}, action.ToAllocate)
	require.Empty(t, action.ToRelease)
	require.Zero(t, action.PodSupplement)

	for _, key := range []string{annoAllocStatusKey, annoAllocReleasedKey} {
		corrupt := affected.DeepCopy()
		corrupt.Annotations[key] = "{"
		_, err := r.Allocator.Schedule(ctx, &allocSpec{
			Pool: pool, Pods: spec.Pods, Sandboxes: []*sandboxv1alpha1.BatchSandbox{corrupt, healthy},
		})
		require.Error(t, err, "corrupt %s must still block scheduling", key)
	}

	// A missing reservation would let the healthy sandbox acquire the held Pod.
	r.Allocator.ReleasePodsAllocation(ctx, pool.Namespace, pool.Name, []string{held.Name})
	action, err = r.Allocator.Schedule(ctx, spec)
	require.Error(t, err)
	require.Nil(t, action)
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
			request, err := allocator.getSandboxRequest(context.Background(), sandbox, nil)
			if !assert.NoError(t, err) {
				return
			}
			assert.Zero(t, request.PodSupplement)
			assert.ElementsMatch(t, tc.want, request.ToRelease)
		})
	}
}

// A sandbox can release several pods over multiple rounds. Its cumulative
// released annotation still names pods that have since been handed to others.
func TestSyncSandboxReleased_PreservesReassignedPods(t *testing.T) {
	ctx := context.Background()
	pool := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}}
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "previous", Namespace: pool.Namespace},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name},
	}
	setSandboxAllocation(sandbox, sandboxAllocation{Pods: []string{"handed-off", "pending", "retained"}})
	c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(sandbox).Build()
	allocator := NewDefaultAllocator(c, c)
	_, err := allocator.GetPoolAllocation(ctx, pool)
	assert.NoError(t, err)
	assert.NoError(t, allocator.SyncSandboxReleased(ctx, sandbox, []string{"handed-off"}))
	current := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "current", Namespace: pool.Namespace},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name},
	}
	assert.NoError(t, c.Create(ctx, current))
	assert.NoError(t, allocator.SyncSandboxAllocation(ctx, current, []string{"handed-off"}))
	for i := 0; i < 2; i++ {
		assert.NoError(t, allocator.SyncSandboxReleased(ctx, sandbox, []string{"handed-off", "pending"}))
		allocation, err := allocator.GetPoolAllocation(ctx, pool)
		assert.NoError(t, err)
		assert.Equal(t, map[string]string{"handed-off": "current", "retained": "previous"}, allocation)
	}
}
