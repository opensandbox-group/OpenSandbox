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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func TestPoolRecycleRetriesUncertainOwnershipAfterRecreation(t *testing.T) {
	ctx := context.Background()
	pool := &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default", UID: "replacement-pool"},
	}
	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "old-pod", Namespace: pool.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxv1alpha1.GroupVersion.String(), Kind: "Pool",
				Name: pool.Name, UID: "previous-pool", Controller: ptr.To(true),
			}},
		},
	}
	failRead := true
	unavailable := apierrors.NewServiceUnavailable("ownership temporarily unknown")
	apiReader := fake.NewClientBuilder().WithObjects(oldPod).WithInterceptorFuncs(
		interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if failRead {
					return unavailable
				}
				return c.Get(ctx, key, obj, opts...)
			},
		},
	).Build()
	reconciler := &PoolReconciler{APIReader: apiReader}
	toRecycle := map[string][]string{"old-sandbox": {oldPod.Name}}

	// The old Pod is absent from the new Pool's candidate list. A failed
	// uncached lookup does not prove it is absent or safe to hand back.
	succeeded, deletePods, err := reconciler.doRecycle(ctx, pool, nil, nil, toRecycle)
	require.ErrorIs(t, err, unavailable)
	require.Empty(t, succeeded)
	require.Empty(t, deletePods)

	failRead = false
	succeeded, deletePods, err = reconciler.doRecycle(ctx, pool, nil, nil, toRecycle)
	require.NoError(t, err)
	require.Equal(t, toRecycle, succeeded)
	require.Empty(t, deletePods, "the old Pool's Pod must not be deleted by the replacement")
}
