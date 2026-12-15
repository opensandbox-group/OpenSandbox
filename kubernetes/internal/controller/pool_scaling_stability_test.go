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
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/algorithm"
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

type rolloutFailingClient struct {
	client.Client
}

func (c rolloutFailingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		return errors.New("replacement rejected")
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestScalePoolCreateFailureOnlyDefersReadyUpdateDeletes(t *testing.T) {
	ctx := context.Background()
	pool := stabilityTestPool(intstr.FromInt(4))
	pool.Spec.CapacitySpec.PoolMin = 4
	pool.Spec.Template = &corev1.PodTemplateSpec{}
	t.Cleanup(func() { poolScaleExpectations.DeleteExpectations(controllerutils.GetControllerKey(pool)) })

	ready := stabilityTestPod("ready", true, time.Now())
	unready := stabilityTestPod("unready", false, time.Now())
	recycle := stabilityTestPod("recycle", true, time.Now())
	r := stabilityTestReconciler(t, ready, unready, recycle)
	r.Client = rolloutFailingClient{r.Client}
	_, err := r.scalePool(ctx, pool, &scaleArgs{
		pods: []*corev1.Pod{ready, unready, recycle}, totalPodCnt: 3,
		updateDeletePods: []string{ready.Name, unready.Name},
		toDeletePods:     []string{recycle.Name},
	})
	require.ErrorContains(t, err, "replacement rejected")
	var remaining corev1.PodList
	require.NoError(t, r.List(ctx, &remaining))
	require.Len(t, remaining.Items, 1)
	require.Equal(t, ready.Name, remaining.Items[0].Name)
}

func TestPoolRolloutPreservesReadyCapacityAcrossReconciles(t *testing.T) {
	for _, tc := range []struct {
		name     string
		capacity sandboxv1alpha1.CapacitySpec
	}{
		{"pool minimum", sandboxv1alpha1.CapacitySpec{PoolMin: 4, PoolMax: 4, BufferMax: 4}},
		{"buffer minimum", sandboxv1alpha1.CapacitySpec{BufferMin: 4, BufferMax: 4, PoolMax: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			one := intstr.FromInt(1)
			pool := stabilityTestPool(one)
			pool.Spec.CapacitySpec = tc.capacity
			pool.Spec.UpdateStrategy = &sandboxv1alpha1.UpdateStrategy{MaxUnavailable: &one}
			pool.Spec.Template = &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "new:v2"}}}}
			key := controllerutils.GetControllerKey(pool)
			t.Cleanup(func() { poolScaleExpectations.DeleteExpectations(key) })
			r := stabilityTestReconciler(t, pool)
			r.Allocator = &stabilityAllocator{stubAllocator: &stubAllocator{podAllocation: map[string]string{}}}
			for _, name := range []string{"a", "b", "c", "d"} {
				pod := stabilityTestPod(name, true, time.Now())
				pod.Labels = map[string]string{labelPoolName: pool.Name, labelPoolRevision: "old"}
				require.NoError(t, r.Create(ctx, pod))
			}
			list := func() []corev1.Pod {
				var pods corev1.PodList
				require.NoError(t, r.List(ctx, &pods))
				return pods.Items
			}
			// Feed each round the previous round's writes, as Reconcile does.
			reconcile := func() error {
				items := list()
				var pods []*corev1.Pod
				names := map[string]struct{}{}
				for i := range items {
					pods = append(pods, &items[i])
					names[items[i].Name] = struct{}{}
					poolScaleExpectations.ObserveScale(key, expectations.Create, items[i].Name)
				}
				observeDeletedPods(key, names)
				_, err := r.reconcilePool(ctx, pool, nil, pods, int32(len(pods)))
				return err
			}

			require.NoError(t, reconcile())
			require.Len(t, list(), 3, "a full pool must free the first slot")
			base := r.Client
			r.Client = rolloutFailingClient{base}
			for range 3 {
				require.ErrorContains(t, reconcile(), "replacement rejected")
				require.Len(t, list(), 3, "failed creates must not drain the pool")
			}
			r.Client = base
			for range 4 {
				require.NoError(t, reconcile())
				require.NoError(t, reconcile()) // replacement still Pending
				items := list()
				require.Len(t, items, 4)
				pending := 0
				for i := range items {
					if items[i].Status.Phase != corev1.PodRunning {
						pending++
						items[i].Status = stabilityTestPod("ready", true, time.Now()).Status
						require.NoError(t, r.Status().Update(ctx, &items[i]))
					}
				}
				require.Equal(t, 1, pending)
				require.NoError(t, reconcile())
			}
			revision, err := r.calculateRevision(pool)
			require.NoError(t, err)
			require.Len(t, list(), 4)
			for _, pod := range list() {
				require.Equal(t, revision, pod.Labels[labelPoolRevision])
			}
		})
	}
}

