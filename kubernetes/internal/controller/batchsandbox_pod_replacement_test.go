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

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/strategy"
)

func replacementSandbox(t *testing.T) *sandboxv1alpha1.BatchSandbox {
	t.Helper()
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: "default", UID: "parent", Generation: 1},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr.To(int32(1)), PodReplacementPolicy: sandboxv1alpha1.BatchSandboxPodReplacementPolicyNever,
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "original"}}}},
		},
	}
	key := client.ObjectKeyFromObject(bs).String()
	t.Cleanup(func() {
		batchSandboxScaleExpectations.DeleteExpectations(key)
		podRecoveryBudgets.delete(key)
		durationStore.Pop(key)
	})
	return bs
}

func replacementPod(bs *sandboxv1alpha1.BatchSandbox, index int, uid types.UID) *corev1.Pod {
	pod := readySandboxPod(batchSandboxPodName(bs, index), uid)
	pod.Labels = map[string]string{labelBatchSandboxNameKey: bs.Name, labelBatchSandboxPodIndexKey: strconv.Itoa(index)}
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(bs, sandboxv1alpha1.GroupVersion.WithKind("BatchSandbox"))}
	return pod
}

func replacementSnapshot(bs *sandboxv1alpha1.BatchSandbox) *sandboxv1alpha1.SandboxSnapshot {
	return &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: internalPauseSnapshotName(bs.Name), Namespace: bs.Namespace, UID: "restore"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase:      sandboxv1alpha1.SandboxSnapshotPhaseSucceed,
			Containers: []sandboxv1alpha1.ContainerSnapshot{{ContainerName: "main", ImageURI: "restored"}},
		},
	}
}

func reconcileReplacement(t *testing.T, r *BatchSandboxReconciler, bs *sandboxv1alpha1.BatchSandbox) ctrl.Result {
	t.Helper()
	key := client.ObjectKeyFromObject(bs)
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, r.Get(t.Context(), key, bs))
	return result
}

func requireReplacementReason(t *testing.T, bs *sandboxv1alpha1.BatchSandbox, kind sandboxv1alpha1.BatchSandboxConditionType, reason string) {
	t.Helper()
	for _, c := range bs.Status.Conditions {
		if c.Type == kind {
			require.Equal(t, sandboxv1alpha1.ConditionTrue, c.Status)
			require.Equal(t, reason, c.Reason)
			return
		}
	}
	t.Fatalf("missing %s in %+v", kind, bs.Status.Conditions)
}

func TestPodReplacementAdmissionAndStatus(t *testing.T) {
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	api, err := client.NewWithWatch(cfg, client.Options{Scheme: testscheme})
	require.NoError(t, err)
	ctx := t.Context()

	for _, policy := range []sandboxv1alpha1.BatchSandboxPodReplacementPolicy{"", "Never", "Recreate", "Always"} {
		for _, pool := range []string{"", "warm", "*"} {
			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "admit", Namespace: "default"},
				Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: pool, PodReplacementPolicy: policy},
			}
			err := api.Create(ctx, bs, client.DryRunAll)
			if policy == "Always" || pool != "" && policy != "" {
				require.True(t, apierrors.IsInvalid(err), "pool %q policy %q: %v", pool, policy, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, policy, bs.Spec.PodReplacementPolicy)
			}
		}
	}

	bs := replacementSandbox(t)
	bs.UID = ""
	require.NoError(t, api.Create(ctx, bs))
	stale := bs.DeepCopy()
	bs.Status.StartedPods = []sandboxv1alpha1.BatchSandboxStartedPod{{Index: 0, UID: "first"}}
	bs.Status.FailedPodUIDs = []string{"first"}
	require.NoError(t, api.Status().Update(ctx, bs))

	r := newTestReconciler()
	r.Client, r.APIReader = api, api
	cleared := bs.Status.DeepCopy()
	cleared.StartedPods, cleared.FailedPodUIDs = nil, nil
	require.NoError(t, r.updateStatus(ctx, bs, cleared))
	latest := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, api.Get(ctx, client.ObjectKeyFromObject(bs), latest))
	require.Nil(t, latest.Status.StartedPods)
	require.Nil(t, latest.Status.FailedPodUIDs)

	// Stale cached RV must conflict rather than clobbering live status during resume.
	snap := replacementSnapshot(latest)
	snap.UID = ""
	require.NoError(t, api.Create(ctx, snap))
	snap.Status = replacementSnapshot(latest).Status
	require.NoError(t, api.Status().Update(ctx, snap))
	_, _, err = r.continueResume(ctx, stale)
	require.True(t, apierrors.IsConflict(err), "%v", err)
}

