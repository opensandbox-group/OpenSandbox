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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// TestDetachedPooledSandboxFindPodForSandboxUsesOwnPod reproduces the state left
// behind after a pooled BatchSandbox is paused and resumed: spec.poolRef is empty
// and spec.template is concrete, but the alloc-status annotation still names the
// former pool Pod. The former pool Pod may still be Running because another
// BatchSandbox picked it up, so the snapshot controller must not use it.
func TestDetachedPooledSandboxFindPodForSandboxUsesOwnPod(t *testing.T) {
	ctx := context.Background()
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "resumed",
			Namespace: "default",
			UID:       "resumed-uid",
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["former-pool-pod"],"poolRef":"pool-a","generation":1}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef:  "",
			Replicas: ptr.To(int32(1)),
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "resumed-image:latest"}},
				},
			},
		},
	}
	formerPoolPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "former-pool-pod",
			Namespace: "default",
			Labels:    map[string]string{labelPoolName: "pool-a"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	resumedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      batchSandboxPodName(bs, batchSandboxFirstPodIndex),
			Namespace: "default",
			Labels:    map[string]string{labelBatchSandboxNameKey: bs.Name},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	r := newTestSnapshotReconciler(bs, formerPoolPod, resumedPod)

	pod, err := r.findPodForSandbox(ctx, bs, bs.Namespace)
	require.NoError(t, err)
	assert.Equal(t, resumedPod.Name, pod.Name, "snapshot must target the resumed sandbox Pod, not the former pool Pod")
}

// TestPooledSandboxFindPodForSandboxSkipsReleasedAndTerminatingPods verifies that
// a pooled sandbox's alloc-status does not select Pods it no longer owns.
func TestPooledSandboxFindPodForSandboxSkipsReleasedAndTerminatingPods(t *testing.T) {
	ctx := context.Background()
	now := metav1.Now()
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pooled",
			Namespace: "default",
			UID:       "pooled-uid",
			Annotations: map[string]string{
				annoAllocStatusKey:  `{"pods":["released-pod","terminating-pod","active-pod"],"poolRef":"pool-a","generation":1}`,
				annoAllocReleaseKey: `{"pods":["released-pod"]}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool-a", Replicas: ptr.To(int32(1))},
	}
	releasedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "released-pod", Namespace: "default"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	terminatingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "terminating-pod",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{"test"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	activePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "active-pod", Namespace: "default"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	r := newTestSnapshotReconciler(bs, releasedPod, terminatingPod, activePod)

	pod, err := r.findPodForSandbox(ctx, bs, bs.Namespace)
	require.NoError(t, err)
	assert.Equal(t, activePod.Name, pod.Name, "snapshot must skip released and terminating Pods")
}

// TestDetachedPooledSandboxRecoverKeepsFormerPoolPodsReserved reproduces a
// controller restart between completePause detaching a pooled BatchSandbox and
// the pool reconciler recycling its source Pod. Recover must keep the former pool
// Pod reserved so it is recycled instead of being handed out as a clean buffer Pod.
func TestDetachedPooledSandboxRecoverKeepsFormerPoolPodsReserved(t *testing.T) {
	ctx := context.Background()
	detached := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "detached",
			Namespace: "default",
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["former-pool-pod","contested-pod"],"poolRef":"pool-a","generation":1}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef:  "",
			Replicas: ptr.To(int32(1)),
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "resumed-image:latest"}},
				},
			},
		},
	}
	active := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "active",
			Namespace: "default",
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["contested-pod"],"poolRef":"pool-a","generation":2}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: "pool-a"},
	}
	recycled := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "recycled",
			Namespace: "default",
			Annotations: map[string]string{
				annoAllocStatusKey:   `{"pods":["recycled-pool-pod"],"poolRef":"pool-a","generation":1}`,
				annoAllocReleasedKey: `{"pods":["recycled-pool-pod"]}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: ""},
	}
	plain := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "default"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: ""},
	}

	c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(detached, active, recycled, plain).Build()
	store := newInMemoryAllocationStore().(*inMemoryAllocationStore)

	require.NoError(t, store.Recover(ctx, c))

	entry, ok := store.pools["default/pool-a"]
	require.True(t, ok, "detached sandbox's former pool must be recovered")
	assert.Equal(t, detached.Name, entry.data["former-pool-pod"],
		"unrecycled former pool Pod must stay reserved to its detached sandbox")
	assert.Equal(t, active.Name, entry.data["contested-pod"],
		"an attached sandbox's live claim must win over a stale detached record")
	assert.NotContains(t, entry.data, "recycled-pool-pod",
		"completed recycling must not keep the Pod reserved")
}
