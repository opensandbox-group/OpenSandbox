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
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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
			ObjectMeta: metav1.ObjectMeta{Name: "pod-active", Namespace: "default", Labels: map[string]string{labelPoolName: "test-pool"}},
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

func TestCompletePause_RevalidatesStaleBatchSandboxViaAPIReader(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-old",
			Namespace: "default",
			Labels: map[string]string{
				labelPoolName: "test-pool-revalidate",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "old-image:v1"}},
		},
	}
	activePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-active",
			Namespace: "default",
			Labels: map[string]string{
				labelPoolName: "test-pool-revalidate",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "active-image:v2"}},
		},
	}
	liveBS := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-1",
			Namespace:  "default",
			UID:        types.UID("sbx-1-uid"),
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey:   `{"pods":["pool-pod-old","pool-pod-active"],"poolRef":"test-pool-revalidate"}`,
				annoAllocReleasedKey: `{"pods":["pool-pod-old"]}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr.To(int32(1)),
			PoolRef:  "test-pool-revalidate",
		},
	}
	sbx2 := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx-2",
			Namespace: "default",
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["pool-pod-old"],"poolRef":"test-pool-revalidate"}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr.To(int32(1)),
			PoolRef:  "test-pool-revalidate",
		},
	}

	// Stale reconcile-local bs still lacks annoAllocReleasedKey.
	staleBS := liveBS.DeepCopy()
	delete(staleBS.Annotations, annoAllocReleasedKey)

	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).WithObjects(oldPod, activePod, liveBS, sbx2).Build()
	r := &BatchSandboxReconciler{
		Client:              c,
		APIReader:           c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	require.NoError(t, r.completePause(context.Background(), staleBS))

	gotOldPod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-old"}, gotOldPod))
	assert.NotContains(t, gotOldPod.Labels, eviction.LabelEvict, "reallocated pod must not be labeled for eviction")

	gotActivePod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-active"}, gotActivePod))
	assert.Equal(t, "true", gotActivePod.Labels[eviction.LabelEvict])

	updatedBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-1"}, updatedBS))
	assert.Empty(t, updatedBS.Spec.PoolRef)
	require.NotNil(t, updatedBS.Spec.Template)
	assert.Equal(t, "active-image:v2", updatedBS.Spec.Template.Spec.Containers[0].Image)
	assert.NotContains(t, updatedBS.Annotations, annoAllocStatusKey)
	assert.NotContains(t, updatedBS.Annotations, annoAllocReleaseKey)
	assert.NotContains(t, updatedBS.Annotations, annoAllocReleasedKey)
}

func TestCompletePause_AbortsEvictLabelingWhenOwnershipChangesMidFlight(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-1",
			Namespace: "default",
			Labels:    map[string]string{labelPoolName: "test-pool-abort-label"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
	}
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-1",
			Namespace:  "default",
			UID:        types.UID("sbx-1-uid"),
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["pool-pod-1"],"poolRef":"test-pool-abort-label"}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr.To(int32(1)),
			PoolRef:  "test-pool-abort-label",
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod, bs).Build()
	var bsReads atomic.Int32
	apiReader := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok && key.Name == "sbx-1" {
				if bsReads.Add(1) == 2 {
					live := &sandboxv1alpha1.BatchSandbox{}
					if err := cli.Get(ctx, key, live); err != nil {
						return err
					}
					if live.Annotations == nil {
						live.Annotations = map[string]string{}
					}
					live.Annotations[annoAllocReleasedKey] = `{"pods":["pool-pod-1"]}`
					if err := cli.Update(ctx, live); err != nil {
						return err
					}
				}
			}
			return cli.Get(ctx, key, obj, opts...)
		},
	})

	r := &BatchSandboxReconciler{
		Client:              c,
		APIReader:           apiReader,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	err := r.completePause(context.Background(), bs.DeepCopy())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no longer actively allocated")

	gotPod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, gotPod))
	assert.NotContains(t, gotPod.Labels, eviction.LabelEvict)

	gotBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-1"}, gotBS))
	assert.Equal(t, "test-pool-abort-label", gotBS.Spec.PoolRef)
}

func TestCompletePause_AbortsDetachWhenNewPodAllocatedAfterLabeling(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-1",
			Namespace: "default",
			Labels:    map[string]string{labelPoolName: "test-pool-abort-detach"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-2",
			Namespace: "default",
			Labels:    map[string]string{labelPoolName: "test-pool-abort-detach"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
	}
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-1",
			Namespace:  "default",
			UID:        types.UID("sbx-1-uid"),
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["pool-pod-1"],"poolRef":"test-pool-abort-detach"}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr.To(int32(1)),
			PoolRef:  "test-pool-abort-detach",
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod1, pod2, bs).Build()
	var injected atomic.Bool
	patchedClient := interceptor.NewClient(c, interceptor.Funcs{
		Patch: func(ctx context.Context, cli client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := cli.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*corev1.Pod); ok && obj.GetName() == "pool-pod-1" && injected.CompareAndSwap(false, true) {
				live := &sandboxv1alpha1.BatchSandbox{}
				if err := cli.Get(ctx, types.NamespacedName{Namespace: "default", Name: "sbx-1"}, live); err != nil {
					return err
				}
				live.Annotations[annoAllocStatusKey] = `{"pods":["pool-pod-1","pool-pod-2"],"poolRef":"test-pool-abort-detach"}`
				if err := cli.Update(ctx, live); err != nil {
					return err
				}
			}
			return nil
		},
	})

	r := &BatchSandboxReconciler{
		Client:              patchedClient,
		APIReader:           c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	err := r.completePause(context.Background(), bs.DeepCopy())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gained unlabelled pool pod pool-pod-2")

	gotBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-1"}, gotBS))
	assert.Equal(t, "test-pool-abort-detach", gotBS.Spec.PoolRef)
}

func TestPoolReconcile_EvictsLabeledOrphanEvenWithStalePodCache(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	pool := &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pool-stale-pod-cache", Namespace: "default", UID: types.UID("pool-stale-uid")},
		Spec: sandboxv1alpha1.PoolSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
			},
			CapacitySpec: sandboxv1alpha1.CapacitySpec{PoolMax: 2, BufferMin: 0, BufferMax: 1},
			RecycleStrategy: &sandboxv1alpha1.RecycleStrategy{
				Type: sandboxv1alpha1.RecycleTypeNoop,
			},
		},
	}
	t.Cleanup(func() {
		poolScaleExpectations.DeleteExpectations("default/test-pool-stale-pod-cache")
	})

	livePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-1",
			Namespace: "default",
			Labels: map[string]string{
				labelPoolName:       pool.Name,
				eviction.LabelEvict: "true",
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.SchemeGroupVersion.WithKind("Pool"))},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
	}
	// Stale pod cache snapshot does NOT have eviction.LabelEvict yet.
	staleCachedPod := livePod.DeepCopy()
	delete(staleCachedPod.Labels, eviction.LabelEvict)

	sbx2 := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx-2", Namespace: "default"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{Replicas: ptr.To(int32(1)), PoolRef: pool.Name},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sandboxv1alpha1.Pool{}, &sandboxv1alpha1.BatchSandbox{}).WithObjects(pool, livePod, sbx2).Build()
	alloc := NewDefaultAllocator(c, c)
	// Seed sbx-1's orphan reservation in the store, simulating sbx-1 detached after pause.
	alloc.(*defaultAllocator).store.UpdateAllocation(context.Background(), "default", pool.Name, "sbx-1", []string{"pool-pod-1"})
	_, err := alloc.GetPoolAllocation(context.Background(), pool)
	require.NoError(t, err)

	r := &PoolReconciler{
		Client:    c,
		APIReader: c,
		Scheme:    scheme,
		Recorder:  record.NewFakeRecorder(10),
		Allocator: alloc,
	}

	res, err := r.reconcilePool(context.Background(), pool, []*sandboxv1alpha1.BatchSandbox{sbx2}, []*corev1.Pod{staleCachedPod}, 1)
	require.NoError(t, err)
	assert.Greater(t, res.RequeueAfter, time.Duration(0))

	// pool-pod-1 must be deleted rather than handed to sbx-2.
	err = c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, &corev1.Pod{})
	assert.True(t, apierrors.IsNotFound(err), "expected stale-cache evict-labeled pod to be deleted, got err=%v", err)

	updatedSbx2 := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-2"}, updatedSbx2))
	assert.Empty(t, updatedSbx2.Annotations[annoAllocStatusKey])
}

func TestSnapshotHandlePending_ReadsLiveBatchSandboxViaAPIReader(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-old",
			Namespace: "default",
			Labels:    map[string]string{labelPoolName: "test-pool-snap"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	staleBS := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx-1",
			Namespace: "default",
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["pool-pod-old"],"poolRef":"test-pool-snap"}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: "test-pool-snap"},
	}
	liveBS := staleBS.DeepCopy()
	liveBS.Annotations[annoAllocReleasedKey] = `{"pods":["pool-pod-old"]}`

	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "sbx-1"},
	}

	cachedClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sandboxv1alpha1.SandboxSnapshot{}).WithObjects(oldPod, staleBS, snapshot).Build()
	apiReader := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sandboxv1alpha1.SandboxSnapshot{}).WithObjects(oldPod, liveBS, snapshot).Build()

	r := &SandboxSnapshotReconciler{
		Client:           cachedClient,
		APIReader:        apiReader,
		Scheme:           scheme,
		Recorder:         record.NewFakeRecorder(10),
		SnapshotRegistry: "registry.example.com/snapshots",
	}

	_, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)

	updatedSnap := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, cachedClient.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "snap-1"}, updatedSnap))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updatedSnap.Status.Phase)
	jobs := &batchv1.JobList{}
	require.NoError(t, cachedClient.List(context.Background(), jobs))
	assert.Empty(t, jobs.Items)
}

func TestCompletePause_PooledPodTerminatingStillDetaches(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	now := metav1.Now()
	termPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pool-pod-term-1",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{"example.com/keep-terminating"},
			Labels: map[string]string{
				labelPoolName: "test-pool-term",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "main", Image: "busybox:latest"},
			},
		},
	}

	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-term-1",
			Namespace:  "default",
			UID:        "uid-sbx-term-1",
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["pool-pod-term-1"],"poolRef":"test-pool-term"}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef: "test-pool-term",
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).
		WithObjects(termPod, bs).
		Build()

	r := &BatchSandboxReconciler{
		Client:              c,
		APIReader:           c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	err := r.completePause(context.Background(), bs)
	require.NoError(t, err)

	updatedBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-term-1"}, updatedBS))
	assert.Empty(t, updatedBS.Spec.PoolRef)
	require.NotNil(t, updatedBS.Spec.Template)
	require.Len(t, updatedBS.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, "busybox:latest", updatedBS.Spec.Template.Spec.Containers[0].Image)
	assert.NotContains(t, updatedBS.Finalizers, finalizerPoolAllocation)
	assert.Empty(t, updatedBS.Annotations[annoAllocStatusKey])

	updatedPod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-term-1"}, updatedPod))
	_, hasEvict := updatedPod.Labels[eviction.LabelEvict]
	assert.False(t, hasEvict, "terminating pod should not be patched with evict label")
}

func TestCompletePause_PooledPodWithMissingAndAlivePodDetaches(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	alivePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-alive",
			Namespace: "default",
			Labels: map[string]string{
				labelPoolName: "test-pool-mixed",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "main", Image: "alpine:3.20"},
			},
		},
	}

	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-mixed-1",
			Namespace:  "default",
			UID:        "uid-sbx-mixed-1",
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["pod-gone","pod-alive"],"poolRef":"test-pool-mixed"}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef: "test-pool-mixed",
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).
		WithObjects(alivePod, bs).
		Build()

	r := &BatchSandboxReconciler{
		Client:              c,
		APIReader:           c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	err := r.completePause(context.Background(), bs)
	require.NoError(t, err)

	updatedBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-mixed-1"}, updatedBS))
	assert.Empty(t, updatedBS.Spec.PoolRef)
	require.NotNil(t, updatedBS.Spec.Template)
	require.Len(t, updatedBS.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, "alpine:3.20", updatedBS.Spec.Template.Spec.Containers[0].Image)
	assert.NotContains(t, updatedBS.Finalizers, finalizerPoolAllocation)
	assert.Empty(t, updatedBS.Annotations[annoAllocStatusKey])

	updatedPod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pod-alive"}, updatedPod))
	assert.Equal(t, "true", updatedPod.Labels[eviction.LabelEvict])
}

func TestSyncPauseOrClear_NoActivePoolPodTransitionsToFailed(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	releasedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-released",
			Namespace: "default",
			Labels: map[string]string{
				labelPoolName: "test-pool-released",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "main", Image: "busybox:latest"},
			},
		},
	}

	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-released-only",
			Namespace:  "default",
			Generation: 2,
			UID:        "uid-sbx-released-only",
			Finalizers: []string{finalizerPoolAllocation},
			Annotations: map[string]string{
				annoAllocStatusKey:   `{"pods":["pool-pod-released"],"poolRef":"test-pool-released"}`,
				annoAllocReleasedKey: `{"pods":["pool-pod-released"]}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef:  "test-pool-released",
			Replicas: ptr.To(int32(1)),
			Pause:    ptr.To(true),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
			PauseObservedGeneration: 2,
		},
	}

	snap := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      internalPauseSnapshotName(bs.Name),
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseSucceed,
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}, &sandboxv1alpha1.SandboxSnapshot{}).
		WithObjects(releasedPod, bs, snap).
		Build()

	r := &BatchSandboxReconciler{
		Client:              c,
		APIReader:           c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	res, err := r.syncPauseOrClear(context.Background(), bs)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, res)

	updatedBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-released-only"}, updatedBS))
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updatedBS.Status.Phase)
	assert.Equal(t, int64(2), updatedBS.Status.PauseObservedGeneration)
	var cond *sandboxv1alpha1.BatchSandboxCondition
	for i := range updatedBS.Status.Conditions {
		if updatedBS.Status.Conditions[i].Type == sandboxv1alpha1.BatchSandboxConditionPauseFailed {
			cond = &updatedBS.Status.Conditions[i]
			break
		}
	}
	require.NotNil(t, cond)
	assert.Equal(t, sandboxv1alpha1.ConditionTrue, cond.Status)
	assert.Equal(t, "PodNotFound", cond.Reason)

	updatedPod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-released"}, updatedPod))
	_, hasEvict := updatedPod.Labels[eviction.LabelEvict]
	assert.False(t, hasEvict, "already-released pod should not be patched with evict label")
}

