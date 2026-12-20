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
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	controllerutils "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/controller"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

// useFreshScaleExpectations isolates the package-level scale expectations for
// one test, the way batchsandbox_expectation_test.go does.
func useFreshScaleExpectations(t *testing.T) {
	t.Helper()
	previousExpectations := batchSandboxScaleExpectations
	batchSandboxScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { batchSandboxScaleExpectations = previousExpectations })
}

func scaledownBatchSandbox(name string, replicas int32) *sandboxv1alpha1.BatchSandbox {
	return &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      name,
			UID:       types.UID(name + "-uid"),
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr.To(replicas),
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "example.invalid/sandbox:test"}},
				},
			},
		},
	}
}

func scaledownPod(bs *sandboxv1alpha1.BatchSandbox, index int) *corev1.Pod {
	podName := batchSandboxPodName(bs, index)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: bs.Namespace,
			Name:      podName,
			UID:       types.UID(string(bs.UID) + "-pod-" + podName),
			Labels: map[string]string{
				labelBatchSandboxPodIndexKey: strconv.Itoa(index),
				labelBatchSandboxNameKey:     bs.Name,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxv1alpha1.SchemeBuilder.GroupVersion.String(),
				Kind:       "BatchSandbox",
				Name:       bs.Name,
				UID:        bs.UID,
				Controller: ptr.To(true),
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.0.0." + strconv.Itoa(index),
		},
	}
}

func newScaledownTestReconciler(objs ...client.Object) *BatchSandboxReconciler {
	fakeClient := fake.NewClientBuilder().
		WithScheme(testscheme).
		WithIndex(&corev1.Pod{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).
		WithObjects(objs...).
		Build()
	return &BatchSandboxReconciler{
		Client:              fakeClient,
		APIReader:           fakeClient,
		Scheme:              testscheme,
		Recorder:            record.NewFakeRecorder(64),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}
}

// TestScaleBatchSandboxDeletesExcessPodsHighestIndexFirst covers a partial
// reduction: indexes below the new replica count keep their Pods, indexes at
// or above it are removed, highest index first.
func TestScaleBatchSandboxDeletesExcessPodsHighestIndexFirst(t *testing.T) {
	useFreshScaleExpectations(t)
	bs := scaledownBatchSandbox("sd-order", 1)
	pods := []*corev1.Pod{scaledownPod(bs, 0), scaledownPod(bs, 1), scaledownPod(bs, 2)}
	objs := []client.Object{bs.DeepCopy()}
	for _, pod := range pods {
		objs = append(objs, pod.DeepCopy())
	}
	var deleted []string
	fakeClient := fake.NewClientBuilder().
		WithScheme(testscheme).
		WithIndex(&corev1.Pod{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleted = append(deleted, obj.GetName())
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &BatchSandboxReconciler{
		Client:              fakeClient,
		APIReader:           fakeClient,
		Scheme:              testscheme,
		Recorder:            record.NewFakeRecorder(64),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	require.NoError(t, r.scaleBatchSandbox(context.Background(), bs, bs.Spec.Template, pods))

	assert.Equal(t, []string{"sd-order-2", "sd-order-1"}, deleted,
		"excess Pods must be deleted from the highest index first")
	require.NoError(t, fakeClient.Get(context.Background(),
		types.NamespacedName{Namespace: "default", Name: "sd-order-0"}, &corev1.Pod{}),
		"index 0 must keep its Pod")
	for _, name := range []string{"sd-order-1", "sd-order-2"} {
		require.Error(t, fakeClient.Get(context.Background(),
			types.NamespacedName{Namespace: "default", Name: name}, &corev1.Pod{}),
			"excess Pod %s must be gone", name)
	}
}

// TestScaleBatchSandboxScaleToZeroDeletesAllPods covers replicas=0: every
// dedicated Pod is removed. Scaling up again must restore the requested
// capacity: the vanished Pods satisfy the pending Delete expectations and the
// create path re-runs.
func TestScaleBatchSandboxScaleToZeroDeletesAllPods(t *testing.T) {
	useFreshScaleExpectations(t)
	bs := scaledownBatchSandbox("sd-zero", 0)
	pods := []*corev1.Pod{scaledownPod(bs, 0), scaledownPod(bs, 1), scaledownPod(bs, 2)}
	objs := []client.Object{bs.DeepCopy()}
	for _, pod := range pods {
		objs = append(objs, pod.DeepCopy())
	}
	r := newScaledownTestReconciler(objs...)

	require.NoError(t, r.scaleBatchSandbox(context.Background(), bs, bs.Spec.Template, pods))

	for _, pod := range pods {
		require.Error(t, r.Get(context.Background(),
			types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, &corev1.Pod{}),
			"Pod %s must be gone at zero replicas", pod.Name)
	}

	bs.Spec.Replicas = ptr.To(int32(2))
	require.NoError(t, r.scaleBatchSandbox(context.Background(), bs, bs.Spec.Template, nil))
	for _, index := range []int{0, 1} {
		require.NoError(t, r.Get(context.Background(),
			types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, index)}, &corev1.Pod{}),
			"scale-up must recreate Pod index %d", index)
	}
	require.Error(t, r.Get(context.Background(),
		types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 2)}, &corev1.Pod{}))
}

