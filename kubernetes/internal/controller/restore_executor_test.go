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
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func restoreExecutorObjects(t *testing.T, pod *corev1.Pod) (*sandboxv1alpha1.BatchSandbox, *sandboxv1alpha1.SandboxSnapshot, *runtime.Scheme) {
	t.Helper()
	marker := restoreSnapshotCRName("snapshot")
	snapshot := restoreTestSnapshot(marker, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, func(s *sandboxv1alpha1.SandboxSnapshot) {
		s.Status.SourceNodeName = "node-221"
		s.Status.RestoreManifestDigest = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		s.Status.RestoreImageRef = "osb-vm-snap/snapshot"
	})
	bs := restoreTestBatchSandbox("restore", "snapshot")
	bs.Spec.Template.Spec.RuntimeClassName = ptr.To("kata-fc-restore-canary")
	bs.CreationTimestamp = metav1.NewTime(time.Now())

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = sandboxv1alpha1.AddToScheme(scheme)
	objects := []runtime.Object{bs, snapshot}
	if pod != nil {
		objects = append(objects, pod)
	}
	return bs, snapshot, scheme
}

func TestKubernetesRestoreExecutorCreatesDeterministicPod(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	probeCalled := false
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo,
		Client: client,
		Scheme: scheme,
		HealthProbe: func(context.Context, *corev1.Pod) error {
			probeCalled = true
			return nil
		},
	}

	phase, reason, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
	require.False(t, probeCalled)

	pod := &corev1.Pod{}
	require.NoError(t, client.Get(context.Background(), types.NamespacedName{Namespace: bs.Namespace, Name: "restore-0"}, pod))
	require.Equal(t, "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", pod.Annotations[AnnotationKataRestoreManifest])
	require.Equal(t, snapshot.Status.RestoreImageRef, pod.Spec.Containers[0].Image)
	require.Equal(t, corev1.PullNever, pod.Spec.Containers[0].ImagePullPolicy)
	require.Equal(t, "0", pod.Labels[labelBatchSandboxPodIndexKey])
	require.Equal(t, bs.Name, pod.Labels[labelBatchSandboxNameKey])
	require.Equal(t, "node-221", pod.Spec.NodeSelector["kubernetes.io/hostname"])
	require.Len(t, pod.OwnerReferences, 1)
}

