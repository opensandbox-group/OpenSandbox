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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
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

	r := newTestSnapshotReconciler(snapshot, job)

	result, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	cleanupJob := &batchv1.Job{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot-unpause", Namespace: "default"}, cleanupJob))
	require.Len(t, cleanupJob.Spec.Template.Spec.Containers, 1)
	cleanupContainer := cleanupJob.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"/usr/local/bin/image-committer"}, cleanupContainer.Command)
	assert.Equal(t, []string{"unpause", "source-pod", "default", "main", "sidecar"}, cleanupContainer.Args)
	assert.Contains(t, cleanupContainer.Env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "source-pod-uid"})
	assert.Empty(t, cleanupJob.Spec.Template.Spec.ServiceAccountName)
	assert.Equal(t, "node-a", cleanupJob.Spec.Template.Spec.NodeName)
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

func TestSandboxSnapshotHandlePending_ExcludesConfiguredSidecarContainers(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "vault-bs",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "sandbox", Image: "registry.internal/agent:v1"},
						{Name: "egress", Image: "registry.internal/egress@sha256:" + fmt.Sprintf("%064d", 1)},
					},
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vault-bs-0",
			Namespace: "default",
			UID:       types.UID("vault-pod-uid"),
			Labels: map[string]string{
				labelBatchSandboxNameKey: "vault-bs",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-a",
			Containers: []corev1.Container{
				{Name: "sandbox", Image: "registry.internal/agent:v1"},
				{Name: "egress", Image: "registry.internal/egress@sha256:" + fmt.Sprintf("%064d", 1)},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "osb-snap-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Namespace: "default",
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName: "vault-bs",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhasePending,
		},
	}

	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = []string{"egress"}

	result, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Equal(t, time.Second, result.RequeueAfter)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name, Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "sandbox", updated.Status.Containers[0].ContainerName)
	assert.Equal(t, "registry.internal/snapshots/vault-bs-sandbox:snap-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", updated.Status.Containers[0].ImageURI)

	job := &batchv1.Job{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name + "-commit", Namespace: "default"}, job))
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, []string{
		"vault-bs-0",
		"default",
		"sandbox:registry.internal/snapshots/vault-bs-sandbox:snap-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, job.Spec.Template.Spec.Containers[0].Args)

	unpauseJob, err := r.buildUnpauseJob(updated)
	require.NoError(t, err)
	assert.Equal(t, []string{"unpause", "vault-bs-0", "default", "sandbox"}, unpauseJob.Spec.Template.Spec.Containers[0].Args)

	// Completing the commit job with only the non-excluded container digest marks the snapshot Succeed.
	commitDigest := "sha256:" + fmt.Sprintf("%064d", 9)
	job.Status.Succeeded = 1
	require.NoError(t, r.Status().Update(context.Background(), job))
	commitPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.Name + "-pod",
			Namespace: "default",
			Labels:    map[string]string{"job-name": job.Name},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: commitJobContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 0,
						Message:  fmt.Sprintf(`{"containers":[{"name":"sandbox","digest":%q}]}`, commitDigest),
					},
				},
			}},
		},
	}
	require.NoError(t, r.Create(context.Background(), commitPod))

	commitResult, err := r.handleCommitting(context.Background(), updated)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, commitResult)

	finalSnap := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name, Namespace: "default"}, finalSnap))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, finalSnap.Status.Phase)
	require.Len(t, finalSnap.Status.Containers, 1)
	assert.Equal(t, commitDigest, finalSnap.Status.Containers[0].ImageDigest)
}

func TestSandboxSnapshotHandlePending_ExcludesSidecarForPooledSandbox(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pooled-vault-bs",
			Namespace: "default",
			Annotations: map[string]string{
				annoAllocStatusKey: `{"pods":["pool-pod-0"]}`,
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			PoolRef: "pool-a",
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-pod-0",
			Namespace: "default",
			UID:       types.UID("pool-pod-uid"),
		},
		Spec: corev1.PodSpec{
			NodeName: "node-b",
			Containers: []corev1.Container{
				{Name: "sandbox", Image: "registry.internal/agent:v1"},
				{Name: "egress", Image: "registry.internal/egress@sha256:" + fmt.Sprintf("%064d", 2)},
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "pooled-vault-bs-pause", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "pooled-vault-bs"},
		Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
	}

	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = []string{"egress"}

	_, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name, Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "sandbox", updated.Status.Containers[0].ContainerName)

	job := &batchv1.Job{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name + "-commit", Namespace: "default"}, job))
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, []string{
		"pool-pod-0",
		"default",
		"sandbox:" + updated.Status.Containers[0].ImageURI,
	}, job.Spec.Template.Spec.Containers[0].Args)
}

