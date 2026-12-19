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
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/algorithm"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	controllerutils "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/controller"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

func stabilityTestPod(name string, ready bool, created time.Time) *corev1.Pod {
	status := corev1.ConditionFalse
	phase := corev1.PodPending
	if ready {
		status = corev1.ConditionTrue
		phase = corev1.PodRunning
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(created),
		},
		Status: corev1.PodStatus{Phase: phase, Conditions: []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: status,
		}}},
	}
}

func stabilityTestPool(maxUnavailable intstr.IntOrString) *sandboxv1alpha1.Pool {
	return &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "pool-uid"},
		Spec: sandboxv1alpha1.PoolSpec{
			CapacitySpec: sandboxv1alpha1.CapacitySpec{
				PoolMin: 0, PoolMax: 100, BufferMin: 0, BufferMax: 0,
			},
			ScaleStrategy: &sandboxv1alpha1.ScaleStrategy{MaxUnavailable: &maxUnavailable},
		},
	}
}

func stabilityTestReconciler(t *testing.T, objects ...client.Object) *PoolReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sandboxv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return &PoolReconciler{
		Client: fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objects...).
			WithStatusSubresource(&sandboxv1alpha1.Pool{}).
			Build(),
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(20),
	}
}

func TestCountReadyIdlePods(t *testing.T) {
	now := time.Now()
	pods := []*corev1.Pod{
		stabilityTestPod("ready-idle", true, now),
		stabilityTestPod("pending-idle", false, now),
		stabilityTestPod("ready-allocated", true, now),
	}
	r := &PoolReconciler{}
	if got := r.countReadyIdlePods(pods, []string{"ready-idle", "pending-idle"}); got != 1 {
		t.Fatalf("countReadyIdlePods() = %d, want 1", got)
	}
}

func TestDesiredBufferCountUsesBandEdges(t *testing.T) {
	tests := []struct {
		name  string
		ready int32
		min   int32
		max   int32
		want  int32
	}{
		{name: "below minimum", ready: 0, min: 20, max: 100, want: 20},
		{name: "at minimum", ready: 20, min: 20, max: 100, want: 20},
		{name: "inside band", ready: 89, min: 20, max: 100, want: 89},
		{name: "at maximum", ready: 100, min: 20, max: 100, want: 100},
		{name: "above maximum", ready: 120, min: 20, max: 100, want: 100},
		{name: "zero capacity", ready: 0, min: 0, max: 0, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := desiredBufferCount(tt.ready, tt.min, tt.max); got != tt.want {
				t.Fatalf("desiredBufferCount(%d, %d, %d) = %d, want %d", tt.ready, tt.min, tt.max, got, tt.want)
			}
		})
	}
}

func TestPickPodsToDeleteLeastUsefulFirst(t *testing.T) {
	now := time.Now()
	pendingOld := stabilityTestPod("pending-old", false, now.Add(-4*time.Minute))
	pendingNew := stabilityTestPod("pending-new", false, now.Add(-time.Minute))
	readyOld := stabilityTestPod("ready-old", true, now.Add(-5*time.Minute))
	readyNew := stabilityTestPod("ready-new", true, now.Add(-2*time.Minute))
	terminating := stabilityTestPod("terminating", false, now)
	deletionTime := metav1.NewTime(now)
	terminating.DeletionTimestamp = &deletionTime

	r := &PoolReconciler{}
	got := r.pickPodsToDelete(
		[]*corev1.Pod{pendingOld, pendingNew, readyOld, readyNew, terminating},
		[]string{pendingOld.Name, pendingNew.Name, readyOld.Name, readyNew.Name, terminating.Name},
		[]string{readyNew.Name, readyNew.Name, terminating.Name},
		3,
	)

	want := []string{"ready-new", "pending-new", "pending-old", "ready-old"}
	if len(got) != len(want) {
		t.Fatalf("pickPodsToDelete() returned %d pods, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Name != want[i] {
			t.Errorf("pod[%d] = %q, want %q", i, got[i].Name, want[i])
		}
	}
}

