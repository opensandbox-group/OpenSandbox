// Copyright 2026 The OpenSandbox Authors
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	controllerutils "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/controller"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
)

func slowStartTestReconciler(t *testing.T) (*PoolReconciler, *sandboxv1alpha1.Pool) {
	t.Helper()
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })
	r := stabilityTestReconciler(t)
	r.Recorder = record.NewFakeRecorder(200)
	pool := finishedTestPool(t, intstr.FromString("100%"))
	pool.Spec.Template.Labels = map[string]string{"template": "preserved"}
	pool.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "shared", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "existing-pvc"},
	}}}
	return r, pool
}

func TestCreatePoolPodsPreservesTemplateAndExpectations(t *testing.T) {
	for _, count := range []int32{0, 1, 3, 10, 50, 100} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			r, pool := slowStartTestReconciler(t)
			before := pool.DeepCopy()
			require.NoError(t, r.createPoolPods(context.Background(), pool, "revision-a", count))
			require.Equal(t, before, pool)
			var pods corev1.PodList
			require.NoError(t, r.List(context.Background(), &pods))
			require.Len(t, pods.Items, int(count))
			expected := poolScaleExpectations.GetExpectations(controllerutils.GetControllerKey(pool))[expectations.Create]
			require.Len(t, expected, int(count))
			for _, pod := range pods.Items {
				require.Equal(t, "revision-a", pod.Labels[labelPoolRevision])
				require.Equal(t, pool.Name, pod.Labels[labelPoolName])
				require.Equal(t, "preserved", pod.Labels["template"])
				require.Equal(t, before.Spec.Template.Spec, pod.Spec)
				require.Equal(t, pool.UID, pod.OwnerReferences[0].UID)
				require.True(t, expected.Has(pod.Name))
			}
		})
	}
}

type poolCreateAttempt struct {
	id      int32
	release chan struct{}
}

func nextPoolCreate(t *testing.T, started <-chan poolCreateAttempt) poolCreateAttempt {
	t.Helper()
	select {
	case attempt := <-started:
		return attempt
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pool pod creation")
		return poolCreateAttempt{}
	}
}

func TestCreatePoolPodsIncreasesBatchSizeWithinBound(t *testing.T) {
	r, pool := slowStartTestReconciler(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	started := make(chan poolCreateAttempt, 50)
	var active, maximum atomic.Int32
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			n := active.Add(1)
			defer active.Add(-1)
			for old := maximum.Load(); n > old && !maximum.CompareAndSwap(old, n); old = maximum.Load() {
			}
			a := poolCreateAttempt{release: make(chan struct{})}
			started <- a
			select {
			case <-a.release:
				return c.Create(ctx, obj, opts...)
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	done := make(chan error, 1)
	go func() { done <- r.createPoolPods(ctx, pool, "revision", 50) }()
	for _, size := range []int{1, 2, 4, 8, 16, 16, 3} {
		batch := make([]poolCreateAttempt, size)
		for i := range batch {
			batch[i] = nextPoolCreate(t, started)
		}
		require.EqualValues(t, size, active.Load())
		select {
		case <-started:
			t.Fatal("next batch started before the current batch completed")
		default:
		}
		for _, attempt := range batch {
			close(attempt.release)
		}
	}
	require.NoError(t, <-done)
	require.EqualValues(t, 16, maximum.Load())
	require.Zero(t, active.Load())
}

func TestCreatePoolPodsStopsAfterFailedBatchAndWaitsForInflight(t *testing.T) {
	r, pool := slowStartTestReconciler(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	started := make(chan poolCreateAttempt, 10)
	var calls atomic.Int32
	failed := errors.New("admission rejected")
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			a := poolCreateAttempt{id: calls.Add(1), release: make(chan struct{})}
			started <- a
			select {
			case <-a.release:
			case <-ctx.Done():
				return ctx.Err()
			}
			if a.id == 2 {
				return failed
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	done := make(chan error, 1)
	go func() { done <- r.createPoolPods(ctx, pool, "revision", 10) }()
	close(nextPoolCreate(t, started).release)
	a, b := nextPoolCreate(t, started), nextPoolCreate(t, started)
	if a.id != 2 {
		a, b = b, a
	}
	close(a.release)
	select {
	case err := <-done:
		t.Fatalf("returned before in-flight create completed: %v", err)
	default:
	}
	close(b.release)
	require.ErrorIs(t, <-done, failed)
	require.EqualValues(t, 3, calls.Load())
	var pods corev1.PodList
	require.NoError(t, r.List(context.Background(), &pods))
	require.Len(t, pods.Items, 2)
	require.Len(t, poolScaleExpectations.GetExpectations(controllerutils.GetControllerKey(pool))[expectations.Create], 2)
}

func TestCreatePoolPodsHonorsCancellation(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprint("before-first-create-", before), func(t *testing.T) {
			r, pool := slowStartTestReconciler(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls atomic.Int32
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					calls.Add(1)
					if err := c.Create(ctx, obj, opts...); err != nil {
						return err
					}
					cancel()
					return nil
				},
			})
			if before {
				cancel()
			}
			require.ErrorIs(t, r.createPoolPods(ctx, pool, "revision", 10), context.Canceled)
			want := int32(1)
			if before {
				want = 0
			}
			require.Equal(t, want, calls.Load())
			require.Len(t, poolScaleExpectations.GetExpectations(controllerutils.GetControllerKey(pool))[expectations.Create], int(want))
		})
	}
}