func TestDedicatedPodStartEvidence(t *testing.T) {
	bs := replacementSandbox(t)
	bs.Spec.Replicas = nil
	pod := replacementPod(bs, 0, "first")
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
	for _, cs := range []corev1.ContainerStatus{
		{Started: ptr.To(true)},
		{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
		{LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
		{RestartCount: 1},
	} {
		cs.Name = "main"
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
		obs := observePodReplacement(bs, []*corev1.Pod{pod}, map[string]int{pod.Name: 0})
		require.Equal(t, pod.UID, obs.startedByIndex[0], "%+v", cs)
	}
	pod.Status.ContainerStatuses[0].Name = "sidecar"
	require.False(t, hasDedicatedPodStarted(pod))
	pod.Status.Phase = corev1.PodSucceeded
	require.True(t, hasDedicatedPodStarted(pod))
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	require.True(t, hasDedicatedPodStarted(pod))
}

func TestPodReplacementConfirmsLossAndFreezes(t *testing.T) {
	t.Run("pre-start-recreates", func(t *testing.T) {
		bs := replacementSandbox(t)
		r := newTestReconciler(bs)
		reconcileReplacement(t, r, bs)
		pod := &corev1.Pod{}
		require.NoError(t, r.Get(t.Context(), client.ObjectKey{Namespace: bs.Namespace, Name: batchSandboxPodName(bs, 0)}, pod))
		reconcileReplacement(t, r, bs) // Observe created Pod before deletion.
		require.Empty(t, bs.Status.StartedPods)
		require.NoError(t, r.Delete(t.Context(), pod))
		reconcileReplacement(t, r, bs)
		require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(pod), pod))
	})

	t.Run("persists-started-on-sibling-create-error", func(t *testing.T) {
		bs := replacementSandbox(t)
		bs.Spec.Replicas = ptr.To(int32(2))
		r := newTestReconciler(bs, replacementPod(bs, 0, "first"))
		r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return context.DeadlineExceeded
			},
		})
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bs)})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(bs), bs))
		require.Equal(t, []sandboxv1alpha1.BatchSandboxStartedPod{{Index: 0, UID: "first"}}, bs.Status.StartedPods)
	})

	t.Run("live-recheck-folds-started-sibling", func(t *testing.T) {
		bs := replacementSandbox(t)
		bs.Spec.Replicas = ptr.To(int32(2))
		bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
		bs.Status.StartedPods = []sandboxv1alpha1.BatchSandboxStartedPod{{Index: 0, UID: "first"}}
		pod0 := replacementPod(bs, 0, "first")
		pod1 := replacementPod(bs, 1, "second")
		r := newTestReconciler(bs)
		r.APIReader = newTestReconciler(bs, pod0, pod1).Client
		reconcileReplacement(t, r, bs)
		require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, bs.Status.Phase)
		require.EqualValues(t, 2, bs.Status.Ready)
		require.Equal(t, []sandboxv1alpha1.BatchSandboxStartedPod{{Index: 0, UID: "first"}, {Index: 1, UID: "second"}}, bs.Status.StartedPods)
		// Deleting sibling 1 later must trigger PodLost instead of recreating it.
		r.APIReader = newTestReconciler(bs, pod0).Client
		reconcileReplacement(t, r, bs)
		require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, bs.Status.Phase)
		requireReplacementReason(t, bs, sandboxv1alpha1.BatchSandboxConditionPodFailed, "PodLost")
		pods := &corev1.PodList{}
		require.NoError(t, r.List(t.Context(), pods))
		require.Empty(t, pods.Items)
	})

	for _, mode := range []string{"live", "replaced", "missing", "foreign-owner", "terminating", "read-error"} {
		t.Run(mode, func(t *testing.T) {
			bs := replacementSandbox(t)
			bs.Finalizers = []string{finalizerTaskCleanup}
			bs.Spec.TaskTemplate = &sandboxv1alpha1.TaskTemplateSpec{Spec: sandboxv1alpha1.TaskSpec{
				Process: &sandboxv1alpha1.ProcessTask{Command: []string{"sleep", "60"}},
			}}
			bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
			bs.Status.StartedPods = []sandboxv1alpha1.BatchSandboxStartedPod{{UID: "first"}}
			bs.Status.Ready = 1
			bs.Annotations = map[string]string{annotationSandboxEndpoints: `["10.0.0.1"]`}
			r := newTestReconciler(bs)
			key := client.ObjectKeyFromObject(bs).String()
			scheduler := &recordingTaskScheduler{}
			r.taskSchedulers.Store(key, scheduler)

			pod := replacementPod(bs, 0, "first")
			switch mode {
			case "foreign-owner":
				pod.OwnerReferences[0].UID = "unrelated"
			case "replaced":
				pod.UID = "second"
			case "terminating":
				pod.DeletionTimestamp, pod.Finalizers = ptr.To(metav1.Now()), []string{"test"}
			}
			live := newTestReconciler(bs, pod)
			if mode == "missing" {
				live = newTestReconciler(bs)
			}
			lists := 0
			r.APIReader = interceptor.NewClient(live.Client.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					lists++
					if mode == "read-error" {
						return context.DeadlineExceeded
					}
					return c.List(ctx, list, opts...)
				},
			})
			if mode == "read-error" {
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bs)})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				return
			}
			reconcileReplacement(t, r, bs)
			require.Equal(t, 1, lists)
			if mode == "live" {
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, bs.Status.Phase)
				require.EqualValues(t, 1, bs.Status.Ready)
				return
			}
			require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, bs.Status.Phase)
			requireReplacementReason(t, bs, sandboxv1alpha1.BatchSandboxConditionPodFailed, "PodLost")
			require.Zero(t, bs.Status.Ready)
			require.Equal(t, "[]", bs.Annotations[annotationSandboxEndpoints])
			require.Zero(t, scheduler.scheduleCalls)
			_, exists := r.taskSchedulers.Load(key)
			require.False(t, exists)
			// PodLost stays terminal and blocks further Pod creation or pause/resume.
			bs.Generation++
			bs.Spec.Pause = ptr.To(true)
			require.NoError(t, r.Update(t.Context(), bs))
			reconcileReplacement(t, r, bs)
			require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, bs.Status.Phase)
			requireReplacementReason(t, bs, sandboxv1alpha1.BatchSandboxConditionPodFailed, "PodLost")
			pods := &corev1.PodList{}
			require.NoError(t, r.List(t.Context(), pods))
			require.Empty(t, pods.Items)
		})
	}
}