func TestScalePoolPendingPodsCoverDesiredCapacity(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	now := time.Now()
	pods := []*corev1.Pod{
		stabilityTestPod("pending-1", false, now),
		stabilityTestPod("pending-2", false, now),
		stabilityTestPod("pending-3", false, now),
		stabilityTestPod("pending-4", false, now),
	}
	objects := make([]client.Object, 0, len(pods))
	idleNames := make([]string, 0, len(pods))
	for _, pod := range pods {
		objects = append(objects, pod)
		idleNames = append(idleNames, pod.Name)
	}
	r := stabilityTestReconciler(t, objects...)
	pool := stabilityTestPool(intstr.FromString("100%"))
	pool.Spec.CapacitySpec.BufferMin = 2
	pool.Spec.CapacitySpec.BufferMax = 4

	pending, err := r.scalePool(context.Background(), pool, &scaleArgs{
		pods: pods, totalPodCnt: 4, idlePods: idleNames, supplyCnt: 2,
	})
	if err != nil || pending {
		t.Fatalf("scalePool() = pending %v, error %v", pending, err)
	}

	var podList corev1.PodList
	if err := r.List(context.Background(), &podList); err != nil {
		t.Fatal(err)
	}
	if len(podList.Items) != 4 {
		t.Fatalf("pod count = %d, want 4; pending capacity should prevent repeated creation", len(podList.Items))
	}
}

func TestScalePoolCountsTerminatingPodsAgainstPoolMax(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	now := time.Now()
	active := []*corev1.Pod{
		stabilityTestPod("pending-1", false, now),
		stabilityTestPod("pending-2", false, now),
	}
	r := stabilityTestReconciler(t, active[0], active[1])
	pool := stabilityTestPool(intstr.FromString("100%"))
	pool.Spec.CapacitySpec.PoolMax = 3

	_, err := r.scalePool(context.Background(), pool, &scaleArgs{
		pods: active, totalPodCnt: 3, idlePods: []string{"pending-1", "pending-2"}, supplyCnt: 5,
	})
	if err != nil {
		t.Fatal(err)
	}

	var podList corev1.PodList
	if err := r.List(context.Background(), &podList); err != nil {
		t.Fatal(err)
	}
	if len(podList.Items) != 2 {
		t.Fatalf("active pod count = %d, want 2; terminating occupancy must block creation", len(podList.Items))
	}
}

func TestScalePoolScalesInDownToPoolMax(t *testing.T) {
	tests := []struct {
		name        string
		capacity    sandboxv1alpha1.CapacitySpec
		allocated   int // pods allocated to sandboxes, never deleted
		idle        int
		wantDeleted int
	}{
		{
			name:     "buffer above lowered pool max",
			capacity: sandboxv1alpha1.CapacitySpec{PoolMax: 2, BufferMin: 1, BufferMax: 4},
			idle:     4, wantDeleted: 2,
		},
		{
			name:     "pool min above pool max",
			capacity: sandboxv1alpha1.CapacitySpec{PoolMax: 2, PoolMin: 4, BufferMax: 4},
			idle:     4, wantDeleted: 2,
		},
		{
			name:      "allocated pods above pool max",
			capacity:  sandboxv1alpha1.CapacitySpec{PoolMax: 2, BufferMax: 4},
			allocated: 3, idle: 1, wantDeleted: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			poolScaleExpectations = expectations.NewScaleExpectations()
			t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

			now := time.Now()
			var pods []*corev1.Pod
			var objects []client.Object
			var idleNames []string
			for i := 0; i < tt.allocated+tt.idle; i++ {
				pod := stabilityTestPod("pod-"+string(rune('a'+i)), true, now.Add(time.Duration(i)*time.Second))
				pods = append(pods, pod)
				objects = append(objects, pod)
				if i >= tt.allocated {
					idleNames = append(idleNames, pod.Name)
				}
			}
			r := stabilityTestReconciler(t, objects...)
			pool := stabilityTestPool(intstr.FromString("100%"))
			pool.Spec.CapacitySpec = tt.capacity

			_, err := r.scalePool(context.Background(), pool, &scaleArgs{
				pods: pods, totalPodCnt: int32(len(pods)), allocatedCnt: int32(tt.allocated), idlePods: idleNames,
			})
			if err != nil {
				t.Fatal(err)
			}
			deleted := poolScaleExpectations.GetExpectations(controllerutils.GetControllerKey(pool))[expectations.Delete]
			if deleted.Len() != tt.wantDeleted {
				t.Fatalf("deleted %d pods %v, want %d", deleted.Len(), deleted.List(), tt.wantDeleted)
			}
			for _, name := range deleted.List() {
				if !slices.Contains(idleNames, name) {
					t.Fatalf("deleted allocated pod %s", name)
				}
			}
		})
	}
}