func TestSandboxSnapshotHandlePending_CustomPoolWithInjectedSidecar(t *testing.T) {
	pool := &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Name: "custom", Namespace: "default"},
		Spec: sandboxv1alpha1.PoolSpec{Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "task-executor"}}},
		}},
	}
	noMatch := pool.DeepCopy()
	noMatch.Spec.Template.Spec.Containers[0].Name = "other"
	noTemplate := pool.DeepCopy()
	noTemplate.Spec.Template = nil
	revision, err := calculatePoolRevision(pool)
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		poolRef string
		pool    *sandboxv1alpha1.Pool
		exclude string
		podRev  string
		getErr  error
		commit  bool
	}{
		{"protect workload", pool.Name, pool, "task-executor", "", nil, false},
		{"exclude injected sidecar", pool.Name, pool, "istio-proxy", "", nil, true},
		{"matching revision", pool.Name, pool, "istio-proxy", " " + revision + " ", nil, true},
		{"stale Pod revision", pool.Name, pool, "istio-proxy", "old-revision", nil, false},
		{"retry Pool GET", pool.Name, pool, "istio-proxy", revision, context.DeadlineExceeded, true},
		{"missing Pool", pool.Name, nil, "istio-proxy", "", nil, false},
		{"missing poolRef", "", nil, "istio-proxy", "", nil, false},
		{"missing template", pool.Name, noTemplate, "istio-proxy", "", nil, false},
		{"no declared container in Pod", pool.Name, noMatch, "istio-proxy", "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "pooled", Namespace: "default"},
				Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: tc.poolRef},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pool-pod", Namespace: bs.Namespace},
				Spec: corev1.PodSpec{
					NodeName:   "node-a",
					Containers: []corev1.Container{{Name: "istio-proxy"}, {Name: "task-executor"}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			if tc.podRev != "" {
				pod.Labels = map[string]string{labelPoolRevision: tc.podRev}
			}
			setSandboxAllocation(bs, sandboxAllocation{Pods: []string{pod.Name}})
			snapshot := &sandboxv1alpha1.SandboxSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "pool-snapshot", Namespace: bs.Namespace},
				Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
				Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
			}
			r := newTestSnapshotReconciler(bs, pod, snapshot)
			if tc.pool != nil {
				require.NoError(t, r.Create(ctx, tc.pool.DeepCopy()))
			}
			r.SnapshotRegistry = "registry.internal/snapshots"
			r.SnapshotExcludeContainers = []string{tc.exclude}

			if tc.getErr != nil {
				live := r.Client.(client.WithWatch)
				r.Client = interceptor.NewClient(live, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*sandboxv1alpha1.Pool); ok {
							return tc.getErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
				result, err := r.handlePending(ctx, snapshot)
				require.ErrorIs(t, err, tc.getErr)
				assert.Equal(t, ctrl.Result{}, result)
				require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
				require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhasePending, snapshot.Status.Phase)
				assert.Nil(t, findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed))
				r.Client = live
			}

			_, err := r.handlePending(ctx, snapshot)
			require.NoError(t, err)
			updated := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), updated))
			jobs := &batchv1.JobList{}
			require.NoError(t, r.List(ctx, jobs))
			if !tc.commit {
				require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
				failed := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
				require.NotNil(t, failed)
				assert.Equal(t, "InvalidSnapshotContainerFilter", failed.Reason)
				assert.Empty(t, jobs.Items)
				return
			}
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
			require.Len(t, updated.Status.Containers, 1)
			assert.Equal(t, "task-executor", updated.Status.Containers[0].ContainerName)
			require.Len(t, jobs.Items, 1)
			assert.Equal(t, []string{pod.Name, pod.Namespace, "task-executor:" + updated.Status.Containers[0].ImageURI},
				jobs.Items[0].Spec.Template.Spec.Containers[0].Args)
		})
	}
}

func TestSandboxSnapshotHandlePending_CustomTemplateWithoutContainerNameSucceedsWhenSidecarExcluded(t *testing.T) {
	tmpl, err := ParseSnapshotImageURITemplate("{{.Registry}}/{{.SandboxName}}:{{.SnapshotTag}}")
	require.NoError(t, err)

	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "vault-bs", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "sandbox", Image: "registry.internal/agent:v1"},
						{Name: "egress", Image: "registry.internal/egress:v1"},
					},
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vault-bs-0",
			Namespace: "default",
			Labels:    map[string]string{labelBatchSandboxNameKey: "vault-bs"},
		},
		Spec:   corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "osb-snap-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "vault-bs"},
		Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
	}

	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotImageURITemplate = tmpl
	r.SnapshotExcludeContainers = []string{"egress"}

	_, err = r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name, Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "sandbox", updated.Status.Containers[0].ContainerName)
	assert.Equal(t, "registry.internal/snapshots/vault-bs:snap-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", updated.Status.Containers[0].ImageURI)
}