func newPoolEnvtestReconciler(t *testing.T, opts cache.Options) *PoolReconciler {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })

	// Run the informer cache and drive Reconcile explicitly to control event order.
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:  testscheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		Cache:   opts,
	})
	require.NoError(t, err)
	require.NoError(t, fieldindex.RegisterFieldIndexes(mgr.GetCache()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	require.True(t, mgr.GetCache().WaitForCacheSync(ctx))

	return &PoolReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    testscheme,
		Recorder:  record.NewFakeRecorder(10),
		Allocator: NewDefaultAllocator(mgr.GetClient(), mgr.GetAPIReader()),
	}
}

func createEnvtestPool(t *testing.T, r *PoolReconciler, key client.ObjectKey) *sandboxv1alpha1.Pool {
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
	require.NoError(t, r.Create(t.Context(), pool))
	require.Eventually(t, func() bool {
		var cached sandboxv1alpha1.Pool
		return r.Get(t.Context(), key, &cached) == nil && cached.UID == pool.UID
	}, 5*time.Second, 20*time.Millisecond)
	return pool
}

func TestRecreatedPoolDoesNotWaitForOldPodCreate(t *testing.T) {
	ctx := t.Context()
	// Keep created Pods out of the cache to model informer lag without racing the watch.
	r := newPoolEnvtestReconciler(t, cache.Options{ByObject: map[client.Object]cache.ByObject{
		&corev1.Pod{}: {Label: labels.SelectorFromSet(labels.Set{"test.opensandbox.io/visible": "true"})},
	}})
	key := client.ObjectKey{Namespace: "default", Name: "recreated-pool"}
	req := ctrl.Request{NamespacedName: key}
	t.Cleanup(func() { poolScaleExpectations.DeleteExpectations(req.String()) })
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

	pool := createEnvtestPool(t, r, key)
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Len(t, ownedPods(pool), 1)

	require.NoError(t, r.Delete(ctx, pool))
	replacement := createEnvtestPool(t, r, key)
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

func TestPoolScheduleFailureRefreshesReadyBufferInEnvtest(t *testing.T) {
	ctx := t.Context()
	r := newPoolEnvtestReconciler(t, cache.Options{})
	key := client.ObjectKey{Namespace: "default", Name: "schedule-failure"}
	req := ctrl.Request{NamespacedName: key}
	t.Cleanup(func() { poolScaleExpectations.DeleteExpectations(req.String()) })
	pool := createEnvtestPool(t, r, key)
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	var pods corev1.PodList
	require.NoError(t, r.APIReader.List(ctx, &pods, client.InNamespace(key.Namespace)))
	require.Len(t, pods.Items, 1)
	pod := &pods.Items[0]
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: key.Namespace},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name, Replicas: ptr.To(int32(1))},
	}
	require.NoError(t, r.Create(ctx, sandbox))
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	require.NoError(t, r.Status().Update(ctx, pod))
	require.Eventually(t, func() bool {
		var cachedPod corev1.Pod
		var cachedSandbox sandboxv1alpha1.BatchSandbox
		return r.Get(ctx, key, pool) == nil && pool.Status.Revision != "" &&
			r.Get(ctx, client.ObjectKeyFromObject(sandbox), &cachedSandbox) == nil &&
			r.Get(ctx, client.ObjectKeyFromObject(pod), &cachedPod) == nil && cachedPod.ResourceVersion == pod.ResourceVersion
	}, 5*time.Second, 20*time.Millisecond)
	require.Zero(t, pool.Status.Available)

	// Corrupting alloc-released would also invalidate the capacity snapshot.
	allocator := r.Allocator.(*defaultAllocator)
	syncer := allocator.syncer
	readErr := errors.New("release read failed")
	allocator.syncer = failingReleaseSyncer{allocationSyncer: syncer, err: readErr}
	result, err := r.Reconcile(ctx, req)
	require.ErrorIs(t, err, readErr)
	require.Zero(t, result)
	require.NoError(t, r.APIReader.Get(ctx, key, pool))
	require.EqualValues(t, 1, pool.Status.Total)
	require.EqualValues(t, 1, pool.Status.Available)
	require.Zero(t, pool.Status.Allocated)
	require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(sandbox), sandbox))
	require.NotContains(t, sandbox.Annotations, annoAllocStatusKey)

	allocator.syncer = syncer
	require.Eventually(t, func() bool {
		var cached sandboxv1alpha1.Pool
		return r.Get(ctx, key, &cached) == nil && cached.ResourceVersion == pool.ResourceVersion
	}, 5*time.Second, 20*time.Millisecond)
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(sandbox), sandbox))
	allocation, err := parseSandboxAllocation(sandbox)
	require.NoError(t, err)
	require.Equal(t, []string{pod.Name}, allocation.Pods)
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