func TestScalePoolCountsPlannedDeletionsTowardPoolMax(t *testing.T) {
	tests := []struct {
		name      string
		idle      []string
		supplyCnt int32
	}{
		// A recycled pod is still listed as idle.
		{name: "recycle", idle: []string{"pod-a", "pod-b", "pod-c", "pod-d", "pod-e"}},
		// A rolling update takes its pod out of the idle list and asks for a
		// replacement.
		{name: "rolling update", idle: []string{"pod-b", "pod-c", "pod-d", "pod-e"}, supplyCnt: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			poolScaleExpectations = expectations.NewScaleExpectations()
			t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

			now := time.Now()
			var pods []*corev1.Pod
			var objects []client.Object
			for i := 0; i < 5; i++ {
				pod := stabilityTestPod("pod-"+string(rune('a'+i)), true, now.Add(time.Duration(i)*time.Second))
				pods = append(pods, pod)
				objects = append(objects, pod)
			}
			r := stabilityTestReconciler(t, objects...)
			pool := stabilityTestPool(intstr.FromString("100%"))
			pool.Spec.CapacitySpec = sandboxv1alpha1.CapacitySpec{PoolMax: 4, BufferMin: 4, BufferMax: 5}

			// Deleting the planned pod-a already brings the pool down to PoolMax.
			_, err := r.scalePool(context.Background(), pool, &scaleArgs{
				pods: pods, totalPodCnt: 5, idlePods: tt.idle, supplyCnt: tt.supplyCnt, toDeletePods: []string{"pod-a"},
			})
			if err != nil {
				t.Fatal(err)
			}
			deleted := poolScaleExpectations.GetExpectations(controllerutils.GetControllerKey(pool))[expectations.Delete]
			if deleted.Len() != 1 || !deleted.Has("pod-a") {
				t.Fatalf("deleted %v, want only the planned pod-a", deleted.List())
			}
		})
	}
}

func TestScalePoolLimitsDeleteBatch(t *testing.T) {
	tests := []struct {
		name           string
		maxUnavailable intstr.IntOrString
		poolMin        int32
		wantDeleted    int
	}{
		{name: "integer", maxUnavailable: intstr.FromInt(2), poolMin: 0, wantDeleted: 2},
		{name: "percentage", maxUnavailable: intstr.FromString("40%"), poolMin: 5, wantDeleted: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			poolScaleExpectations = expectations.NewScaleExpectations()
			t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

			now := time.Now()
			pods := make([]*corev1.Pod, 0, 10)
			objects := make([]client.Object, 0, 10)
			idleNames := make([]string, 0, 10)
			for i := 0; i < 10; i++ {
				pod := stabilityTestPod("pod-"+string(rune('a'+i)), false, now.Add(time.Duration(i)*time.Second))
				pods = append(pods, pod)
				objects = append(objects, pod)
				idleNames = append(idleNames, pod.Name)
			}
			r := stabilityTestReconciler(t, objects...)
			pool := stabilityTestPool(tt.maxUnavailable)
			pool.Spec.CapacitySpec.PoolMin = tt.poolMin

			_, err := r.scalePool(context.Background(), pool, &scaleArgs{
				pods: pods, totalPodCnt: 10, idlePods: idleNames,
			})
			if err != nil {
				t.Fatal(err)
			}
			deleteExpectations := poolScaleExpectations.GetExpectations(controllerutils.GetControllerKey(pool))[expectations.Delete]
			if deleteExpectations.Len() != tt.wantDeleted {
				t.Fatalf("delete expectations = %d, want %d", deleteExpectations.Len(), tt.wantDeleted)
			}
		})
	}
}