func TestDispatchRestore_LogsProgressWithoutRepeatedPendingEvents(t *testing.T) {
	bs, snapshot, _ := restoreExecutorObjects(t, nil)
	var stages []string
	var events []map[string]any
	var readyChecks, healthyChecks int
	var endpointFinishedBefore time.Time
	logger := funcr.NewJSON(func(line string) {
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		if event["msg"] == "VM restore probing Ready Pod" {
			readyChecks++
			require.Equal(t, "restore-pod-uid", event["podUID"])
			require.Equal(t, string(bs.UID), event["batchSandboxUID"])
		}
		if event["msg"] == "VM restore Ready Pod passed execd probe" {
			healthyChecks++
			require.Equal(t, "restore-pod-uid", event["podUID"])
			require.Equal(t, string(bs.UID), event["batchSandboxUID"])
			_, err := time.Parse(time.RFC3339Nano, event["probeFinishedAtUTC"].(string))
			require.NoError(t, err)
		}
		if event["msg"] == "VM restore stage completed" {
			events = append(events, event)
			stage := event["stage"].(string)
			stages = append(stages, stage)
			if stage == "execd_healthy" {
				endpointFinishedBefore = time.Now()
				time.Sleep(20 * time.Millisecond) // Simulate a slow log sink.
			}
		}
	}, funcr.Options{Verbosity: 1})
	ctx := logf.IntoContext(context.Background(), logger)
	r := newTestReconciler(bs, snapshot)
	var endpointWriteErr error
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok && obj.GetAnnotations()[annotationSandboxEndpoints] != "" && endpointWriteErr != nil {
				return endpointWriteErr
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if pod, ok := obj.(*corev1.Pod); ok {
				pod.UID = "restore-pod-uid"
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	probeErr := errors.New("execd not ready")
	r.RestoreExecutor = &KubernetesRestoreExecutor{Client: r.Client, RuntimeInfoVerifier: restoreFixtureRuntimeInfo,
		HealthProbe: func(context.Context, *corev1.Pod) error { return probeErr },
	}
	step := func() ctrl.Result {
		t.Helper()
		result, handled, err := r.dispatchRestore(ctx, getBatchSandboxForRestore(t, r, bs.Name))
		require.NoError(t, err)
		require.True(t, handled)
		return result
	}
	step() // Create with the gate still set.
	step() // Activate.
	step() // Pending: no actual progression.
	require.Equal(t, []string{"pod_created", "pod_activated"}, stages)

	pod := &corev1.Pod{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, pod))
	readyAt := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.250.0.42", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: readyAt}}}
	require.NoError(t, r.Status().Update(ctx, pod))
	step() // Ready, but the probe fails twice: don't emit nominal successes.
	step()
	require.Equal(t, []string{"pod_created", "pod_activated"}, stages)
	failedProbeObservations := readyChecks
	require.Zero(t, healthyChecks)
	probeErr = nil
	endpointWriteErr = errors.New("endpoint write failed")
	result, handled, err := r.dispatchRestore(ctx, getBatchSandboxForRestore(t, r, bs.Name))
	require.True(t, handled)
	require.ErrorIs(t, err, endpointWriteErr)
	require.Empty(t, result)
	withoutEndpoint := getBatchSandboxForRestore(t, r, bs.Name)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, withoutEndpoint.Status.Phase)
	require.Empty(t, withoutEndpoint.Annotations[annotationSandboxEndpoints])
	require.Equal(t, []string{"pod_created", "pod_activated"}, stages)
	require.Equal(t, 1, healthyChecks, "debug must retain successful probes even when endpoint publication fails")
	endpointWriteErr = nil
	require.Empty(t, step())
	require.Empty(t, step()) // Terminal: no more events.
	require.Equal(t, []string{"pod_created", "pod_activated", "execd_healthy", "endpoint_published", "succeeded"}, stages)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, getBatchSandboxForRestore(t, r, bs.Name).Status.Phase)
	for i, event := range events {
		require.Equal(t, string(bs.UID), event["batchSandboxUID"])
		require.Equal(t, float64(1), event["attempt"])
		finished, err := time.Parse(time.RFC3339Nano, event["finishedAtUTC"].(string))
		require.NoError(t, err)
		require.False(t, finished.IsZero())
		if i < 4 {
			require.Equal(t, string(pod.UID), event["podUID"])
		}
	}
	require.Equal(t, readyAt.Format(time.RFC3339Nano), events[2]["podReadyTransitionUTC"])
	_, err = time.Parse(time.RFC3339Nano, events[2]["readyObservedAtUTC"].(string))
	require.NoError(t, err)
	require.GreaterOrEqual(t, events[2]["durationMs"].(float64), float64(0))
	t.Run("ready observation visible before successful probe", func(t *testing.T) {
		require.Equal(t, 2, failedProbeObservations, "verbose diagnostics must expose the Ready observations from both failed probes")
	})
	t.Run("endpoint timing excludes log sink", func(t *testing.T) {
		finished, err := time.Parse(time.RFC3339Nano, events[3]["finishedAtUTC"].(string))
		require.NoError(t, err)
		require.False(t, finished.After(endpointFinishedBefore))
	})
}

func TestKubernetesRestoreExecutorContinuationCreatesOrdinaryPod(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	bs.Annotations[AnnotationRestoreContinuationTest] = "true"
	bs.Spec.Template.Spec.Containers[0].Image = "execd-continuation:latest"
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&corev1.Pod{}).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store, Scheme: scheme, ContinuationTestEnabled: true}

	phase, reason, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)

	pod := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), types.NamespacedName{Namespace: bs.Namespace, Name: "restore-0"}, pod))
	require.Equal(t, "execd-continuation:latest", pod.Spec.Containers[0].Image)
	require.NotContains(t, pod.Annotations, AnnotationKataRestoreManifest)
	require.NotContains(t, pod.Annotations, AnnotationContainerdRestore)
	require.Equal(t, "true", pod.Annotations[AnnotationRestoreContinuationTest])
	require.Equal(t, "true", pod.Annotations[annotationRestorePod])
	require.Equal(t, "node-221", pod.Spec.NodeSelector["kubernetes.io/hostname"])
}