// TestScaleBatchSandboxObservesDeleteExpectationForVanishedPod covers the
// observability of a Delete whose Pod disappeared before any reconcile listed
// it: the expectation is satisfied instead of timing out and blocking scale.
func TestScaleBatchSandboxObservesDeleteExpectationForVanishedPod(t *testing.T) {
	useFreshScaleExpectations(t)
	bs := scaledownBatchSandbox("sd-observe", 1)
	pods := []*corev1.Pod{scaledownPod(bs, 0), scaledownPod(bs, 1)}
	objs := []client.Object{bs.DeepCopy()}
	for _, pod := range pods {
		objs = append(objs, pod.DeepCopy())
	}
	r := newScaledownTestReconciler(objs...)
	controllerKey := controllerutils.GetControllerKey(bs)
	vanishedPodName := batchSandboxPodName(bs, 2)
	batchSandboxScaleExpectations.ExpectScale(controllerKey, expectations.Delete, vanishedPodName)

	require.NoError(t, r.scaleBatchSandbox(context.Background(), bs, bs.Spec.Template, pods))

	got := batchSandboxScaleExpectations.GetExpectations(controllerKey)
	assert.NotContains(t, got[expectations.Delete], vanishedPodName,
		"a Delete expectation whose Pod is no longer listed must be observed")
	require.NoError(t, r.Get(context.Background(),
		types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 0)}, &corev1.Pod{}))
	require.Error(t, r.Get(context.Background(),
		types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 1)}, &corev1.Pod{}),
		"index 1 is still excess and must be deleted")
}