func TestNeverProtectsStartedPodFromRecovery(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(strconv.FormatBool(started), func(t *testing.T) {
			bs := replacementSandbox(t)
			bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePending
			pod := replacementPod(bs, 0, "first")
			pod.ResourceVersion = "10"
			pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-10 * time.Minute))
			pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "OutOfcpu"}
			if started {
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1}}
			}
			r := newTestReconciler(bs, pod)
			var deletePre *metav1.Preconditions
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletePre = (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					return c.Delete(ctx, obj, opts...)
				},
			})
			reconcileReplacement(t, r, bs)
			pods := &corev1.PodList{}
			require.NoError(t, r.List(t.Context(), pods))
			if started {
				require.Nil(t, deletePre)
				require.Len(t, pods.Items, 1)
				require.Equal(t, pod.UID, pods.Items[0].UID)
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, bs.Status.Phase)
			} else {
				require.NotNil(t, deletePre)
				require.Equal(t, pod.UID, *deletePre.UID)
				require.Equal(t, pod.ResourceVersion, *deletePre.ResourceVersion)
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, bs.Status.Phase)
				require.True(t, len(pods.Items) == 0 || pods.Items[0].UID != pod.UID)
			}
		})
	}
}

func TestNeverFailureAndCompletionPrecedence(t *testing.T) {
	bs := replacementSandbox(t)
	bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
	bs.Status.StartedPods = []sandboxv1alpha1.BatchSandboxStartedPod{{UID: "first"}}
	view := func(pods ...*corev1.Pod) {
		index, err := calPodIndex(strategy.NewPoolStrategy(bs), bs, pods)
		require.NoError(t, err)
		obs := observePodReplacement(bs, pods, index)
		bs.Status = *computeRuntimeView(bs, pods, index, obs).status
	}
	view(crashLoopPod("sandbox-0", "first"))
	require.Equal(t, []string{"first"}, bs.Status.FailedPodUIDs)
	view(readySandboxPod("sandbox-0", "first"))
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, bs.Status.Phase)
	require.Empty(t, bs.Status.FailedPodUIDs)
	view(terminalFailedPod("sandbox-0", "first"))
	requireReplacementReason(t, bs, sandboxv1alpha1.BatchSandboxConditionPodFailed, "ContainerFailed")
	// Terminal failure under Never must block spec.pause=true from restarting the lifecycle.
	bs.Generation++
	bs.Spec.Pause = ptr.To(true)
	_, handled, err := newTestReconciler(bs).dispatchPauseResume(t.Context(), bs)
	require.NoError(t, err)
	require.False(t, handled)
	view()
	require.Empty(t, bs.Status.FailedPodUIDs)
	requireReplacementReason(t, bs, sandboxv1alpha1.BatchSandboxConditionPodFailed, "ContainerFailed")
	bs.Status = sandboxv1alpha1.BatchSandboxStatus{Phase: sandboxv1alpha1.BatchSandboxPhaseCompleted, StartedPods: bs.Status.StartedPods}
	view()
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseCompleted, bs.Status.Phase)
}