func TestSandboxSnapshotHandlePending_EmptyExcludeListSnapshotsAllContainers(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "multi-bs",
			Namespace: "default",
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "sandbox", Image: "registry.internal/agent:v1"},
						{Name: "sidecar", Image: "registry.internal/sidecar:v1"},
					},
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "multi-bs-0",
			Namespace: "default",
			Labels:    map[string]string{labelBatchSandboxNameKey: "multi-bs"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-a",
			Containers: bs.Spec.Template.Spec.Containers,
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-snap", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "multi-bs"},
		Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
	}

	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"

	_, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "multi-snap", Namespace: "default"}, updated))
	require.Len(t, updated.Status.Containers, 2)
	assert.Equal(t, "sandbox", updated.Status.Containers[0].ContainerName)
	assert.Equal(t, "sidecar", updated.Status.Containers[1].ContainerName)
}

func TestSandboxSnapshotHandlePending_RejectsExcludingPrimaryContainer(t *testing.T) {
	tests := []struct {
		name        string
		containers  []corev1.Container
		annotations map[string]string
		exclude     []string
		wantName    string
	}{
		{
			name: "sandbox_with_egress",
			containers: []corev1.Container{
				{Name: "sandbox", Image: "registry.internal/agent:v1"},
				{Name: "egress", Image: "registry.internal/egress:v1"},
			},
			exclude:  []string{"sandbox"},
			wantName: "sandbox",
		},
		{
			name: "custom_main_with_egress",
			containers: []corev1.Container{
				{Name: "main", Image: "registry.internal/agent:v1"},
				{Name: "egress", Image: "registry.internal/egress:v1"},
			},
			exclude:  []string{"main"},
			wantName: "main",
		},
		{
			name: "single_container_pod",
			containers: []corev1.Container{
				{Name: "egress", Image: "registry.internal/egress:v1"},
			},
			exclude:  []string{"egress"},
			wantName: "egress",
		},
		{
			name: "qemu_vm_container",
			containers: []corev1.Container{
				{Name: "rootfs", Image: "registry.internal/qemu:release"},
				{Name: "egress", Image: "registry.internal/egress:v1"},
			},
			annotations: map[string]string{
				"sandbox.opensandbox.io/checkpoint-provider":  "qemu",
				"sandbox.opensandbox.io/qemu-container":       "rootfs",
				"sandbox.opensandbox.io/qemu-qmp-socket":      "/run/qemu/qmp.sock",
				"sandbox.opensandbox.io/qemu-launch-manifest": "/run/qemu/launch.json",
			},
			exclude:  []string{"rootfs"},
			wantName: "rootfs",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test-bs", Namespace: "default"},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{Containers: tc.containers},
					},
				},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-bs-0",
					Namespace:   "default",
					Labels:      map[string]string{labelBatchSandboxNameKey: "test-bs"},
					Annotations: tc.annotations,
				},
				Spec:   corev1.PodSpec{NodeName: "node-a", Containers: tc.containers},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			snapshot := &sandboxv1alpha1.SandboxSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "rejected-snap", Namespace: "default"},
				Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "test-bs"},
				Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
			}

			r := newTestSnapshotReconciler(bs, pod, snapshot)
			r.SnapshotRegistry = "registry.internal/snapshots"
			r.SnapshotExcludeContainers = tc.exclude

			result, err := r.handlePending(context.Background(), snapshot)
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, result)

			updated := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name, Namespace: "default"}, updated))
			assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
			failedCond := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
			require.NotNil(t, failedCond)
			assert.Equal(t, "InvalidSnapshotContainerFilter", failedCond.Reason)
			assert.Contains(t, failedCond.Message, tc.wantName)
			assert.Contains(t, failedCond.Message, "snapshot-exclude-containers")

			jobList := &batchv1.JobList{}
			require.NoError(t, r.List(context.Background(), jobList, client.InNamespace("default")))
			assert.Empty(t, jobList.Items)
		})
	}
}

func TestSandboxSnapshotHandlePending_ExcludesLeadingEgressWhenSandboxPresent(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "reordered-bs", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "egress", Image: "registry.internal/egress:v1"},
						{Name: "sandbox", Image: "registry.internal/agent:v1"},
					},
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "reordered-bs-0",
			Namespace: "default",
			Labels:    map[string]string{labelBatchSandboxNameKey: "reordered-bs"},
		},
		Spec:   corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "osb-snap-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "reordered-bs"},
		Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
	}

	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = []string{"egress"}

	_, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name, Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "sandbox", updated.Status.Containers[0].ContainerName)
}