// TestScaleBatchSandboxSkipsTerminatingExcessPod covers an excess Pod that
// already carries a DeletionTimestamp: no second delete is issued for it.
func TestScaleBatchSandboxSkipsTerminatingExcessPod(t *testing.T) {
	useFreshScaleExpectations(t)
	bs := scaledownBatchSandbox("sd-term", 1)
	terminating := scaledownPod(bs, 1)
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{"sandbox.opensandbox.io/test"}
	pods := []*corev1.Pod{scaledownPod(bs, 0), terminating}
	objs := []client.Object{bs.DeepCopy()}
	for _, pod := range pods {
		objs = append(objs, pod.DeepCopy())
	}
	var deleted []string
	fakeClient := fake.NewClientBuilder().
		WithScheme(testscheme).
		WithIndex(&corev1.Pod{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleted = append(deleted, obj.GetName())
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &BatchSandboxReconciler{
		Client:              fakeClient,
		APIReader:           fakeClient,
		Scheme:              testscheme,
		Recorder:            record.NewFakeRecorder(64),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	require.NoError(t, r.scaleBatchSandbox(context.Background(), bs, bs.Spec.Template, pods))

	assert.Empty(t, deleted, "a Pod that is already terminating must not be deleted again")
	require.NoError(t, fakeClient.Get(context.Background(),
		types.NamespacedName{Namespace: bs.Namespace, Name: terminating.Name}, &corev1.Pod{}))
	assert.Empty(t, batchSandboxScaleExpectations.GetExpectations(controllerutils.GetControllerKey(bs)),
		"no scale expectation may be left for a Pod that is already terminating")
}

// TestReconcileScaleDownClearsEndpointsAnnotation drives two reconciles after a
// reduction to zero replicas: the Pods are deleted by the first pass and the
// endpoints annotation is recomputed from the surviving (zero) Pods by the next.
func TestReconcileScaleDownClearsEndpointsAnnotation(t *testing.T) {
	useFreshScaleExpectations(t)
	bs := scaledownBatchSandbox("sd-endpoints", 0)
	bs.Annotations = map[string]string{annotationSandboxEndpoints: `["10.0.0.0","10.0.0.1","10.0.0.2"]`}
	bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
	pods := []*corev1.Pod{scaledownPod(bs, 0), scaledownPod(bs, 1), scaledownPod(bs, 2)}
	objs := []client.Object{bs.DeepCopy()}
	for _, pod := range pods {
		objs = append(objs, pod.DeepCopy())
	}
	r := newScaledownTestReconciler(objs...)
	req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}}

	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(context.Background(), req.NamespacedName, updated))
	assert.Equal(t, int32(0), updated.Status.Replicas, "status must report the reduced replica count")
	assert.Equal(t, `[]`, updated.Annotations[annotationSandboxEndpoints],
		"the endpoints annotation must be cleared at zero replicas")
}

