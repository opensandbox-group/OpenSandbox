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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/eviction"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

func TestCompletePause_StripsEvictLabelFromTemplateAndClearsAllocAnnotations(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-bs",
			Namespace:  "default",
			Generation: 2,
			UID:        "test-bs-uid",
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey:   `{"pods":["pool-pod-1"],"poolRef":"test-pool","generation":2}`,
				annoAllocReleaseKey:  `{"pods":["old-pod-1"]}`,
				annoAllocReleasedKey: `{"pods":["old-pod-0"]}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Pause:    ptr.To(true),
			PoolRef:  "test-pool",
			Replicas: ptr.To(int32(1)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			PauseObservedGeneration: 2,
			Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
		},
	}

	poolPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-1",
			Namespace: "default",
			Labels: map[string]string{
				labelPoolName:       "test-pool",
				labelPoolRevision:   "rev-1",
				eviction.LabelEvict: "true",
				"app":               "demo",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "pool-image:latest"}},
		},
	}

	r := newTestReconciler(bs, poolPod)
	require.NoError(t, r.completePause(context.Background(), bs))

	updated := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-bs"}, updated))
	require.NotNil(t, updated.Spec.Template)
	assert.NotContains(t, updated.Spec.Template.Labels, eviction.LabelEvict)
	assert.Equal(t, "demo", updated.Spec.Template.Labels["app"])
	assert.NotContains(t, updated.Annotations, annoAllocStatusKey)
	assert.NotContains(t, updated.Annotations, annoAllocReleaseKey)
	assert.NotContains(t, updated.Annotations, annoAllocReleasedKey)
}

func TestFindPodForSandbox_DetachedIgnoresStaleAllocStatus(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx-1",
			Namespace: "default",
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["pool-pod-1"],"poolRef":"test-pool"}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef:  "",
			Replicas: ptr.To(int32(1)),
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "img"}}},
			},
		},
	}
	stalePoolPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-pod-1", Namespace: "default"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	resumedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx-1-resumed-0",
			Namespace: "default",
			Labels:    map[string]string{labelBatchSandboxNameKey: "sbx-1"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(bs, stalePoolPod, resumedPod).Build()
	r := &SandboxSnapshotReconciler{Client: c, Scheme: testscheme}

	pod, err := r.findPodForSandbox(context.Background(), bs, "default")
	require.NoError(t, err)
	require.NotNil(t, pod)
	assert.Equal(t, "sbx-1-resumed-0", pod.Name)
}

func TestFindPodForSandbox_PooledSkipsReleasedAndTerminatingPods(t *testing.T) {
	now := metav1.Now()
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx-pool",
			Namespace: "default",
			Annotations: map[string]string{
				annoAllocStatusKey:   `{"pods":["pod-terminating","pod-releasing","pod-released","pod-active"],"poolRef":"test-pool"}`,
				annoAllocReleaseKey:  `{"pods":["pod-releasing"]}`,
				annoAllocReleasedKey: `{"pods":["pod-released"]}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef:  "test-pool",
			Replicas: ptr.To(int32(1)),
		},
	}
	pods := []client.Object{
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-terminating", Namespace: "default", DeletionTimestamp: &now, Finalizers: []string{"test/finalizer"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-releasing", Namespace: "default"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-released", Namespace: "default"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-active", Namespace: "default"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		},
	}
	c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(append([]client.Object{bs}, pods...)...).Build()
	r := &SandboxSnapshotReconciler{Client: c, Scheme: testscheme}

	pod, err := r.findPodForSandbox(context.Background(), bs, "default")
	require.NoError(t, err)
	require.NotNil(t, pod)
	assert.Equal(t, "pod-active", pod.Name)

	// When no active pool pod remains, pooled lookup returns nil without falling back.
	require.NoError(t, c.Delete(context.Background(), pods[3]))
	pod, err = r.findPodForSandbox(context.Background(), bs, "default")
	require.NoError(t, err)
	assert.Nil(t, pod)
}