func TestSandboxSnapshotHandlePending_PodOrderProtectsPrimaryAcrossShardPatchesAndWebhooks(t *testing.T) {
	tests := []struct {
		name               string
		templateContainers []corev1.Container
		shardPatches       []k8sruntime.RawExtension
		podIndex           string
		podContainers      []corev1.Container
		excludeAllowed     string
		excludeRejected    string
	}{
		{
			name: "shardPatches_reorders_main_before_egress",
			templateContainers: []corev1.Container{
				{Name: "egress", Image: "registry.internal/egress:v1"},
				{Name: "main", Image: "registry.internal/agent:v1"},
			},
			shardPatches: []k8sruntime.RawExtension{
				{Raw: []byte(`{"spec":{"$setElementOrder/containers":[{"name":"main"},{"name":"egress"}]}}`)},
			},
			podContainers: []corev1.Container{
				{Name: "main", Image: "registry.internal/agent:v1"},
				{Name: "egress", Image: "registry.internal/egress:v1"},
			},
			excludeAllowed:  "egress",
			excludeRejected: "main",
		},
		{
			name:               "shardPatches_non_image_fields_with_injected_sidecar",
			templateContainers: []corev1.Container{{Name: "sandbox", Image: "agent:v1"}, {Name: "egress", Image: "egress:v1"}},
			shardPatches: []k8sruntime.RawExtension{
				{Raw: []byte(`{"spec":{"containers":[{"name":"sandbox","image":"agent:v2"}]}}`)},
				{Raw: []byte(`{
					"metadata":{"annotations":{"team":"dev"}},
					"spec":{"containers":[
						{"name":"sandbox","env":[{"name":"MODE","value":"debug"}],"resources":{"requests":{"cpu":"100m"}}}
					]}
				}`)},
			},
			podIndex:        "1",
			podContainers:   []corev1.Container{{Name: "istio-proxy"}, {Name: "sandbox"}, {Name: "egress"}},
			excludeAllowed:  "egress",
			excludeRejected: "sandbox",
		},
		{
			name: "webhook_injects_sidecar_before_main",
			templateContainers: []corev1.Container{
				{Name: "main", Image: "registry.internal/agent:v1"},
			},
			podContainers: []corev1.Container{
				{Name: "istio-proxy", Image: "registry.internal/istio-proxy:v1"},
				{Name: "main", Image: "registry.internal/agent:v1"},
			},
			excludeAllowed:  "istio-proxy",
			excludeRejected: "main",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			newFixture := func(snapName string, exclude []string) (*SandboxSnapshotReconciler, *sandboxv1alpha1.SandboxSnapshot) {
				bs := &sandboxv1alpha1.BatchSandbox{
					ObjectMeta: metav1.ObjectMeta{Name: "order-bs", Namespace: "default"},
					Spec: sandboxv1alpha1.BatchSandboxSpec{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: tc.templateContainers},
						},
						ShardPatches: tc.shardPatches,
					},
				}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "order-bs-0",
						Namespace: "default",
						Labels:    map[string]string{labelBatchSandboxNameKey: "order-bs"},
					},
					Spec:   corev1.PodSpec{NodeName: "node-a", Containers: tc.podContainers},
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				}
				if tc.podIndex != "" {
					pod.Labels[labelBatchSandboxPodIndexKey] = tc.podIndex
				}
				snapshot := &sandboxv1alpha1.SandboxSnapshot{
					ObjectMeta: metav1.ObjectMeta{Name: snapName, Namespace: "default"},
					Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "order-bs"},
					Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
				}
				r := newTestSnapshotReconciler(bs, pod, snapshot)
				r.SnapshotRegistry = "registry.internal/snapshots"
				r.SnapshotExcludeContainers = exclude
				return r, snapshot
			}

			// Empty exclusions keep the unmodified base template order.
			if len(tc.shardPatches) > 0 {
				r, snap := newFixture("unfiltered-snap", nil)
				_, err := r.handlePending(context.Background(), snap)
				require.NoError(t, err)
				require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(snap), snap))
				require.Len(t, snap.Status.Containers, 2)
				assert.Equal(t, tc.templateContainers[0].Name, snap.Status.Containers[0].ContainerName)
				assert.Equal(t, tc.templateContainers[1].Name, snap.Status.Containers[1].ContainerName)
			}

			// Only the primary remains, whether the sidecar was declared or injected.
			rAllow, snapAllow := newFixture("allow-snap", []string{tc.excludeAllowed})
			_, err := rAllow.handlePending(context.Background(), snapAllow)
			require.NoError(t, err)
			updatedAllow := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, rAllow.Get(context.Background(), types.NamespacedName{Name: snapAllow.Name, Namespace: "default"}, updatedAllow))
			assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updatedAllow.Status.Phase)
			require.Len(t, updatedAllow.Status.Containers, 1)
			assert.Equal(t, tc.excludeRejected, updatedAllow.Status.Containers[0].ContainerName)

			// Excluding the actual primary container fails closed with no commit Job created.
			rReject, snapReject := newFixture("reject-snap", []string{tc.excludeRejected})
			result, err := rReject.handlePending(context.Background(), snapReject)
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, result)
			updatedReject := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, rReject.Get(context.Background(), types.NamespacedName{Name: snapReject.Name, Namespace: "default"}, updatedReject))
			assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updatedReject.Status.Phase)
			failedCond := findSnapshotCondition(updatedReject.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
			require.NotNil(t, failedCond)
			assert.Equal(t, "InvalidSnapshotContainerFilter", failedCond.Reason)
			assert.Contains(t, failedCond.Message, tc.excludeRejected)

			jobList := &batchv1.JobList{}
			require.NoError(t, rReject.List(context.Background(), jobList, client.InNamespace("default")))
			assert.Empty(t, jobList.Items)
		})
	}
}

