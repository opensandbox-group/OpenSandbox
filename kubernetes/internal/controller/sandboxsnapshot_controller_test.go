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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	snapshotcontract "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshot"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/fieldindex"
)

func newTestSnapshotReconciler(objs ...client.Object) *SandboxSnapshotReconciler {
	scheme := k8sruntime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(batchv1.AddToScheme(scheme))
	utilruntime.Must(sandboxv1alpha1.AddToScheme(scheme))

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.SandboxSnapshot{}).
		WithObjects(objs...).
		Build()

	return &SandboxSnapshotReconciler{
		Client:    fakeClient,
		APIReader: fakeClient,
		Scheme:    scheme,
		Recorder:  record.NewFakeRecorder(10),
	}
}

func TestSandboxSnapshotHandleCommitting_SetsSucceedReadyCondition(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry/test:tag"},
			},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
		},
		Status: batchv1.JobStatus{
			Succeeded: 1,
		},
	}

	r := newTestSnapshotReconciler(snapshot, job)

	result, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, updated.Status.Phase)

	foundReady := false
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.SandboxSnapshotConditionReady {
			foundReady = true
			assert.Equal(t, sandboxv1alpha1.ConditionTrue, cond.Status)
			assert.Equal(t, "SnapshotReady", cond.Reason)
			assert.NotNil(t, cond.LastTransitionTime)
		}
		if cond.Type == sandboxv1alpha1.SandboxSnapshotConditionFailed {
			assert.NotEqual(t, sandboxv1alpha1.ConditionTrue, cond.Status)
		}
	}
	assert.True(t, foundReady, "Ready condition should be set after successful commit")
}

func TestSandboxSnapshotHandleCommitting_PersistsImageDigestsFromTerminationMessage(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry/test-main:tag"},
				{ContainerName: "sidecar", ImageURI: "registry/test-sidecar:tag"},
			},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
		},
		Status: batchv1.JobStatus{
			Succeeded: 1,
		},
	}
	commitPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit-abcde",
			Namespace: "default",
			Labels: map[string]string{
				"job-name": "test-snapshot-commit",
			},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: commitJobContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 0,
							Message:  `{"containers":[{"name":"main","image":"registry/test-main:tag","digest":"sha256:main"},{"name":"sidecar","image":"registry/test-sidecar:tag","digest":"sha256:sidecar"}]}`,
						},
					},
				},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot, job, commitPod)

	result, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 2)
	assert.Equal(t, "sha256:main", updated.Status.Containers[0].ImageDigest)
	assert.Equal(t, "sha256:sidecar", updated.Status.Containers[1].ImageDigest)
}

func TestSandboxSnapshotHandleCommitting_RootfsCommitWithoutResultFails(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase:  sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			Format: sandboxv1alpha1.SandboxSnapshotFormatRootfsV1,
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry/test-main:tag"},
			},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
		},
		Status: batchv1.JobStatus{
			Succeeded: 1,
		},
	}

	r := newTestSnapshotReconciler(snapshot, job)

	result, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)

	failedCond := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failedCond)
	assert.Equal(t, sandboxv1alpha1.ConditionTrue, failedCond.Status)
	assert.Equal(t, "CommitResultUnavailable", failedCond.Reason)
	assert.Contains(t, failedCond.Message, "main")
}

func TestSandboxSnapshotHandleCommitting_RootfsCommitWithIncompleteResultFails(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase:  sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			Format: sandboxv1alpha1.SandboxSnapshotFormatRootfsV1,
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry/test-main:tag"},
				{ContainerName: "sidecar", ImageURI: "registry/test-sidecar:tag"},
			},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
		},
		Status: batchv1.JobStatus{
			Succeeded: 1,
		},
	}
	commitPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit-abcde",
			Namespace: "default",
			Labels: map[string]string{
				"job-name": "test-snapshot-commit",
			},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: commitJobContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 0,
							Message:  `{"containers":[{"name":"main","image":"registry/test-main:tag","digest":"sha256:main"}]}`,
						},
					},
				},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot, job, commitPod)

	result, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)

	failedCond := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failedCond)
	assert.Equal(t, sandboxv1alpha1.ConditionTrue, failedCond.Status)
	assert.Equal(t, "CommitResultIncomplete", failedCond.Reason)
	assert.Contains(t, failedCond.Message, "sidecar")
}

func TestSandboxSnapshotHandleCommitting_RootfsCommitWithAllDigestsSucceeds(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase:  sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			Format: sandboxv1alpha1.SandboxSnapshotFormatRootfsV1,
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry/test-main:tag"},
			},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
		},
		Status: batchv1.JobStatus{
			Succeeded: 1,
		},
	}
	commitPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit-abcde",
			Namespace: "default",
			Labels: map[string]string{
				"job-name": "test-snapshot-commit",
			},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: commitJobContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 0,
							Message:  `{"containers":[{"name":"main","image":"registry/test-main:tag","digest":"sha256:main"}]}`,
						},
					},
				},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot, job, commitPod)

	result, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "sha256:main", updated.Status.Containers[0].ImageDigest)
}

func TestSandboxSnapshotHandleCommitting_StaleCacheReadsResultFromAPIServer(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase:  sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			Format: sandboxv1alpha1.SandboxSnapshotFormatRootfsV1,
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry/test-main:tag"},
			},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
		},
		Status: batchv1.JobStatus{
			Succeeded: 1,
		},
	}
	commitPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit-abcde",
			Namespace: "default",
			Labels: map[string]string{
				"job-name": "test-snapshot-commit",
			},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: commitJobContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 0,
							Message:  `{"containers":[{"name":"main","image":"registry/test-main:tag","digest":"sha256:main"}]}`,
						},
					},
				},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot, job, commitPod)
	live := r.Client.(client.WithWatch)
	// The informer cache has not observed the commit Pod yet, while the API
	// server already holds its termination message.
	r.Client = interceptor.NewClient(live, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return nil },
	})

	result, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, live.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "sha256:main", updated.Status.Containers[0].ImageDigest)
}

func findSnapshotCondition(conditions []sandboxv1alpha1.SandboxSnapshotCondition, conditionType sandboxv1alpha1.SandboxSnapshotConditionType) *sandboxv1alpha1.SandboxSnapshotCondition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}
	return nil
}

func TestUpdateSnapshotStatus_DoesNotDowngradeSucceededSnapshot(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseSucceed,
			Conditions: []sandboxv1alpha1.SandboxSnapshotCondition{
				{
					Type:   sandboxv1alpha1.SandboxSnapshotConditionReady,
					Status: sandboxv1alpha1.ConditionTrue,
					Reason: "SnapshotReady",
				},
			},
		},
	}
	r := newTestSnapshotReconciler(snapshot)

	err := r.updateSnapshotStatus(context.Background(), snapshot, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "CommitJobFailed", "late failure")
	require.NoError(t, err)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, updated.Status.Phase)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.SandboxSnapshotConditionFailed {
			assert.NotEqual(t, sandboxv1alpha1.ConditionTrue, cond.Status)
		}
	}
}

func TestSandboxSnapshotHandleCommitting_KeepsRetryingWhenJobHasNotTerminallyFailed(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry/test:tag"},
			},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
		},
		Status: batchv1.JobStatus{
			Active: 1,
			Failed: 1,
		},
	}

	r := newTestSnapshotReconciler(snapshot, job)

	result, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, result.RequeueAfter)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
}

