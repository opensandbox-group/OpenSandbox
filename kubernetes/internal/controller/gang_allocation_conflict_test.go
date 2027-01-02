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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

func TestSetAllocationGuardsFirstAllocationWithResourceVersion(t *testing.T) {
	environment := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	apiClient, err := client.NewWithWatch(config, client.Options{Scheme: testscheme})
	require.NoError(t, err)
	ctx := context.Background()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "gang-allocation-"}}
	require.NoError(t, apiClient.Create(ctx, namespace))
	t.Cleanup(func() { require.NoError(t, apiClient.Delete(ctx, namespace)) })
	syncer := NewDefaultAllocator(apiClient, apiClient).(*defaultAllocator).syncer

	newSandbox := func(name string) *sandboxv1alpha1.BatchSandbox {
		return &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace.Name},
			Spec: sandboxv1alpha1.BatchSandboxSpec{
				PoolRef:          "pool",
				Replicas:         ptr.To(int32(4)),
				AllocationPolicy: &sandboxv1alpha1.BatchSandboxAllocationPolicy{MinAvailable: ptr.To(int32(2))},
			},
		}
	}
	raiseMinAvailable := func(t *testing.T, sandbox *sandboxv1alpha1.BatchSandbox) {
		t.Helper()
		latest := &sandboxv1alpha1.BatchSandbox{}
		require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(sandbox), latest))
		latest.Spec.AllocationPolicy.MinAvailable = ptr.To(int32(4))
		require.NoError(t, apiClient.Update(ctx, latest))
	}

	t.Run("first allocation conflicts with a concurrent spec update", func(t *testing.T) {
		sandbox := newSandbox("first-allocation")
		require.NoError(t, apiClient.Create(ctx, sandbox))
		scheduled := sandbox.DeepCopy()
		raiseMinAvailable(t, sandbox)

		err := syncer.SetAllocation(ctx, scheduled, &sandboxAllocation{Pods: []string{"pod-1", "pod-2"}})
		require.True(t, apierrors.IsConflict(err), "first allocation must be guarded by the scheduled resourceVersion, got %v", err)

		stored := &sandboxv1alpha1.BatchSandbox{}
		require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(sandbox), stored))
		require.NotContains(t, stored.Annotations, annoAllocStatusKey)
		require.NotContains(t, stored.Finalizers, finalizerPoolAllocation)

		require.NoError(t, syncer.SetAllocation(ctx, stored, &sandboxAllocation{Pods: []string{"pod-1", "pod-2"}}))
		require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(sandbox), stored))
		allocation, err := parseSandboxAllocation(stored)
		require.NoError(t, err)
		require.Equal(t, []string{"pod-1", "pod-2"}, allocation.Pods)
		require.Contains(t, stored.Finalizers, finalizerPoolAllocation)
	})

	t.Run("subsequent allocation is not guarded", func(t *testing.T) {
		sandbox := newSandbox("subsequent-allocation")
		sandbox.Annotations = map[string]string{annoAllocStatusKey: `{"pods":["pod-1"]}`}
		sandbox.Finalizers = []string{finalizerPoolAllocation}
		require.NoError(t, apiClient.Create(ctx, sandbox))
		listed := sandbox.DeepCopy()
		raiseMinAvailable(t, sandbox)

		require.NoError(t, syncer.SetAllocation(ctx, listed, &sandboxAllocation{Pods: []string{"pod-1", "pod-2"}}))
		stored := &sandboxv1alpha1.BatchSandbox{}
		require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(sandbox), stored))
		allocation, err := parseSandboxAllocation(stored)
		require.NoError(t, err)
		require.Equal(t, []string{"pod-1", "pod-2"}, allocation.Pods)
	})
}