func TestCreatePoolPodsCancelsInflightBatch(t *testing.T) {
	r, pool := slowStartTestReconciler(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan poolCreateAttempt, 10)
	var active, calls atomic.Int32
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			calls.Add(1)
			active.Add(1)
			defer active.Add(-1)
			attempt := poolCreateAttempt{release: make(chan struct{})}
			started <- attempt
			select {
			case <-attempt.release:
				return c.Create(ctx, obj, opts...)
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	done := make(chan error, 1)
	go func() { done <- r.createPoolPods(ctx, pool, "revision", 10) }()
	close(nextPoolCreate(t, started).release)
	nextPoolCreate(t, started)
	nextPoolCreate(t, started)
	require.EqualValues(t, 2, active.Load())
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled creates to exit")
	}
	require.Zero(t, active.Load())
	require.EqualValues(t, 3, calls.Load())

	var pods corev1.PodList
	require.NoError(t, r.List(context.Background(), &pods))
	require.Len(t, pods.Items, 1)
	expected := poolScaleExpectations.GetExpectations(controllerutils.GetControllerKey(pool))[expectations.Create]
	require.Len(t, expected, 1)
	require.True(t, expected.Has(pods.Items[0].Name))
}

func TestScalePoolConcurrentCreatePreservesCapacityBudget(t *testing.T) {
	r, pool := slowStartTestReconciler(t)
	pool.Spec.CapacitySpec.BufferMin = 10
	pool.Spec.CapacitySpec.BufferMax = 10
	maxUnavailable := intstr.FromInt(4)
	pool.Spec.ScaleStrategy.MaxUnavailable = &maxUnavailable
	pending := stabilityTestPod("pending", false, time.Now())
	require.NoError(t, r.Create(context.Background(), pending))
	_, err := r.scalePool(context.Background(), pool, &scaleArgs{
		pods: []*corev1.Pod{pending}, totalPodCnt: 1, idlePods: []string{pending.Name}, updateRevision: "revision",
	})
	require.NoError(t, err)
	var pods corev1.PodList
	require.NoError(t, r.List(context.Background(), &pods))
	require.Len(t, pods.Items, 4)
	require.Len(t, poolScaleExpectations.GetExpectations(controllerutils.GetControllerKey(pool))[expectations.Create], 3)
}