func TestPooledPause_EvictsDetachedPodAcrossRestartAndNoopPool(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	newPoolAndPod := func() (*sandboxv1alpha1.Pool, *corev1.Pod, *sandboxv1alpha1.BatchSandbox) {
		pool := &sandboxv1alpha1.Pool{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-pool",
				Namespace:  "default",
				UID:        "pool-uid-1",
				Generation: 1,
			},
			Spec: sandboxv1alpha1.PoolSpec{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "pool-image:latest"}}},
				},
				CapacitySpec: sandboxv1alpha1.CapacitySpec{
					BufferMin: 1,
					BufferMax: 2,
					PoolMin:   1,
					PoolMax:   4,
				},
				RecycleStrategy: &sandboxv1alpha1.RecycleStrategy{
					Type: sandboxv1alpha1.RecycleTypeNoop,
				},
			},
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pool-pod-1",
				Namespace: "default",
				Labels: map[string]string{
					labelPoolName:     "test-pool",
					labelPoolRevision: "rev-1",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: sandboxv1alpha1.SchemeBuilder.GroupVersion.String(),
					Kind:       "Pool",
					Name:       "test-pool",
					UID:        "pool-uid-1",
					Controller: ptr.To(true),
				}},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "main", Image: "pool-image:latest"}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				}},
			},
		}
		bs1 := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "sbx-1",
				Namespace:  "default",
				Generation: 2,
				UID:        "sbx-1-uid",
				Finalizers: []string{finalizerPoolAllocation},
				Annotations: map[string]string{
					annoAllocStatusKey: `{"pods":["pool-pod-1"],"poolRef":"test-pool","generation":2}`,
				},
			},
			Spec: sandboxv1alpha1.BatchSandboxSpec{
				Pause:    ptr.To(true),
				PoolRef:  "test-pool",
				Replicas: ptr.To(int32(1)),
			},
			Status: sandboxv1alpha1.BatchSandboxStatus{
				PauseObservedGeneration: 2,
				Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
			},
		}
		return pool, pod, bs1
	}

	buildPoolClient := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&sandboxv1alpha1.Pool{}, &sandboxv1alpha1.BatchSandbox{}).
			WithIndex(&corev1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(obj client.Object) []string {
				var uids []string
				for _, ref := range obj.GetOwnerReferences() {
					uids = append(uids, string(ref.UID))
				}
				return uids
			}).
			WithIndex(&sandboxv1alpha1.BatchSandbox{}, fieldindex.IndexNameForPoolRef, func(obj client.Object) []string {
				bs, ok := obj.(*sandboxv1alpha1.BatchSandbox)
				if !ok || bs.Spec.PoolRef == "" {
					return nil
				}
				return []string{bs.Spec.PoolRef}
			}).
			WithObjects(objs...).
			Build()
	}

	t.Run("controller restart after completePause does not reallocate dirty pod to new sandbox", func(t *testing.T) {
		poolScaleExpectations.DeleteExpectations("default/test-pool")
		t.Cleanup(func() { poolScaleExpectations.DeleteExpectations("default/test-pool") })
		pool, pod, bs1 := newPoolAndPod()
		bs2 := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "sbx-2", Namespace: "default", UID: "sbx-2-uid"},
			Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "test-pool", Replicas: ptr.To(int32(1))},
		}
		c := buildPoolClient(pool, pod, bs1, bs2)
		bsReconciler := &BatchSandboxReconciler{
			Client:              c,
			Scheme:              scheme,
			Recorder:            record.NewFakeRecorder(10),
			StatusRVExpectation: expectations.NewResourceVersionExpectation(),
		}
		require.NoError(t, bsReconciler.completePause(context.Background(), bs1))

		// Simulate controller restart with a fresh empty inMemoryAllocationStore.
		poolReconciler := &PoolReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  record.NewFakeRecorder(10),
			Allocator: NewDefaultAllocator(c, c),
		}
		_, err := poolReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-pool"}})
		require.NoError(t, err)

		// Dirty pod must be evicted/deleted, never allocated to sbx-2.
		err = c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, &corev1.Pod{})
		assert.True(t, apierrors.IsNotFound(err), "expected dirty pool-pod-1 to be deleted, got err=%v", err)

		updatedSbx2 := &sandboxv1alpha1.BatchSandbox{}
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-2"}, updatedSbx2))
		assert.NotContains(t, updatedSbx2.Annotations[annoAllocStatusKey], "pool-pod-1")

		// Pool must have automatically provisioned at least one clean replacement Pod without LabelEvict.
		poolPods := &corev1.PodList{}
		require.NoError(t, c.List(context.Background(), poolPods, client.InNamespace("default")))
		var replacementCount int
		for i := range poolPods.Items {
			if poolPods.Items[i].Name != "pool-pod-1" {
				replacementCount++
				assert.NotContains(t, poolPods.Items[i].Labels, eviction.LabelEvict)
			}
		}
		assert.GreaterOrEqual(t, replacementCount, 1, "expected pool to auto-provision a clean replacement Pod")
	})

	t.Run("controller restart after detached sandbox deleted still evicts dirty pod", func(t *testing.T) {
		poolScaleExpectations.DeleteExpectations("default/test-pool")
		t.Cleanup(func() { poolScaleExpectations.DeleteExpectations("default/test-pool") })
		pool, pod, bs1 := newPoolAndPod()
		bs2 := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "sbx-2", Namespace: "default", UID: "sbx-2-uid"},
			Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "test-pool", Replicas: ptr.To(int32(1))},
		}
		c := buildPoolClient(pool, pod, bs1, bs2)
		bsReconciler := &BatchSandboxReconciler{
			Client:              c,
			Scheme:              scheme,
			Recorder:            record.NewFakeRecorder(10),
			StatusRVExpectation: expectations.NewResourceVersionExpectation(),
		}
		require.NoError(t, bsReconciler.completePause(context.Background(), bs1))
		require.NoError(t, c.Delete(context.Background(), bs1))

		poolReconciler := &PoolReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  record.NewFakeRecorder(10),
			Allocator: NewDefaultAllocator(c, c),
		}
		_, err := poolReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-pool"}})
		require.NoError(t, err)

		err = c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, &corev1.Pod{})
		assert.True(t, apierrors.IsNotFound(err), "expected dirty pool-pod-1 to be deleted, got err=%v", err)
	})

	t.Run("noop pool without restart requeues and evicts newly detached pod", func(t *testing.T) {
		poolScaleExpectations.DeleteExpectations("default/test-pool")
		t.Cleanup(func() { poolScaleExpectations.DeleteExpectations("default/test-pool") })
		pool, pod, bs1 := newPoolAndPod()
		c := buildPoolClient(pool, pod, bs1)
		alloc := NewDefaultAllocator(c, c)
		// Trigger checkRecovery via GetPoolAllocation before pause so the reconciler runs in steady state (no restart).
		_, err := alloc.GetPoolAllocation(context.Background(), pool)
		require.NoError(t, err)

		bsReconciler := &BatchSandboxReconciler{
			Client:              c,
			Scheme:              scheme,
			Recorder:            record.NewFakeRecorder(10),
			StatusRVExpectation: expectations.NewResourceVersionExpectation(),
		}
		require.NoError(t, bsReconciler.completePause(context.Background(), bs1))

		poolReconciler := &PoolReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  record.NewFakeRecorder(10),
			Allocator: alloc,
		}
		res, err := poolReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-pool"}})
		require.NoError(t, err)
		assert.Greater(t, res.RequeueAfter, time.Duration(0), "expected requeue to evict newly idle pod")

		_, err = poolReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-pool"}})
		require.NoError(t, err)
		err = c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, &corev1.Pod{})
		assert.True(t, apierrors.IsNotFound(err), "expected dirty pool-pod-1 to be deleted on second reconcile, got err=%v", err)
	})
}

