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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func TestDeletionSkipsTerminalPodsDuringTaskCleanup(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sandboxPhase sandboxv1alpha1.BatchSandboxPhase
		podPhase     corev1.PodPhase
		podReason    string
	}{
		{
			name:         "completed sandbox with PodSucceeded pod",
			sandboxPhase: sandboxv1alpha1.BatchSandboxPhaseCompleted,
			podPhase:     corev1.PodSucceeded,
		},
		{
			name:         "failed sandbox with evicted PodFailed pod",
			sandboxPhase: sandboxv1alpha1.BatchSandboxPhaseFailed,
			podPhase:     corev1.PodFailed,
			podReason:    "Evicted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := metav1.Now()
			sandbox := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "terminal-cleanup",
					Namespace:         "default",
					UID:               "sandbox-uid",
					DeletionTimestamp: &now,
					Finalizers:        []string{finalizerTaskCleanup},
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							RestartPolicy: corev1.RestartPolicyNever,
							Containers:    []corev1.Container{{Name: "main", Image: "example.com/main"}},
						},
					},
					TaskTemplate: &sandboxv1alpha1.TaskTemplateSpec{
						Spec: sandboxv1alpha1.TaskSpec{
							Process: &sandboxv1alpha1.ProcessTask{Command: []string{"echo", "done"}},
						},
					},
				},
				Status: sandboxv1alpha1.BatchSandboxStatus{
					Phase: tc.sandboxPhase,
				},
			}
			// A terminal-phase Pod still reports its PodIP with nil DeletionTimestamp
			// after all containers (including task-executor) have exited. No scheduler
			// is cached (e.g., cleared on Completed or after controller restart).
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "terminal-cleanup-0",
					Namespace:       sandbox.Namespace,
					UID:             "pod-uid",
					Labels:          map[string]string{labelBatchSandboxNameKey: sandbox.Name},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sandbox, sandboxv1alpha1.GroupVersion.WithKind("BatchSandbox"))},
				},
				Status: corev1.PodStatus{
					Phase:  tc.podPhase,
					Reason: tc.podReason,
					PodIP:  "127.0.0.1",
				},
			}

			r := newTestReconciler(sandbox, pod)
			key := client.ObjectKeyFromObject(sandbox)
			t.Cleanup(func() { _ = durationStore.Pop(key.String()) })

			// First reconcile must recover without contacting the dead PodIP,
			// release the task locally, and delete the finished Pod.
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})),
				"terminal Pod must be deleted once task cleanup finishes")

			// Second reconcile removes finalizerTaskCleanup after the Pod is gone.
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.True(t, apierrors.IsNotFound(r.Get(ctx, key, &sandboxv1alpha1.BatchSandbox{})),
				"BatchSandbox must finish deletion after terminal Pod is removed")
		})
	}
}