func TestObserveDeletedPodsCompletesDeleteBatch(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })
	controllerKey := "default/pool"
	poolScaleExpectations.ExpectScale(controllerKey, expectations.Delete, "gone")
	poolScaleExpectations.ExpectScale(controllerKey, expectations.Delete, "terminating")

	observeDeletedPods(controllerKey, map[string]struct{}{"terminating": {}})
	dirty := poolScaleExpectations.GetExpectations(controllerKey)[expectations.Delete]
	if dirty.Has("gone") || !dirty.Has("terminating") {
		t.Fatalf("unexpected remaining delete expectations: %v", dirty.List())
	}

	observeDeletedPods(controllerKey, map[string]struct{}{})
	if satisfied, _, _ := poolScaleExpectations.SatisfiedExpectations(controllerKey); !satisfied {
		t.Fatal("expected delete batch to be satisfied after all pods disappear")
	}
}

type deleteFailingClient struct {
	client.Client
}

func (c *deleteFailingClient) Delete(context.Context, client.Object, ...client.DeleteOption) error {
	return errors.New("delete failed")
}

func TestScalePoolRollsBackExpectationOnDeleteFailure(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	pod := stabilityTestPod("pod", false, time.Now())
	r := stabilityTestReconciler(t, pod)
	r.Client = &deleteFailingClient{Client: r.Client}
	pool := stabilityTestPool(intstr.FromInt(1))

	_, err := r.scalePool(context.Background(), pool, &scaleArgs{
		pods: []*corev1.Pod{pod}, totalPodCnt: 1, idlePods: []string{pod.Name},
	})
	if err == nil {
		t.Fatal("expected delete error")
	}
	if satisfied, _, dirty := poolScaleExpectations.SatisfiedExpectations(controllerutils.GetControllerKey(pool)); !satisfied {
		t.Fatalf("delete failure left stale expectation: %v", dirty)
	}
}

func TestScalePoolUnsatisfiedExpectationIsNotAnError(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })
	pool := stabilityTestPool(intstr.FromInt(1))
	poolScaleExpectations.ExpectScale(controllerutils.GetControllerKey(pool), expectations.Delete, "terminating")

	r := stabilityTestReconciler(t)
	pending, err := r.scalePool(context.Background(), pool, &scaleArgs{})
	if err != nil || !pending {
		t.Fatalf("scalePool() = pending %v, error %v; want a non-error retry", pending, err)
	}
}

type stabilityAllocator struct {
	*stubAllocator
}

func (a *stabilityAllocator) Schedule(context.Context, *allocSpec) (*algorithm.AllocAction, error) {
	return &algorithm.AllocAction{}, nil
}

func TestRecreatedPoolDoesNotWaitForOldPodCreate(t *testing.T) {
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })

	// Keep created Pods out of the cache to model informer lag without racing
	// the watch. Drive Reconcile explicitly so it never sees the deletion.
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:  testscheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {Label: labels.SelectorFromSet(labels.Set{"test.opensandbox.io/visible": "true"})},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, fieldindex.RegisterFieldIndexes(mgr.GetCache()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	require.True(t, mgr.GetCache().WaitForCacheSync(ctx))

	r := &PoolReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    testscheme,
		Recorder:  record.NewFakeRecorder(10),
		Allocator: NewDefaultAllocator(mgr.GetClient(), mgr.GetAPIReader()),
	}
	key := client.ObjectKey{Namespace: "default", Name: "recreated-pool"}
	req := ctrl.Request{NamespacedName: key}
	t.Cleanup(func() { poolScaleExpectations.DeleteExpectations(req.String()) })
	createPool := func() *sandboxv1alpha1.Pool {
		t.Helper()
		pool := &sandboxv1alpha1.Pool{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
			Spec: sandboxv1alpha1.PoolSpec{
				CapacitySpec: sandboxv1alpha1.CapacitySpec{PoolMax: 2, BufferMin: 1, BufferMax: 1},
				Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "busybox"}},
				}},
			},
		}
		require.NoError(t, r.Create(ctx, pool))
		require.Eventually(t, func() bool {
			var cached sandboxv1alpha1.Pool
			return r.Get(ctx, key, &cached) == nil && cached.UID == pool.UID
		}, 5*time.Second, 20*time.Millisecond)
		return pool
	}
	ownedPods := func(pool *sandboxv1alpha1.Pool) []string {
		t.Helper()
		var pods corev1.PodList
		require.NoError(t, r.APIReader.List(ctx, &pods, client.InNamespace(key.Namespace)))
		var names []string
		for i := range pods.Items {
			if metav1.IsControlledBy(&pods.Items[i], pool) {
				names = append(names, pods.Items[i].Name)
			}
		}
		return names
	}

	pool := createPool()
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Len(t, ownedPods(pool), 1)

	require.NoError(t, r.Delete(ctx, pool))
	replacement := createPool()
	require.NotEqual(t, pool.UID, replacement.UID)
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	created := ownedPods(replacement)
	require.Len(t, created, 1, "the replacement should start its own buffer immediately")

	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, defaultRetryTime, result.RequeueAfter)
	require.Equal(t, created, ownedPods(replacement), "the same UID must wait for its own pending create")
}

