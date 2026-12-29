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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

const testRestoreConsumerFinalizer = "sandbox.opensandbox.io/restore-consumer"

func TestVMSnapshotDeletionWaitsForPersistedRestoreConsumers(t *testing.T) {
	for _, mode := range []string{"pending-before-pod", "failed", "deleting", "missing-pinned-uid", "old-generation", "orphan-pod"} {
		t.Run(mode, func(t *testing.T) {
			bs, snapshot, _ := restoreExecutorObjects(t, nil)
			snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
			snapshot.DeletionTimestamp = ptr.To(metav1.Now())
			objects := []client.Object{snapshot}
			switch mode {
			case "failed":
				bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseFailed
			case "deleting":
				bs.DeletionTimestamp = ptr.To(metav1.Now())
				bs.Finalizers = []string{testRestoreConsumerFinalizer}
			case "missing-pinned-uid":
				delete(bs.Annotations, AnnotationRestoreSnapshotUID)
			case "old-generation":
				bs.Annotations[AnnotationRestoreSnapshotGeneration] = "999"
			case "orphan-pod":
				objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "orphan", Namespace: snapshot.Namespace, Annotations: map[string]string{AnnotationRestoreSnapshotUID: string(snapshot.UID), annotationRestorePod: "true"}}})
			}
			if mode != "orphan-pod" {
				objects = append(objects, bs)
			}
			r := newTestSnapshotReconciler(objects...)
			result, err := r.handleDeletion(context.Background(), snapshot)
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
			require.Contains(t, current.Finalizers, sandboxSnapshotFinalizer)
		})
	}
}

func TestVMSnapshotDeletionReadFailureRetainsFinalizer(t *testing.T) {
	_, snapshot, _ := restoreExecutorObjects(t, nil)
	snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
	snapshot.DeletionTimestamp = ptr.To(metav1.Now())
	r := newTestSnapshotReconciler(snapshot)
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return errors.New("consumer list unavailable")
	}})
	_, err := r.handleDeletion(context.Background(), snapshot)
	require.ErrorContains(t, err, "consumer list unavailable")
	current := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
	require.Contains(t, current.Finalizers, sandboxSnapshotFinalizer)
}

func TestKubernetesRestoreExecutorPersistsConsumerBeforeSnapshotRead(t *testing.T) {
	for _, initialized := range []bool{false, true} {
		t.Run(map[bool]string{false: "new-metadata", true: "existing-metadata"}[initialized], func(t *testing.T) {
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			if initialized {
				bs.Annotations[AnnotationRestoreAttempt] = "1"
				bs.Annotations[AnnotationRestoreDeadline] = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
			}
			base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
			checked := false
			c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, options ...client.GetOption) error {
				if _, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok {
					persisted := &sandboxv1alpha1.BatchSandbox{}
					require.NoError(t, reader.Get(ctx, client.ObjectKeyFromObject(bs), persisted))
					require.Contains(t, persisted.Finalizers, testRestoreConsumerFinalizer, "snapshot read preceded durable consumer protection")
					checked = true
				}
				return reader.Get(ctx, key, obj, options...)
			}})
			e := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}
			_, _, err := e.Execute(context.Background(), bs)
			require.NoError(t, err)
			require.True(t, checked)
		})
	}
}

func TestSnapshotDeletionCannotPassRestoreThatAlreadyReadSnapshot(t *testing.T) {
	bs, snapshot, _ := restoreExecutorObjects(t, nil)
	snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
	r := newTestSnapshotReconciler(bs, snapshot)
	readSnapshot := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	base := r.Client.(client.WithWatch)
	c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := reader.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if _, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok {
			close(readSnapshot)
			select {
			case <-resume:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}})
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}).Execute(ctx, bs)
		done <- err
	}()
	select {
	case <-readSnapshot:
	case <-ctx.Done():
		t.Fatal("restore did not reach snapshot read")
	}
	require.NoError(t, base.Delete(ctx, snapshot))
	current := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(snapshot), current))
	result, err := r.handleDeletion(ctx, current)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "snapshot deletion passed a persisted in-flight restore")
	require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(snapshot), current))
	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("restore did not finish after deletion gate")
	}
}