func TestContinueResume_LegacyPoolRefClearsAllocAnnotations(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "test-bs-pause", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "test-bs"},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseSucceed,
		},
	}
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-bs",
			Namespace:  "default",
			Generation: 3,
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey:   `{"pods":["pool-pod-1"],"poolRef":"test-pool"}`,
				annoAllocReleaseKey:  `{"pods":["pool-pod-1"]}`,
				annoAllocReleasedKey: `{"pods":["old-pod-0"]}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Pause:    ptr.To(false),
			PoolRef:  "test-pool",
			Replicas: ptr.To(int32(1)),
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "img:orig"}}},
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			PauseObservedGeneration: 3,
			Phase:                   sandboxv1alpha1.BatchSandboxPhaseResuming,
		},
	}

	r := newTestReconciler(bs, snapshot)
	_, err := r.continueResume(context.Background(), bs)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-bs"}, updated))
	assert.Equal(t, "", updated.Spec.PoolRef)
	assert.NotContains(t, updated.Finalizers, finalizerPoolAllocation)
	assert.NotContains(t, updated.Annotations, annoAllocStatusKey)
	assert.NotContains(t, updated.Annotations, annoAllocReleaseKey)
	assert.NotContains(t, updated.Annotations, annoAllocReleasedKey)
}

func TestFindPodForSandbox_NonPooledSkipsTerminatingAndPooledFailsClosedOnBadReleaseAnno(t *testing.T) {
	now := metav1.Now()

	t.Run("non-pooled skips terminating pod and picks healthy pod", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "sbx-np", Namespace: "default"},
			Spec: sandboxv1alpha1.BatchSandboxSpec{
				Replicas: ptr.To(int32(1)),
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "img"}}},
				},
			},
		}
		termPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "sbx-np-old",
				Namespace:         "default",
				DeletionTimestamp: &now,
				Finalizers:        []string{"test/finalizer"},
				Labels:            map[string]string{labelBatchSandboxNameKey: "sbx-np"},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		livePod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sbx-np-live",
				Namespace: "default",
				Labels:    map[string]string{labelBatchSandboxNameKey: "sbx-np"},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(bs, termPod, livePod).Build()
		r := &SandboxSnapshotReconciler{Client: c, Scheme: testscheme}

		pod, err := r.findPodForSandbox(context.Background(), bs, "default")
		require.NoError(t, err)
		require.NotNil(t, pod)
		assert.Equal(t, "sbx-np-live", pod.Name)
	})

	t.Run("pooled fails closed on malformed release annotation and mismatched poolRef", func(t *testing.T) {
		bsBad := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sbx-bad",
				Namespace: "default",
				Annotations: map[string]string{
					annoAllocStatusKey:  `{"pods":["pod-1"],"poolRef":"test-pool"}`,
					annoAllocReleaseKey: `{malformed-json`,
				},
			},
			Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: "test-pool", Replicas: ptr.To(int32(1))},
		}
		c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(bsBad).Build()
		r := &SandboxSnapshotReconciler{Client: c, Scheme: testscheme}

		pod, err := r.findPodForSandbox(context.Background(), bsBad, "default")
		require.Error(t, err)
		assert.Nil(t, pod)

		bsMismatch := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sbx-mismatch",
				Namespace: "default",
				Annotations: map[string]string{
					annoAllocStatusKey: `{"pods":["pod-1"],"poolRef":"other-pool"}`,
				},
			},
			Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: "test-pool", Replicas: ptr.To(int32(1))},
		}
		pod1 := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "default"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		c2 := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(bsMismatch, pod1).Build()
		r2 := &SandboxSnapshotReconciler{Client: c2, Scheme: testscheme}

		pod, err = r2.findPodForSandbox(context.Background(), bsMismatch, "default")
		require.NoError(t, err)
		assert.Nil(t, pod)
	})
}

func TestCompletePause_ExcludesCompletedReleasesFromEvictionAndTemplate(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-bs-overlap",
			Namespace:  "default",
			Generation: 2,
			UID:        "test-bs-overlap-uid",
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey:   `{"pods":["old-pod-0","pool-pod-1"],"poolRef":"test-pool","generation":2}`,
				annoAllocReleasedKey: `{"pods":["old-pod-0"]}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Pause:    ptr.To(true),
			PoolRef:  "test-pool",
			Replicas: ptr.To(int32(1)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			PauseObservedGeneration: 2,
			Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
		},
	}

	returnedHealthyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "old-pod-0",
			Namespace: "default",
			Labels: map[string]string{
				labelPoolName:     "test-pool",
				labelPoolRevision: "rev-1",
				"role":            "returned",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "old-image:v1"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	activePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-1",
			Namespace: "default",
			Labels: map[string]string{
				labelPoolName:     "test-pool",
				labelPoolRevision: "rev-1",
				"role":            "active",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "active-image:v2"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	r := newTestReconciler(bs, returnedHealthyPod, activePod)
	require.NoError(t, r.completePause(context.Background(), bs))

	updatedOldPod := &corev1.Pod{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "old-pod-0"}, updatedOldPod))
	assert.NotContains(t, updatedOldPod.Labels, eviction.LabelEvict, "already-released pool pod must not be labeled for eviction")

	updatedActivePod := &corev1.Pod{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, updatedActivePod))
	assert.Equal(t, "true", updatedActivePod.Labels[eviction.LabelEvict])

	updatedBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-bs-overlap"}, updatedBS))
	require.NotNil(t, updatedBS.Spec.Template)
	require.Len(t, updatedBS.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, "active-image:v2", updatedBS.Spec.Template.Spec.Containers[0].Image)
	assert.Equal(t, "active", updatedBS.Spec.Template.Labels["role"])
}