func TestKubernetesRestoreExecutorContinuationRequiresExplicitFlag(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	bs.Annotations[AnnotationRestoreContinuationTest] = "true"
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&corev1.Pod{}).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store, Scheme: scheme}

	phase, reason, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
	pod := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), types.NamespacedName{Namespace: bs.Namespace, Name: "restore-0"}, pod))
	require.Equal(t, snapshot.Status.RestoreImageRef, pod.Spec.Containers[0].Image)
	require.Equal(t, snapshot.Status.RestoreManifestDigest, pod.Annotations[AnnotationKataRestoreManifest])
}

func TestKubernetesRestoreExecutorContinuationPublishesEndpoint(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	bs.Annotations[AnnotationRestoreContinuationTest] = "true"
	bs.Spec.Template.Spec.Containers[0].Image = "execd-continuation:latest"
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&corev1.Pod{}).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo,
		Client:                  store,
		Scheme:                  scheme,
		ContinuationTestEnabled: true,
		HealthProbe:             func(context.Context, *corev1.Pod) error { return nil },
	}
	require.NoError(t, func() error {
		_, _, err := executor.Execute(context.Background(), bs)
		return err
	}())
	pod := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), types.NamespacedName{Namespace: bs.Namespace, Name: "restore-0"}, pod))
	pod.UID = "continuation-pod-uid"
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.250.0.44", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	require.NoError(t, store.Status().Update(context.Background(), pod))
	phase, reason, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, phase)
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(context.Background(), types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, current))
	require.Equal(t, `["10.250.0.44"]`, current.Annotations[annotationSandboxEndpoints])
}

func TestKubernetesRestoreExecutorRequiresExecdHealth(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&corev1.Pod{}).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: client, Scheme: scheme, HealthProbe: func(context.Context, *corev1.Pod) error { return errors.New("execd not ready") }, Timeout: time.Hour}
	_, _, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	pod := &corev1.Pod{}
	require.NoError(t, client.Get(context.Background(), types.NamespacedName{Namespace: bs.Namespace, Name: "restore-0"}, pod))
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.250.0.42", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	require.NoError(t, client.Status().Update(context.Background(), pod))

	phase, reason, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, client.Get(context.Background(), types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, current))
	require.Empty(t, current.Annotations[annotationSandboxEndpoints])

	executor.HealthProbe = func(context.Context, *corev1.Pod) error { return nil }
	phase, reason, err = executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, phase)
	require.NoError(t, client.Get(context.Background(), types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, current))
	require.Equal(t, `["10.250.0.42"]`, current.Annotations[annotationSandboxEndpoints])
}

func TestKubernetesRestoreExecutorRejectsConflictingPod(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*corev1.Pod)
	}{
		{"no controller owner", func(p *corev1.Pod) { p.OwnerReferences = nil }},
		{"previous BatchSandbox UID", func(p *corev1.Pod) { p.OwnerReferences[0].UID = "old-batch-uid" }},
		{"wrong owner kind", func(p *corev1.Pod) { p.OwnerReferences[0].Kind = "Pool" }},
		{"wrong owner API", func(p *corev1.Pod) { p.OwnerReferences[0].APIVersion = "other.io/v1" }},
		{"wrong owner name", func(p *corev1.Pod) { p.OwnerReferences[0].Name = "other" }},
		{"previous snapshot UID", func(p *corev1.Pod) { p.Annotations[AnnotationRestoreSnapshotUID] = "old-snapshot" }},
		{"previous snapshot generation", func(p *corev1.Pod) { p.Annotations[AnnotationRestoreSnapshotGeneration] = "2" }},
		{"wrong manifest", func(p *corev1.Pod) { p.Annotations[AnnotationKataRestoreManifest] = "sha256:wrong" }},
		{"missing restore marker", func(p *corev1.Pod) { delete(p.Annotations, annotationRestorePod) }},
		{"wrong image", func(p *corev1.Pod) { p.Spec.Containers[0].Image = "ordinary-image" }},
		{"pullable image", func(p *corev1.Pod) { p.Spec.Containers[0].ImagePullPolicy = corev1.PullAlways }},
		{"wrong runtime", func(p *corev1.Pod) { p.Spec.RuntimeClassName = ptr.To("runc") }},
		{"wrong node selector", func(p *corev1.Pod) { p.Spec.NodeSelector["kubernetes.io/hostname"] = "node-219" }},
		{"wrong bound node", func(p *corev1.Pod) { p.Spec.NodeName = "node-219" }},
		{"extra workload", func(p *corev1.Pod) { p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "extra"}) }},
		{"terminating pod", func(p *corev1.Pod) { p.DeletionTimestamp = ptr.To(metav1.Now()); p.Finalizers = []string{"test/hold"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			creator := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
			executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: creator}
			_, _, err := executor.Execute(ctx, bs)
			require.NoError(t, err)
			pod := &corev1.Pod{}
			require.NoError(t, creator.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, pod))
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			tt.mutate(pod)
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot, pod).Build()
			executor.Client = store
			executor.HealthProbe = func(context.Context, *corev1.Pod) error { t.Error("conflicting Pod must not be probed"); return nil }
			phase, reason, err := executor.Execute(ctx, bs)
			require.NoError(t, err)
			require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, phase)
			require.Equal(t, ReasonRestoreFailed, reason)
			unchanged := &corev1.Pod{}
			require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(pod), unchanged))
			require.Equal(t, pod.Spec, unchanged.Spec)
			require.Equal(t, pod.Annotations, unchanged.Annotations)
		})
	}
}