func TestSandboxSnapshotHandleCommitting_CreatesUnpauseJobWhenCommitJobFailed(t *testing.T) {
	ctx := context.Background()
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase:          sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			SourcePodName:  "source-pod",
			SourceNodeName: "node-a",
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry/test-main:tag"},
				{ContainerName: "sidecar", ImageURI: "registry/test-sidecar:tag"},
			},
		},
	}
	sourcePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "source-pod",
			Namespace: "default",
			UID:       types.UID("source-pod-uid"),
		},
		Spec: corev1.PodSpec{
			NodeName: "node-a",
			Containers: []corev1.Container{
				{Name: "main", Image: "app:latest"},
				{Name: "sidecar", Image: "sidecar:latest"},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: commitJobContainerName,
				Env:  []corev1.EnvVar{{Name: "SOURCE_POD_UID", Value: "source-pod-uid"}},
			}},
		}}},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{
				{
					Type:    batchv1.JobFailed,
					Status:  corev1.ConditionTrue,
					Reason:  "DeadlineExceeded",
					Message: "Job was active longer than specified deadline",
				},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot, sourcePod, job)

	// Pass 1: creates unpause recovery Job and keeps snapshot in Committing until recovery settles.
	result, err := r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	assert.Equal(t, unpauseRecoveryRequeueInterval, result.RequeueAfter)

	cleanupJob := &batchv1.Job{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "test-snapshot-unpause", Namespace: "default"}, cleanupJob))
	assert.Equal(t, "1", cleanupJob.Annotations[annotationUnpauseJobAttempt])
	require.Len(t, cleanupJob.Spec.Template.Spec.Containers, 1)
	cleanupContainer := cleanupJob.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"/usr/local/bin/image-committer"}, cleanupContainer.Command)
	assert.Equal(t, []string{"unpause", "source-pod", "default", "main", "sidecar"}, cleanupContainer.Args)
	assert.Contains(t, cleanupContainer.Env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "source-pod-uid"})
	assert.Empty(t, cleanupJob.Spec.Template.Spec.ServiceAccountName)
	assert.Equal(t, "node-a", cleanupJob.Spec.Template.Spec.NodeName)

	inProgress := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, inProgress))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, inProgress.Status.Phase,
		"snapshot must stay Committing until unpause recovery Job settles so BatchSandbox does not prematurely report Running on a frozen pod")

	// Pass 2: once unpause recovery Job succeeds, snapshot transitions to Failed.
	cleanupJob.Status.Succeeded = 1
	require.NoError(t, r.Status().Update(ctx, cleanupJob))

	result, err = r.handleCommitting(ctx, inProgress)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	failedSnap := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, failedSnap))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, failedSnap.Status.Phase)
	failedCond := findSnapshotCondition(failedSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failedCond)
	assert.Equal(t, "CommitJobFailed", failedCond.Reason)
	assert.Equal(t, "Job was active longer than specified deadline", failedCond.Message)
}

func newFailedCommitRecoveryFixture(snapshotName string) (*sandboxv1alpha1.SandboxSnapshot, *corev1.Pod, *batchv1.Job) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       snapshotName,
			Namespace:  "default",
			Generation: 1,
			Finalizers: []string{sandboxSnapshotFinalizer},
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName: "test-bs",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			ObservedGeneration: 1,
			Phase:              sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			Format:             sandboxv1alpha1.SandboxSnapshotFormatRootfsV1,
			SourcePodName:      "source-pod",
			SourceNodeName:     "node-a",
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry/test-main:tag"},
			},
		},
	}
	sourcePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "source-pod",
			Namespace: "default",
			UID:       types.UID("source-pod-uid-1"),
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-a",
			Containers: []corev1.Container{{Name: "main", Image: "python:3.11"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}
	commitJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotName + "-commit",
			Namespace: "default",
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: commitJobContainerName,
				Env:  []corev1.EnvVar{{Name: "SOURCE_POD_UID", Value: "source-pod-uid-1"}},
			}},
		}}},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{
				{
					Type:    batchv1.JobFailed,
					Status:  corev1.ConditionTrue,
					Reason:  "BackoffLimitExceeded",
					Message: "commit worker killed by OOM after freezing container",
				},
			},
		},
	}
	return snapshot, sourcePod, commitJob
}

func TestSandboxSnapshotUnpauseRecovery_TransientAPIErrorsRetryUntilConverged(t *testing.T) {
	ctx := context.Background()
	snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-transient")
	baseReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
	live := baseReconciler.Client.(client.WithWatch)

	var failPodGet bool
	var failUnpauseJobCreate bool
	var failStatusUpdate bool

	baseReconciler.Recorder = record.NewFakeRecorder(32)
	baseReconciler.Client = interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Pod); ok && failPodGet && key.Name == "source-pod" {
				return fmt.Errorf("injected apiserver timeout reading source pod")
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if job, ok := obj.(*batchv1.Job); ok && failUnpauseJobCreate && job.Name == "snap-transient-unpause" {
				return fmt.Errorf("injected webhook timeout creating unpause job")
			}
			return c.Create(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok && failStatusUpdate && subResourceName == "status" {
				return fmt.Errorf("injected conflict/timeout updating snapshot status")
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

	// Fault 1: transient Get(Pod) failure -> error returned, snapshot stays Committing, no unpause job yet.
	failPodGet = true
	_, err := baseReconciler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "injected apiserver timeout reading source pod")
	failPodGet = false

	current := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, live.Get(ctx, req.NamespacedName, current))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, current.Status.Phase)

	// Fault 2: transient Create(Job) failure -> error returned, snapshot stays Committing, attempt budget untouched.
	failUnpauseJobCreate = true
	_, err = baseReconciler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "injected webhook timeout creating unpause job")
	failUnpauseJobCreate = false

	require.NoError(t, live.Get(ctx, req.NamespacedName, current))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, current.Status.Phase)
	assert.Zero(t, parseUnpauseFailedAttempts(current), "transient API create error must not burn node recovery attempts")

	// Step 3: API healthy -> creates unpause job attempt 1 and waits in Committing.
	res, err := baseReconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

	unpauseJob := &batchv1.Job{}
	require.NoError(t, live.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-transient-unpause"}, unpauseJob))
	assert.Equal(t, "1", unpauseJob.Annotations[annotationUnpauseJobAttempt])

	// Step 4: while unpause job is still active, snapshot stays Committing.
	unpauseJob.Status.Active = 1
	require.NoError(t, live.Status().Update(ctx, unpauseJob))
	res, err = baseReconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

	// Step 5: unpause job succeeds, but status update transiently fails -> retried cleanly on next pass.
	unpauseJob.Status.Active = 0
	unpauseJob.Status.Succeeded = 1
	require.NoError(t, live.Status().Update(ctx, unpauseJob))

	failStatusUpdate = true
	_, err = baseReconciler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "injected conflict/timeout updating snapshot status")
	failStatusUpdate = false

	res, err = baseReconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, res)

	require.NoError(t, live.Get(ctx, req.NamespacedName, current))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, current.Status.Phase)
	failedCond := findSnapshotCondition(current.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failedCond)
	assert.Equal(t, "CommitJobFailed", failedCond.Reason)
	assert.Equal(t, "commit worker killed by OOM after freezing container", failedCond.Message)
}

