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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

type staleReleaseFixture struct {
	t      *testing.T
	ctx    context.Context
	r      *PoolReconciler
	pool   *sandboxv1alpha1.Pool
	podKey client.ObjectKey
	podUID types.UID
	execs  atomic.Int32
}

func newStaleReleaseFixture(t *testing.T, clients ...client.Client) *staleReleaseFixture {
	t.Helper()
	pool := recycleGuardTestPool(sandboxv1alpha1.RecycleTypeRestart)
	pool.Annotations = map[string]string{"sandbox.opensandbox.io/restart-config": `{"retryInterval":"1h","maxRetries":3}`}
	pod := recycleGuardTestPod(t, pool, "one-pod")
	pod.UID = "same-pod-uid"
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", ContainerID: "containerd://initial", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	f := &staleReleaseFixture{t: t, ctx: context.Background(), pool: pool, podKey: client.ObjectKeyFromObject(pod)}
	if len(clients) > 0 {
		c := clients[0]
		pool.UID = ""
		require.NoError(t, c.Create(f.ctx, pool))
		pod.UID = ""
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.GroupVersion.WithKind("Pool"))}
		pod.Spec.Containers = []corev1.Container{{Name: "main", Image: "unused:test"}}
		podStatus := pod.Status.DeepCopy()
		require.NoError(t, c.Create(f.ctx, pod))
		pod.Status = *podStatus
		require.NoError(t, c.Status().Update(f.ctx, pod))
		f.r = &PoolReconciler{Client: c, APIReader: c, Allocator: NewDefaultAllocator(c, c)}
	} else {
		f.r = newRecycleGuardTestReconciler(pool, pod)
	}
	f.podUID = pod.UID
	f.r.Recorder = record.NewFakeRecorder(1000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			f.execs.Add(1)
		}
		http.Error(w, "container not running", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	f.r.RestConfig = &rest.Config{Host: server.URL}
	return f
}

func (f *staleReleaseFixture) create(name string) *sandboxv1alpha1.BatchSandbox {
	replicas := int32(1)
	sb := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid")}, Spec: sandboxv1alpha1.BatchSandboxSpec{PoolRef: f.pool.Name, Replicas: &replicas}}
	require.NoError(f.t, f.r.Create(f.ctx, sb))
	return sb
}

func (f *staleReleaseFixture) latest(sb *sandboxv1alpha1.BatchSandbox) *sandboxv1alpha1.BatchSandbox {
	out := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(f.t, f.r.Get(f.ctx, client.ObjectKeyFromObject(sb), out))
	return out
}

func (f *staleReleaseFixture) pod() *corev1.Pod {
	pod := &corev1.Pod{}
	require.NoError(f.t, f.r.Get(f.ctx, f.podKey, pod))
	require.Equal(f.t, f.podUID, pod.UID)
	return pod
}

func (f *staleReleaseFixture) round(sandboxes ...*sandboxv1alpha1.BatchSandbox) *scheduleResult {
	result, err := f.r.scheduleSandbox(f.ctx, f.pool, sandboxes, []*corev1.Pod{f.pod()})
	require.NoError(f.t, err)
	var rec struct {
		ID         string `json:"id"`
		RetryCount int    `json:"retryCount"`
	}
	if raw := f.pod().Annotations["sandbox.opensandbox.io/restart-record"]; raw != "" {
		require.NoError(f.t, json.Unmarshal([]byte(raw), &rec))
	}
	f.t.Logf("allocation=%v record=%s retry=%d execs=%d pending=%v", result.LatestAllocation, rec.ID, rec.RetryCount, f.execs.Load(), result.RecyclePending)
	return result
}

func (f *staleReleaseFixture) release(sb *sandboxv1alpha1.BatchSandbox, deleting bool) *sandboxv1alpha1.BatchSandbox {
	sb = f.latest(sb)
	if deleting {
		require.NoError(f.t, f.r.Delete(f.ctx, sb))
	} else {
		sb.Annotations[annoAllocReleaseKey] = `{"pods":["one-pod"]}`
		require.NoError(f.t, f.r.Update(f.ctx, sb))
	}
	return f.latest(sb)
}

func (f *staleReleaseFixture) restarted(id string) {
	pod := f.pod()
	pod.Status.ContainerStatuses[0].ContainerID = "containerd://" + id
	require.NoError(f.t, f.r.Status().Update(f.ctx, pod))
}