func TestPoolReconcileRefillsOnlyAfterTerminatingPodIsRemoved(t *testing.T) {
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })

	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:  testscheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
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
		Recorder:  record.NewFakeRecorder(20),
		Allocator: NewDefaultAllocator(mgr.GetClient(), mgr.GetAPIReader()),
	}
	pool := &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "terminating-pod-pool"},
		Spec: sandboxv1alpha1.PoolSpec{
			CapacitySpec: sandboxv1alpha1.CapacitySpec{PoolMax: 1, BufferMin: 1, BufferMax: 1},
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "main", Image: "busybox"}},
			}},
		},
	}
	require.NoError(t, r.Create(ctx, pool))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pool)}
	t.Cleanup(func() { poolScaleExpectations.DeleteExpectations(req.String()) })
	require.Eventually(t, func() bool {
		return r.Get(ctx, req.NamespacedName, &sandboxv1alpha1.Pool{}) == nil
	}, 5*time.Second, 20*time.Millisecond)
	reconcile := func() {
		t.Helper()
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	ownedPods := func(reader client.Reader) []corev1.Pod {
		t.Helper()
		var list corev1.PodList
		require.NoError(t, reader.List(ctx, &list, client.InNamespace(pool.Namespace)))
		return slices.DeleteFunc(list.Items, func(pod corev1.Pod) bool {
			return !metav1.IsControlledBy(&pod, pool)
		})
	}
	available := func() int32 {
		t.Helper()
		var current sandboxv1alpha1.Pool
		require.NoError(t, r.APIReader.Get(ctx, req.NamespacedName, &current))
		return current.Status.Available
	}

	reconcile()
	owned := ownedPods(r.APIReader)
	require.Len(t, owned, 1)
	pod := owned[0].DeepCopy()
	pod.Finalizers = []string{"test.opensandbox.io/hold-deletion"}
	require.NoError(t, r.Update(ctx, pod))
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	require.NoError(t, r.Status().Update(ctx, pod))
	require.Eventually(t, func() bool {
		var cached corev1.Pod
		return r.Get(ctx, client.ObjectKeyFromObject(pod), &cached) == nil && cached.ResourceVersion == pod.ResourceVersion
	}, 5*time.Second, 20*time.Millisecond)
	reconcile()
	require.EqualValues(t, 1, available())

	require.NoError(t, r.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	require.Eventually(t, func() bool {
		var cached corev1.Pod
		return r.Get(ctx, client.ObjectKeyFromObject(pod), &cached) == nil && !cached.DeletionTimestamp.IsZero()
	}, 5*time.Second, 20*time.Millisecond)
	reconcile()
	require.Zero(t, available(), "a terminating Pod is not available")
	owned = ownedPods(r.APIReader)
	require.Len(t, owned, 1, "the terminating Pod still occupies the only physical slot")
	require.Equal(t, pod.UID, owned[0].UID)

	terminating := owned[0].DeepCopy()
	terminating.Finalizers = nil
	require.NoError(t, r.Update(ctx, terminating))
	require.Eventually(t, func() bool {
		var cached corev1.Pod
		return apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(pod), &cached))
	}, 5*time.Second, 20*time.Millisecond)
	reconcile()
	owned = ownedPods(r.APIReader)
	require.Len(t, owned, 1, "removal frees the slot for a replacement")
	require.NotEqual(t, pod.UID, owned[0].UID)
}