func TestReconcilePoolUpdatesStatusWhileScaleIsPending(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	pool := stabilityTestPool(intstr.FromInt(1))
	pool.Generation = 7
	r := stabilityTestReconciler(t, pool)
	r.Allocator = &stabilityAllocator{stubAllocator: &stubAllocator{podAllocation: map[string]string{}}}
	poolScaleExpectations.ExpectScale(controllerutils.GetControllerKey(pool), expectations.Delete, "terminating")

	result, err := r.reconcilePool(context.Background(), pool, nil, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter != defaultRetryTime {
		t.Fatalf("RequeueAfter = %v, want %v", result.RequeueAfter, defaultRetryTime)
	}

	updated := &sandboxv1alpha1.Pool{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(pool), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.ObservedGeneration != pool.Generation {
		t.Fatalf("ObservedGeneration = %d, want %d", updated.Status.ObservedGeneration, pool.Generation)
	}
}

// TestKeepBackfillableUpdateDeletes checks the gate on the template update's
// deletions: unready pods always go, ready pods only up to createRoom, and the
// order chosen by the update strategy is preserved.
func TestKeepBackfillableUpdateDeletes(t *testing.T) {
	now := time.Now()
	pods := []*corev1.Pod{
		stabilityTestPod("ready-1", true, now),
		stabilityTestPod("unready", false, now),
		stabilityTestPod("ready-2", true, now),
		stabilityTestPod("ready-3", true, now),
	}
	updateDeletePods := []string{"ready-1", "unready", "ready-2", "ready-3", "missing"}
	tests := []struct {
		name       string
		createRoom int32
		want       []string
	}{
		// No room: every ready pod waits; the unready pod and a name that is
		// no longer listed (pickPodsToDelete skips it) pass through.
		{name: "no room", createRoom: 0, want: []string{"unready", "missing"}},
		{name: "partial room", createRoom: 2, want: []string{"ready-1", "unready", "ready-2", "missing"}},
		{name: "enough room", createRoom: 5, want: updateDeletePods},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := keepBackfillableUpdateDeletes(podsByName(pods), updateDeletePods, tt.createRoom)
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Fatalf("keepBackfillableUpdateDeletes(room=%d) = %v, want %v", tt.createRoom, got, tt.want)
			}
		})
	}
}