func TestSandboxSnapshotHandlePending_ShardPatchTargets(t *testing.T) {
	ctx := context.Background()
	controller := true
	for _, tc := range []struct {
		name        string
		patch       string
		unfiltered  []string
		allowPause  bool
		allowPublic bool
	}{
		{"add", `{"name":"metrics","image":"metrics:v1"}`, []string{"sandbox", "egress"}, false, false},
		{"remove excluded container", `{"name":"egress","$patch":"delete"}`, []string{"sandbox", "egress"}, false, false},
		{"replace", `{"name":"egress","$patch":"delete"},{"name":"metrics","image":"metrics:v1"}`, []string{"sandbox", "egress"}, false, false},
		{"override target image", `{"name":"sandbox","image":"agent:v2"}`, []string{"sandbox", "egress"}, false, true},
		{"explicit same target image", `{"name":"sandbox","image":"agent:v1"}`, []string{"sandbox", "egress"}, false, true},
		{"override excluded image", `{"name":"egress","image":"egress:v2"}`, []string{"sandbox", "egress"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sharded", Namespace: "default", UID: "bs-uid"},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "sandbox", Image: "agent:v1"}, {Name: "egress", Image: "egress:v1"}},
					}},
					ShardPatches: []k8sruntime.RawExtension{
						{Raw: []byte(`{}`)},
						{Raw: []byte(`{"spec":{"containers":[` + tc.patch + `]}}`)},
					},
				},
			}
			// No index label: the Pod name selects the second shard.
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "sharded-1", Namespace: bs.Namespace, Labels: map[string]string{labelBatchSandboxNameKey: bs.Name}},
				Spec:       corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			for _, mode := range []struct {
				name  string
				pause bool
				allow bool
			}{
				{"pause", true, tc.allowPause},
				{"public", false, tc.allowPublic},
			} {
				t.Run(mode.name, func(t *testing.T) {
					snapshot := &sandboxv1alpha1.SandboxSnapshot{
						ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: bs.Namespace},
						Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
					}
					if mode.pause {
						snapshot.OwnerReferences = []metav1.OwnerReference{{
							APIVersion: sandboxv1alpha1.GroupVersion.String(),
							Kind:       "BatchSandbox",
							Name:       bs.Name,
							UID:        bs.UID,
							Controller: &controller,
						}}
					}
					r := newTestSnapshotReconciler(bs, pod, snapshot)
					r.SnapshotRegistry = "registry.internal/snapshots"
					r.SnapshotExcludeContainers = []string{"egress"}
					_, err := r.handlePending(ctx, snapshot.DeepCopy())
					require.NoError(t, err)
					updated := &sandboxv1alpha1.SandboxSnapshot{}
					require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), updated))
					jobs := &batchv1.JobList{}
					require.NoError(t, r.List(ctx, jobs))
					if mode.allow {
						require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
						require.Len(t, updated.Status.Containers, 1)
						assert.Equal(t, "sandbox", updated.Status.Containers[0].ContainerName)
						require.Len(t, jobs.Items, 1)
						assert.Equal(t, r.getJobName(snapshot), jobs.Items[0].Name)
					} else {
						require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
						failed := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
						require.NotNil(t, failed)
						assert.Equal(t, "InvalidSnapshotContainerFilter", failed.Reason)
						assert.Empty(t, jobs.Items)
					}
				})
			}

			snapshot := &sandboxv1alpha1.SandboxSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: bs.Namespace},
				Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
			}
			r := newTestSnapshotReconciler(bs, pod, snapshot)
			r.SnapshotRegistry = "registry.internal/snapshots"
			_, err := r.handlePending(ctx, snapshot)
			require.NoError(t, err)
			updated := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), updated))
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
			var names []string
			for _, c := range updated.Status.Containers {
				names = append(names, c.ContainerName)
			}
			assert.ElementsMatch(t, tc.unfiltered, names)
		})
	}
}