func TestCompletePause_FailsClosedOnReleasedAndPoolRefEdgeCases(t *testing.T) {
	t.Run("all allocated pods already released", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "bs-all-released",
				Namespace:  "default",
				Finalizers: []string{finalizerPoolAllocation},
				Annotations: map[string]string{
					annoAllocStatusKey:   `{"pods":["old-pod-0"],"poolRef":"test-pool"}`,
					annoAllocReleasedKey: `{"pods":["old-pod-0"]}`,
				},
			},
			Spec: sandboxv1alpha1.BatchSandboxSpec{
				Pause:    ptr.To(true),
				PoolRef:  "test-pool",
				Replicas: ptr.To(int32(1)),
			},
		}
		oldPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "old-pod-0", Namespace: "default"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "old-image:v1"}}},
		}
		r := newTestReconciler(bs, oldPod)
		err := r.completePause(context.Background(), bs)
		require.Error(t, err)

		gotPod := &corev1.Pod{}
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "old-pod-0"}, gotPod))
		assert.NotContains(t, gotPod.Labels, eviction.LabelEvict)

		gotBS := &sandboxv1alpha1.BatchSandbox{}
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "bs-all-released"}, gotBS))
		assert.Equal(t, "test-pool", gotBS.Spec.PoolRef)
	})

	t.Run("malformed alloc-released JSON", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "bs-bad-released",
				Namespace:  "default",
				Finalizers: []string{finalizerPoolAllocation},
				Annotations: map[string]string{
					annoAllocStatusKey:   `{"pods":["pool-pod-1"],"poolRef":"test-pool"}`,
					annoAllocReleasedKey: `{`,
				},
			},
			Spec: sandboxv1alpha1.BatchSandboxSpec{
				Pause:    ptr.To(true),
				PoolRef:  "test-pool",
				Replicas: ptr.To(int32(1)),
			},
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-pod-1", Namespace: "default"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "active-image:v2"}}},
		}
		r := newTestReconciler(bs, pod)
		err := r.completePause(context.Background(), bs)
		require.Error(t, err)

		gotPod := &corev1.Pod{}
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, gotPod))
		assert.NotContains(t, gotPod.Labels, eviction.LabelEvict)

		gotBS := &sandboxv1alpha1.BatchSandbox{}
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "bs-bad-released"}, gotBS))
		assert.Equal(t, "test-pool", gotBS.Spec.PoolRef)
	})

	t.Run("mismatched alloc poolRef", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "bs-poolref-mismatch",
				Namespace:  "default",
				Finalizers: []string{finalizerPoolAllocation},
				Annotations: map[string]string{
					annoAllocStatusKey: `{"pods":["pool-pod-1"],"poolRef":"other-pool"}`,
				},
			},
			Spec: sandboxv1alpha1.BatchSandboxSpec{
				Pause:    ptr.To(true),
				PoolRef:  "test-pool",
				Replicas: ptr.To(int32(1)),
			},
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-pod-1", Namespace: "default"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "active-image:v2"}}},
		}
		r := newTestReconciler(bs, pod)
		err := r.completePause(context.Background(), bs)
		require.Error(t, err)

		gotPod := &corev1.Pod{}
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, gotPod))
		assert.NotContains(t, gotPod.Labels, eviction.LabelEvict)

		gotBS := &sandboxv1alpha1.BatchSandbox{}
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "bs-poolref-mismatch"}, gotBS))
		assert.Equal(t, "test-pool", gotBS.Spec.PoolRef)
	})
}