func TestRestoreConsumerDeletionReleasesOnlyAfterDeadlineAndOwnedPods(t *testing.T) {
	for _, mode := range []string{"expired-no-pod", "active-deadline", "owned-pod", "foreign-pod", "unidentified-owned-pod", "missing-deadline"} {
		t.Run(mode, func(t *testing.T) {
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			bs.Finalizers = []string{testRestoreConsumerFinalizer}
			bs.DeletionTimestamp = ptr.To(metav1.Now())
			bs.Annotations[AnnotationRestoreDeadline] = time.Now().Add(-time.Minute).Format(time.RFC3339Nano)
			bs.Annotations[AnnotationRestoreAttempt] = "1"
			if mode == "active-deadline" {
				bs.Annotations[AnnotationRestoreDeadline] = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
			}
			if mode == "missing-deadline" {
				delete(bs.Annotations, AnnotationRestoreDeadline)
			}
			objects := []client.Object{bs, snapshot}
			if mode == "owned-pod" || mode == "foreign-pod" || mode == "unidentified-owned-pod" {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: restorePodName(bs.Name), Namespace: bs.Namespace, UID: "restore-pod", Finalizers: []string{"test/hold"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(bs, sandboxv1alpha1.GroupVersion.WithKind("BatchSandbox"))}, Annotations: map[string]string{annotationRestorePod: "true", AnnotationRestoreSnapshotUID: string(snapshot.UID), AnnotationRestoreSnapshotGeneration: "1"}}}
				if mode == "foreign-pod" {
					pod.OwnerReferences[0].UID = "foreign"
				}
				if mode == "unidentified-owned-pod" {
					delete(pod.Annotations, annotationRestorePod)
				}
				objects = append(objects, pod)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			r := &BatchSandboxReconciler{Client: c}
			result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bs)})
			current := &sandboxv1alpha1.BatchSandbox{}
			getErr := c.Get(context.Background(), client.ObjectKeyFromObject(bs), current)
			switch mode {
			case "expired-no-pod", "foreign-pod":
				require.NoError(t, err)
				require.True(t, apierrors.IsNotFound(getErr), "completed consumer remained stuck on finalizer")
			case "unidentified-owned-pod", "missing-deadline":
				require.Error(t, err)
				require.NoError(t, getErr)
			default:
				require.NoError(t, err)
				require.NoError(t, getErr)
				require.Positive(t, result.RequeueAfter)
			}
			if mode == "owned-pod" || mode == "foreign-pod" || mode == "unidentified-owned-pod" {
				pod := &corev1.Pod{}
				require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, pod))
				require.Equal(t, mode == "owned-pod", !pod.DeletionTimestamp.IsZero(), "foreign or unidentified Pod lifecycle changed")
			}
		})
	}
}

func TestRestoreStopsCreatingPodWhenConsumerDeletionStarts(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		err := reader.Get(ctx, key, obj, opts...)
		if _, ok := obj.(*corev1.Pod); ok && apierrors.IsNotFound(err) {
			current := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, reader.Get(ctx, client.ObjectKeyFromObject(bs), current))
			require.NoError(t, reader.Delete(ctx, current))
		}
		return err
	}})
	_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}).Execute(context.Background(), bs)
	require.Error(t, err)
	pods := &corev1.PodList{}
	require.NoError(t, base.List(context.Background(), pods))
	require.Empty(t, pods.Items, "restore created a Pod after consumer deletion started")
}

func TestVMSnapshotDeletionDoesNotFinalizeChangedRequest(t *testing.T) {
	for _, mode := range []string{"uid", "generation", "not-deleting"} {
		t.Run(mode, func(t *testing.T) {
			_, observed, _ := restoreExecutorObjects(t, nil)
			observed.Status = sandboxv1alpha1.SandboxSnapshotStatus{}
			observed.Finalizers = []string{sandboxSnapshotFinalizer}
			observed.DeletionTimestamp = ptr.To(metav1.Now())
			current := observed.DeepCopy()
			switch mode {
			case "uid":
				current.UID = "replacement"
			case "generation":
				current.Generation++
			case "not-deleting":
				current.DeletionTimestamp = nil
			}
			r := newTestSnapshotReconciler(current)
			_, err := r.handleDeletion(context.Background(), observed)
			require.NoError(t, err)
			got := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(current), got))
			require.Contains(t, got.Finalizers, sandboxSnapshotFinalizer)
		})
	}
}

func TestVMSnapshotDeletionRequiresMatchingNodeCleanupAcknowledgment(t *testing.T) {
	for _, mode := range []string{"missing", "uid", "generation", "node", "operation", "active-checkpoint", "valid"} {
		t.Run(mode, func(t *testing.T) {
			_, snapshot, _ := restoreExecutorObjects(t, nil)
			snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
			snapshot.DeletionTimestamp = ptr.To(metav1.Now())
			snapshot.Annotations = map[string]string{"sandbox.opensandbox.io/checkpoint-node": "node-221", "sandbox.opensandbox.io/checkpoint-operation": "snapshot-op", "sandbox.opensandbox.io/checkpoint-deadline": time.Now().Add(-time.Minute).Format(time.RFC3339Nano)}
			ack := map[string]interface{}{"snapshotUID": string(snapshot.UID), "generation": snapshot.Generation, "nodeName": "node-221", "operationID": "snapshot-op"}
			switch mode {
			case "uid":
				ack["snapshotUID"] = "other"
			case "generation":
				ack["generation"] = snapshot.Generation + 1
			case "node":
				ack["nodeName"] = "node-219"
			case "operation":
				ack["operationID"] = "other-op"
			case "active-checkpoint":
				snapshot.Annotations["sandbox.opensandbox.io/checkpoint-deadline"] = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
			}
			if mode != "missing" {
				raw, err := json.Marshal(ack)
				require.NoError(t, err)
				snapshot.Annotations["sandbox.opensandbox.io/artifact-cleanup-ack"] = string(raw)
			}
			r := newTestSnapshotReconciler(snapshot)
			result, err := r.handleDeletion(context.Background(), snapshot)
			require.NoError(t, err)
			got := &sandboxv1alpha1.SandboxSnapshot{}
			getErr := r.Get(context.Background(), client.ObjectKeyFromObject(snapshot), got)
			if mode == "valid" {
				require.True(t, apierrors.IsNotFound(getErr))
			} else {
				require.NoError(t, getErr)
				require.Contains(t, got.Finalizers, sandboxSnapshotFinalizer)
				require.Positive(t, result.RequeueAfter)
			}
		})
	}
}