func TestSnapshotSourceContainers_ShardIndexFallback(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{Spec: sandboxv1alpha1.BatchSandboxSpec{
		Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "base"}}}},
		ShardPatches: []k8sruntime.RawExtension{
			{Raw: []byte(`{"spec":{"containers":[{"name":"main","image":"first"}]}}`)},
		},
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "legacy"}}
	containers, _, err := snapshotSourceContainers(bs, pod)
	require.NoError(t, err)
	require.Len(t, containers, 1)
	assert.Equal(t, "first", containers[0].Image)

	for _, index := range []string{"invalid", "-1"} {
		pod.Labels = map[string]string{labelBatchSandboxPodIndexKey: index}
		_, _, err := snapshotSourceContainers(bs, pod)
		require.ErrorContains(t, err, "invalid shard index")
	}
}

func TestSandboxSnapshotHandlePending_InvalidShardPatch(t *testing.T) {
	ctx := context.Background()
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-patch", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}}},
			ShardPatches: []k8sruntime.RawExtension{
				{Raw: []byte(`{"spec":{"containers":[{"image":"missing-merge-key"}]}}`)},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: bs.Name + "-0", Namespace: bs.Namespace},
		Spec:       corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: bs.Namespace},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
	}
	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = []string{"main"}

	_, err := r.handlePending(ctx, snapshot)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, snapshot.Status.Phase)
	failed := findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failed)
	assert.Equal(t, "InvalidShardPatch", failed.Reason)
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(ctx, jobs))
	assert.Empty(t, jobs.Items)
}

func TestSandboxSnapshotHandleCommitting_MissingJobUnpausesOnInvalidShardPatch(t *testing.T) {
	ctx := context.Background()
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-patch-retry", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "sandbox"}, {Name: "egress"}},
			}},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: bs.Name + "-0", Namespace: bs.Namespace, UID: "source-uid"},
		Spec:       corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: bs.Namespace},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
	}
	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = []string{"egress"}
	_, err := r.handlePending(ctx, snapshot)
	require.NoError(t, err)
	key := client.ObjectKeyFromObject(snapshot)
	require.NoError(t, r.Get(ctx, key, snapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)
	require.NoError(t, r.Delete(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: r.getJobName(snapshot), Namespace: bs.Namespace}}))

	// Simulate an edited, unreplayable shard patch while retrying a missing Committing Job.
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(bs), bs))
	bs.Spec.ShardPatches = []k8sruntime.RawExtension{{Raw: []byte(`{"spec":{"containers":[{"image":"missing-merge-key"}]}}`)}}
	require.NoError(t, r.Update(ctx, bs))

	_, err = r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(ctx, key, updated))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	failed := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failed)
	assert.Equal(t, "InvalidShardPatch", failed.Reason)
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(ctx, jobs))
	require.Len(t, jobs.Items, 1)
	unpause := &jobs.Items[0]
	assert.Equal(t, r.getUnpauseJobName(snapshot), unpause.Name)
	assert.Equal(t, string(pod.UID), imageCommitterEnvValue(unpause, "SOURCE_POD_UID"))
	assert.Equal(t, []string{"unpause", pod.Name, pod.Namespace, "sandbox"}, unpause.Spec.Template.Spec.Containers[0].Args)
}

func TestSandboxSnapshotHandleCommitting_MissingJobWithoutRecordedTargets(t *testing.T) {
	ctx := context.Background()
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "workload"},
		Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting},
	}
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: snapshot.Spec.SandboxName, Namespace: snapshot.Namespace},
		Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "sandbox"}}},
		}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: bs.Name + "-0", Namespace: bs.Namespace},
		Spec:       corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	_, err := r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, snapshot.Status.Phase)
	failed := findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failed)
	assert.Equal(t, "InvalidSnapshotContainerFilter", failed.Reason)
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(ctx, jobs))
	assert.Empty(t, jobs.Items)
}

