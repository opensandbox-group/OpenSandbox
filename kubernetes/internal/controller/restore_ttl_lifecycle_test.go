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
	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"testing"
	"time"
)

func TestRestoreLifecycleTerminalRetainsExpirationAndRenewal(t *testing.T) {
	for _, phase := range []sandboxv1alpha1.BatchSandboxPhase{sandboxv1alpha1.BatchSandboxPhaseSucceed, sandboxv1alpha1.BatchSandboxPhaseFailed} {
		t.Run(string(phase), func(t *testing.T) {
			bs, _, scheme := restoreExecutorObjects(t, nil)
			bs.Status.Phase = phase
			bs.Spec.ExpireTime = &metav1.Time{Time: time.Now().Add(time.Hour)}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs).WithStatusSubresource(bs).Build()
			executor := NewMockRestoreExecutor(RestoreOutcomeSucceed)
			r := &BatchSandboxReconciler{Client: c, APIReader: c, RestoreExecutor: executor}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bs)}
			result, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)
			require.Greater(t, result.RequeueAfter, 59*time.Minute)
			require.LessOrEqual(t, result.RequeueAfter, time.Hour)
			require.Zero(t, executor.Attempts)
			current := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, c.Get(context.Background(), req.NamespacedName, current))
			current.Spec.ExpireTime = &metav1.Time{Time: time.Now().Add(2 * time.Hour)}
			require.NoError(t, c.Update(context.Background(), current))
			result, err = r.Reconcile(context.Background(), req)
			require.NoError(t, err)
			require.Greater(t, result.RequeueAfter, 119*time.Minute)
			require.Zero(t, executor.Attempts)
			require.NoError(t, c.Get(context.Background(), req.NamespacedName, current))
			current.Spec.ExpireTime = nil
			require.NoError(t, c.Update(context.Background(), current))
			result, err = r.Reconcile(context.Background(), req)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			require.Zero(t, executor.Attempts)
			pods := &corev1.PodList{}
			require.NoError(t, c.List(context.Background(), pods))
			require.Empty(t, pods.Items)
		})
	}
}
func TestRestoreLifecyclePendingUsesEarlierExpiration(t *testing.T) {
	bs, snap, scheme := restoreExecutorObjects(t, nil)
	bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePending
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snap).WithStatusSubresource(bs).Build()
	var expiresAt time.Time
	c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := reader.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if current, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok {
			// Exercise the in-memory subsecond requeue without metav1.Time's
			// wire truncation. API expiration is covered by the envtest suite.
			if expiresAt.IsZero() {
				expiresAt = time.Now().Add(750 * time.Millisecond)
			}
			current.Spec.ExpireTime = &metav1.Time{Time: expiresAt}
		}
		return nil
	}})
	executor := NewMockRestoreExecutor(RestoreOutcomeTimeout)
	executor.Timeout = time.Hour
	result, err := (&BatchSandboxReconciler{Client: c, APIReader: c, RestoreExecutor: executor}).Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bs)})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Less(t, result.RequeueAfter, 800*time.Millisecond)
}
func TestRestoreLifecycleExpirationReturnsBeforeExecutor(t *testing.T) {
	bs, snap, scheme := restoreExecutorObjects(t, nil)
	bs.Spec.ExpireTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snap).WithStatusSubresource(bs).Build()
	deletes := 0
	c := interceptor.NewClient(base, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		deletes++
		o := &client.DeleteOptions{}
		for _, v := range opts {
			v.ApplyToDelete(o)
		}
		require.NotNil(t, o.Preconditions)
		require.NotNil(t, o.Preconditions.UID)
		require.NotNil(t, o.Preconditions.ResourceVersion)
		return c.Delete(ctx, obj, opts...)
	}})
	executor := NewMockRestoreExecutor(RestoreOutcomeSucceed)
	_, err := (&BatchSandboxReconciler{Client: c, APIReader: base, RestoreExecutor: executor}).Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bs)})
	require.NoError(t, err)
	require.Equal(t, 1, deletes)
	require.Zero(t, executor.Attempts)
	require.True(t, apierrors.IsNotFound(base.Get(context.Background(), client.ObjectKeyFromObject(bs), &sandboxv1alpha1.BatchSandbox{})))
	require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(snap), snap))
}
func TestRestoreLifecycleExpiredCacheHonorsAuthoritativeRenewal(t *testing.T) {
	for _, mode := range []string{"renewed", "removed", "replacement", "read-error"} {
		t.Run(mode, func(t *testing.T) {
			bs, _, scheme := restoreExecutorObjects(t, nil)
			bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
			bs.Spec.ExpireTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
			live := bs.DeepCopy()
			live.Spec.ExpireTime = &metav1.Time{Time: time.Now().Add(time.Hour)}
			if mode == "removed" {
				live.Spec.ExpireTime = nil
			}
			if mode == "replacement" {
				live.UID = "replacement-uid"
			}
			base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).WithStatusSubresource(bs).Build()
			deletes := 0
			stale := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if b, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok {
					*b = *bs.DeepCopy()
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			}, Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deletes++
				return c.Delete(ctx, obj, opts...)
			}})
			var reader client.Reader = base
			failure := errors.New("authoritative read unavailable")
			if mode == "read-error" {
				reader = interceptor.NewClient(base, interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return failure
				}})
			}
			executor := NewMockRestoreExecutor(RestoreOutcomeSucceed)
			result, err := (&BatchSandboxReconciler{Client: stale, APIReader: reader, RestoreExecutor: executor}).Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bs)})
			if mode == "read-error" {
				require.ErrorIs(t, err, failure)
			} else {
				require.NoError(t, err)
			}
			if mode == "renewed" {
				require.Greater(t, result.RequeueAfter, 59*time.Minute)
			}
			require.Zero(t, deletes)
			require.Zero(t, executor.Attempts)
			require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(live), &sandboxv1alpha1.BatchSandbox{}))
		})
	}
}
func TestRestoreLifecycleRenewalRacingDeleteIsPreserved(t *testing.T) {
	bs, _, scheme := restoreExecutorObjects(t, nil)
	bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
	bs.Spec.ExpireTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs).WithStatusSubresource(bs).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		current := &sandboxv1alpha1.BatchSandbox{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(bs), current))
		current.Spec.ExpireTime = &metav1.Time{Time: time.Now().Add(time.Hour)}
		require.NoError(t, c.Update(ctx, current))
		return c.Delete(ctx, obj, opts...)
	}})
	_, err := (&BatchSandboxReconciler{Client: c, APIReader: base}).Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bs)})
	require.True(t, apierrors.IsConflict(err))
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	require.True(t, current.Spec.ExpireTime.After(time.Now()))
}