func TestSandboxSnapshotUnpauseRecovery_BoundedJobRetriesAndExhaustion(t *testing.T) {
	t.Run("succeeds on third attempt after two failed unpause jobs", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-retry-ok")
		r := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		r.Recorder = record.NewFakeRecorder(32)
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		for attempt := 1; attempt <= 2; attempt++ {
			// Reconcile creates attempt N.
			res, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

			unpauseJob := &batchv1.Job{}
			require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-retry-ok-unpause"}, unpauseJob))
			assert.Equal(t, fmt.Sprintf("%d", attempt), unpauseJob.Annotations[annotationUnpauseJobAttempt])

			// Simulate node-level failure of attempt N.
			unpauseJob.Status.Conditions = []batchv1.JobCondition{{
				Type:    batchv1.JobFailed,
				Status:  corev1.ConditionTrue,
				Reason:  "BackoffLimitExceeded",
				Message: fmt.Sprintf("containerd socket busy on attempt %d", attempt),
			}}
			require.NoError(t, r.Status().Update(ctx, unpauseJob))

			// Reconcile records failure count and deletes failed Job to make room for retry.
			res, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, r.Get(ctx, req.NamespacedName, current))
			assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, current.Status.Phase)
			assert.Equal(t, attempt, parseUnpauseFailedAttempts(current))
		}

		// Reconcile creates attempt 3 (final bounded attempt).
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		unpauseJob := &batchv1.Job{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-retry-ok-unpause"}, unpauseJob))
		assert.Equal(t, "3", unpauseJob.Annotations[annotationUnpauseJobAttempt])

		// Attempt 3 succeeds!
		unpauseJob.Status.Succeeded = 1
		require.NoError(t, r.Status().Update(ctx, unpauseJob))

		res, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		failedCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
		require.NotNil(t, failedCond)
		assert.Equal(t, "CommitJobFailed", failedCond.Reason)
		assert.Equal(t, "commit worker killed by OOM after freezing container", failedCond.Message)
		assert.Nil(t, findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed),
			"SourceUnpauseFailed must not be set when unpause recovery eventually succeeds")
	})

	t.Run("exhausts maxUnpauseRecoveryAttempts cleanly without infinite loop or double counting", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-exhaust")
		baseReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		live := baseReconciler.Client.(client.WithWatch)
		recorder := record.NewFakeRecorder(32)
		baseReconciler.Recorder = recorder

		var failJobDeleteOnce bool
		var createCallsAfterTerminal int
		var reachedTerminal bool
		baseReconciler.Client = interceptor.NewClient(live, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if job, ok := obj.(*batchv1.Job); ok && failJobDeleteOnce && job.Name == "snap-exhaust-unpause" {
					failJobDeleteOnce = false
					return fmt.Errorf("injected transient delete failure")
				}
				return c.Delete(ctx, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if reachedTerminal {
					createCallsAfterTerminal++
				}
				return c.Create(ctx, obj, opts...)
			},
		})

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		for attempt := 1; attempt <= maxUnpauseRecoveryAttempts; attempt++ {
			res, err := baseReconciler.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

			unpauseJob := &batchv1.Job{}
			require.NoError(t, live.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-exhaust-unpause"}, unpauseJob))
			assert.Equal(t, fmt.Sprintf("%d", attempt), unpauseJob.Annotations[annotationUnpauseJobAttempt])

			unpauseJob.Status.Conditions = []batchv1.JobCondition{{
				Type:    batchv1.JobFailed,
				Status:  corev1.ConditionTrue,
				Reason:  "BackoffLimitExceeded",
				Message: fmt.Sprintf("node containerd unreachable (attempt %d)", attempt),
			}}
			require.NoError(t, live.Status().Update(ctx, unpauseJob))

			if attempt == 1 {
				// Inject transient Delete failure on attempt 1: retry must NOT double-increment failedAttempts!
				failJobDeleteOnce = true
				_, err = baseReconciler.Reconcile(ctx, req)
				require.ErrorContains(t, err, "injected transient delete failure")

				mid := &sandboxv1alpha1.SandboxSnapshot{}
				require.NoError(t, live.Get(ctx, req.NamespacedName, mid))
				assert.Equal(t, 1, parseUnpauseFailedAttempts(mid))
			}

			res, err = baseReconciler.Reconcile(ctx, req)
			require.NoError(t, err)
			if attempt < maxUnpauseRecoveryAttempts {
				assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)
			} else {
				assert.Equal(t, ctrl.Result{}, res, "exhausting max attempts must converge without further requeue")
			}
		}

		reachedTerminal = true
		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		assert.Equal(t, maxUnpauseRecoveryAttempts, parseUnpauseFailedAttempts(finalSnap))
		failedCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
		require.NotNil(t, failedCond)
		assert.Equal(t, "CommitJobFailed", failedCond.Reason)
		assert.Equal(t,
			"commit worker killed by OOM after freezing container; source unpause recovery failed after 3 attempts: node containerd unreachable (attempt 3)",
			failedCond.Message,
		)
		unpauseCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed)
		require.NotNil(t, unpauseCond)
		assert.Equal(t, sandboxv1alpha1.ConditionTrue, unpauseCond.Status)
		assert.Equal(t, "UnpauseRecoveryExhausted", unpauseCond.Reason)
		assert.Equal(t, "source unpause recovery failed after 3 attempts: node containerd unreachable (attempt 3)", unpauseCond.Message)

		// Final failed Job remains inspectable for operator debugging until TTL expiry.
		lastJob := &batchv1.Job{}
		require.NoError(t, live.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-exhaust-unpause"}, lastJob))
		assert.Equal(t, fmt.Sprintf("%d", maxUnpauseRecoveryAttempts), lastJob.Annotations[annotationUnpauseJobAttempt])

		// Subsequent reconciles on terminal Failed snapshot are strict no-ops (no tight loop).
		for i := 0; i < 3; i++ {
			res, err := baseReconciler.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, res)
		}
		assert.Zero(t, createCallsAfterTerminal)

		var sawExhaustedEvent bool
		for len(recorder.Events) > 0 {
			ev := <-recorder.Events
			if strings.Contains(ev, "UnpauseRecoveryExhausted") {
				sawExhaustedEvent = true
			}
		}
		assert.True(t, sawExhaustedEvent, "expected UnpauseRecoveryExhausted warning event")
	})
}

func TestSandboxSnapshotUnpauseRecovery_FailedJobDeleteFencedByUID(t *testing.T) {
	ctx := context.Background()
	snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-uid-fence")
	attempt1UID := types.UID("unpause-attempt-1-uid")
	attempt2UID := types.UID("unpause-attempt-2-uid")

	attempt1Job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "snap-uid-fence-unpause",
			Namespace: "default",
			UID:       attempt1UID,
			Annotations: map[string]string{
				annotationUnpauseJobAttempt: "1",
			},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{
				Type:    batchv1.JobFailed,
				Status:  corev1.ConditionTrue,
				Reason:  "BackoffLimitExceeded",
				Message: "containerd socket busy on attempt 1",
			}},
		},
	}

	baseReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob, attempt1Job)
	live := baseReconciler.Client.(client.WithWatch)

	var (
		replacedBeforeDelete bool
		capturedPrecondition *types.UID
		conflictReturned     bool
	)
	baseReconciler.Client = interceptor.NewClient(live, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			job, ok := obj.(*batchv1.Job)
			if !ok || job.Name != "snap-uid-fence-unpause" {
				return c.Delete(ctx, obj, opts...)
			}

			// Simulate an overlapping reconcile having already deleted failed Attempt 1
			// and created Attempt 2 with the same Job name and a new UID right before
			// our stale Delete reaches the API server.
			if !replacedBeforeDelete {
				replacedBeforeDelete = true
				if err := c.Delete(ctx, attempt1Job); err != nil {
					return err
				}
				attempt2Job := &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "snap-uid-fence-unpause",
						Namespace: "default",
						UID:       attempt2UID,
						Annotations: map[string]string{
							annotationUnpauseJobAttempt: "2",
						},
					},
				}
				if err := c.Create(ctx, attempt2Job); err != nil {
					return err
				}
			}

			delOpts := (&client.DeleteOptions{}).ApplyOptions(opts)
			if delOpts.Preconditions != nil && delOpts.Preconditions.UID != nil {
				uidCopy := *delOpts.Preconditions.UID
				capturedPrecondition = &uidCopy

				current := &batchv1.Job{}
				if err := c.Get(ctx, types.NamespacedName{Namespace: job.Namespace, Name: job.Name}, current); err != nil {
					return err
				}
				if current.UID != *delOpts.Preconditions.UID {
					conflictReturned = true
					return apierrors.NewConflict(
						batchv1.Resource("jobs"),
						job.Name,
						fmt.Errorf("Precondition failed: UID in precondition: %v, UID in object meta: %v", *delOpts.Preconditions.UID, current.UID),
					)
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}
	res, err := baseReconciler.Reconcile(ctx, req)
	require.NoError(t, err, "UID precondition Conflict must be treated as benign stale delete and requeue cleanly")
	assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

	require.NotNil(t, capturedPrecondition, "Delete of failed unpause Job must carry a UID precondition")
	assert.Equal(t, attempt1UID, *capturedPrecondition, "Delete precondition must fence on failed Attempt 1 UID")
	assert.True(t, conflictReturned, "API server UID mismatch should return 409 Conflict")

	survivingJob := &batchv1.Job{}
	require.NoError(t, live.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-uid-fence-unpause"}, survivingJob),
		"replacement Attempt 2 Job must NOT be deleted by stale reconcile")
	assert.Equal(t, attempt2UID, survivingJob.UID)
	assert.Equal(t, "2", survivingJob.Annotations[annotationUnpauseJobAttempt])
}

