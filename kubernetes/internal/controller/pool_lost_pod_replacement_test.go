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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

const replacementTestNamespace = "default"

func replacementTestPool() *sandboxv1alpha1.Pool {
	return &sandboxv1alpha1.Pool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: replacementTestNamespace, UID: "pool-uid"}}
}

func replacementTestPod(pool *sandboxv1alpha1.Pool, name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: replacementTestNamespace,
			Labels:          map[string]string{labelPoolName: pool.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.SchemeBuilder.GroupVersion.WithKind("Pool"))},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func replacementTestSandbox(name string, replicas int32, annotations map[string]string) *sandboxv1alpha1.BatchSandbox {
	return &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: replacementTestNamespace, UID: types.UID(name + "-uid"), Annotations: annotations},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{Replicas: ptr.To(replicas), PoolRef: "pool"},
	}
}

type replacementTestEnv struct {
	r        *PoolReconciler
	c        client.Client
	recorder *record.FakeRecorder
}

func newReplacementTestEnv(t *testing.T, funcs *interceptor.Funcs, objects ...client.Object) *replacementTestEnv {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...)
	if funcs != nil {
		builder = builder.WithInterceptorFuncs(*funcs)
	}
	c := builder.Build()
	recorder := record.NewFakeRecorder(20)
	return &replacementTestEnv{
		r:        &PoolReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: recorder, Allocator: NewDefaultAllocator(c, c)},
		c:        c,
		recorder: recorder,
	}
}

func (e *replacementTestEnv) sandbox(t *testing.T, name string) *sandboxv1alpha1.BatchSandbox {
	t.Helper()
	sbx := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, e.c.Get(context.Background(), types.NamespacedName{Namespace: replacementTestNamespace, Name: name}, sbx))
	return sbx
}

func (e *replacementTestEnv) allocation(t *testing.T, name string) []string {
	t.Helper()
	alloc, err := parseSandboxAllocation(e.sandbox(t, name))
	require.NoError(t, err)
	return alloc.Pods
}