func TestRestoreConsumerBindingSurvivesSpecMutation(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	e := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}
	_, _, err := e.Execute(context.Background(), bs)
	require.NoError(t, err)
	pod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, pod))
	require.NoError(t, c.Delete(context.Background(), pod))
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	current.Spec.RestoreFromSnapshot = "different-snapshot"
	current.Annotations[AnnotationRestoreSnapshotUID] = "different-uid"
	current.Generation++
	require.NoError(t, c.Update(context.Background(), current))
	inUse, err := snapshotuse.HasConsumers(context.Background(), c, snapshot)
	require.NoError(t, err)
	require.True(t, inUse, "spec mutation lost the persisted original snapshot consumer")
}

func TestRestoreExecutorRejectsConsumerRetarget(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	e := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}
	_, _, err := e.Execute(context.Background(), bs)
	require.NoError(t, err)
	pod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, pod))
	require.NoError(t, c.Delete(context.Background(), pod))
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	other := snapshot.DeepCopy()
	other.Name = "different-snapshot"
	other.UID = "different-uid"
	other.ResourceVersion = ""
	require.NoError(t, c.Create(context.Background(), other))
	current.Spec.RestoreFromSnapshot = other.Name
	current.Annotations[AnnotationRestoreSnapshotUID] = string(other.UID)
	current.Generation++
	require.NoError(t, c.Update(context.Background(), current))
	_, _, err = e.Execute(context.Background(), current)
	require.Error(t, err, "restore consumer was silently retargeted")
	pods := &corev1.PodList{}
	require.NoError(t, c.List(context.Background(), pods))
	require.Empty(t, pods.Items)
}

func TestRestoreCancellationBeforeCreateDoesNotCreatePod(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		err := reader.Get(ctx, key, obj, opts...)
		if _, ok := obj.(*corev1.Pod); ok && apierrors.IsNotFound(err) {
			cancel()
		}
		return err
	}})
	_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}).Execute(ctx, bs)
	require.ErrorIs(t, err, context.Canceled)
	pods := &corev1.PodList{}
	require.NoError(t, base.List(context.Background(), pods))
	require.Empty(t, pods.Items)
}

func TestSnapshotDeletionBeforeRestorePreventsPodCreation(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
	snapshot.DeletionTimestamp = ptr.To(metav1.Now())
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	phase, reason, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}).Execute(context.Background(), bs)
	require.NoError(t, err)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, phase)
	require.Equal(t, ReasonSnapshotNotFound, reason)
	pods := &corev1.PodList{}
	require.NoError(t, c.List(context.Background(), pods))
	require.Empty(t, pods.Items)
}

func TestVMSnapshotDeletionUsesUncachedConsumers(t *testing.T) {
	bs, snapshot, _ := restoreExecutorObjects(t, nil)
	snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
	snapshot.DeletionTimestamp = ptr.To(metav1.Now())
	snapshot.Status = sandboxv1alpha1.SandboxSnapshotStatus{}
	r := newTestSnapshotReconciler(snapshot)
	authority := newTestSnapshotReconciler(snapshot, bs)
	r.APIReader = authority.Client
	result, err := r.handleDeletion(context.Background(), snapshot)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	got := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(snapshot), got))
	require.Contains(t, got.Finalizers, sandboxSnapshotFinalizer)
}

func TestRestoreExecutorWaitsForRetryRearmBeforeSideEffects(t *testing.T) {
	for _, offset := range []time.Duration{-time.Hour, time.Hour} {
		bs, snapshot, scheme := restoreExecutorObjects(t, nil)
		bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePending
		bs.Status.Conditions = []sandboxv1alpha1.BatchSandboxCondition{{Type: sandboxv1alpha1.BatchSandboxConditionPodFailed, Status: sandboxv1alpha1.ConditionTrue, Reason: ReasonRestoreTimeout}}
		bs.Annotations[AnnotationRestoreAttempt] = "1"
		bs.Annotations[AnnotationRestoreDeadline] = time.Now().Add(offset).Format(time.RFC3339Nano)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
		phase, reason, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}).Execute(context.Background(), bs)
		require.NoError(t, err)
		require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, phase)
		require.Empty(t, reason)
		pods := &corev1.PodList{}
		require.NoError(t, c.List(context.Background(), pods))
		require.Empty(t, pods.Items, "unarmed retry created a Pod for the previous attempt")
	}
}