func TestSandboxSnapshotHandleCommitting_MissingJobRejectsChangedTargets(t *testing.T) {
	ctx := context.Background()
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "sandbox"}, {Name: "egress"}, {Name: "metrics"}}},
		}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: bs.Name + "-0", Namespace: bs.Namespace, UID: "source-uid"},
		Spec:       corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: bs.Namespace},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
	}
	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = []string{"metrics"}
	_, err := r.handlePending(ctx, snapshot)
	require.NoError(t, err)
	key := client.ObjectKeyFromObject(snapshot)
	require.NoError(t, r.Get(ctx, key, snapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)
	recorded := snapshot.Status.Containers
	require.Len(t, recorded, 2)
	require.Equal(t, "egress", recorded[1].ContainerName)
	require.NoError(t, r.Delete(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: r.getJobName(snapshot), Namespace: bs.Namespace}}))

	// The new filter selects the same number of containers but a different sidecar.
	r.SnapshotExcludeContainers = []string{"egress"}
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, c.Get(ctx, key, current))
			assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, current.Status.Phase)
			return c.Create(ctx, obj, opts...)
		},
	})
	_, err = r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(ctx, key, updated))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	failed := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failed)
	assert.Equal(t, "InvalidSnapshotContainerFilter", failed.Reason)
	assert.Equal(t, recorded, updated.Status.Containers)
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(ctx, jobs))
	require.Len(t, jobs.Items, 1)
	unpause := &jobs.Items[0]
	assert.Equal(t, r.getUnpauseJobName(snapshot), unpause.Name)
	assert.Equal(t, string(pod.UID), imageCommitterEnvValue(unpause, "SOURCE_POD_UID"))
	assert.Equal(t, []string{"unpause", pod.Name, pod.Namespace, "sandbox", "egress"}, unpause.Spec.Template.Spec.Containers[0].Args)
}

func TestSandboxSnapshotHandleCommitting_MissingJobUnpausesWhenPrimaryBecomesExcluded(t *testing.T) {
	ctx := context.Background()
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "sandbox"}, {Name: "egress"}}},
		}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: bs.Name + "-0", Namespace: bs.Namespace, UID: "source-uid"},
		Spec:       corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: bs.Namespace},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
	}
	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = []string{"egress"}
	_, err := r.handlePending(ctx, snapshot)
	require.NoError(t, err)
	key := client.ObjectKeyFromObject(snapshot)
	require.NoError(t, r.Get(ctx, key, snapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)
	require.NoError(t, r.Delete(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: r.getJobName(snapshot), Namespace: bs.Namespace}}))

	// Restarting with the primary container excluded fails before target comparison,
	// so recovery must still schedule best-effort unpause for the recorded targets.
	r.SnapshotExcludeContainers = []string{"sandbox"}
	_, err = r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(ctx, key, updated))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	failed := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failed)
	assert.Equal(t, "InvalidSnapshotContainerFilter", failed.Reason)
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(ctx, jobs))
	require.Len(t, jobs.Items, 1)
	unpause := &jobs.Items[0]
	assert.Equal(t, r.getUnpauseJobName(snapshot), unpause.Name)
	assert.Equal(t, string(pod.UID), imageCommitterEnvValue(unpause, "SOURCE_POD_UID"))
	assert.Equal(t, []string{"unpause", pod.Name, pod.Namespace, "sandbox"}, unpause.Spec.Template.Spec.Containers[0].Args)
}

func TestSandboxSnapshotHandlePending_NonMatchingExclusionSkipsPoolRevisionCheck(t *testing.T) {
	ctx := context.Background()
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-pool-sbx", Namespace: "default"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{PoolRef: "worker-pool"},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-pool-pod-0",
			Namespace: bs.Namespace,
			Labels:    map[string]string{labelPoolRevision: "stale-rev"},
		},
		Spec:   corev1.PodSpec{NodeName: "node-a", Containers: []corev1.Container{{Name: "worker", Image: "worker:v1"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	setSandboxAllocation(bs, sandboxAllocation{Pods: []string{pod.Name}})
	pool := &sandboxv1alpha1.Pool{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-pool", Namespace: bs.Namespace},
		Spec: sandboxv1alpha1.PoolSpec{
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker", Image: "worker:v2"}}}},
		},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-snap", Namespace: bs.Namespace},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
	}
	r := newTestSnapshotReconciler(bs, pod, pool, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = []string{"egress"}

	_, err := r.handlePending(ctx, snapshot)
	require.NoError(t, err)
	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), updated))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "worker", updated.Status.Containers[0].ContainerName)
}