func TestKubernetesRestoreExecutorProtectsIdentityMarkers(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	bs.Spec.Template.Annotations = map[string]string{AnnotationRestoreSnapshotUID: "spoofed", AnnotationRestoreSnapshotGeneration: "99", annotationRestorePod: "false"}
	bs.Spec.Template.Labels = map[string]string{labelBatchSandboxNameKey: "other", labelBatchSandboxPodIndexKey: "9"}
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store}).Execute(context.Background(), bs)
	require.NoError(t, err)
	pod := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, pod))
	require.Equal(t, "snapshot-test-uid", pod.Annotations[AnnotationRestoreSnapshotUID])
	require.Equal(t, "1", pod.Annotations[AnnotationRestoreSnapshotGeneration])
	require.Equal(t, "true", pod.Annotations[annotationRestorePod])
	require.Equal(t, "restore", pod.Labels[labelBatchSandboxNameKey])
	require.Equal(t, "0", pod.Labels[labelBatchSandboxPodIndexKey])
}

func TestKubernetesRestoreExecutorRevalidatesSnapshot(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*sandboxv1alpha1.SandboxSnapshot)
		phase  sandboxv1alpha1.BatchSandboxPhase
		reason string
	}{
		{"replaced snapshot", func(s *sandboxv1alpha1.SandboxSnapshot) { s.UID = "replacement" }, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotIdentityMismatch},
		{"changed generation", func(s *sandboxv1alpha1.SandboxSnapshot) { s.Generation++ }, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotIdentityMismatch},
		{"incompatible runtime class", func(s *sandboxv1alpha1.SandboxSnapshot) {
			s.Status.RuntimeFingerprint = &sandboxv1alpha1.RuntimeFingerprint{RuntimeClassName: "other-kata-handler"}
		}, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRuntimeIncompatible},
		{"snapshot no longer ready", func(s *sandboxv1alpha1.SandboxSnapshot) {
			s.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseCommitting
		}, sandboxv1alpha1.BatchSandboxPhasePending, ReasonSnapshotNotReady},
		{"snapshot failed", func(s *sandboxv1alpha1.SandboxSnapshot) { s.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseFailed }, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotNotReady},
		{"deleting snapshot", func(s *sandboxv1alpha1.SandboxSnapshot) {
			s.DeletionTimestamp = ptr.To(metav1.Now())
			s.Finalizers = []string{"test/hold"}
		}, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			tt.mutate(snapshot)
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
			phase, reason, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store}).Execute(context.Background(), bs)
			require.NoError(t, err)
			require.Equal(t, tt.phase, phase)
			require.Equal(t, tt.reason, reason)
			pods := &corev1.PodList{}
			require.NoError(t, store.List(context.Background(), pods))
			require.Empty(t, pods.Items, "invalid snapshot must not create a restore Pod")
		})
	}
}