func TestSandboxSnapshotUnpauseRecovery_SourcePodDeletedTerminatingOrUIDReplaced(t *testing.T) {
	t.Run("source pod already deleted skips unpause job and settles Failed", func(t *testing.T) {
		ctx := context.Background()
		snapshot, _, commitJob := newFailedCommitRecoveryFixture("snap-pod-gone")
		r := newTestSnapshotReconciler(snapshot, commitJob)
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		unpauseJob := &batchv1.Job{}
		err = r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-pod-gone-unpause"}, unpauseJob)
		assert.Error(t, err, "must not create unpause job when source pod no longer exists")

		updated := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, updated))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	})

	t.Run("source pod terminating skips unpause job and settles Failed", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-pod-terminating")
		now := metav1.Now()
		sourcePod.DeletionTimestamp = &now
		sourcePod.Finalizers = []string{"test/hold-pod"}

		r := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		updated := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, updated))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	})

	t.Run("source pod replaced with different UID mid-recovery cleans up job without touching replacement pod", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-pod-uid-changed")
		r := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		// Pass 1: creates unpause job for original sourcePod (UID=source-pod-uid-1).
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		unpauseJob := &batchv1.Job{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-pod-uid-changed-unpause"}, unpauseJob))

		// Original source pod is deleted and recreated with the same name but a DIFFERENT UID!
		require.NoError(t, r.Delete(ctx, sourcePod))
		replacementPod := sourcePod.DeepCopy()
		replacementPod.ResourceVersion = ""
		replacementPod.UID = types.UID("replacement-pod-uid-2")
		require.NoError(t, r.Create(ctx, replacementPod))

		// Pass 2: detects UID mismatch, deletes stale unpause job, and transitions cleanly to Failed.
		res, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		err = r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-pod-uid-changed-unpause"}, &batchv1.Job{})
		assert.Error(t, err, "stale unpause job must be cleaned up when source pod is replaced")

		updated := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, updated))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	})
}

func TestSandboxSnapshotUnpauseRecovery_ControllerRestartAndCommitJobTTLExpiry(t *testing.T) {
	ctx := context.Background()
	snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-restart")
	initialReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
	sharedClient := initialReconciler.Client
	scheme := initialReconciler.Scheme

	newRestartedReconciler := func() *SandboxSnapshotReconciler {
		return &SandboxSnapshotReconciler{
			Client:           sharedClient,
			APIReader:        sharedClient,
			Scheme:           scheme,
			Recorder:         record.NewFakeRecorder(16),
			SnapshotRegistry: "registry.example/snapshots",
		}
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

	// Leader 1 creates attempt 1 unpause job, then crashes.
	res, err := newRestartedReconciler().Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

	// Attempt 1 fails on node while Leader 1 is down.
	attempt1Job := &batchv1.Job{}
	require.NoError(t, sharedClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-restart-unpause"}, attempt1Job))
	attempt1Job.Status.Conditions = []batchv1.JobCondition{{
		Type:    batchv1.JobFailed,
		Status:  corev1.ConditionTrue,
		Reason:  "BackoffLimitExceeded",
		Message: "transient runtime error",
	}}
	require.NoError(t, sharedClient.Status().Update(ctx, attempt1Job))

	// Leader 2 starts up, records failed-attempts=1, deletes attempt 1 job, then crashes!
	res, err = newRestartedReconciler().Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

	// Meanwhile, K8s TTL controller garbage-collects the failed commit Job (TTLSecondsAfterFinished expired)!
	require.NoError(t, sharedClient.Delete(ctx, commitJob))

	// Leader 3 starts up: commit Job is gone AND attempt 1 unpause Job is gone.
	// It must resume unpause recovery (attempt 2) from snapshot annotations instead of re-running handlePending!
	res, err = newRestartedReconciler().Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

	err = sharedClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-restart-commit"}, &batchv1.Job{})
	assert.Error(t, err, "must NOT re-create commit job when unpause recovery is already in progress")

	attempt2Job := &batchv1.Job{}
	require.NoError(t, sharedClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-restart-unpause"}, attempt2Job))
	assert.Equal(t, "2", attempt2Job.Annotations[annotationUnpauseJobAttempt])
	assert.Contains(t, attempt2Job.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "source-pod-uid-1"})

	// Attempt 2 succeeds under Leader 4 -> snapshot converges to Failed with preserved commit failure message!
	attempt2Job.Status.Succeeded = 1
	require.NoError(t, sharedClient.Status().Update(ctx, attempt2Job))

	res, err = newRestartedReconciler().Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, res)

	finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, sharedClient.Get(ctx, req.NamespacedName, finalSnap))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
	failedCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failedCond)
	assert.Equal(t, "CommitJobFailed", failedCond.Reason)
	assert.Equal(t, "commit worker killed by OOM after freezing container", failedCond.Message)
}

func TestSandboxSnapshotUnpauseRecovery_BothCommitAndAttemptOneJobsTTLDeletedDuringOutage(t *testing.T) {
	for _, attempt1SucceededBeforeTTL := range []bool{true, false} {
		name := "attempt1_failed_before_ttl"
		if attempt1SucceededBeforeTTL {
			name = "attempt1_succeeded_before_ttl"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-dual-ttl")
			sourcePod.Labels = map[string]string{labelBatchSandboxNameKey: "test-bs"}
			// Include a valid BatchSandbox and SnapshotRegistry so any accidental
			// fallthrough to handlePending would succeed in launching a second commit Job.
			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-bs",
					Namespace:  "default",
					Generation: 3,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "main", Image: "python:3.11"}},
						},
					},
				},
			}

			initial := newTestSnapshotReconciler(bs, snapshot, sourcePod, commitJob)
			sharedClient := initial.Client
			scheme := initial.Scheme

			newLeader := func() *SandboxSnapshotReconciler {
				return &SandboxSnapshotReconciler{
					Client:           sharedClient,
					APIReader:        sharedClient,
					Scheme:           scheme,
					Recorder:         record.NewFakeRecorder(16),
					SnapshotRegistry: "registry.example/snapshots",
				}
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

			// Step 1: Leader 1 observes commit JobFailed, persists durable recovery context
			// (failed-attempts="0", source UID, failure message) BEFORE creating attempt 1, and creates attempt 1.
			res, err := newLeader().Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

			persistedAfterCreate := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, sharedClient.Get(ctx, req.NamespacedName, persistedAfterCreate))
			assert.Equal(t, "0", persistedAfterCreate.Annotations[annotationUnpauseFailedAttempts],
				"recovery marker must be durably persisted on SandboxSnapshot before attempt 1 can expire via TTL")
			assert.Equal(t, "source-pod-uid-1", persistedAfterCreate.Annotations[annotationUnpauseSourcePodUID])
			assert.Equal(t, "commit worker killed by OOM after freezing container", persistedAfterCreate.Annotations[annotationUnpauseFailureMessage])

			attempt1Job := &batchv1.Job{}
			require.NoError(t, sharedClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-dual-ttl-unpause"}, attempt1Job))
			if attempt1SucceededBeforeTTL {
				attempt1Job.Status.Succeeded = 1
			} else {
				attempt1Job.Status.Conditions = []batchv1.JobCondition{{
					Type:    batchv1.JobFailed,
					Status:  corev1.ConditionTrue,
					Reason:  "BackoffLimitExceeded",
					Message: "node transient failure during outage",
				}}
			}
			require.NoError(t, sharedClient.Status().Update(ctx, attempt1Job))

			// Step 2: Controller is unavailable > 300s; K8s TTL controller deletes BOTH
			// the failed commit Job AND the finished attempt-1 unpause Job!
			require.NoError(t, sharedClient.Delete(ctx, commitJob))
			require.NoError(t, sharedClient.Delete(ctx, attempt1Job))

			// Step 3: Leader 2 restarts after > 300s. It MUST NOT fall through to handlePending
			// or create a second commit Job against the live source Pod!
			res, err = newLeader().Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

			err = sharedClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-dual-ttl-commit"}, &batchv1.Job{})
			assert.Error(t, err, "must NEVER re-create commit Job after commit Job and attempt-1 unpause Job were TTL-collected")

			recoveryJob := &batchv1.Job{}
			require.NoError(t, sharedClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-dual-ttl-unpause"}, recoveryJob))
			assert.Contains(t, recoveryJob.Spec.Template.Spec.Containers[0].Env,
				corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "source-pod-uid-1"})

			// Idempotent unpause succeeds and snapshot converges cleanly to Failed with original failure message.
			recoveryJob.Status.Succeeded = 1
			require.NoError(t, sharedClient.Status().Update(ctx, recoveryJob))

			res, err = newLeader().Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, res)

			finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, sharedClient.Get(ctx, req.NamespacedName, finalSnap))
			assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
			failedCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
			require.NotNil(t, failedCond)
			assert.Equal(t, "CommitJobFailed", failedCond.Reason)
			assert.Equal(t, "commit worker killed by OOM after freezing container", failedCond.Message)
		})
	}
}