func TestNeverPauseResumeLifecycle(t *testing.T) {
	bs := replacementSandbox(t)
	bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePausing
	bs.Status.StartedPods = []sandboxv1alpha1.BatchSandboxStartedPod{{UID: "first"}}
	bs.Finalizers = []string{finalizerTaskCleanup}
	bs.Spec.TaskTemplate = &sandboxv1alpha1.TaskTemplateSpec{Spec: sandboxv1alpha1.TaskSpec{
		Process: &sandboxv1alpha1.ProcessTask{Command: []string{"sleep", "60"}},
	}}
	bs.Spec.ShardPatches = []runtime.RawExtension{{Raw: []byte(`{"metadata":{"annotations":{"sandbox.opensandbox.io/resume-snapshot-uid":"old"}}}`)}}
	old := replacementPod(bs, 0, "first")
	old.Finalizers = []string{"test"}
	snapshot := replacementSnapshot(bs)
	r := newTestReconciler(bs, old, snapshot)
	scheduler := &recordingTaskScheduler{}
	r.taskSchedulers.Store(client.ObjectKeyFromObject(bs).String(), scheduler)

	// Complete pause deletes the live Pod and clears StartedPods.
	reconcileReplacement(t, r, bs)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePaused, bs.Status.Phase)
	require.Empty(t, bs.Status.StartedPods)

	// Resume waits while the retiring pre-pause Pod still exists.
	bs.Spec.Pause, bs.Generation = ptr.To(false), 2
	require.NoError(t, r.Update(t.Context(), bs))
	require.Equal(t, time.Second, reconcileReplacement(t, r, bs).RequeueAfter)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePaused, bs.Status.Phase)

	// Once the old Pod is gone, resume stamps the snapshot UID and creates the restored Pod.
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(old), old))
	old.Finalizers = nil
	require.NoError(t, r.Update(t.Context(), old))
	reconcileReplacement(t, r, bs)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseResuming, bs.Status.Phase)
	reconcileReplacement(t, r, bs)
	pod := &corev1.Pod{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(old), pod))
	require.Equal(t, "restored", pod.Spec.Containers[0].Image)
	require.Equal(t, string(snapshot.UID), pod.Annotations[resumeSnapshotUIDAnnotation])
	require.NotContains(t, sourcePodTemplateForPause(pod).Annotations, resumeSnapshotUIDAnnotation)

	// Image-pull failure ACKs the template-rewrite generation so it does not loop, and retry recovers.
	bs.Generation++
	require.NoError(t, r.Update(t.Context(), bs))
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "main", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}},
	}}
	require.NoError(t, r.Status().Update(t.Context(), pod))
	reconcileReplacement(t, r, bs)
	requireReplacementReason(t, bs, sandboxv1alpha1.BatchSandboxConditionResumeFailed, "ErrImagePull")
	require.Equal(t, bs.Generation, bs.Status.PauseObservedGeneration)
	reconcileReplacement(t, r, bs)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, bs.Status.Phase)

	bs.Generation++ // Explicit retry.
	require.NoError(t, r.Update(t.Context(), bs))
	reconcileReplacement(t, r, bs)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseResuming, bs.Status.Phase)
	pod.UID = "restored-uid"
	require.NoError(t, r.Update(t.Context(), pod))
	pod.Status = readySandboxPod(pod.Name, "restored-uid").Status
	require.NoError(t, r.Status().Update(t.Context(), pod))
	reconcileReplacement(t, r, bs)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, bs.Status.Phase)
	require.Equal(t, []sandboxv1alpha1.BatchSandboxStartedPod{{UID: pod.UID}}, bs.Status.StartedPods)
	require.True(t, apierrors.IsNotFound(r.Get(t.Context(), client.ObjectKeyFromObject(snapshot), snapshot)))
	require.Len(t, r.Recorder.(*record.FakeRecorder).Events, 1)

	// TTL renewal after resume advances generation with pause=false still set; it must not replay resume.
	bs.Generation++
	require.NoError(t, r.Update(t.Context(), bs))
	reconcileReplacement(t, r, bs)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, bs.Status.Phase)
	require.Equal(t, bs.Generation, bs.Status.PauseObservedGeneration)

	// Concurrent CrashLoopBackOff during TTL renewal stays recoverable with FailedPodUIDs intact.
	bs.Generation++
	require.NoError(t, r.Update(t.Context(), bs))
	pod.Status = crashLoopPod(pod.Name, pod.UID).Status
	require.NoError(t, r.Status().Update(t.Context(), pod))
	reconcileReplacement(t, r, bs)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, bs.Status.Phase)
	require.Equal(t, []string{string(pod.UID)}, bs.Status.FailedPodUIDs)
	require.False(t, hasTrueBatchSandboxCondition(bs.Status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed))

	// Missing snapshot with a live restored Pod stays Resuming while not Ready, then converges to Succeed + StartedPods.
	missing := replacementSandbox(t)
	missing.Name = "missing-snap"
	missing.Spec.Pause = ptr.To(false)
	missing.Spec.Template.Annotations = map[string]string{resumeSnapshotUIDAnnotation: "snap-uid"}
	missing.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseResuming
	setConditionInStatus(&missing.Status, sandboxv1alpha1.BatchSandboxConditionResumeFailed, sandboxv1alpha1.ConditionTrue, "ErrImagePull", "retry")
	restored := replacementPod(missing, 0, "restored-live")
	restored.Annotations = missing.Spec.Template.Annotations
	readyStatus := restored.Status
	readyStatus.PodIP = "10.0.0.5"
	restored.Status = corev1.PodStatus{Phase: corev1.PodPending}
	mr := newTestReconciler(missing)
	mr.APIReader = newTestReconciler(missing, restored).Client
	require.Equal(t, time.Second, reconcileReplacement(t, mr, missing).RequeueAfter)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseResuming, missing.Status.Phase)
	require.Empty(t, missing.Status.StartedPods)
	restored.Status = readyStatus
	mr.APIReader = newTestReconciler(missing, restored).Client
	reconcileReplacement(t, mr, missing)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, missing.Status.Phase)
	require.EqualValues(t, 1, missing.Status.Ready)
	require.Equal(t, []sandboxv1alpha1.BatchSandboxStartedPod{{Index: 0, UID: "restored-live"}}, missing.Status.StartedPods)
	require.Equal(t, `["10.0.0.5"]`, missing.Annotations[annotationSandboxEndpoints])
	require.False(t, hasTrueBatchSandboxCondition(missing.Status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed))
	// Losing the restored Pod immediately after Succeed triggers PodLost without recreation.
	mr.APIReader = newTestReconciler(missing).Client
	reconcileReplacement(t, mr, missing)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, missing.Status.Phase)
	requireReplacementReason(t, missing, sandboxv1alpha1.BatchSandboxConditionPodFailed, "PodLost")
	pods := &corev1.PodList{}
	require.NoError(t, mr.List(t.Context(), pods))
	require.Empty(t, pods.Items)

	// Missing snapshot with a started but terminating restored Pod directly enters PodLost.
	lost := replacementSandbox(t)
	lost.Name = "missing-snap-lost"
	lost.Spec.Template.Annotations = map[string]string{resumeSnapshotUIDAnnotation: "snap-uid"}
	lost.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseResuming
	lostPod := replacementPod(lost, 0, "restored-terminating")
	lostPod.Annotations = lost.Spec.Template.Annotations
	lostPod.DeletionTimestamp, lostPod.Finalizers = ptr.To(metav1.Now()), []string{"test"}
	lr := newTestReconciler(lost)
	lr.APIReader = newTestReconciler(lost, lostPod).Client
	reconcileReplacement(t, lr, lost)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, lost.Status.Phase)
	requireReplacementReason(t, lost, sandboxv1alpha1.BatchSandboxConditionPodFailed, "PodLost")
	requireReplacementReason(t, lost, sandboxv1alpha1.BatchSandboxConditionResumeFailed, "PodLost")
}