// TestScalePoolGatesOnlyUpdateDeletes: with the scale-up rate limit used up
// (3 unready pods against maxUnavailable 3), the update's ready pod is kept,
// while the update's unready pod and the recycle handler's ready pod are still
// deleted.
func TestScalePoolGatesOnlyUpdateDeletes(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	now := time.Now()
	pods := []*corev1.Pod{
		stabilityTestPod("alloc-unready-1", false, now),
		stabilityTestPod("alloc-unready-2", false, now),
		stabilityTestPod("update-ready", true, now),
		stabilityTestPod("update-unready", false, now),
		stabilityTestPod("recycled-ready", true, now),
	}
	objects := make([]client.Object, 0, len(pods))
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	r := stabilityTestReconciler(t, objects...)
	pool := stabilityTestPool(intstr.FromInt(3))

	_, err := r.scalePool(context.Background(), pool, &scaleArgs{
		pods: pods, totalPodCnt: int32(len(pods)), allocatedCnt: 2, supplyCnt: 2,
		updateDeletePods: []string{"update-ready", "update-unready"},
		toDeletePods:     []string{"recycled-ready"},
	})
	if err != nil {
		t.Fatal(err)
	}
	remaining := map[string]bool{}
	var podList corev1.PodList
	if err := r.List(context.Background(), &podList); err != nil {
		t.Fatal(err)
	}
	for _, pod := range podList.Items {
		remaining[pod.Name] = true
	}
	if !remaining["update-ready"] {
		t.Error("update-ready was deleted although scale-up had no room to replace it")
	}
	if remaining["update-unready"] || remaining["recycled-ready"] {
		t.Errorf("ungated deletions did not happen, remaining pods: %v", remaining)
	}
}

// An evicted idle Pod is reaped separately. Counting it as starting would
// consume the only scale-up slot and wrongly defer the ready Pod's update.
func TestScalePoolEvictedIdlePodDoesNotBlockUpdate(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	now := time.Now()
	evicted := finishedTestPod("evicted", corev1.PodFailed, now)
	old := stabilityTestPod("old", true, now)
	current := stabilityTestPod("current", true, now)
	r := stabilityTestReconciler(t, evicted, old, current)
	pool := stabilityTestPool(intstr.FromInt(1))
	pool.Spec.CapacitySpec.BufferMax = 2

	// The update already removed old from the idle list and requested
	// one replacement. This leaves no ordinary scale-in to mask a missed update.
	_, err := r.scalePool(t.Context(), pool, &scaleArgs{
		pods: []*corev1.Pod{evicted, old, current}, totalPodCnt: 3,
		idlePods:         []string{evicted.Name, current.Name},
		updateDeletePods: []string{old.Name}, supplyCnt: 1,
	})
	require.NoError(t, err)
	var remaining corev1.PodList
	require.NoError(t, r.List(t.Context(), &remaining))
	require.Len(t, remaining.Items, 1)
	require.Equal(t, current.Name, remaining.Items[0].Name)
}

// updateRoundsRevision is the template revision the rollout tests move to;
// their pods start on "v1" (see makePod).
const updateRoundsRevision = "v2"

// runPoolUpdateRounds drives a template update the way reconcilePool does
// (update strategy Compute, then scalePool) for the given number of rounds
// against the fake client. Pods labeled allocated=true by makePod count as
// allocated. Between rounds it observes creates and deletes as Reconcile does,
// and with readyNew it marks newly created pods ready, standing in for the
// kubelet. It returns the idle pods afterwards: ready on the old revision,
// ready on the new revision, and still starting.
func runPoolUpdateRounds(t *testing.T, r *PoolReconciler, pool *sandboxv1alpha1.Pool, rounds int, readyNew bool) (readyOld, readyNewCnt, starting int) {
	t.Helper()
	ctx := context.Background()
	controllerKey := controllerutils.GetControllerKey(pool)
	listPods := func() []*corev1.Pod {
		var podList corev1.PodList
		if err := r.List(ctx, &podList); err != nil {
			t.Fatal(err)
		}
		pods := make([]*corev1.Pod, 0, len(podList.Items))
		for i := range podList.Items {
			pods = append(pods, &podList.Items[i])
		}
		return pods
	}
	for range rounds {
		pods := listPods()
		names := make(map[string]struct{}, len(pods))
		idle := make([]string, 0, len(pods))
		allocated := int32(0)
		for _, pod := range pods {
			names[pod.Name] = struct{}{}
			poolScaleExpectations.ObserveScale(controllerKey, expectations.Create, pod.Name)
			if pod.Labels["allocated"] == "true" {
				allocated++
				continue
			}
			idle = append(idle, pod.Name)
		}
		observeDeletedPods(controllerKey, names)

		res := (&recreateUpdateStrategy{pool: pool}).Compute(ctx, updateRoundsRevision, pods, idle)
		if _, err := r.scalePool(ctx, pool, &scaleArgs{
			updateRevision: updateRoundsRevision, pods: pods, totalPodCnt: int32(len(pods)),
			allocatedCnt: allocated, idlePods: res.IdlePods,
			updateDeletePods: res.ToDeletePods, supplyCnt: res.SupplyUpdateRevision,
		}); err != nil {
			t.Fatal(err)
		}

		if readyNew {
			for _, pod := range listPods() {
				if pod.Labels[labelPoolRevision] == updateRoundsRevision && !utils.IsPodReady(pod) {
					setPodReady(t, r, pod, true)
				}
			}
		}
	}
	for _, pod := range listPods() {
		if pod.Labels["allocated"] == "true" {
			continue
		}
		switch {
		case !utils.IsPodReady(pod):
			starting++
		case pod.Labels[labelPoolRevision] == updateRoundsRevision:
			readyNewCnt++
		default:
			readyOld++
		}
	}
	return readyOld, readyNewCnt, starting
}