func TestKubernetesRestoreExecutorRechecksAfterHealthProbe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(context.Context, client.Client, *corev1.Pod, *sandboxv1alpha1.SandboxSnapshot) error
		phase  sandboxv1alpha1.BatchSandboxPhase
		reason string
	}{
		{"snapshot generation changed", func(ctx context.Context, c client.Client, _ *corev1.Pod, s *sandboxv1alpha1.SandboxSnapshot) error {
			s.Generation++
			return c.Update(ctx, s)
		}, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotIdentityMismatch},
		{"snapshot deleted", func(ctx context.Context, c client.Client, _ *corev1.Pod, s *sandboxv1alpha1.SandboxSnapshot) error {
			return c.Delete(ctx, s)
		}, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotNotFound},
		{"snapshot failed", func(ctx context.Context, c client.Client, _ *corev1.Pod, s *sandboxv1alpha1.SandboxSnapshot) error {
			s.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseFailed
			return c.Status().Update(ctx, s)
		}, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonSnapshotNotReady},
		{"snapshot source node lost", func(ctx context.Context, c client.Client, _ *corev1.Pod, s *sandboxv1alpha1.SandboxSnapshot) error {
			s.Status.SourceNodeName = ""
			return c.Status().Update(ctx, s)
		}, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRuntimeIncompatible},
		{"snapshot runtime class changed", func(ctx context.Context, c client.Client, _ *corev1.Pod, s *sandboxv1alpha1.SandboxSnapshot) error {
			s.Status.RuntimeFingerprint = &sandboxv1alpha1.RuntimeFingerprint{RuntimeClassName: "other-kata-handler"}
			return c.Status().Update(ctx, s)
		}, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRuntimeIncompatible},
		{"pod deleting", func(ctx context.Context, c client.Client, p *corev1.Pod, _ *sandboxv1alpha1.SandboxSnapshot) error {
			return c.Delete(ctx, p)
		}, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreFailed},
		{"pod replaced", func(ctx context.Context, c client.Client, p *corev1.Pod, _ *sandboxv1alpha1.SandboxSnapshot) error {
			p.Finalizers = nil
			if err := c.Update(ctx, p); err != nil {
				return err
			}
			if err := c.Delete(ctx, p); err != nil {
				return err
			}
			p.ResourceVersion = ""
			p.UID = "replacement-pod-uid"
			return c.Create(ctx, p)
		}, sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreFailed},
		{"pod no longer ready", func(ctx context.Context, c client.Client, p *corev1.Pod, _ *sandboxv1alpha1.SandboxSnapshot) error {
			p.Status.Conditions[0].Status = corev1.ConditionFalse
			return c.Status().Update(ctx, p)
		}, sandboxv1alpha1.BatchSandboxPhasePending, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			snapshot.Finalizers = []string{"test/hold"}
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&corev1.Pod{}, &sandboxv1alpha1.SandboxSnapshot{}).Build()
			executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store}
			_, _, err := executor.Execute(ctx, bs)
			require.NoError(t, err)
			// Scheduling activation precedes kubelet readiness and its health
			// callback; retain the Pod version observed after that transition.
			_, _, err = executor.Execute(ctx, bs)
			require.NoError(t, err)
			pod := &corev1.Pod{}
			require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, pod))
			pod.UID = "restored-pod-uid"
			pod.Finalizers = []string{"test/hold"}
			require.NoError(t, store.Update(ctx, pod))
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			require.NoError(t, store.Status().Update(ctx, pod))
			executor.HealthProbe = func(context.Context, *corev1.Pod) error {
				require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
				require.NoError(t, tc.change(ctx, store, pod, snapshot))
				return nil
			}
			phase, reason, err := executor.Execute(ctx, bs)
			require.NoError(t, err)
			require.Equal(t, tc.phase, phase)
			require.Equal(t, tc.reason, reason)
		})
	}
}