// TestReconcileScaleDownWithdrawsTerminatingPodEndpoint runs against a real
// API server (envtest). A Pod deleted while a finalizer holds it keeps its
// DeletionTimestamp and stays listed, which the fake-client regressions above
// cannot observe because the fake client removes Pods immediately. The
// endpoints view must withdraw the terminating Pod's address as soon as
// deletion starts, keep the surviving index published, and converge once the
// Pod is gone.
func TestReconcileScaleDownWithdrawsTerminatingPodEndpoint(t *testing.T) {
	testEnvironment := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := testEnvironment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, testEnvironment.Stop()) })

	ctx := context.Background()
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:  testscheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	require.NoError(t, err)
	require.NoError(t, fieldindex.RegisterFieldIndexes(mgr.GetCache()))
	mgrCtx, mgrCancel := context.WithCancel(ctx)
	mgrDone := make(chan struct{})
	go func() {
		defer close(mgrDone)
		if err := mgr.Start(mgrCtx); err != nil && mgrCtx.Err() == nil {
			t.Errorf("manager start failed: %v", err)
		}
	}()
	t.Cleanup(func() {
		mgrCancel()
		<-mgrDone
	})
	require.True(t, mgr.GetCache().WaitForCacheSync(ctx))

	useFreshScaleExpectations(t)
	bs := scaledownBatchSandbox("sd-terminating-endpoint", 2)
	bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
	require.NoError(t, mgr.GetClient().Create(ctx, bs))
	require.NoError(t, mgr.GetClient().Status().Update(ctx, bs))

	for index, pod := range []*corev1.Pod{scaledownPod(bs, 0), scaledownPod(bs, 1)} {
		// The fake-client fixtures carry no containers; a real API server does
		// not accept them.
		pod.Spec.Containers = []corev1.Container{{Name: "main", Image: "example.invalid/sandbox:test"}}
		require.NoError(t, mgr.GetClient().Create(ctx, pod))
		// Envtest has no kubelet: publish the running phase and the Pod IP
		// through the status subresource.
		pod.Status.Phase = corev1.PodRunning
		pod.Status.PodIP = "10.0.0." + strconv.Itoa(index)
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		require.NoError(t, mgr.GetClient().Status().Update(ctx, pod))
	}

	// The reconciler reads through the manager cache while the test asserts on
	// fresh reads through the API reader, so expectations about what a pass
	// sees are tied to explicit cache catch-up checks below.
	r := &BatchSandboxReconciler{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		Scheme:              testscheme,
		Recorder:            record.NewFakeRecorder(64),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}
	key := types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}
	req := reconcile.Request{NamespacedName: key}
	readEndpoints := func() string {
		latest := &sandboxv1alpha1.BatchSandbox{}
		require.NoError(t, mgr.GetAPIReader().Get(ctx, key, latest))
		return latest.Annotations[annotationSandboxEndpoints]
	}

	// Seed the published endpoints through one full reconcile.
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, `["10.0.0.0","10.0.0.1"]`, readEndpoints())

	// Scale down to one replica and hold the excess Pod with a finalizer so
	// its deletion keeps it listed with a DeletionTimestamp.
	latestBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, mgr.GetAPIReader().Get(ctx, key, latestBS))
	latestBS.Spec.Replicas = ptr.To(int32(1))
	require.NoError(t, mgr.GetClient().Update(ctx, latestBS))
	terminating := &corev1.Pod{}
	require.NoError(t, mgr.GetAPIReader().Get(ctx,
		types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 1)}, terminating))
	terminating.Finalizers = []string{"sandbox.opensandbox.io/test-scale-down-hold"}
	require.NoError(t, mgr.GetClient().Update(ctx, terminating))
	require.Eventually(t, func() bool {
		cached := &sandboxv1alpha1.BatchSandbox{}
		if err := mgr.GetClient().Get(ctx, key, cached); err != nil {
			return false
		}
		return cached.Spec.Replicas != nil && int(*cached.Spec.Replicas) == 1
	}, 10*time.Second, 100*time.Millisecond, "the cache must observe the reduced replica count")

	// First pass after the reduction: the delete starts and the API server
	// sets the DeletionTimestamp the finalizer holds.
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		held := &corev1.Pod{}
		if err := mgr.GetAPIReader().Get(ctx,
			types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 1)}, held); err != nil {
			return false
		}
		if held.DeletionTimestamp == nil {
			return false
		}
		cached := &corev1.Pod{}
		return mgr.GetClient().Get(ctx,
			types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 1)}, cached) == nil &&
			cached.DeletionTimestamp != nil
	}, 10*time.Second, 100*time.Millisecond, "the excess Pod must be terminating and visible to the cache")

	// Second pass: the terminating Pod is still listed, and its address must
	// be withdrawn from the endpoints view while the surviving index keeps
	// its published IP.
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, `["10.0.0.0",""]`, readEndpoints(),
		"a terminating Pod must stop publishing its endpoint immediately")

	// Release the finalizer: the API server completes the deletion and the
	// annotation converges without the withdrawn slot.
	held := &corev1.Pod{}
	require.NoError(t, mgr.GetAPIReader().Get(ctx,
		types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 1)}, held))
	held.Finalizers = nil
	require.NoError(t, mgr.GetClient().Update(ctx, held))
	require.Eventually(t, func() bool {
		return mgr.GetClient().Get(ctx,
			types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 1)}, &corev1.Pod{}) != nil
	}, 10*time.Second, 100*time.Millisecond, "the released Pod must leave the cache")

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, `["10.0.0.0"]`, readEndpoints())
}

// TestScaleDownIndexesNotContiguous covers gaps in the owned Pod set: indexes
// below the desired count are backfilled and only the indexes at or above it
// are removed.
func TestScaleDownIndexesNotContiguous(t *testing.T) {
	useFreshScaleExpectations(t)
	bs := scaledownBatchSandbox("sd-gaps", 2)
	pods := []*corev1.Pod{scaledownPod(bs, 0), scaledownPod(bs, 3)}
	objs := []client.Object{bs.DeepCopy()}
	for _, pod := range pods {
		objs = append(objs, pod.DeepCopy())
	}
	r := newScaledownTestReconciler(objs...)

	require.NoError(t, r.scaleBatchSandbox(context.Background(), bs, bs.Spec.Template, pods))

	for _, index := range []int{0, 1} {
		require.NoError(t, r.Get(context.Background(),
			types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, index)}, &corev1.Pod{}),
			"index %d must exist after scaling to %d replicas", index, *bs.Spec.Replicas)
	}
	require.Error(t, r.Get(context.Background(),
		types.NamespacedName{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 3)}, &corev1.Pod{}),
		"index 3 must be gone at two replicas")
}