func TestPooledLongPoolNameMatchingAcrossPauseEvictAndSnapshot(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))
	pool63 := strings.Repeat("a", 63)
	pool64 := strings.Repeat("a", 63) + "b"
	const ownerUID = types.UID("pool-uid-64")

	testCases := []struct {
		name      string
		poolRef   string
		labelVal  string
		ownerRef  *metav1.OwnerReference
		wantMatch bool
	}{
		{
			name:      "63-char literal pool name",
			poolRef:   pool63,
			labelVal:  pool63,
			wantMatch: true,
		},
		{
			name:     "64-char uid-encoded pool name with matching owner",
			poolRef:  pool64,
			labelVal: poolNameLabelValue(pool64, ownerUID),
			ownerRef: &metav1.OwnerReference{
				APIVersion: sandboxv1alpha1.SchemeBuilder.GroupVersion.String(),
				Kind:       "Pool",
				Name:       pool64,
				UID:        ownerUID,
				Controller: ptr.To(true),
			},
			wantMatch: true,
		},
		{
			name:     "64-char uid-encoded pool name with mismatched owner UID",
			poolRef:  pool64,
			labelVal: poolNameLabelValue(pool64, ownerUID),
			ownerRef: &metav1.OwnerReference{
				APIVersion: sandboxv1alpha1.SchemeBuilder.GroupVersion.String(),
				Kind:       "Pool",
				Name:       pool64,
				UID:        "different-uid",
				Controller: ptr.To(true),
			},
			wantMatch: false,
		},
		{
			name:      "64-char uid-encoded pool name without owner reference",
			poolRef:   pool64,
			labelVal:  poolNameLabelValue(pool64, ownerUID),
			wantMatch: false,
		},
		{
			name:      "missing pool-name label (unrelated same-name pod)",
			poolRef:   "test-pool",
			labelVal:  "",
			wantMatch: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			allocJSON := fmt.Sprintf(`{"pods":["pool-pod-1"],"poolRef":%q,"generation":2}`, tc.poolRef)
			basePod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pool-pod-1",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "pool-image:latest"}}},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			if tc.labelVal != "" {
				basePod.Labels = map[string]string{labelPoolName: tc.labelVal}
			}
			if tc.ownerRef != nil {
				basePod.OwnerReferences = []metav1.OwnerReference{*tc.ownerRef}
			}
			baseBS := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "sbx-long-pool",
					Namespace:  "default",
					Generation: 2,
					UID:        "sbx-long-uid",
					Finalizers: []string{finalizerPoolAllocation},
					Annotations: map[string]string{
						annoAllocStatusKey: allocJSON,
					},
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Pause:    ptr.To(true),
					PoolRef:  tc.poolRef,
					Replicas: ptr.To(int32(1)),
				},
				Status: sandboxv1alpha1.BatchSandboxStatus{
					PauseObservedGeneration: 2,
					Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
				},
			}

			t.Run("snapshot source lookup", func(t *testing.T) {
				c := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(basePod.DeepCopy(), baseBS.DeepCopy()).
					Build()
				r := &SandboxSnapshotReconciler{Client: c, APIReader: c, Scheme: scheme}
				pod, err := r.findPodForSandbox(ctx, baseBS.DeepCopy(), "default")
				require.NoError(t, err)
				if tc.wantMatch {
					require.NotNil(t, pod)
					assert.Equal(t, "pool-pod-1", pod.Name)
				} else {
					assert.Nil(t, pod)
				}
			})

			t.Run("markPoolPodsForEviction", func(t *testing.T) {
				c := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(basePod.DeepCopy(), baseBS.DeepCopy()).
					Build()
				r := &BatchSandboxReconciler{
					Client:              c,
					APIReader:           c,
					Scheme:              scheme,
					StatusRVExpectation: expectations.NewResourceVersionExpectation(),
				}
				err := r.markPoolPodsForEviction(ctx, baseBS.DeepCopy(), []*corev1.Pod{basePod.DeepCopy()})
				updatedPod := &corev1.Pod{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, updatedPod))
				if tc.wantMatch {
					require.NoError(t, err)
					assert.Equal(t, "true", updatedPod.Labels[eviction.LabelEvict])
				} else {
					require.Error(t, err)
					_, hasEvict := updatedPod.Labels[eviction.LabelEvict]
					assert.False(t, hasEvict)
				}
			})

			t.Run("completePause", func(t *testing.T) {
				c := fake.NewClientBuilder().
					WithScheme(scheme).
					WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).
					WithObjects(basePod.DeepCopy(), baseBS.DeepCopy()).
					Build()
				r := &BatchSandboxReconciler{
					Client:              c,
					APIReader:           c,
					Scheme:              scheme,
					StatusRVExpectation: expectations.NewResourceVersionExpectation(),
				}
				bsCopy := baseBS.DeepCopy()
				err := r.completePause(ctx, bsCopy)
				updatedBS := &sandboxv1alpha1.BatchSandbox{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: baseBS.Name}, updatedBS))
				if tc.wantMatch {
					require.NoError(t, err)
					assert.Empty(t, updatedBS.Spec.PoolRef)
					assert.NotContains(t, updatedBS.Annotations, annoAllocStatusKey)
				} else {
					require.ErrorIs(t, err, errNoActivePoolPodsForPause)
					assert.Equal(t, tc.poolRef, updatedBS.Spec.PoolRef)
				}
			})
		})
	}
}