func TestKubernetesRestoreExecutorUsesAuthoritativeReader(t *testing.T) {
	for _, stage := range []string{"runtime class before create", "runtime class after probe"} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			snapshot.Status.RuntimeFingerprint = &sandboxv1alpha1.RuntimeFingerprint{RuntimeClassName: "kata-fc-restore-canary"}
			objects := []client.Object{bs, snapshot}
			afterProbe := stage == "runtime class after probe"
			if afterProbe {
				creator := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
				_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: creator}).Execute(ctx, bs)
				require.NoError(t, err)
				pod := &corev1.Pod{}
				require.NoError(t, creator.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, pod))
				pod.UID = "restored-pod-uid"
				pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.250.0.42", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
				objects = append(objects, pod)
			}
			stale := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			authority := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&sandboxv1alpha1.SandboxSnapshot{}).Build()
			drift := func() {
				current := &sandboxv1alpha1.SandboxSnapshot{}
				require.NoError(t, authority.Get(ctx, client.ObjectKeyFromObject(snapshot), current))
				current.Status.RuntimeFingerprint.RuntimeClassName = "other-kata-handler"
				require.NoError(t, authority.Status().Update(ctx, current))
			}
			if !afterProbe {
				drift()
			}
			probeCalled := false
			executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: stale, APIReader: authority, HealthProbe: func(context.Context, *corev1.Pod) error {
				probeCalled = true
				drift()
				return nil
			}}
			phase, reason, err := executor.Execute(ctx, bs)
			require.NoError(t, err)
			require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, phase)
			require.Equal(t, ReasonRuntimeIncompatible, reason)
			require.Equal(t, afterProbe, probeCalled)
			cachedSnapshot := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, stale.Get(ctx, client.ObjectKeyFromObject(snapshot), cachedSnapshot))
			require.Equal(t, "kata-fc-restore-canary", cachedSnapshot.Status.RuntimeFingerprint.RuntimeClassName)
			for _, store := range []client.Client{stale, authority} {
				current := &sandboxv1alpha1.BatchSandbox{}
				require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(bs), current))
				require.Empty(t, current.Annotations[annotationSandboxEndpoints])
				if !afterProbe {
					require.True(t, apierrors.IsNotFound(store.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, &corev1.Pod{})), "incompatible authority must prevent Pod creation")
				}
			}
		})
	}

	for _, changed := range []string{"snapshot", "pod"} {
		t.Run(changed, func(t *testing.T) {
			ctx := context.Background()
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			creator := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
			_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: creator}).Execute(ctx, bs)
			require.NoError(t, err)
			pod := &corev1.Pod{}
			require.NoError(t, creator.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, pod))
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			stale := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot, pod).Build()
			if changed == "snapshot" {
				snapshot.UID = "recreated-snapshot"
			} else {
				pod.OwnerReferences[0].UID = "other-owner"
			}
			authority := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot, pod).Build()
			executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: stale, APIReader: authority, HealthProbe: func(context.Context, *corev1.Pod) error {
				t.Error("stale cached objects must not authorize a probe")
				return nil
			}}
			phase, reason, err := executor.Execute(ctx, bs)
			require.NoError(t, err)
			require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, phase)
			if changed == "snapshot" {
				require.Equal(t, ReasonSnapshotIdentityMismatch, reason)
			} else {
				require.Equal(t, ReasonRestoreFailed, reason)
			}
		})
	}
}

func TestRestoreEndpointPublicationRejectsChangedRequest(t *testing.T) {
	for _, change := range []string{"UID", "generation", "snapshot"} {
		t.Run(change, func(t *testing.T) {
			observed, _, scheme := restoreExecutorObjects(t, nil)
			current := observed.DeepCopy()
			switch change {
			case "UID":
				current.UID = "replacement-batch"
			case "generation":
				current.Generation++
			case "snapshot":
				current.Annotations[AnnotationRestoreSnapshotUID] = "replacement-snapshot"
			}
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current).Build()
			_, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store}).publishRestoreEndpoint(context.Background(), observed, "10.250.0.42")
			require.Error(t, err)
			after := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, store.Get(context.Background(), client.ObjectKeyFromObject(current), after))
			require.Empty(t, after.Annotations[annotationSandboxEndpoints])
		})
	}
}

func TestRestoreEndpointPublicationRejectsConcurrentTerminalResult(t *testing.T) {
	for _, terminal := range []sandboxv1alpha1.BatchSandboxPhase{sandboxv1alpha1.BatchSandboxPhaseFailed, sandboxv1alpha1.BatchSandboxPhaseSucceed} {
		t.Run(string(terminal), func(t *testing.T) {
			observed, _, scheme := restoreExecutorObjects(t, nil)
			current := observed.DeepCopy()
			current.Status.Phase = terminal
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current).Build()
			_, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store}).publishRestoreEndpoint(context.Background(), observed, "10.250.0.42")
			require.Error(t, err, "a late executor must not publish endpoints after a terminal result")
			after := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, store.Get(context.Background(), client.ObjectKeyFromObject(current), after))
			require.Empty(t, after.Annotations[annotationSandboxEndpoints])
		})
	}
}