func TestSandboxSnapshotUnpauseRecovery_QEMUContractBuildAndInvalidContract(t *testing.T) {
	t.Run("valid QEMU pod runs recover-qemu job and settles Failed", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-qemu-recover")
		snapshot.Status.Format = sandboxv1alpha1.SandboxSnapshotFormatQEMUV1
		sourcePod.Annotations = map[string]string{
			"sandbox.opensandbox.io/checkpoint-provider":  "qemu",
			"sandbox.opensandbox.io/qemu-container":       "main",
			"sandbox.opensandbox.io/qemu-qmp-socket":      "/run/qemu/qmp.sock",
			"sandbox.opensandbox.io/qemu-launch-manifest": "/run/qemu/launch.json",
		}

		r := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		unpauseJob := &batchv1.Job{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-qemu-recover-unpause"}, unpauseJob))
		assert.True(t, unpauseJob.Spec.Template.Spec.HostPID)
		container := unpauseJob.Spec.Template.Spec.Containers[0]
		assert.Equal(t, []string{"recover-qemu", "source-pod", "default", "main", "/run/qemu/qmp.sock", "main"}, container.Args)
		assert.Contains(t, container.Env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "source-pod-uid-1"})
		require.NotNil(t, container.SecurityContext)
		require.NotNil(t, container.SecurityContext.Capabilities)
		assert.Equal(t, []corev1.Capability{"SYS_PTRACE"}, container.SecurityContext.Capabilities.Add)

		unpauseJob.Status.Succeeded = 1
		require.NoError(t, r.Status().Update(ctx, unpauseJob))

		res, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		assert.Nil(t, findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed))
	})

	t.Run("corrupted QEMU pod annotation settles Failed without infinite retry", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-qemu-bad")
		snapshot.Status.Format = sandboxv1alpha1.SandboxSnapshotFormatQEMUV1
		sourcePod.Annotations = map[string]string{
			"sandbox.opensandbox.io/checkpoint-provider": "qemu",
			// Missing required qemu-container / qmp-socket annotations
		}

		r := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		failedCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
		require.NotNil(t, failedCond)
		assert.Equal(t, "CommitJobFailed", failedCond.Reason)
		assert.Contains(t, failedCond.Message, "commit worker killed by OOM after freezing container; source unpause recovery failed due to invalid recovery contract:")
		unpauseCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed)
		require.NotNil(t, unpauseCond)
		assert.Equal(t, sandboxv1alpha1.ConditionTrue, unpauseCond.Status)
		assert.Equal(t, "InvalidUnpauseContract", unpauseCond.Reason)
		assert.Contains(t, unpauseCond.Message, "invalid recovery contract")
	})
}

func TestSandboxSnapshotUnpauseRecovery_PersistentCreateRejectionBounded(t *testing.T) {
	t.Run("ResourceQuota Forbidden on every Create settles in 3 reconciles and stays terminal across 200 reconciles", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-quota-reject")
		baseReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		live := baseReconciler.Client.(client.WithWatch)
		recorder := record.NewFakeRecorder(256)
		baseReconciler.Recorder = recorder

		var createAttempts int
		baseReconciler.Client = interceptor.NewClient(live, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if job, ok := obj.(*batchv1.Job); ok && job.Name == "snap-quota-reject-unpause" {
					createAttempts++
					return apierrors.NewForbidden(
						batchv1.Resource("jobs"),
						job.Name,
						fmt.Errorf("exceeded quota: must specify limits.cpu,limits.memory"),
					)
				}
				return c.Create(ctx, obj, opts...)
			},
		})

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		terminalAtReconcile := -1
		for i := 1; i <= 200; i++ {
			res, err := baseReconciler.Reconcile(ctx, req)
			if i < maxUnpauseCreateFailures {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, ctrl.Result{}, res)
			}
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, live.Get(ctx, req.NamespacedName, current))
			if terminalAtReconcile == -1 && current.Status.Phase == sandboxv1alpha1.SandboxSnapshotPhaseFailed {
				terminalAtReconcile = i
			}
		}

		assert.Equal(t, maxUnpauseCreateFailures, terminalAtReconcile,
			"persistent Create rejection must settle as Failed once maxUnpauseCreateFailures is reached")
		assert.Equal(t, maxUnpauseCreateFailures, createAttempts,
			"must stop retrying Create once recovery settles as Failed")

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)

		failedCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
		require.NotNil(t, failedCond)
		assert.Equal(t, "CommitJobFailed", failedCond.Reason)
		assert.Contains(t, failedCond.Message, "commit worker killed by OOM after freezing container; source unpause recovery failed after 3 job creation attempts:")
		assert.Contains(t, failedCond.Message, "exceeded quota")

		unpauseCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed)
		require.NotNil(t, unpauseCond)
		assert.Equal(t, sandboxv1alpha1.ConditionTrue, unpauseCond.Status)
		assert.Equal(t, "UnpauseRecoveryExhausted", unpauseCond.Reason)
		assert.Contains(t, unpauseCond.Message, "source unpause recovery failed after 3 job creation attempts:")
		assert.Contains(t, unpauseCond.Message, "exceeded quota")

		var createFailEvents, exhaustedEvents int
		for len(recorder.Events) > 0 {
			ev := <-recorder.Events
			if strings.Contains(ev, "FailedCreateUnpauseJob") {
				createFailEvents++
			}
			if strings.Contains(ev, "UnpauseRecoveryExhausted") {
				exhaustedEvents++
			}
		}
		assert.Equal(t, maxUnpauseCreateFailures, createFailEvents)
		assert.Equal(t, 1, exhaustedEvents)
	})

	t.Run("generic persistent Create failure with transient status update error settles without extra Create or duplicate suffix", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-create-status-retry")
		baseReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		live := baseReconciler.Client.(client.WithWatch)

		var createAttempts int
		failStatusOnce := true
		baseReconciler.Client = interceptor.NewClient(live, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if job, ok := obj.(*batchv1.Job); ok && job.Name == "snap-create-status-retry-unpause" {
					createAttempts++
					return fmt.Errorf("admission webhook connection refused")
				}
				return c.Create(ctx, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if _, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok && subResourceName == "status" && failStatusOnce {
					failStatusOnce = false
					return fmt.Errorf("injected transient status update failure")
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		})

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		for i := 1; i < maxUnpauseCreateFailures; i++ {
			_, err := baseReconciler.Reconcile(ctx, req)
			require.ErrorContains(t, err, "admission webhook connection refused")
		}
		_, err := baseReconciler.Reconcile(ctx, req)
		require.ErrorContains(t, err, "injected transient status update failure")
		assert.Equal(t, maxUnpauseCreateFailures, createAttempts)

		res, err := baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)
		assert.Equal(t, maxUnpauseCreateFailures, createAttempts)

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		failedCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
		require.NotNil(t, failedCond)
		assert.Equal(t,
			"commit worker killed by OOM after freezing container; source unpause recovery failed after 3 job creation attempts: admission webhook connection refused",
			failedCond.Message,
		)
	})

	t.Run("transient Create failures reset once job is created and preserve full node attempt budget", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-create-reset")
		baseReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		live := baseReconciler.Client.(client.WithWatch)

		var remainingTransientCreateFailures int
		baseReconciler.Client = interceptor.NewClient(live, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if job, ok := obj.(*batchv1.Job); ok && job.Name == "snap-create-reset-unpause" && remainingTransientCreateFailures > 0 {
					remainingTransientCreateFailures--
					return fmt.Errorf("transient apiserver hiccup")
				}
				return c.Create(ctx, obj, opts...)
			},
		})

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		remainingTransientCreateFailures = 2
		_, err := baseReconciler.Reconcile(ctx, req)
		require.Error(t, err)
		_, err = baseReconciler.Reconcile(ctx, req)
		require.Error(t, err)

		res, err := baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		afterCreate := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, afterCreate))
		assert.Zero(t, parseUnpauseCreateFailures(afterCreate), "create failure counter must clear after job creation succeeds")

		attempt1Job := &batchv1.Job{}
		require.NoError(t, live.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-create-reset-unpause"}, attempt1Job))
		attempt1Job.Status.Conditions = []batchv1.JobCondition{{
			Type:    batchv1.JobFailed,
			Status:  corev1.ConditionTrue,
			Reason:  "BackoffLimitExceeded",
			Message: "attempt 1 runtime error",
		}}
		require.NoError(t, live.Status().Update(ctx, attempt1Job))

		res, err = baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		remainingTransientCreateFailures = 2
		_, err = baseReconciler.Reconcile(ctx, req)
		require.Error(t, err)
		_, err = baseReconciler.Reconcile(ctx, req)
		require.Error(t, err)

		res, err = baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		attempt2Job := &batchv1.Job{}
		require.NoError(t, live.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-create-reset-unpause"}, attempt2Job))
		assert.Equal(t, "2", attempt2Job.Annotations[annotationUnpauseJobAttempt])
		attempt2Job.Status.Succeeded = 1
		require.NoError(t, live.Status().Update(ctx, attempt2Job))

		res, err = baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		assert.Nil(t, findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed))
	})

	t.Run("ambiguous third Create that persisted job before transport timeout does not abandon live job", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-ambiguous-create")
		baseReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		live := baseReconciler.Client.(client.WithWatch)

		var createCalls int
		baseReconciler.Client = interceptor.NewClient(live, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				job, ok := obj.(*batchv1.Job)
				if !ok || job.Name != "snap-ambiguous-create-unpause" {
					return c.Create(ctx, obj, opts...)
				}
				createCalls++
				if createCalls < maxUnpauseCreateFailures {
					return fmt.Errorf("webhook timeout before persistence")
				}
				// Third Create succeeds on API server (visible via APIReader), then client connection drops!
				if err := c.Create(ctx, obj, opts...); err != nil {
					return err
				}
				return fmt.Errorf("transport EOF after server persisted job")
			},
		})

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		// First two Creates genuinely fail before persistence.
		for i := 1; i < maxUnpauseCreateFailures; i++ {
			_, err := baseReconciler.Reconcile(ctx, req)
			require.Error(t, err)
		}

		// Third Create persists the Job then returns transport EOF: APIReader detects the live Job,
		// keeps snapshot in Committing, and clears createFailures instead of falsely declaring exhaustion!
		res, err := baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		midSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, midSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, midSnap.Status.Phase)
		assert.Zero(t, parseUnpauseCreateFailures(midSnap))

		persistedJob := &batchv1.Job{}
		require.NoError(t, live.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-ambiguous-create-unpause"}, persistedJob))
		persistedJob.Status.Succeeded = 1
		require.NoError(t, live.Status().Update(ctx, persistedJob))

		res, err = baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		assert.Nil(t, findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed))
	})
}