func TestGangAllocationRecomputesAfterFirstAllocationConflict(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	ctx := context.Background()
	environment := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:  testscheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	require.NoError(t, err)
	require.NoError(t, fieldindex.RegisterFieldIndexes(mgr.GetCache()))
	mgrCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(mgrCtx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	require.True(t, mgr.GetCache().WaitForCacheSync(mgrCtx))
	apiClient, err := client.NewWithWatch(config, client.Options{Scheme: testscheme})
	require.NoError(t, err)
	r := &PoolReconciler{
		Client:    mgr.GetClient(),
		APIReader: apiClient,
		Scheme:    testscheme,
		Recorder:  record.NewFakeRecorder(20),
		Allocator: NewDefaultAllocator(mgr.GetClient(), apiClient),
	}
	key := client.ObjectKey{Namespace: "default", Name: "gang-conflict"}
	req := ctrl.Request{NamespacedName: key}
	t.Cleanup(func() { poolScaleExpectations.DeleteExpectations(req.String()) })

	maxUnavailable := intstr.FromString("100%")
	pool := &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Spec: sandboxv1alpha1.PoolSpec{
			CapacitySpec:  sandboxv1alpha1.CapacitySpec{PoolMax: 4, BufferMin: 0, BufferMax: 0},
			ScaleStrategy: &sandboxv1alpha1.ScaleStrategy{MaxUnavailable: &maxUnavailable},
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

	revision, err := r.calculateRevision(pool)
	require.NoError(t, err)
	for _, name := range []string{"gang-pod-1", "gang-pod-2"} {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: key.Namespace,
				Labels:          map[string]string{labelPoolName: poolNameLabelValue(pool.Name, pool.UID), labelPoolRevision: revision},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.GroupVersion.WithKind("Pool"))},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
		}
		require.NoError(t, r.Create(ctx, pod))
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		require.NoError(t, r.Status().Update(ctx, pod))
	}

	minAvailable := int32(2)
	sandbox := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "gang", Namespace: key.Namespace},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef:          pool.Name,
			Replicas:         ptr.To(int32(4)),
			AllocationPolicy: &sandboxv1alpha1.BatchSandboxAllocationPolicy{MinAvailable: &minAvailable},
		},
	}
	require.NoError(t, r.Create(ctx, sandbox))
	require.Eventually(t, func() bool {
		var cachedPool, livePool sandboxv1alpha1.Pool
		if r.Get(ctx, key, &cachedPool) != nil || r.APIReader.Get(ctx, key, &livePool) != nil || cachedPool.ResourceVersion != livePool.ResourceVersion {
			return false
		}
		var cachedSandbox sandboxv1alpha1.BatchSandbox
		if r.Get(ctx, client.ObjectKeyFromObject(sandbox), &cachedSandbox) != nil || cachedSandbox.ResourceVersion != sandbox.ResourceVersion {
			return false
		}
		var podList corev1.PodList
		if r.List(ctx, &podList, client.InNamespace(key.Namespace)) != nil {
			return false
		}
		ready := 0
		for i := range podList.Items {
			if utils.IsPodReady(&podList.Items[i]) && metav1.IsControlledBy(&podList.Items[i], pool) {
				ready++
			}
		}
		return ready == 2
	}, 5*time.Second, 20*time.Millisecond)

	// Raise minAvailable after the schedule picked the two ready Pods but
	// before the first allocation patch reaches the API server.
	var raised atomic.Bool
	intercepted := interceptor.NewClient(apiClient, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if sbx, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok && sbx.Name == sandbox.Name && !raised.Swap(true) {
				data, err := patch.Data(obj)
				require.NoError(t, err)
				if strings.Contains(string(data), annoAllocStatusKey) {
					latest := &sandboxv1alpha1.BatchSandbox{}
					require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(sandbox), latest))
					latest.Spec.AllocationPolicy.MinAvailable = ptr.To(int32(4))
					require.NoError(t, r.Client.Update(ctx, latest))
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	r.Allocator = NewDefaultAllocator(intercepted, r.APIReader)

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.True(t, raised.Load(), "the first allocation patch must have been attempted")

	stored := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(sandbox), stored))
	require.EqualValues(t, 2, stored.Generation)
	require.EqualValues(t, 4, *stored.Spec.AllocationPolicy.MinAvailable)
	allocation, err := parseSandboxAllocation(stored)
	require.NoError(t, err)
	require.Empty(t, allocation.Pods, "the stale two-Pod allocation must not be written once the threshold was raised")
	require.NotContains(t, stored.Finalizers, finalizerPoolAllocation)

	latestPool := &sandboxv1alpha1.Pool{}
	require.NoError(t, r.APIReader.Get(ctx, key, latestPool))
	poolAllocation, err := r.Allocator.GetPoolAllocation(ctx, latestPool)
	require.NoError(t, err)
	require.Empty(t, poolAllocation)

	var podList corev1.PodList
	require.NoError(t, r.APIReader.List(ctx, &podList, client.InNamespace(key.Namespace)))
	owned := 0
	for i := range podList.Items {
		if metav1.IsControlledBy(&podList.Items[i], pool) {
			owned++
		}
	}
	require.Equal(t, 4, owned, "the deferred gang demand should scale the pool to four Pods")

	// The two ready Pods stayed available, so a later two-replica request gets both.
	require.Eventually(t, func() bool {
		var cachedPool, livePool sandboxv1alpha1.Pool
		if r.Get(ctx, key, &cachedPool) != nil || r.APIReader.Get(ctx, key, &livePool) != nil || cachedPool.ResourceVersion != livePool.ResourceVersion {
			return false
		}
		var pods corev1.PodList
		return r.List(ctx, &pods, client.InNamespace(key.Namespace)) == nil && len(pods.Items) == 4
	}, 5*time.Second, 20*time.Millisecond)

	later := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "later", Namespace: key.Namespace},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool.Name, Replicas: ptr.To(int32(2))},
	}
	require.NoError(t, r.Create(ctx, later))
	require.Eventually(t, func() bool {
		var cached sandboxv1alpha1.BatchSandbox
		return r.Get(ctx, client.ObjectKeyFromObject(later), &cached) == nil && cached.ResourceVersion == later.ResourceVersion
	}, 5*time.Second, 20*time.Millisecond)
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	storedLater := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(later), storedLater))
	laterAllocation, err := parseSandboxAllocation(storedLater)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"gang-pod-1", "gang-pod-2"}, laterAllocation.Pods)
}