func TestPooledPause_CrashBetweenEvictLabelAndDetachRecovery(t *testing.T) {
	t.Cleanup(func() { poolScaleExpectations.DeleteExpectations("default/test-pool-crash-recovery") })
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	pool := &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pool-crash-recovery", Namespace: "default", UID: "pool-uid-1", Generation: 1},
		Spec: sandboxv1alpha1.PoolSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "pool-image:latest"}}},
			},
			CapacitySpec: sandboxv1alpha1.CapacitySpec{BufferMin: 1, BufferMax: 2, PoolMin: 1, PoolMax: 4},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-1",
			Namespace: "default",
			Labels: map[string]string{
				labelPoolName:       "test-pool-crash-recovery",
				labelPoolRevision:   "rev-1",
				eviction.LabelEvict: "true",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxv1alpha1.SchemeBuilder.GroupVersion.String(),
				Kind:       "Pool",
				Name:       "test-pool-crash-recovery",
				UID:        "pool-uid-1",
				Controller: ptr.To(true),
			}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "pool-image:latest"}}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-1",
			Namespace:  "default",
			Generation: 2,
			UID:        "sbx-1-uid",
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["pool-pod-1"],"poolRef":"test-pool-crash-recovery","generation":2}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{Pause: ptr.To(true), PoolRef: "test-pool-crash-recovery", Replicas: ptr.To(int32(1))},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			PauseObservedGeneration: 2,
			Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.Pool{}, &sandboxv1alpha1.BatchSandbox{}).
		WithIndex(&corev1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(obj client.Object) []string {
			var uids []string
			for _, ref := range obj.GetOwnerReferences() {
				uids = append(uids, string(ref.UID))
			}
			return uids
		}).
		WithIndex(&sandboxv1alpha1.BatchSandbox{}, fieldindex.IndexNameForPoolRef, func(obj client.Object) []string {
			bsObj, ok := obj.(*sandboxv1alpha1.BatchSandbox)
			if !ok || bsObj.Spec.PoolRef == "" {
				return nil
			}
			return []string{bsObj.Spec.PoolRef}
		}).
		WithObjects(pool, pod, bs).
		Build()

	// Step 1: Controller restarts before completePause detaches bs; PoolReconciler must NOT delete allocated pod.
	poolReconciler := &PoolReconciler{
		Client:    c,
		APIReader: c,
		Scheme:    scheme,
		Recorder:  record.NewFakeRecorder(10),
		Allocator: NewDefaultAllocator(c, c),
	}
	_, err := poolReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-pool-crash-recovery"}})
	require.NoError(t, err)
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, &corev1.Pod{}))

	// Step 2: BatchSandboxReconciler retries completePause; template must strip LabelEvict and detach bs.
	bsReconciler := &BatchSandboxReconciler{
		Client:              c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}
	require.NoError(t, bsReconciler.completePause(context.Background(), bs))
	updatedBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-1"}, updatedBS))
	assert.Empty(t, updatedBS.Spec.PoolRef)
	require.NotNil(t, updatedBS.Spec.Template)
	assert.NotContains(t, updatedBS.Spec.Template.Labels, eviction.LabelEvict)

	// Step 3: PoolReconciler reconciles again, requeues on newly idle evict-labeled pod, and evicts it.
	res, err := poolReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-pool-crash-recovery"}})
	require.NoError(t, err)
	assert.Greater(t, res.RequeueAfter, time.Duration(0))

	_, err = poolReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-pool-crash-recovery"}})
	require.NoError(t, err)
	err = c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, &corev1.Pod{})
	assert.True(t, apierrors.IsNotFound(err), "expected detached pool-pod-1 to be evicted, got err=%v", err)
}
