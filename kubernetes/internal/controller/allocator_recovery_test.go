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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

func newRecoveryTestSandbox(namespace, name, poolName string, annotations map[string]string) *sandboxv1alpha1.BatchSandbox {
	return &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: annotations,
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: poolName},
	}
}

func recoveryTestAllocationJSON(t *testing.T, pods ...string) string {
	t.Helper()
	raw, err := json.Marshal(&sandboxAllocation{Pods: pods})
	require.NoError(t, err)
	return string(raw)
}

func TestInMemoryAllocationStore_RecoverPoolIsolatesMalformedMetadata(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	healthy := newRecoveryTestSandbox("default", "healthy", "pool-a", map[string]string{
		annoAllocStatusKey: recoveryTestAllocationJSON(t, "pod-a"),
	})
	badReleased := newRecoveryTestSandbox("default", "bad-released", "pool-b", map[string]string{
		annoAllocStatusKey:   recoveryTestAllocationJSON(t, "pod-b"),
		annoAllocReleasedKey: "{",
	})
	badAllocation := newRecoveryTestSandbox("default", "bad-allocation", "pool-c", map[string]string{
		annoAllocStatusKey: "{",
	})

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&sandboxv1alpha1.BatchSandbox{}, fieldindex.IndexNameForPoolRef, fieldindex.PoolRefIndexFunc).
		WithObjects(healthy, badReleased, badAllocation).Build()
	store := newInMemoryAllocationStore().(*inMemoryAllocationStore)
	ctx := context.Background()

	require.NoError(t, store.RecoverPool(ctx, c, "default", "pool-a"))
	assert.Equal(t, "healthy", store.pools["default/pool-a"].data["pod-a"])

	err := store.RecoverPool(ctx, c, "default", "pool-b")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad-released")
	_, published := store.pools["default/pool-b"]
	assert.False(t, published, "a malformed record must not publish a partial pool snapshot")

	err = store.RecoverPool(ctx, c, "default", "pool-c")
	require.Error(t, err)
	_, published = store.pools["default/pool-c"]
	assert.False(t, published, "a malformed alloc-status must not publish a partial pool snapshot")

	// Repairing the record recovers the pool without recreating the store.
	repaired := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(badReleased), repaired))
	repaired.Annotations[annoAllocReleasedKey] = `{"pods":[]}`
	require.NoError(t, c.Update(ctx, repaired))

	require.NoError(t, store.RecoverPool(ctx, c, "default", "pool-b"))
	assert.Equal(t, "bad-released", store.pools["default/pool-b"].data["pod-b"])
}

func TestInMemoryAllocationStore_RecoverPoolScopesListToNamespaceAndPool(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	healthy := newRecoveryTestSandbox("default", "healthy", "pool-a", map[string]string{
		annoAllocStatusKey: recoveryTestAllocationJSON(t, "pod-a"),
	})
	malformedOtherPool := newRecoveryTestSandbox("default", "other-pool", "pool-b", map[string]string{
		annoAllocStatusKey: "{",
	})
	malformedOtherNamespace := newRecoveryTestSandbox("other", "other-ns", "pool-a", map[string]string{
		annoAllocStatusKey: "{",
	})
	base := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&sandboxv1alpha1.BatchSandbox{}, fieldindex.IndexNameForPoolRef, fieldindex.PoolRefIndexFunc).
		WithObjects(healthy, malformedOtherPool, malformedOtherNamespace).Build()

	var listOpts client.ListOptions
	c := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			listOpts = client.ListOptions{}
			for _, opt := range opts {
				opt.ApplyToList(&listOpts)
			}
			return c.List(ctx, list, opts...)
		},
	})
	store := newInMemoryAllocationStore().(*inMemoryAllocationStore)
	require.NoError(t, store.RecoverPool(context.Background(), c, "default", "pool-a"))
	assert.Equal(t, "default", listOpts.Namespace)
	assert.Equal(t, "poolRef=pool-a", listOpts.FieldSelector.String())
	assert.Equal(t, map[string]string{"pod-a": "healthy"}, store.pools["default/pool-a"].data)
}

type listErrorClient struct {
	client.Client
	err error
}

func (c listErrorClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.err
}

func TestInMemoryAllocationStore_RecoverPoolKeepsSnapshotOnListFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	healthy := newRecoveryTestSandbox("default", "healthy", "pool-a", map[string]string{
		annoAllocStatusKey: recoveryTestAllocationJSON(t, "pod-a"),
	})
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&sandboxv1alpha1.BatchSandbox{}, fieldindex.IndexNameForPoolRef, fieldindex.PoolRefIndexFunc).
		WithObjects(healthy).Build()
	store := newInMemoryAllocationStore().(*inMemoryAllocationStore)
	ctx := context.Background()

	require.NoError(t, store.RecoverPool(ctx, fakeClient, "default", "pool-a"))

	listErr := errors.New("list failed")
	err := store.RecoverPool(ctx, listErrorClient{Client: fakeClient, err: listErr}, "default", "pool-a")
	require.ErrorIs(t, err, listErr)
	assert.Equal(t, "healthy", store.pools["default/pool-a"].data["pod-a"], "a failed list must not be treated as an empty allocation set")
}

func TestDefaultAllocator_PoolRecoveryIsolationAndRetry(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))

	healthy := newRecoveryTestSandbox("default", "healthy", "pool-a", map[string]string{
		annoAllocStatusKey: recoveryTestAllocationJSON(t, "pod-a"),
	})
	broken := newRecoveryTestSandbox("default", "broken", "pool-b", map[string]string{
		annoAllocStatusKey:   recoveryTestAllocationJSON(t, "pod-b"),
		annoAllocReleasedKey: "{",
	})
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&sandboxv1alpha1.BatchSandbox{}, fieldindex.IndexNameForPoolRef, fieldindex.PoolRefIndexFunc).
		WithObjects(healthy, broken).Build()
	allocator := NewDefaultAllocator(c, c)
	ctx := context.Background()

	poolA := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pool-a"}}
	poolB := &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pool-b"}}

	allocationA, err := allocator.GetPoolAllocation(ctx, poolA)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"pod-a": "healthy"}, allocationA)

	_, err = allocator.GetPoolAllocation(ctx, poolB)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pool-b")

	// Healthy pool keeps serving while the malformed pool is unavailable.
	allocationA, err = allocator.GetPoolAllocation(ctx, poolA)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"pod-a": "healthy"}, allocationA)

	repaired := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(broken), repaired))
	repaired.Annotations[annoAllocReleasedKey] = `{"pods":[]}`
	require.NoError(t, c.Update(ctx, repaired))

	allocationB, err := allocator.GetPoolAllocation(ctx, poolB)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"pod-b": "broken"}, allocationB)
}
