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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

const testRestoreSchedulingGate = "sandbox.opensandbox.io/restore-consumer"

// A metadata round trip must not extend the persisted operation deadline.
func TestRestoreExecutorUsesAbsoluteDeadlineAfterMetadataWrite(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	var recorded, observed time.Time
	c := interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*sandboxv1alpha1.BatchSandbox); ok {
				var err error
				recorded, err = time.Parse(time.RFC3339Nano, obj.GetAnnotations()[AnnotationRestoreDeadline])
				require.NoError(t, err)
				time.Sleep(20 * time.Millisecond)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok {
				var bounded bool
				observed, bounded = ctx.Deadline()
				require.True(t, bounded)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}).Execute(context.Background(), bs)
	require.NoError(t, err)
	require.False(t, recorded.IsZero())
	require.True(t, observed.Equal(recorded), "request deadline %s differs from persisted deadline %s", observed, recorded)
}

func TestRestoreExecutorStopsWhenMetadataWriteExhaustsDeadline(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	bs.Annotations[AnnotationRestoreAttempt] = "1"
	// Capture the executor admission time before building the fixture. A slow
	// machine must still exercise expiry during the metadata write.
	admittedAt := time.Now()
	bs.Annotations[AnnotationRestoreDeadline] = admittedAt.Add(100 * time.Millisecond).Format(time.RFC3339Nano)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			deadline, err := time.Parse(time.RFC3339Nano, obj.GetAnnotations()[AnnotationRestoreDeadline])
			require.NoError(t, err)
			<-time.After(time.Until(deadline) + time.Millisecond)
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c, Now: func() time.Time { return admittedAt }, Timeout: 50 * time.Millisecond}).Execute(context.Background(), bs)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	pods := &corev1.PodList{}
	require.NoError(t, base.List(context.Background(), pods))
	require.Empty(t, pods.Items)
}

func TestRestorePodCreationRequiresSeparateActivation(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	bs.Spec.Template.Spec.NodeName = "node-221"
	bs.Spec.Template.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "example.com/approval"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	e := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}
	_, _, err := e.Execute(context.Background(), bs)
	require.NoError(t, err)
	pod := &corev1.Pod{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, pod))
	require.Empty(t, pod.Spec.NodeName, "nodeName bypasses scheduling gates")
	require.Equal(t, "node-221", pod.Spec.NodeSelector["kubernetes.io/hostname"])
	require.Contains(t, pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: testRestoreSchedulingGate})
	require.Contains(t, pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: "example.com/approval"})
	_, _, err = e.Execute(context.Background(), bs)
	require.NoError(t, err)
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(pod), pod))
	require.Equal(t, []corev1.PodSchedulingGate{{Name: "example.com/approval"}}, pod.Spec.SchedulingGates)
}

// The API may commit Create even after its client has timed out. Such a Pod
// must remain unable to start after the persisted consumer has disappeared.
func TestLateRestorePodCreationAfterConsumerDeletionCannotStart(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	deadline := time.Now().Add(300 * time.Millisecond)
	bs.Annotations[AnnotationRestoreAttempt] = "1"
	bs.Annotations[AnnotationRestoreDeadline] = deadline.Format(time.RFC3339Nano)
	bs.Spec.Template.Spec.NodeName = "node-221"
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	started, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	c := interceptor.NewClient(base, interceptor.Funcs{Create: func(_ context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		close(started)
		<-resume
		return c.Create(context.Background(), obj, opts...)
	}})
	done := make(chan error, 1)
	go func() {
		_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}).Execute(context.Background(), bs)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("restore did not reach Create")
	}
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	require.Contains(t, current.Finalizers, snapshotuse.RestoreConsumerFinalizer)
	require.NoError(t, base.Delete(context.Background(), current))
	<-time.After(time.Until(deadline) + time.Millisecond)
	require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	_, err := (&BatchSandboxReconciler{Client: base}).reconcileRestoreConsumerDeletion(context.Background(), current)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(base.Get(context.Background(), client.ObjectKeyFromObject(bs), current)))
	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("delayed Create did not finish")
	}
	pod := &corev1.Pod{}
	require.NoError(t, base.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, pod))
	require.Empty(t, pod.Spec.NodeName)
	require.Contains(t, pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: testRestoreSchedulingGate})
	_, _, err = (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: base}).Execute(context.Background(), bs)
	require.Error(t, err)
	require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(pod), pod))
	require.Contains(t, pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: testRestoreSchedulingGate})
}

func TestRestoreActivationCannotResurrectDeletedPod(t *testing.T) {
	bs, snapshot, scheme := restoreExecutorObjects(t, nil)
	deadline := time.Now().Add(300 * time.Millisecond)
	bs.Annotations[AnnotationRestoreAttempt] = "1"
	bs.Annotations[AnnotationRestoreDeadline] = deadline.Format(time.RFC3339Nano)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
	_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: base}).Execute(context.Background(), bs)
	require.NoError(t, err)
	pod := &corev1.Pod{}
	require.NoError(t, base.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, pod))
	pod.UID = "restore-pod-uid"
	require.NoError(t, base.Update(context.Background(), pod))
	// Model a late API activation commit, independently of client cancellation.
	started, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	c := interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(*corev1.Pod); ok {
			close(started)
			<-resume
			return c.Patch(context.Background(), obj, patch, opts...)
		}
		return c.Patch(ctx, obj, patch, opts...)
	}})
	done := make(chan error, 1)
	go func() {
		_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}).Execute(context.Background(), bs)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("restore did not reach gated activation")
	}
	current := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	require.NoError(t, base.Delete(context.Background(), current))
	<-time.After(time.Until(deadline) + time.Millisecond)
	require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(bs), current))
	r := &BatchSandboxReconciler{Client: base}
	_, err = r.reconcileRestoreConsumerDeletion(context.Background(), current)
	require.NoError(t, err)
	_, err = r.reconcileRestoreConsumerDeletion(context.Background(), current)
	require.NoError(t, err)
	release()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("delayed activation did not finish")
	}
	pods := &corev1.PodList{}
	require.NoError(t, base.List(context.Background(), pods))
	require.Empty(t, pods.Items, "late activation recreated a deleted Pod")
	require.True(t, apierrors.IsNotFound(base.Get(context.Background(), client.ObjectKeyFromObject(bs), current)))
}

func TestRestoreActivationRechecksConsumerAfterSnapshotRead(t *testing.T) {
	for _, mode := range []string{"deleting", "finalizer-removed", "changed-attempt"} {
		t.Run(mode, func(t *testing.T) {
			bs, snapshot, scheme := restoreExecutorObjects(t, nil)
			base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bs, snapshot).Build()
			_, _, err := (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: base}).Execute(context.Background(), bs)
			require.NoError(t, err)
			c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if _, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok {
					current := &sandboxv1alpha1.BatchSandbox{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(bs), current))
					switch mode {
					case "deleting":
						require.NoError(t, c.Delete(ctx, current))
					case "finalizer-removed":
						current.Finalizers = nil
						require.NoError(t, c.Update(ctx, current))
					case "changed-attempt":
						current.Annotations[AnnotationRestoreAttempt] = "2"
						require.NoError(t, c.Update(ctx, current))
					}
				}
				return nil
			}})
			_, _, err = (&KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo, Client: c}).Execute(context.Background(), bs)
			require.Error(t, err)
			pod := &corev1.Pod{}
			require.NoError(t, base.Get(context.Background(), client.ObjectKey{Namespace: bs.Namespace, Name: restorePodName(bs.Name)}, pod))
			require.Contains(t, pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: testRestoreSchedulingGate})
		})
	}
}