func TestSandboxSnapshotUnpauseRecovery_WallClockDeadlineBoundsRecovery(t *testing.T) {
	t.Run("stuck Pending unpause job past recovery deadline is deleted and settles with SourceUnpauseFailed", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-deadline-pending")
		r := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		currentTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		r.nowFunc = func() time.Time { return currentTime }

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		currentTime = currentTime.Add(4*time.Minute + 59*time.Second)
		res, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		currentTime = currentTime.Add(time.Second)
		res, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		err = r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-deadline-pending-unpause"}, &batchv1.Job{})
		assert.True(t, apierrors.IsNotFound(err), "stuck non-terminal unpause job must be deleted once recovery deadline expires")

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		failedCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
		require.NotNil(t, failedCond)
		assert.Equal(t, "CommitJobFailed", failedCond.Reason)
		assert.Contains(t, failedCond.Message, "source unpause recovery timed out after 5m0s")
		unpauseCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed)
		require.NotNil(t, unpauseCond)
		assert.Equal(t, "UnpauseRecoveryExhausted", unpauseCond.Reason)
		assert.Contains(t, unpauseCond.Message, "source unpause recovery timed out after 5m0s")
	})

	t.Run("persistent source pod read errors settle once wall-clock deadline passes", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-deadline-pod-err")
		baseReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		live := baseReconciler.Client.(client.WithWatch)
		currentTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		baseReconciler.nowFunc = func() time.Time { return currentTime }

		baseReconciler.Client = interceptor.NewClient(live, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Pod); ok && key.Name == "source-pod" {
					return fmt.Errorf("apiserver pod watch cache degraded")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		_, err := baseReconciler.Reconcile(ctx, req)
		require.ErrorContains(t, err, "apiserver pod watch cache degraded")

		currentTime = currentTime.Add(5 * time.Minute)
		res, err := baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		unpauseCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed)
		require.NotNil(t, unpauseCond)
		assert.Equal(t, "UnpauseRecoveryExhausted", unpauseCond.Reason)
		assert.Contains(t, unpauseCond.Message, "apiserver pod watch cache degraded")
	})

	t.Run("succeeded unpause job observed after deadline settles cleanly without SourceUnpauseFailed", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-deadline-succeeded")
		r := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		currentTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		r.nowFunc = func() time.Time { return currentTime }

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		unpauseJob := &batchv1.Job{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-deadline-succeeded-unpause"}, unpauseJob))
		unpauseJob.Status.Succeeded = 1
		require.NoError(t, r.Status().Update(ctx, unpauseJob))

		currentTime = currentTime.Add(6 * time.Minute)
		res, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, r.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		assert.Nil(t, findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed))
		failedCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
		require.NotNil(t, failedCond)
		assert.Equal(t, "commit worker killed by OOM after freezing container", failedCond.Message)
	})

	t.Run("timeout cleanup retries transient Delete error and cleans up active job on pod read failure", func(t *testing.T) {
		ctx := context.Background()
		snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("snap-deadline-cleanup")
		baseReconciler := newTestSnapshotReconciler(snapshot, sourcePod, commitJob)
		live := baseReconciler.Client.(client.WithWatch)
		currentTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		baseReconciler.nowFunc = func() time.Time { return currentTime }

		var failPodGet bool
		var failJobDeleteOnce bool
		baseReconciler.Client = interceptor.NewClient(live, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Pod); ok && failPodGet && key.Name == "source-pod" {
					return fmt.Errorf("transient pod read timeout")
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if job, ok := obj.(*batchv1.Job); ok && failJobDeleteOnce && job.Name == "snap-deadline-cleanup-unpause" {
					failJobDeleteOnce = false
					return fmt.Errorf("transient job delete error")
				}
				return c.Delete(ctx, obj, opts...)
			},
		})

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}

		// T0: creates active unpause job.
		res, err := baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, unpauseRecoveryRequeueInterval, res.RequeueAfter)

		// T0 + 5m: pod read fails AND first Delete of active unpause job fails -> stays Committing to retry Delete!
		currentTime = currentTime.Add(5 * time.Minute)
		failPodGet = true
		failJobDeleteOnce = true
		_, err = baseReconciler.Reconcile(ctx, req)
		require.ErrorContains(t, err, "transient job delete error")

		midSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, midSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, midSnap.Status.Phase)

		// Retry succeeds in deleting active unpause job (despite pod read still failing) and settles Failed!
		res, err = baseReconciler.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, res)

		err = live.Get(ctx, types.NamespacedName{Namespace: "default", Name: "snap-deadline-cleanup-unpause"}, &batchv1.Job{})
		assert.True(t, apierrors.IsNotFound(err), "active unpause job must be cleaned up before settling on timeout")

		finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
		require.NoError(t, live.Get(ctx, req.NamespacedName, finalSnap))
		assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, finalSnap.Status.Phase)
		unpauseCond := findSnapshotCondition(finalSnap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionSourceUnpauseFailed)
		require.NotNil(t, unpauseCond)
		assert.Equal(t, "UnpauseRecoveryExhausted", unpauseCond.Reason)
	})
}