func TestRestoreEndpointPublicationUsesOptimisticLock(t *testing.T) {
	bs, _, scheme := restoreExecutorObjects(t, nil)
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			current := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(bs), current))
			current.Generation++
			require.NoError(t, c.Update(ctx, current))
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	_, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store}).publishRestoreEndpoint(context.Background(), bs, "10.250.0.42")
	require.True(t, apierrors.IsConflict(err), "stale metadata patch must fail with conflict: %v", err)
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	require.Empty(t, current.Annotations[annotationSandboxEndpoints])
}

func TestKubernetesRestoreExecutorTimesOutFailedPod(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	bs.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "restore-0", Namespace: "default"}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot, pod).WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: client, Scheme: scheme, Timeout: time.Minute}

	phase, reason, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, phase)
	require.Equal(t, ReasonRestoreTimeout, reason)
}

func TestRestoreTimeoutStopsOnlyTheAcceptedRestorePod(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*corev1.Pod)
		keep   bool
	}{
		{name: "accepted restore"},
		{name: "another owner", keep: true, mutate: func(p *corev1.Pod) { p.OwnerReferences[0].UID = "other-request" }},
		{name: "another snapshot", keep: true, mutate: func(p *corev1.Pod) { p.Annotations[AnnotationRestoreSnapshotUID] = "other-snapshot" }},
		{name: "ordinary pod", keep: true, mutate: func(p *corev1.Pod) { delete(p.Annotations, annotationRestorePod) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).Build()
			executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store, Timeout: time.Minute}
			_, _, err := executor.Execute(context.Background(), bs)
			require.NoError(t, err)
			key := types.NamespacedName{Namespace: bs.Namespace, Name: "restore-0"}
			pod := &corev1.Pod{}
			require.NoError(t, store.Get(context.Background(), key, pod))
			pod.UID = "accepted-restore-pod"
			if test.mutate != nil {
				test.mutate(pod)
			}
			require.NoError(t, store.Update(context.Background(), pod))
			executor.Now = func() time.Time { return bs.CreationTimestamp.Add(time.Hour) }
			phase, reason, err := executor.Execute(context.Background(), bs)
			require.NoError(t, err)
			require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, phase)
			require.Equal(t, ReasonRestoreTimeout, reason)
			err = store.Get(context.Background(), key, &corev1.Pod{})
			if test.keep {
				require.NoError(t, err, "unrelated Pod must survive a restore timeout")
			} else {
				require.True(t, apierrors.IsNotFound(err), "timed-out restore Pod must stop kubelet sandbox retries")
			}
		})
	}
}

func TestRestoreTimeoutRetriesFencedDeletionFailures(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store, Timeout: time.Minute}
	_, _, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	key := types.NamespacedName{Namespace: bs.Namespace, Name: "restore-0"}
	pod := &corev1.Pod{}
	require.NoError(t, store.Get(context.Background(), key, pod))
	pod.UID = "accepted-restore-pod"
	require.NoError(t, store.Update(context.Background(), pod))
	executor.Client = interceptor.NewClient(store, interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, observed client.Object, options ...client.DeleteOption) error {
			deleteOptions := (&client.DeleteOptions{}).ApplyOptions(options)
			require.NotNil(t, deleteOptions.Preconditions)
			require.Equal(t, observed.GetUID(), *deleteOptions.Preconditions.UID)
			require.Equal(t, observed.GetResourceVersion(), *deleteOptions.Preconditions.ResourceVersion)
			return apierrors.NewConflict(corev1.Resource("pods"), observed.GetName(), errors.New("Pod changed before deletion"))
		},
	})
	executor.Now = func() time.Time { return bs.CreationTimestamp.Add(time.Hour) }
	phase, _, err := executor.Execute(context.Background(), bs)
	require.True(t, apierrors.IsConflict(err), "deletion failure must be retried before a terminal result")
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
	require.NoError(t, store.Get(context.Background(), key, &corev1.Pod{}))
}

func TestRestoreTimeoutPreservesConcurrentSuccessfulRestore(t *testing.T) {
	ctx := context.Background()
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store, Timeout: time.Minute}
	_, _, err := executor.Execute(ctx, bs)
	require.NoError(t, err)
	key := client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}
	pod := &corev1.Pod{}
	require.NoError(t, store.Get(ctx, key, pod))
	pod.UID = "accepted-restore-pod"
	require.NoError(t, store.Update(ctx, pod))
	completed := false
	executor.Client = interceptor.NewClient(store, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if subResourceName == "status" && !completed {
				completed = true
				current := &sandboxv1alpha1.BatchSandbox{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(bs), current))
				current.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
				require.NoError(t, c.Status().Update(ctx, current))
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})
	executor.Now = func() time.Time { return bs.CreationTimestamp.Add(time.Hour) }
	phase, _, err := executor.Execute(ctx, bs)
	require.True(t, apierrors.IsConflict(err), "a concurrent success must win the status CAS before Pod deletion")
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(bs), current))
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, current.Status.Phase)
	require.NoError(t, store.Get(ctx, key, &corev1.Pod{}), "a timeout racing with a successful status update must preserve the successful Pod")
}