// setPodReady flips a pod's readiness in the fake client. Pods have a status
// subresource there, so the change must go through Status().Update.
func setPodReady(t *testing.T, r *PoolReconciler, pod *corev1.Pod, ready bool) {
	t.Helper()
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	if err := r.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
}

// newUpdateRoundsReconciler seeds the fake client with allocated pods (the
// first unreadyAllocated of them unready) and ready idle pods, all on the old
// revision, and returns a pool with bufferMin = bufferMax = idle.
func newUpdateRoundsReconciler(t *testing.T, allocatedCnt, unreadyAllocated, idle int, scaleMax, updateMax intstr.IntOrString) (*PoolReconciler, *sandboxv1alpha1.Pool) {
	t.Helper()
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })
	resetPodCounter()

	objects := make([]client.Object, 0, allocatedCnt+idle)
	for i := range allocatedCnt {
		pod := makePod(fmt.Sprintf("alloc-%d", i), "v1", i >= unreadyAllocated, false)
		pod.Namespace = "default"
		objects = append(objects, pod)
	}
	for i := range idle {
		pod := makePod(fmt.Sprintf("idle-%d", i), "v1", true, true)
		pod.Namespace = "default"
		objects = append(objects, pod)
	}
	r := stabilityTestReconciler(t, objects...)
	// A recorder without a channel drops events; the default buffered one
	// would block once a multi-round rollout emits more than 20 events.
	r.Recorder = &record.FakeRecorder{}
	pool := stabilityTestPool(scaleMax)
	pool.Spec.CapacitySpec.BufferMin = int32(idle)
	pool.Spec.CapacitySpec.BufferMax = int32(idle)
	pool.Spec.UpdateStrategy = &sandboxv1alpha1.UpdateStrategy{MaxUnavailable: &updateMax}
	pool.Spec.Template = &corev1.PodTemplateSpec{}
	return r, pool
}