func TestSandboxSnapshotUnpauseRecovery_ForwardsExhaustedOutcomeToBatchSandboxPauseFailed(t *testing.T) {
	ctx := context.Background()
	replicas := int32(1)
	pause := true
	bsUID := types.UID("test-bs-uid")
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-bs",
			Namespace:  "default",
			UID:        bsUID,
			Generation: 2,
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: &replicas,
			Pause:    &pause,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "python:3.11"}},
				},
			},
		},
		Status: sandboxv1alpha1.BatchSandboxStatus{
			PauseObservedGeneration: 2,
			Phase:                   sandboxv1alpha1.BatchSandboxPhasePausing,
		},
	}
	snapshot, sourcePod, commitJob := newFailedCommitRecoveryFixture("test-bs-pause")
	sourcePod.Name = "test-bs-0"
	sourcePod.Labels = map[string]string{labelBatchSandboxNameKey: "test-bs"}
	sourcePod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "sandbox.opensandbox.io/v1alpha1",
		Kind:       "BatchSandbox",
		Name:       bs.Name,
		UID:        bsUID,
		Controller: ptrToBool(true),
	}}
	snapshot.Status.SourcePodName = sourcePod.Name

	scheme := k8sruntime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(batchv1.AddToScheme(scheme))
	utilruntime.Must(sandboxv1alpha1.AddToScheme(scheme))

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&corev1.Pod{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithStatusSubresource(&sandboxv1alpha1.BatchSandbox{}, &sandboxv1alpha1.SandboxSnapshot{}).
		WithObjects(bs, snapshot, sourcePod, commitJob).
		Build()

	bsReconciler := &BatchSandboxReconciler{
		Client:              fakeClient,
		APIReader:           fakeClient,
		Scheme:              scheme,
		Recorder:            record.NewFakeRecorder(32),
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}
	snapReconciler := &SandboxSnapshotReconciler{
		Client:    fakeClient,
		APIReader: fakeClient,
		Scheme:    scheme,
		Recorder:  record.NewFakeRecorder(32),
	}

	snapReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: snapshot.Name}}
	for attempt := 1; attempt <= maxUnpauseRecoveryAttempts; attempt++ {
		_, err := snapReconciler.Reconcile(ctx, snapReq)
		require.NoError(t, err)

		unpauseJob := &batchv1.Job{}
		require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "test-bs-pause-unpause"}, unpauseJob))
		unpauseJob.Status.Conditions = []batchv1.JobCondition{{
			Type:    batchv1.JobFailed,
			Status:  corev1.ConditionTrue,
			Reason:  "BackoffLimitExceeded",
			Message: "containerd unpause rpc failed",
		}}
		require.NoError(t, fakeClient.Status().Update(ctx, unpauseJob))

		_, err = snapReconciler.Reconcile(ctx, snapReq)
		require.NoError(t, err)
	}

	result, err := bsReconciler.syncPauseOrClear(ctx, bs)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	updatedBS := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: bs.Name}, updatedBS))
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, updatedBS.Status.Phase)

	var pauseFailedCond *sandboxv1alpha1.BatchSandboxCondition
	for i := range updatedBS.Status.Conditions {
		if updatedBS.Status.Conditions[i].Type == sandboxv1alpha1.BatchSandboxConditionPauseFailed {
			pauseFailedCond = &updatedBS.Status.Conditions[i]
			break
		}
	}
	require.NotNil(t, pauseFailedCond, "BatchSandbox must surface PauseFailed=True")
	assert.Equal(t, sandboxv1alpha1.ConditionTrue, pauseFailedCond.Status)
	assert.Equal(t, "SnapshotFailed", pauseFailedCond.Reason)
	assert.Equal(t,
		"commit worker killed by OOM after freezing container; source unpause recovery failed after 3 attempts: containerd unpause rpc failed",
		pauseFailedCond.Message,
	)
}

func TestSandboxSnapshotHandlePending_MissingRegistrySetsFailedCondition(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhasePending,
		},
	}

	r := newTestSnapshotReconciler(snapshot)

	result, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)

	foundFailed := false
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.SandboxSnapshotConditionFailed {
			foundFailed = true
			assert.Equal(t, sandboxv1alpha1.ConditionTrue, cond.Status)
			assert.Equal(t, "RegistryNotConfigured", cond.Reason)
			assert.Contains(t, cond.Message, "snapshot-registry")
		}
	}
	assert.True(t, foundFailed, "Failed condition should be set when registry config is missing")
}

func TestSandboxSnapshotHandlePending_UsesSourcePodContainersWhenTemplateMissing(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-bs",
			Namespace:  "default",
			Generation: 2,
			UID:        types.UID("test-bs-uid"),
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef: "test-pool",
		},
	}
	setSandboxAllocation(bs, sandboxAllocation{Pods: []string{"pool-pod"}})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod",
			Namespace: "default",
			UID:       types.UID("pool-pod-uid"),
		},
		Spec: corev1.PodSpec{
			NodeName: "node-a",
			Containers: []corev1.Container{
				{Name: "sandbox-container", Image: "pool-image:latest"},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "sandbox.opensandbox.io/v1alpha1",
					Kind:               "BatchSandbox",
					Name:               "test-bs",
					UID:                types.UID("test-bs-uid"),
					Controller:         ptrToBool(true),
					BlockOwnerDeletion: ptrToBool(true),
				},
			},
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName: "test-bs",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhasePending,
		},
	}

	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.default.svc.cluster.local:5000"

	result, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, time.Second, result.RequeueAfter)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
	assert.Equal(t, "pool-pod", updated.Status.SourcePodName)
	assert.Equal(t, "node-a", updated.Status.SourceNodeName)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "sandbox-container", updated.Status.Containers[0].ContainerName)
	assert.Equal(t, "registry.default.svc.cluster.local:5000/test-bs-sandbox-container:snap-gen2", updated.Status.Containers[0].ImageURI)

	job := &batchv1.Job{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot-commit", Namespace: "default"}, job))
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	assert.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "pool-pod-uid"})
}

func TestSandboxSnapshotHandlePending_PublicSnapshotUsesSnapshotIDTag(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-bs",
			Namespace:  "default",
			Generation: 7,
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "sandbox", Image: "python:3.11"},
					},
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-bs-0",
			Namespace: "default",
			Labels: map[string]string{
				labelBatchSandboxNameKey: "test-bs",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-a",
			Containers: []corev1.Container{
				{Name: "sandbox", Image: "python:3.11"},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "osb-snap-11111111222243338444555555555555",
			Namespace: "default",
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName: "test-bs",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhasePending,
		},
	}

	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.default.svc.cluster.local:5000"

	result, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, time.Second, result.RequeueAfter)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name, Namespace: "default"}, updated))
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(
		t,
		"registry.default.svc.cluster.local:5000/test-bs-sandbox:snap-11111111222243338444555555555555",
		updated.Status.Containers[0].ImageURI,
	)
}

func TestBuildCommitJob_SetsBoundedBackoffLimit(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			SourcePodName:  "test-pod",
			SourceNodeName: "node-1",
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{
					ContainerName: "main",
					ImageURI:      "registry.example.com/test:tag",
				},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot)
	r.SnapshotPushSecret = "registry-snapshot-push-secret"

	job, err := r.buildCommitJob(snapshot, "", "")
	require.NoError(t, err)
	require.NotNil(t, job.Spec.BackoffLimit)
	assert.Equal(t, DefaultCommitJobBackoffLimit, *job.Spec.BackoffLimit)
	assert.Equal(t, fmt.Sprintf("%s-commit", snapshot.Name), job.Name)
}