func TestNeverSnapshotFailureAndSourceGuard(t *testing.T) {
	for _, mode := range []string{"lost", "replaced", "terminating", "healthy", "transient"} {
		t.Run("snapshot-failed-"+mode, func(t *testing.T) {
			bs := replacementSandbox(t)
			bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePausing
			bs.Status.Ready = 1
			bs.Status.StartedPods = []sandboxv1alpha1.BatchSandboxStartedPod{{UID: "first"}}
			bs.Annotations = map[string]string{annotationSandboxEndpoints: `["10.0.0.1"]`}
			snapshot := replacementSnapshot(bs)
			snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseFailed
			r := newTestReconciler(bs, snapshot)
			pod := replacementPod(bs, 0, "first")
			switch mode {
			case "healthy", "replaced", "terminating":
				if mode == "replaced" {
					pod.UID = "second"
				} else if mode == "terminating" {
					pod.DeletionTimestamp, pod.Finalizers = ptr.To(metav1.Now()), []string{"test"}
				}
				r.APIReader = newTestReconciler(pod).Client
			case "transient":
				r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						return context.DeadlineExceeded
					},
				})
			}
			if mode == "transient" {
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bs)})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				return
			}
			reconcileReplacement(t, r, bs)
			if mode == "healthy" {
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, bs.Status.Phase)
				requireReplacementReason(t, bs, sandboxv1alpha1.BatchSandboxConditionPauseFailed, "SnapshotFailed")
				return
			}
			require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, bs.Status.Phase)
			requireReplacementReason(t, bs, sandboxv1alpha1.BatchSandboxConditionPauseFailed, "PodNotFound")
			requireReplacementReason(t, bs, sandboxv1alpha1.BatchSandboxConditionPodFailed, "PodLost")
			require.Zero(t, bs.Status.Ready)
			require.Equal(t, "[]", bs.Annotations[annotationSandboxEndpoints])
		})
	}

	for _, mode := range []string{"replaced", "terminating"} {
		t.Run("source-guard-"+mode, func(t *testing.T) {
			bs := replacementSandbox(t)
			bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePausing
			bs.Status.StartedPods = []sandboxv1alpha1.BatchSandboxStartedPod{{UID: "first"}}
			pod := replacementPod(bs, 0, "first")
			if mode == "replaced" {
				pod.UID = "second"
			} else {
				pod.DeletionTimestamp, pod.Finalizers = ptr.To(metav1.Now()), []string{"test"}
			}
			snapshot := replacementSnapshot(bs)
			snapshot.OwnerReferences = pod.OwnerReferences
			snapshot.Status = sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending}
			r := newTestSnapshotReconciler(bs, pod, snapshot)
			r.SnapshotRegistry = "registry.example"
			_, err := r.handlePending(t.Context(), snapshot)
			require.NoError(t, err)
			require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(snapshot), snapshot))
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, snapshot.Status.Phase)
			failure := findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
			require.NotNil(t, failure)
			require.Equal(t, "SourcePodLost", failure.Reason)
		})
	}

	t.Run("multi-replica-source-match", func(t *testing.T) {
		bs := replacementSandbox(t)
		bs.Spec.Replicas = ptr.To(int32(2))
		bs.Status.StartedPods = []sandboxv1alpha1.BatchSandboxStartedPod{{Index: 0, UID: "zero"}, {Index: 1, UID: "one"}}
		require.True(t, matchesRecordedStartedPod(bs, replacementPod(bs, 1, "one")))
		require.False(t, matchesRecordedStartedPod(bs, replacementPod(bs, 1, "other")))
	})
}