func TestSyncPauseOrClear_NoActivePoolPodAcksQueuedResumeAndStaysFailedOnReconcile(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	releasedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-released",
			Namespace: "default",
		},
	}
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-queued-resume",
			Namespace:  "default",
			Generation: 3,
			UID:        "sbx-queued-resume-uid",
			Annotations: map[string]string{
				annoAllocStatusKey:   `{"pods":["pool-pod-released"],"poolRef":"test-pool","generation":2}`,
				annoAllocReleasedKey: `{"pods":["pool-pod-released"],"poolRef":"test-pool","generation":2}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Pause:    ptr.To(false),
			PoolRef:  "test-pool",
			Replicas: ptr.To(int32(1)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
			PauseObservedGeneration: 2,
		},
	}
	snap := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      internalPauseSnapshotName(bs.Name),
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseSucceed,
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}, &sandboxv1alpha1.SandboxSnapshot{}).
		WithObjects(releasedPod, bs, snap).
		Build()

	r := &BatchSandboxReconciler{
		Client:              c,
		APIReader:           c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	res, err := r.syncPauseOrClear(context.Background(), bs)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, res)

	updatedBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-queued-resume"}, updatedBS))
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updatedBS.Status.Phase)
	assert.Equal(t, int64(3), updatedBS.Status.PauseObservedGeneration)
	assert.Equal(t, "test-pool", updatedBS.Spec.PoolRef)

	var cond *sandboxv1alpha1.BatchSandboxCondition
	for i := range updatedBS.Status.Conditions {
		if updatedBS.Status.Conditions[i].Type == sandboxv1alpha1.BatchSandboxConditionPauseFailed {
			cond = &updatedBS.Status.Conditions[i]
			break
		}
	}
	require.NotNil(t, cond)
	assert.Equal(t, sandboxv1alpha1.ConditionTrue, cond.Status)
	assert.Equal(t, "PodNotFound", cond.Reason)

	// A subsequent resume attempt (Generation=4, spec.pause=false) must be refused
	// without detaching poolRef or panicking on nil Spec.Template.
	updatedBS.Generation = 4
	require.NoError(t, c.Update(context.Background(), updatedBS))

	reconcileRes, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "sbx-queued-resume"},
	})
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, reconcileRes)

	afterReconcile := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx-queued-resume"}, afterReconcile))
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, afterReconcile.Status.Phase)
	assert.Equal(t, int64(4), afterReconcile.Status.PauseObservedGeneration)
	assert.Equal(t, "test-pool", afterReconcile.Spec.PoolRef)
	assert.True(t, hasTrueBatchSandboxCondition(afterReconcile.Status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed))
}

func TestSyncPauseOrClear_UnlabelledSameNamePodTransitionsToFailed(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	unrelatedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-1",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "unrelated:latest"}}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-unlabelled-pod",
			Namespace:  "default",
			Generation: 2,
			UID:        "sbx-unlabelled-uid",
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
			Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
			PauseObservedGeneration: 2,
		},
	}
	snap := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      internalPauseSnapshotName(bs.Name),
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseSucceed,
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}, &sandboxv1alpha1.SandboxSnapshot{}).
		WithObjects(unrelatedPod, bs, snap).
		Build()

	r := &BatchSandboxReconciler{
		Client:              c,
		APIReader:           c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	res, err := r.syncPauseOrClear(context.Background(), bs)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, res)

	updatedBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: bs.Name}, updatedBS))
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updatedBS.Status.Phase)
	assert.Equal(t, "test-pool", updatedBS.Spec.PoolRef)

	updatedPod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pool-pod-1"}, updatedPod))
	_, hasEvict := updatedPod.Labels[eviction.LabelEvict]
	assert.False(t, hasEvict, "unrelated pod without pool-name label must not be marked for eviction")
}

func TestContinueResume_RefusesDetachWhenTemplateIsNil(t *testing.T) {
	for _, format := range []sandboxv1alpha1.SandboxSnapshotFormat{"", sandboxv1alpha1.SandboxSnapshotFormatQEMUV1} {
		t.Run("format="+string(format), func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "sbx-nil-template",
					Namespace:  "default",
					Generation: 3,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Pause:    ptr.To(false),
					PoolRef:  "test-pool",
					Replicas: ptr.To(int32(1)),
				},
				Status: sandboxv1alpha1.BatchSandboxStatus{
					Phase:                   sandboxv1alpha1.BatchSandboxPhaseResuming,
					PauseObservedGeneration: 3,
				},
			}
			snap := &sandboxv1alpha1.SandboxSnapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      internalPauseSnapshotName(bs.Name),
					Namespace: "default",
				},
				Status: sandboxv1alpha1.SandboxSnapshotStatus{
					Phase:  sandboxv1alpha1.SandboxSnapshotPhaseSucceed,
					Format: format,
				},
			}

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}, &sandboxv1alpha1.SandboxSnapshot{}).
				WithObjects(bs, snap).
				Build()
			r := &BatchSandboxReconciler{
				Client:              c,
				APIReader:           c,
				Scheme:              scheme,
				Recorder:            record.NewFakeRecorder(10),
				StatusRVExpectation: expectations.NewResourceVersionExpectation(),
			}

			res, err := r.continueResume(context.Background(), bs)
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, res)

			updated := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: bs.Name}, updated))
			assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
			assert.Equal(t, "test-pool", updated.Spec.PoolRef)
			assert.True(t, hasTrueBatchSandboxCondition(updated.Status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed))
		})
	}
}

func TestSyncPauseOrClear_SnapshotFailedAlignsFindPodForSandbox(t *testing.T) {
	now := metav1.Now()
	for _, tc := range []struct {
		name         string
		pod          *corev1.Pod
		extraAnnoKey string
	}{
		{
			name: "released pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pool-pod-1",
					Namespace: "default",
					Labels:    map[string]string{labelPoolName: "test-pool"},
				},
			},
			extraAnnoKey: annoAllocReleasedKey,
		},
		{
			name: "terminating pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "pool-pod-1",
					Namespace:         "default",
					Labels:            map[string]string{labelPoolName: "test-pool"},
					DeletionTimestamp: &now,
					Finalizers:        []string{"test/finalizer"},
				},
			},
		},
		{
			name: "unlabelled same-name pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pool-pod-1",
					Namespace: "default",
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

			annos := map[string]string{
				annoAllocStatusKey: `{"pods":["pool-pod-1"],"poolRef":"test-pool","generation":2}`,
			}
			if tc.extraAnnoKey != "" {
				annos[tc.extraAnnoKey] = `{"pods":["pool-pod-1"]}`
			}
			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "sbx-snap-failed",
					Namespace:   "default",
					Generation:  2,
					Annotations: annos,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Pause:    ptr.To(true),
					PoolRef:  "test-pool",
					Replicas: ptr.To(int32(1)),
				},
				Status: sandboxv1alpha1.BatchSandboxStatus{
					Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
					PauseObservedGeneration: 2,
				},
			}
			snap := &sandboxv1alpha1.SandboxSnapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      internalPauseSnapshotName(bs.Name),
					Namespace: "default",
				},
				Status: sandboxv1alpha1.SandboxSnapshotStatus{
					Phase: sandboxv1alpha1.SandboxSnapshotPhaseFailed,
				},
			}

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}, &sandboxv1alpha1.SandboxSnapshot{}).
				WithObjects(tc.pod, bs, snap).
				Build()
			r := &BatchSandboxReconciler{
				Client:              c,
				APIReader:           c,
				Scheme:              scheme,
				Recorder:            record.NewFakeRecorder(10),
				StatusRVExpectation: expectations.NewResourceVersionExpectation(),
			}

			res, err := r.syncPauseOrClear(context.Background(), bs)
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, res)

			updated := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: bs.Name}, updated))
			assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
			var pauseFailed *sandboxv1alpha1.BatchSandboxCondition
			for i := range updated.Status.Conditions {
				if updated.Status.Conditions[i].Type == sandboxv1alpha1.BatchSandboxConditionPauseFailed {
					pauseFailed = &updated.Status.Conditions[i]
					break
				}
			}
			require.NotNil(t, pauseFailed)
			assert.Equal(t, sandboxv1alpha1.ConditionTrue, pauseFailed.Status)
			assert.Equal(t, "PodNotFound", pauseFailed.Reason)
		})
	}
}

func TestContinueResume_PropagatesStatusErrorWhenTemplateIsNil(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "sbx-continue-resume-err",
			Namespace:  "default",
			Generation: 3,
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Pause:    ptr.To(false),
			PoolRef:  "test-pool",
			Replicas: ptr.To(int32(1)),
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			Phase:                   sandboxv1alpha1.BatchSandboxPhaseResuming,
			PauseObservedGeneration: 2,
		},
	}
	snap := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      internalPauseSnapshotName(bs.Name),
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseSucceed,
		},
	}

	var failStatusUpdate atomic.Bool
	failStatusUpdate.Store(true)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}, &sandboxv1alpha1.SandboxSnapshot{}).
		WithObjects(bs, snap).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if subResourceName == "status" && failStatusUpdate.Load() {
					return fmt.Errorf("injected transient status update error")
				}
				return client.Status().Update(ctx, obj, opts...)
			},
		}).
		Build()

	r := &BatchSandboxReconciler{
		Client:              c,
		APIReader:           c,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(10),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	_, err := r.continueResume(context.Background(), bs.DeepCopy())
	require.Error(t, err)

	failStatusUpdate.Store(false)
	res, err := r.continueResume(context.Background(), bs.DeepCopy())
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, res)

	updated := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: bs.Name}, updated))
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	assert.Equal(t, "test-pool", updated.Spec.PoolRef)
	assert.Nil(t, updated.Spec.Template)
	var resumeFailed *sandboxv1alpha1.BatchSandboxCondition
	for i := range updated.Status.Conditions {
		if updated.Status.Conditions[i].Type == sandboxv1alpha1.BatchSandboxConditionResumeFailed {
			resumeFailed = &updated.Status.Conditions[i]
			break
		}
	}
	require.NotNil(t, resumeFailed)
	assert.Equal(t, sandboxv1alpha1.ConditionTrue, resumeFailed.Status)
	assert.Equal(t, "NoTemplate", resumeFailed.Reason)
}