// TestPoolUpdateWaitsWhileScaleUpIsRateLimited is the regression test for the
// warm buffer being drained by an update whose replacements cannot be started.
// With defaults (25% / 25%), 2 unready allocated pods use up the scale-up rate
// limit (25% of 7 desired = 2). An absolute scale-up limit of 1 is likewise
// exhausted by a single unready allocation, even though the update budget
// ignores it. Both cases must preserve all 4 ready idle pods while waiting,
// then finish the rollout once the allocated pods become ready again.
func TestPoolUpdateWaitsWhileScaleUpIsRateLimited(t *testing.T) {
	for _, tt := range []struct {
		name      string
		allocated int
		limit     intstr.IntOrString
	}{
		{name: "percentage limit", allocated: 2, limit: intstr.FromString("25%")},
		{name: "absolute limit", allocated: 1, limit: intstr.FromInt(1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, pool := newUpdateRoundsReconciler(t, tt.allocated, tt.allocated, 4, tt.limit, tt.limit)

			readyOld, readyNew, starting := runPoolUpdateRounds(t, r, pool, 4, true)
			if readyOld != 4 || readyNew != 0 || starting != 0 {
				t.Fatalf("while rate limited: readyOld=%d readyNew=%d starting=%d, want 4/0/0 (buffer kept)", readyOld, readyNew, starting)
			}

			// Recover every allocation so the same scale allowance becomes
			// available again; the waiting rollout must then finish normally.
			for i := range tt.allocated {
				pod := &corev1.Pod{}
				if err := r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: fmt.Sprintf("alloc-%d", i)}, pod); err != nil {
					t.Fatal(err)
				}
				setPodReady(t, r, pod, true)
			}
			readyOld, readyNew, starting = runPoolUpdateRounds(t, r, pool, 8, true)
			if readyOld != 0 || readyNew != 4 || starting != 0 {
				t.Fatalf("after allocated pods recover: readyOld=%d readyNew=%d starting=%d, want 0/4/0 (rollout done)", readyOld, readyNew, starting)
			}
		})
	}
}

// TestPoolUpdateDoesNotOutrunScaleUp: the update budget (50% of 8 idle = 4) is
// larger than the scale-up rate limit (1). Only one ready pod may be out while
// its replacement is starting; before the gate, one more ready pod was
// deleted every round while that replacement was still starting.
func TestPoolUpdateDoesNotOutrunScaleUp(t *testing.T) {
	r, pool := newUpdateRoundsReconciler(t, 0, 0, 8, intstr.FromInt(1), intstr.FromString("50%"))

	// New pods never become ready here: the replacement stays starting.
	readyOld, readyNew, starting := runPoolUpdateRounds(t, r, pool, 4, false)
	if readyOld != 7 || readyNew != 0 || starting != 1 {
		t.Fatalf("readyOld=%d readyNew=%d starting=%d, want 7/0/1", readyOld, readyNew, starting)
	}
}

// TestPoolUpdateProgressesWhenScaleUpHasRoom covers the cases the gate must not
// stall: a busy pool where one unready allocated pod still leaves scale-up
// room (25% of 21 desired = 6, minus 1), and a pool at PoolMax, where the
// update's own deletions free the slots its replacements need.
func TestPoolUpdateProgressesWhenScaleUpHasRoom(t *testing.T) {
	// An unready allocation must not block the rollout once an absolute
	// scale limit leaves a spare slot: 2 allowed - 1 unready = 1 replacement.
	t.Run("absolute scale limit leaves room", func(t *testing.T) {
		r, pool := newUpdateRoundsReconciler(t, 1, 1, 4, intstr.FromInt(2), intstr.FromInt(1))
		readyOld, readyNew, starting := runPoolUpdateRounds(t, r, pool, 8, true)
		if readyOld != 0 || readyNew != 4 || starting != 0 {
			t.Fatalf("readyOld=%d readyNew=%d starting=%d, want 0/4/0", readyOld, readyNew, starting)
		}
	})
	t.Run("unready allocated pod on a busy pool", func(t *testing.T) {
		r, pool := newUpdateRoundsReconciler(t, 16, 1, 4, intstr.FromString("25%"), intstr.FromString("25%"))
		readyOld, readyNew, starting := runPoolUpdateRounds(t, r, pool, 8, true)
		if readyOld != 0 || readyNew != 4 || starting != 0 {
			t.Fatalf("readyOld=%d readyNew=%d starting=%d, want 0/4/0", readyOld, readyNew, starting)
		}
	})
	t.Run("pool at PoolMax", func(t *testing.T) {
		r, pool := newUpdateRoundsReconciler(t, 2, 0, 4, intstr.FromString("25%"), intstr.FromString("25%"))
		pool.Spec.CapacitySpec.PoolMax = 6
		readyOld, readyNew, starting := runPoolUpdateRounds(t, r, pool, 10, true)
		if readyOld != 0 || readyNew != 4 || starting != 0 {
			t.Fatalf("readyOld=%d readyNew=%d starting=%d, want 0/4/0", readyOld, readyNew, starting)
		}
	})
}