func (e *replacementTestEnv) events() []string {
	var out []string
	for {
		select {
		case ev := <-e.recorder.Events:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func (e *replacementTestEnv) poolAllocation(t *testing.T, pool *sandboxv1alpha1.Pool) map[string]string {
	t.Helper()
	alloc, err := e.r.Allocator.GetPoolAllocation(context.Background(), pool)
	require.NoError(t, err)
	return alloc
}

// A sandbox lost two pods but the pool could refill only one per round. The
// second round reads the sandbox from a cache that has not observed the first
// round's write, so building alloc-status from it would drop the live
// replacement x and leave it looking idle to the store (#3804 review).
func TestReplacementSurvivesStaleSandboxCache(t *testing.T) {
	ctx := context.Background()
	pool := replacementTestPool()
	stale := replacementTestSandbox("sbx", 2, map[string]string{annoAllocStatusKey: `{"pods":["a","b"]}`})
	x, y := replacementTestPod(pool, "x"), replacementTestPod(pool, "y")
	env := newReplacementTestEnv(t, nil, stale.DeepCopy(), x, y)

	// Round 1: a and b are gone, only x is idle.
	_, err := env.r.scheduleSandbox(ctx, pool, []*sandboxv1alpha1.BatchSandbox{stale.DeepCopy()}, []*corev1.Pod{x})
	require.NoError(t, err)
	require.Equal(t, []string{"x", "b"}, env.allocation(t, "sbx"))

	// Round 2: y became ready, but the cached sandbox still says [a, b].
	_, err = env.r.scheduleSandbox(ctx, pool, []*sandboxv1alpha1.BatchSandbox{stale.DeepCopy()}, []*corev1.Pod{x, y})
	require.NoError(t, err)

	require.Equal(t, []string{"x", "y"}, env.allocation(t, "sbx"))
	require.Equal(t, map[string]string{"x": "sbx", "y": "sbx"}, env.poolAllocation(t, pool))
}

// alloc-status keeps handed-back pods as history. Replacing a different lost
// pod must not write a released pod back into the store, where it may already
// belong to another sandbox (#3804 review).
func TestReplacementKeepsReleasedPodsOutOfStore(t *testing.T) {
	ctx := context.Background()
	pool := replacementTestPool()
	sbx := replacementTestSandbox("sbx", 2, map[string]string{
		annoAllocStatusKey:   `{"pods":["a","b"]}`,
		annoAllocReleasedKey: `{"pods":["a"]}`,
	})
	other := replacementTestSandbox("other", 1, map[string]string{annoAllocStatusKey: `{"pods":["a"]}`})
	a, c := replacementTestPod(pool, "a"), replacementTestPod(pool, "c")
	env := newReplacementTestEnv(t, nil, sbx.DeepCopy(), other.DeepCopy(), a, c)
	// a was released by sbx and then allocated to other; b is lost. Seed the
	// store directly so the outcome does not depend on Recover's list order.
	env.poolAllocation(t, pool)
	env.r.Allocator.(*defaultAllocator).store.UpdateAllocation(ctx, replacementTestNamespace, pool.Name, "other", []string{"a"})
	env.r.Allocator.(*defaultAllocator).store.UpdateAllocation(ctx, replacementTestNamespace, pool.Name, "sbx", []string{"b"})

	_, err := env.r.scheduleSandbox(ctx, pool, []*sandboxv1alpha1.BatchSandbox{sbx.DeepCopy(), other.DeepCopy()}, []*corev1.Pod{a, c})
	require.NoError(t, err)

	require.Equal(t, []string{"a", "c"}, env.allocation(t, "sbx"), "slot positions are kept")
	require.Equal(t, map[string]string{"a": "other", "c": "sbx"}, env.poolAllocation(t, pool))
}

// One sandbox's allocation write fails while another's replacement persists.
// The persisted replacement is not lost on retry, so its warning must be
// recorded in this round (#3804 review).
func TestReplacementWarningSurvivesUnrelatedSyncFailure(t *testing.T) {
	ctx := context.Background()
	pool := replacementTestPool()
	ok := replacementTestSandbox("ok", 1, map[string]string{annoAllocStatusKey: `{"pods":["lost"]}`})
	failing := replacementTestSandbox("failing", 1, nil)
	x, y := replacementTestPod(pool, "x"), replacementTestPod(pool, "y")
	patchErr := errors.New("injected patch failure")
	env := newReplacementTestEnv(t, &interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetName() == "failing" {
				return patchErr
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}, ok.DeepCopy(), failing.DeepCopy(), x, y)

	_, err := env.r.scheduleSandbox(ctx, pool, []*sandboxv1alpha1.BatchSandbox{ok.DeepCopy(), failing.DeepCopy()}, []*corev1.Pod{x, y})
	require.ErrorIs(t, err, patchErr)

	require.Len(t, env.allocation(t, "ok"), 1)
	require.NotEqual(t, "lost", env.allocation(t, "ok")[0])
	var warnings []string
	for _, ev := range env.events() {
		if strings.Contains(ev, eventReasonLostPodReplaced) {
			warnings = append(warnings, ev)
		}
	}
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "lost")
}

// Another writer changes alloc-status between the fresh read and the patch.
// The fenced write must conflict and be recomputed instead of overwriting it.
func TestReplacementRetriesOnConcurrentWrite(t *testing.T) {
	ctx := context.Background()
	pool := replacementTestPool()
	sbx := replacementTestSandbox("sbx", 2, map[string]string{annoAllocStatusKey: `{"pods":["a","b"]}`})
	x, y := replacementTestPod(pool, "x"), replacementTestPod(pool, "y")
	var c client.Client
	patches := 0
	env := newReplacementTestEnv(t, &interceptor.Funcs{
		Patch: func(ctx context.Context, wc client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			if patches == 1 {
				// A concurrent round already replaced a with x.
				latest := &sandboxv1alpha1.BatchSandbox{}
				require.NoError(t, wc.Get(ctx, client.ObjectKeyFromObject(obj), latest))
				latest.Annotations[annoAllocStatusKey] = `{"pods":["x","b"]}`
				require.NoError(t, wc.Update(ctx, latest))
			}
			return wc.Patch(ctx, obj, patch, opts...)
		},
	}, sbx.DeepCopy(), x, y)
	c = env.c

	replaced, err := env.r.Allocator.SyncSandboxReplacement(ctx, sbx.DeepCopy(), []string{"a", "b"}, []string{"y"})
	require.NoError(t, err)

	require.GreaterOrEqual(t, patches, 2, "the conflicting write must be retried")
	stored := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sbx), stored))
	alloc, err := parseSandboxAllocation(stored)
	require.NoError(t, err)
	require.Equal(t, []string{"x", "y"}, alloc.Pods)
	require.Equal(t, []podReplacement{{index: 1, lost: "b", replaced: "y"}}, replaced)
}

// The round judged two pods lost from a stale cache, but the fresh read shows
// one was already replaced. The spare new pod must stay unallocated instead of
// being appended past replicas.
func TestReplacementDoesNotOverAllocateWhenAlreadyReplaced(t *testing.T) {
	ctx := context.Background()
	pool := replacementTestPool()
	stored := replacementTestSandbox("sbx", 2, map[string]string{annoAllocStatusKey: `{"pods":["x","b"]}`})
	env := newReplacementTestEnv(t, nil, stored.DeepCopy(), replacementTestPod(pool, "x"), replacementTestPod(pool, "y"), replacementTestPod(pool, "z"))

	replaced, err := env.r.Allocator.SyncSandboxReplacement(ctx, stored.DeepCopy(), []string{"a", "b"}, []string{"y", "z"})
	require.NoError(t, err)

	require.Equal(t, []string{"x", "y"}, env.allocation(t, "sbx"))
	require.Equal(t, []podReplacement{{index: 1, lost: "b", replaced: "y"}}, replaced)
	require.Equal(t, map[string]string{"x": "sbx", "y": "sbx"}, env.poolAllocation(t, pool), "z stays idle")
}