// Both paths use production Schedule/doAllocate/doRelease, not alternating
// IDs on TryRestart. Only the API storage and container exec are substituted.
func TestPoolRecycleFreshHandoff(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		for _, recover := range []bool{false, true} {
			name := "explicit"
			if deleting {
				name = "deletion"
			}
			if recover {
				name += "-allocator-recovery"
			}
			t.Run(name, func(t *testing.T) {
				f := newStaleReleaseFixture(t)
				a := f.create("a")
				require.Equal(t, "a", f.round(a).LatestAllocation[f.podKey.Name])
				a = f.release(a, deleting)
				b := f.create("b")
				for i := 0; i < 5; i++ {
					if recover && i == 1 {
						f.r.Allocator = NewDefaultAllocator(f.r.Client, f.r.APIReader)
					}
					result := f.round(f.latest(a), f.latest(b))
					require.Equal(t, "a", result.LatestAllocation[f.podKey.Name])
					require.True(t, result.RecyclePending)
					allocated, err := f.r.Allocator.GetSandboxAllocation(f.ctx, f.latest(b))
					require.NoError(t, err)
					require.Empty(t, allocated, "B must wait while A is still restarting")
				}
				require.EqualValues(t, 1, f.execs.Load())
				f.restarted("after-a")
				result := f.round(f.latest(a), f.latest(b))
				require.Empty(t, result.LatestAllocation)
				if deleting {
					result = f.round(f.latest(b))
				} else {
					result = f.round(f.latest(a), f.latest(b))
				}
				require.Equal(t, "b", result.LatestAllocation[f.podKey.Name])
				b = f.release(b, false)
				if deleting {
					result = f.round(b)
				} else {
					result = f.round(f.latest(a), b)
				}
				require.Equal(t, "b", result.LatestAllocation[f.podKey.Name])
				require.True(t, result.RecyclePending)
				require.EqualValues(t, 2, f.execs.Load())
			})
		}
	}
}

func TestPoolRecycleRecoveryAfterHandoff(t *testing.T) {
	for _, order := range []string{"previous-first", "current-first"} {
		t.Run(order, func(t *testing.T) {
			f := newStaleReleaseFixture(t)
			previous := f.create("z")
			f.round(previous)
			require.True(t, f.round(f.release(previous, false)).RecyclePending)
			f.restarted("z-complete")
			require.Empty(t, f.round(f.latest(previous)).LatestAllocation)

			current := f.create("a")
			require.Equal(t, current.Name, f.round(f.latest(previous), current).LatestAllocation[f.podKey.Name])

			// Recover lists persisted sandboxes independently of the scheduling order.
			owners := []sandboxv1alpha1.BatchSandbox{*f.latest(previous), *f.latest(current)}
			if order == "current-first" {
				owners[0], owners[1] = owners[1], owners[0]
			}
			c := interceptor.NewClient(f.r.Client.(client.WithWatch), interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
					list.(*sandboxv1alpha1.BatchSandboxList).Items = owners
					return nil
				},
			})
			f.r.Allocator = NewDefaultAllocator(c, f.r.APIReader)
			require.Equal(t, current.Name, f.round(f.latest(previous), f.latest(current)).LatestAllocation[f.podKey.Name])

			current = f.release(current, true)
			require.True(t, f.round(f.latest(previous), current).RecyclePending)
			require.Contains(t, f.latest(current).Finalizers, finalizerPoolAllocation)
			require.EqualValues(t, 2, f.execs.Load())
			f.restarted("a-complete")
			require.Empty(t, f.round(f.latest(previous), f.latest(current)).LatestAllocation)
			require.True(t, apierrors.IsNotFound(f.r.Get(f.ctx, client.ObjectKeyFromObject(current), &sandboxv1alpha1.BatchSandbox{})))
		})
	}
}

// Hold one pre-release informer snapshot across the next round. APIReader still
// reads current objects, as it does in production. No allocation/record is forged.
func TestPoolRecycleStaleCompletedRelease(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		name := "explicit"
		if deleting {
			name = "deletion"
		}
		t.Run(name, func(t *testing.T) { runStaleCompletedRelease(t, newStaleReleaseFixture(t), deleting) })
	}
}