func TestBuildCommitJob_ExecutesImageCommitterDirectlyWithIsolatedArgs(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			SourcePodName:  "pod-with-shell-chars-$(touch /tmp/nope)",
			SourceNodeName: "node-1",
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{
					ContainerName: "main;echo nope",
					ImageURI:      "registry.example.com/test:tag",
				},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot)
	r.SnapshotRegistryInsecure = true
	r.ImageCommitterPodTemplate = &corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      map[string]string{"identity.example/use": "true"},
			Annotations: map[string]string{"example.com/template": "enabled"},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: "snapshot-committer",
			NodeName:           "must-be-overridden",
			RestartPolicy:      corev1.RestartPolicyAlways,
			SecurityContext:    &corev1.PodSecurityContext{RunAsNonRoot: ptrToBool(true)},
			Tolerations:        []corev1.Toleration{{Key: "snapshot", Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{
				{
					Name:    commitJobContainerName,
					Image:   "must-be-overridden",
					Command: []string{"must-be-overridden"},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
					},
					Env: []corev1.EnvVar{
						{Name: "CUSTOM_ENV", Value: "custom"},
						{Name: "SOURCE_POD_UID", Value: "must-be-overridden"},
					},
				},
				{Name: "audit-sidecar", Image: "example.com/audit:latest"},
			},
		},
	}

	job, err := r.buildCommitJob(snapshot, "source-pod-uid", "")
	require.NoError(t, err)
	require.Len(t, job.Spec.Template.Spec.Containers, 2)

	container := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"/usr/local/bin/image-committer"}, container.Command)
	assert.Equal(t, []string{
		"pod-with-shell-chars-$(touch /tmp/nope)",
		"default",
		"main;echo nope:registry.example.com/test:tag",
	}, container.Args)
	assert.Contains(t, container.Env, corev1.EnvVar{Name: "CONTAINERD_SOCKET", Value: ContainerdSocketPath})
	assert.Contains(t, container.Env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "source-pod-uid"})
	assert.Contains(t, container.Env, corev1.EnvVar{Name: "SNAPSHOT_REGISTRY_INSECURE", Value: "true"})
	assert.Equal(t, "snapshot-committer", job.Spec.Template.Spec.ServiceAccountName)
	assert.Equal(t, "node-1", job.Spec.Template.Spec.NodeName)
	assert.Equal(t, corev1.RestartPolicyNever, job.Spec.Template.Spec.RestartPolicy)
	assert.Equal(t, map[string]string{"identity.example/use": "true"}, job.Spec.Template.Labels)
	assert.Equal(t, map[string]string{"example.com/template": "enabled"}, job.Spec.Template.Annotations)
	assert.Contains(t, container.Env, corev1.EnvVar{Name: "CUSTOM_ENV", Value: "custom"})
	assert.Equal(t, resource.MustParse("250m"), container.Resources.Requests[corev1.ResourceCPU])
	assert.Equal(t, r.imageCommitterImage(), container.Image)
	assert.Equal(t, []string{"/usr/local/bin/image-committer"}, container.Command)
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "containerd-fifo", MountPath: containerdFIFODir})
	assert.Contains(t, job.Spec.Template.Spec.Tolerations, corev1.Toleration{Key: "snapshot", Operator: corev1.TolerationOpExists})
	assert.Equal(t, "audit-sidecar", job.Spec.Template.Spec.Containers[1].Name)

	var fifoVolume *corev1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == "containerd-fifo" {
			fifoVolume = &job.Spec.Template.Spec.Volumes[i]
			break
		}
	}
	require.NotNil(t, fifoVolume)
	require.NotNil(t, fifoVolume.HostPath)
	assert.Equal(t, containerdFIFODir, fifoVolume.HostPath.Path)
	require.NotNil(t, fifoVolume.HostPath.Type)
	assert.Equal(t, corev1.HostPathDirectoryOrCreate, *fifoVolume.HostPath.Type)

	require.NotNil(t, job.Spec.Template.Spec.SecurityContext)
	require.NotNil(t, job.Spec.Template.Spec.SecurityContext.RunAsNonRoot)
	assert.True(t, *job.Spec.Template.Spec.SecurityContext.RunAsNonRoot)
	require.NotNil(t, container.SecurityContext)
	require.NotNil(t, container.SecurityContext.RunAsUser)
	assert.Zero(t, *container.SecurityContext.RunAsUser)
	require.NotNil(t, container.SecurityContext.RunAsNonRoot)
	assert.False(t, *container.SecurityContext.RunAsNonRoot)
	require.NotNil(t, container.SecurityContext.AllowPrivilegeEscalation)
	assert.False(t, *container.SecurityContext.AllowPrivilegeEscalation)
	require.NotNil(t, container.SecurityContext.Capabilities)
	assert.Equal(t, []corev1.Capability{"ALL"}, container.SecurityContext.Capabilities.Drop)
	assert.Empty(t, container.SecurityContext.Capabilities.Add)
}

func TestBuildCommitJob_QEMUUsesStructuredRequestAndWorkVolume(t *testing.T) {
	snapshotObject := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "test-snapshot", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "test-sandbox"},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Format:         sandboxv1alpha1.SandboxSnapshotFormatQEMUV1,
			SourcePodName:  "test-pod",
			SourceNodeName: "node-1",
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry.example/snapshots/test-main:snap-123"},
			},
		},
	}
	r := newTestSnapshotReconciler(snapshotObject)
	r.SnapshotRegistry = "registry.example/snapshots"
	contract := snapshotcontract.WorkloadContract{
		Provider: snapshotcontract.ProviderQEMU,
		QEMU: &snapshotcontract.QEMUContract{
			ContainerName:      "main",
			QMPSocketPath:      "/run/qemu/qmp.sock",
			LaunchManifestPath: "/run/qemu/launch.json",
			RequiredNodeClass:  "shenlong-v1",
			VolumeMountPaths:   []string{"/dev/kvm", "/immutable-base"},
		},
	}

	job, err := r.buildCommitJob(snapshotObject, "source-pod-uid", "registry.example/snapshots/test-sandbox-vmstate:snap-123", contract)
	require.NoError(t, err)
	assert.True(t, job.Spec.Template.Spec.HostPID)
	container := job.Spec.Template.Spec.Containers[0]
	require.NotNil(t, container.SecurityContext)
	require.NotNil(t, container.SecurityContext.Capabilities)
	assert.Equal(t, []corev1.Capability{"SYS_PTRACE"}, container.SecurityContext.Capabilities.Add)
	require.Equal(t, []string{"snapshot", "--request-base64"}, container.Args[:2])
	requestData, err := base64.StdEncoding.DecodeString(container.Args[2])
	require.NoError(t, err)
	var request snapshotcontract.Request
	require.NoError(t, json.Unmarshal(requestData, &request))
	assert.Equal(t, snapshotcontract.ProviderQEMU, request.Provider)
	assert.Equal(t, "source-pod-uid", request.PodUID)
	assert.Equal(t, "registry.example/snapshots/test-sandbox-vmstate:snap-123", request.VMStateImageURI)
	assert.False(t, request.LeaveSourceFrozen)
	require.NotNil(t, request.QEMU)
	assert.Equal(t, "/run/qemu/qmp.sock", request.QEMU.QMPSocketPath)
	assert.Equal(t, "shenlong-v1", request.QEMU.RequiredNodeClass)
	assert.Equal(t, []string{"/dev/kvm", "/immutable-base"}, request.QEMU.VolumeMountPaths)
	containerdRuntimeDir := filepath.Dir(ContainerdSocketPath)
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "containerd-sock", MountPath: containerdRuntimeDir})
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "vmstate-work", MountPath: "/workspace/checkpoint"})
	require.NotNil(t, job.Spec.Template.Spec.Volumes[0].HostPath)
	assert.Equal(t, containerdRuntimeDir, job.Spec.Template.Spec.Volumes[0].HostPath.Path)
	require.NotNil(t, container.Resources.Limits.StorageEphemeral())
}

func TestBuildCommitJob_InternalQEMUSnapshotLeavesSourceFrozen(t *testing.T) {
	controller := true
	snapshotObject := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "BatchSandbox",
				Controller: &controller,
			}},
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "test-sandbox"},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Format:         sandboxv1alpha1.SandboxSnapshotFormatQEMUV1,
			SourcePodName:  "test-pod",
			SourceNodeName: "node-1",
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry.example/snapshots/test-main:snap-123"},
			},
		},
	}
	r := newTestSnapshotReconciler(snapshotObject)
	r.SnapshotRegistry = "registry.example/snapshots"
	contract := snapshotcontract.WorkloadContract{
		Provider: snapshotcontract.ProviderQEMU,
		QEMU: &snapshotcontract.QEMUContract{
			ContainerName:      "main",
			QMPSocketPath:      "/run/qemu/qmp.sock",
			LaunchManifestPath: "/run/qemu/launch.json",
		},
	}

	job, err := r.buildCommitJob(snapshotObject, "source-pod-uid", "registry.example/snapshots/test-sandbox-vmstate:snap-123", contract)
	require.NoError(t, err)
	requestData, err := base64.StdEncoding.DecodeString(job.Spec.Template.Spec.Containers[0].Args[2])
	require.NoError(t, err)
	var request snapshotcontract.Request
	require.NoError(t, json.Unmarshal(requestData, &request))
	assert.True(t, request.LeaveSourceFrozen)
}