func TestSandboxSnapshotHandleCommitting_MissingJobChecksDriftBeforeURIRendering(t *testing.T) {
	ctx := context.Background()
	tmpl, err := ParseSnapshotImageURITemplate("{{.Registry}}/{{.SandboxName}}:{{.SnapshotTag}}")
	require.NoError(t, err)
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-uri-bs", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "sandbox"}, {Name: "egress"}}},
		}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: bs.Name + "-0", Namespace: bs.Namespace, UID: "source-uid"},
		Spec:       corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-uri-snap", Namespace: bs.Namespace},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
	}
	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotImageURITemplate = tmpl
	r.SnapshotExcludeContainers = []string{"egress"}
	_, err = r.handlePending(ctx, snapshot)
	require.NoError(t, err)
	key := client.ObjectKeyFromObject(snapshot)
	require.NoError(t, r.Get(ctx, key, snapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)
	require.NoError(t, r.Delete(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: r.getJobName(snapshot), Namespace: bs.Namespace}}))

	// Removing the exclusion would collide on the custom template URI; drift check
	// must run first and schedule best-effort unpause for the recorded targets.
	r.SnapshotExcludeContainers = nil
	_, err = r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(ctx, key, updated))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	failed := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failed)
	assert.Equal(t, "InvalidSnapshotContainerFilter", failed.Reason)
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(ctx, jobs))
	require.Len(t, jobs.Items, 1)
	assert.Equal(t, r.getUnpauseJobName(snapshot), jobs.Items[0].Name)
}

func TestSandboxSnapshotHandlePending_QEMUExcludesSidecarWhileKeepingVMContainer(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "qemu-vault-bs", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "rootfs", Image: "registry.internal/qemu:release"},
						{Name: "egress", Image: "registry.internal/egress:v1"},
					},
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "qemu-vault-bs-0",
			Namespace: "default",
			UID:       types.UID("qemu-vault-uid"),
			Labels:    map[string]string{labelBatchSandboxNameKey: "qemu-vault-bs"},
			Annotations: map[string]string{
				"sandbox.opensandbox.io/checkpoint-provider":  "qemu",
				"sandbox.opensandbox.io/qemu-container":       "rootfs",
				"sandbox.opensandbox.io/qemu-qmp-socket":      "/run/qemu/qmp.sock",
				"sandbox.opensandbox.io/qemu-launch-manifest": "/run/qemu/launch.json",
			},
		},
		Spec:   corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "osb-snap-cccccccccccccccccccccccccccccccc", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "qemu-vault-bs"},
		Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
	}

	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = []string{"egress"}

	_, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name, Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, updated.Status.Phase)
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotFormatQEMUV1, updated.Status.Format)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "rootfs", updated.Status.Containers[0].ContainerName)

	job := &batchv1.Job{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name + "-commit", Namespace: "default"}, job))
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	args := job.Spec.Template.Spec.Containers[0].Args
	require.Equal(t, []string{"snapshot", "--request-base64"}, args[:2])
	requestData, err := base64.StdEncoding.DecodeString(args[2])
	require.NoError(t, err)
	var request snapshotcontract.Request
	require.NoError(t, json.Unmarshal(requestData, &request))
	require.Len(t, request.Containers, 1)
	assert.Equal(t, "rootfs", request.Containers[0].Name)
	assert.Equal(t, "registry.internal/snapshots/qemu-vault-bs-vmstate:snap-cccccccccccccccccccccccccccccccc", request.VMStateImageURI)

	workloadContract, err := snapshotcontract.ContractFromPod(pod)
	require.NoError(t, err)
	unpauseJob, err := r.buildUnpauseJob(updated, workloadContract)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"recover-qemu",
		"qemu-vault-bs-0",
		"default",
		"rootfs",
		"/run/qemu/qmp.sock",
		"rootfs",
	}, unpauseJob.Spec.Template.Spec.Containers[0].Args)
}

func TestSandboxSnapshotHandlePending_RetriesFilterFailureStatusUpdateError(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "only-egress-bs", Namespace: "default"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "egress", Image: "registry.internal/egress:v1"}},
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "only-egress-bs-0",
			Namespace: "default",
			Labels:    map[string]string{labelBatchSandboxNameKey: "only-egress-bs"},
		},
		Spec:   corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "retry-excluded-snap", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "only-egress-bs"},
		Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
	}

	scheme := k8sruntime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(batchv1.AddToScheme(scheme))
	utilruntime.Must(sandboxv1alpha1.AddToScheme(scheme))
	failOnce := true
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.SandboxSnapshot{}).
		WithObjects(bs, pod, snapshot).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if failOnce {
					failOnce = false
					return fmt.Errorf("transient status update error")
				}
				return c.Status().Update(ctx, obj, opts...)
			},
		}).
		Build()

	r := &SandboxSnapshotReconciler{
		Client:                    fakeClient,
		APIReader:                 fakeClient,
		Scheme:                    scheme,
		Recorder:                  record.NewFakeRecorder(10),
		SnapshotRegistry:          "registry.internal/snapshots",
		SnapshotExcludeContainers: []string{"egress"},
	}

	_, err := r.handlePending(context.Background(), snapshot)
	require.ErrorContains(t, err, "transient status update error")

	_, err = r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: snapshot.Name, Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	failedCond := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failedCond)
	assert.Equal(t, "InvalidSnapshotContainerFilter", failedCond.Reason)
}