func TestRestoreTimeoutSkipsAlreadySuccessfulRestore(t *testing.T) {
	ctx := context.Background()
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store, Timeout: time.Minute}
	_, _, err := executor.Execute(ctx, bs)
	require.NoError(t, err)
	key := client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}
	pod := &corev1.Pod{}
	require.NoError(t, store.Get(ctx, key, pod))
	pod.UID = "accepted-restore-pod"
	require.NoError(t, store.Update(ctx, pod))
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(bs), current))
	current.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
	require.NoError(t, store.Status().Update(ctx, current))
	executor.Now = func() time.Time { return bs.CreationTimestamp.Add(time.Hour) }
	phase, reason, err := executor.Execute(ctx, bs)
	require.NoError(t, err)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, phase)
	require.Empty(t, reason)
	require.NoError(t, store.Get(ctx, key, &corev1.Pod{}), "an already successful restore must preserve its Pod")
}

func TestRestoreRetryRearmsDeadlineAndRotatesPodAttempt(t *testing.T) {
	ctx := context.Background()
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePending
	bs.Annotations[AnnotationRestoreAttempt] = "1"
	bs.Annotations[AnnotationRestoreDeadline] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store, Timeout: time.Minute}
	_, _, err := executor.Execute(ctx, bs)
	require.NoError(t, err)
	key := client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}
	pod := &corev1.Pod{}
	require.NoError(t, store.Get(ctx, key, pod))
	pod.UID = "accepted-restore-pod"
	pod.Annotations[AnnotationRestoreAttempt] = "1"
	require.NoError(t, store.Update(ctx, pod))
	// The controller's explicit retry bridge clears the phase while retaining
	// the timeout condition; reconcileRestore must re-arm before Execute.
	reconciler := &BatchSandboxReconciler{Client: store, RestoreExecutor: executor, RestorePollInterval: 200 * time.Millisecond}
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(bs), current))
	current.Annotations[AnnotationRestoreDeadline] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	require.NoError(t, store.Update(ctx, current))
	current.Status.Conditions = []sandboxv1alpha1.BatchSandboxCondition{{Type: sandboxv1alpha1.BatchSandboxConditionPodFailed, Status: sandboxv1alpha1.ConditionTrue, Reason: ReasonRestoreTimeout}}
	require.NoError(t, store.Status().Update(ctx, current))
	require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(bs), current))
	result, handled, err := reconciler.dispatchRestore(ctx, current)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, time.Second, result.RequeueAfter, "re-arm alone must not enable fast polling")
	updated := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(ctx, client.ObjectKeyFromObject(bs), updated))
	require.Equal(t, "2", updated.Annotations[AnnotationRestoreAttempt])
	deadline, err := time.Parse(time.RFC3339Nano, updated.Annotations[AnnotationRestoreDeadline])
	require.NoError(t, err)
	require.True(t, deadline.After(time.Now().UTC()))
	require.Empty(t, updated.Status.Conditions, "rearming a retry clears the stale timeout condition")
	require.True(t, apierrors.IsNotFound(store.Get(ctx, key, &corev1.Pod{})), "retry must not reuse the previous restore Pod")
}

func TestRestoreExecutorUsesRearmedDeadline(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	bs.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	bs.Annotations[AnnotationRestoreAttempt] = "2"
	bs.Annotations[AnnotationRestoreDeadline] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: store, Timeout: time.Minute}
	firstPhase, _, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, firstPhase)
	phase, reason, err := executor.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
	require.Empty(t, reason)
}

// Existing lifecycle tests isolate the external runtime evidence boundary.
// Runtime admission itself is exercised by restore_runtime_heartbeat_test.go.
func restoreFixtureRuntimeInfo(context.Context, string, *sandboxv1alpha1.RuntimeFingerprint, time.Time) error {
	return nil
}