func runStaleCompletedRelease(t *testing.T, f *staleReleaseFixture, deleting bool) {
	previous := f.create("previous")
	f.round(previous)
	previous = f.release(previous, deleting)
	stalePrevious := previous.DeepCopy()
	a := f.create("a")
	f.round(f.latest(previous), f.latest(a))
	f.restarted("previous-complete")
	require.Empty(t, f.round(f.latest(previous), f.latest(a)).LatestAllocation)

	result := f.round(stalePrevious.DeepCopy(), f.latest(a))
	allocated, err := f.r.Allocator.GetSandboxAllocation(f.ctx, f.latest(a))
	require.NoError(t, err)
	require.Equal(t, []string{f.podKey.Name}, allocated)
	require.EqualValues(t, 1, f.execs.Load())
	require.Equal(t, "a", result.LatestAllocation[f.podKey.Name], "replaying an already-completed release must not drop A's newly persisted reservation")
	round := func(sandboxes ...*sandboxv1alpha1.BatchSandbox) *scheduleResult {
		sandboxes = append([]*sandboxv1alpha1.BatchSandbox{stalePrevious.DeepCopy()}, sandboxes...)
		return f.round(sandboxes...)
	}

	// Keep replaying the stale snapshot. Start A's recycle, then ask for B while
	// A's container ID remains unchanged: B must not acquire that same Pod UID.
	a = f.release(a, true)
	require.True(t, round(a).RecyclePending)
	b := f.create("b")
	result = round(f.latest(a), f.latest(b))
	bAllocated, err := f.r.Allocator.GetSandboxAllocation(f.ctx, f.latest(b))
	require.NoError(t, err)
	t.Logf("A still restarting; B persisted allocation=%v; pool allocation=%v", bAllocated, result.LatestAllocation)
	require.Empty(t, bAllocated, "same Pod must not be assigned to B before A's restart completes")

	for i := 0; i < 5; i++ {
		result = round(f.latest(a), f.latest(b))
		require.Equal(t, "a", result.LatestAllocation[f.podKey.Name])
		require.True(t, result.RecyclePending)
		require.Empty(t, result.ToDelete)
		require.Contains(t, f.latest(a).Finalizers, finalizerPoolAllocation)
		require.NotContains(t, f.latest(b).Finalizers, finalizerPoolAllocation)
	}
	require.EqualValues(t, 2, f.execs.Load(), "completed release must not restart the new owner's container")

	f.restarted("a-complete")
	require.Empty(t, round(f.latest(a), f.latest(b)).LatestAllocation)
	require.True(t, apierrors.IsNotFound(f.r.Get(f.ctx, client.ObjectKeyFromObject(a), &sandboxv1alpha1.BatchSandbox{})), "A's finalizer must converge after restart")
	require.Equal(t, "b", round(f.latest(b)).LatestAllocation[f.podKey.Name])
	b = f.release(b, true)
	require.True(t, round(b).RecyclePending)
	require.EqualValues(t, 3, f.execs.Load())
	f.restarted("b-complete")
	require.Empty(t, round(f.latest(b)).LatestAllocation)
	require.True(t, apierrors.IsNotFound(f.r.Get(f.ctx, client.ObjectKeyFromObject(b), &sandboxv1alpha1.BatchSandbox{})), "B's finalizer must converge after restart")
	result = round()
	require.False(t, result.RecyclePending, "a completed release must remain a no-op even when the pod is idle")
	require.Empty(t, result.ToDelete)
	require.EqualValues(t, 3, f.execs.Load())
}

func TestPoolRecycleEnvtestStaleCompletedRelease(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		name := "explicit"
		if deleting {
			name = "deletion"
		}
		t.Run(name, func(t *testing.T) { runStaleReleaseEnvtest(t, deleting) })
	}
}

func runStaleReleaseEnvtest(t *testing.T, deleting bool) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		assets = getFirstFoundEnvTestBinaryDir()
	}
	environment := &envtest.Environment{
		BinaryAssetsDirectory: assets,
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	c, err := client.NewWithWatch(config, client.Options{Scheme: testscheme})
	require.NoError(t, err)
	runStaleCompletedRelease(t, newStaleReleaseFixture(t, poolRefIndexClient(c)), deleting)
}

// poolRefIndexClient emulates the manager cache's poolRef field index for the
// uncached envtest client, since the API server cannot evaluate CRD field selectors.
func poolRefIndexClient(c client.Client) client.Client {
	return interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			var listOpts client.ListOptions
			listOpts.ApplyOptions(opts)
			if bsList, ok := list.(*sandboxv1alpha1.BatchSandboxList); ok {
				if poolName, found := listOpts.FieldSelector.RequiresExactMatch(fieldindex.IndexNameForPoolRef); found {
					if err := cl.List(ctx, bsList, client.InNamespace(listOpts.Namespace)); err != nil {
						return err
					}
					items := bsList.Items[:0]
					for i := range bsList.Items {
						if bsList.Items[i].Spec.PoolRef == poolName {
							items = append(items, bsList.Items[i])
						}
					}
					bsList.Items = items
					return nil
				}
			}
			return cl.List(ctx, list, opts...)
		},
	})
}

func TestPoolReleaseUnreservedForeignPodIgnoresCachedPod(t *testing.T) {
	f := newStaleReleaseFixture(t)
	sandbox := f.create("previous")
	f.round(sandbox)
	sandbox = f.release(sandbox, true)
	cachedPod := f.pod()
	livePod := cachedPod.DeepCopy()
	livePod.OwnerReferences[0].UID = "different-pool-uid"
	require.NoError(t, f.r.Update(f.ctx, livePod))
	// Pool UID cleanup can remove the reservation before the informer catches up.
	f.r.Allocator.ReleasePodsAllocation(f.ctx, f.pool.Namespace, f.pool.Name, []string{cachedPod.Name})
	f.pool.Spec.RecycleStrategy.Type = sandboxv1alpha1.RecycleTypeDelete

	toDelete, pending, err := f.r.doRelease(f.ctx, f.pool, []*sandboxv1alpha1.BatchSandbox{sandbox}, []*corev1.Pod{cachedPod}, map[string][]string{sandbox.Name: {cachedPod.Name}})
	require.NoError(t, err)
	require.Empty(t, toDelete, "the live foreign Pod must not be deleted using its stale cached object")
	require.False(t, pending)
	require.True(t, apierrors.IsNotFound(f.r.Get(f.ctx, client.ObjectKeyFromObject(sandbox), &sandboxv1alpha1.BatchSandbox{})))
}
