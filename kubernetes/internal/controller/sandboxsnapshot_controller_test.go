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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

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

func controlledByCommitJob(job *batchv1.Job, pod *corev1.Pod) *corev1.Pod {
	pod.OwnerReferences = []metav1.OwnerReference{
		*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job")),
	}
	return pod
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

	r := newTestSnapshotReconciler(snapshot, job, controlledByCommitJob(job, commitPod))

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

	r := newTestSnapshotReconciler(snapshot, job, controlledByCommitJob(job, commitPod))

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

	r := newTestSnapshotReconciler(snapshot, job, controlledByCommitJob(job, commitPod))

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

	r := newTestSnapshotReconciler(snapshot, job, controlledByCommitJob(job, commitPod))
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

func TestSandboxSnapshotHandleCommitting_IgnoresPreviousJobPod(t *testing.T) {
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
	oldJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
			UID:       types.UID("old-job-uid"),
		},
	}
	currentJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit",
			Namespace: "default",
			UID:       types.UID("current-job-uid"),
		},
		Status: batchv1.JobStatus{Succeeded: 1},
	}
	oldPod := controlledByCommitJob(oldJob, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit-old",
			Namespace: "default",
			Labels:    map[string]string{"job-name": "test-snapshot-commit"},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: commitJobContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 0,
				Message:  `{"containers":[{"name":"main","image":"registry/test-main:tag","digest":"sha256:old"}]}`,
			}},
		}}},
	})
	currentPod := controlledByCommitJob(currentJob, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit-current",
			Namespace: "default",
			Labels:    map[string]string{"job-name": "test-snapshot-commit"},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: commitJobContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 0,
				Message:  `{"containers":[{"name":"main","image":"registry/test-main:tag","digest":"sha256:current"}]}`,
			}},
		}}},
	})

	r := newTestSnapshotReconciler(snapshot, currentJob, oldPod, currentPod)
	live := r.Client.(client.WithWatch)
	// Simulate a cache that still lists the previous same-name Job's Pod while
	// the API server already holds the current Job's Pod.
	r.Client = interceptor.NewClient(live, interceptor.Funcs{
		List: func(ctx context.Context, base client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			pods, ok := list.(*corev1.PodList)
			if !ok {
				return base.List(ctx, list, opts...)
			}
			*pods = corev1.PodList{Items: []corev1.Pod{*oldPod.DeepCopy()}}
			return nil
		},
	})

	_, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 1)
	assert.Equal(t, "sha256:current", updated.Status.Containers[0].ImageDigest)
}

func TestSandboxSnapshotHandleCommitting_IgnoresUncontrolledLabelOnlyPod(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "test-snapshot", Namespace: "default"},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase:      sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
			Format:     sandboxv1alpha1.SandboxSnapshotFormatRootfsV1,
			Containers: []sandboxv1alpha1.ContainerSnapshot{{ContainerName: "main", ImageURI: "registry/test-main:tag"}},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "test-snapshot-commit", Namespace: "default", UID: types.UID("current-job-uid")},
		Status:     batchv1.JobStatus{Succeeded: 1},
	}
	// A matching label without the Job controller owner reference is not proof
	// that the Pod belongs to this Job.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-commit-pod",
			Namespace: "default",
			Labels:    map[string]string{"job-name": "test-snapshot-commit"},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: commitJobContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 0,
				Message:  `{"containers":[{"name":"main","image":"registry/test-main:tag","digest":"sha256:uncontrolled"}]}`,
			}},
		}}},
	}

	r := newTestSnapshotReconciler(snapshot, job, pod)
	_, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	require.Len(t, updated.Status.Containers, 1)
	assert.Empty(t, updated.Status.Containers[0].ImageDigest)
	failed := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failed)
	assert.Equal(t, "CommitResultUnavailable", failed.Reason)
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

func failedCommitSnapshotFixture(t *testing.T) (*SandboxSnapshotReconciler, *sandboxv1alpha1.SandboxSnapshot, *batchv1.Job) {
	t.Helper()
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-snapshot",
			Namespace:  "default",
			UID:        types.UID("snapshot-uid"),
			Generation: 1,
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
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(snapshot), snapshot))
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(job), job))
	return r, snapshot, job
}

func TestSandboxSnapshotHandleCommitting_CreatesUnpauseJobWhenCommitJobFailed(t *testing.T) {
	r, snapshot, _ := failedCommitSnapshotFixture(t)
	result, err := r.handleCommitting(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Positive(t, result.RequeueAfter)
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(snapshot), snapshot))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)
	assert.Nil(t, findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed))
	ready := findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, sandboxv1alpha1.ConditionFalse, ready.Status)
	assert.Equal(t, sourceRecoverySubmitted, ready.Reason)

	cleanupJob := &batchv1.Job{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-snapshot-unpause", Namespace: "default"}, cleanupJob))
	require.NotNil(t, cleanupJob.Spec.BackoffLimit)
	assert.Equal(t, int32(2), *cleanupJob.Spec.BackoffLimit)
	require.NotNil(t, cleanupJob.Spec.ActiveDeadlineSeconds)
	assert.Positive(t, *cleanupJob.Spec.ActiveDeadlineSeconds)
	require.Len(t, cleanupJob.Spec.Template.Spec.Containers, 1)
	cleanupContainer := cleanupJob.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"/usr/local/bin/image-committer"}, cleanupContainer.Command)
	assert.Equal(t, []string{"unpause", "source-pod", "default", "main", "sidecar"}, cleanupContainer.Args)
	assert.Contains(t, cleanupContainer.Env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "source-pod-uid"})
	assert.Empty(t, cleanupJob.Spec.Template.Spec.ServiceAccountName)
	assert.Equal(t, "node-a", cleanupJob.Spec.Template.Spec.NodeName)
}

// Exercise the controller's work queue with real status writes and a one-shot
// failure at each source lookup. No test code requeues the snapshots.
func newSnapshotEnvtest(t *testing.T, cacheOptions cache.Options) (client.WithWatch, ctrl.Manager) {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := k8sruntime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))
	live, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Cache: cacheOptions, Metrics: metricsserver.Options{BindAddress: "0"}})
	require.NoError(t, err)
	return live, mgr
}

func TestSandboxSnapshotHandleCommitting_ReusedJobName(t *testing.T) {
	// Model an informer that has seen the new Job succeed but still only
	// knows about the previous Job's Pod.
	live, mgr := newSnapshotEnvtest(t, cache.Options{ByObject: map[client.Object]cache.ByObject{
		&corev1.Pod{}: {Field: fields.OneTermEqualSelector("metadata.name", "a-old-commit")},
	}})
	ctx := t.Context()
	r := &SandboxSnapshotReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  record.NewFakeRecorder(10),
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-pause", Namespace: "default"},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "sandbox"},
	}
	require.NoError(t, live.Create(ctx, snapshot))
	snapshot.Status = sandboxv1alpha1.SandboxSnapshotStatus{
		Phase:      sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
		Format:     sandboxv1alpha1.SandboxSnapshotFormatRootfsV1,
		Containers: []sandboxv1alpha1.ContainerSnapshot{{ContainerName: "main", ImageURI: "registry/test:tag"}},
	}
	require.NoError(t, live.Status().Update(ctx, snapshot))

	// Envtest has no Job controller or kubelet. Use the API server's Job
	// labels and UID, then publish the result through the status subresources.
	commit := func(podName, digest string) *batchv1.Job {
		t.Helper()
		job, err := r.buildCommitJob(snapshot, "source-uid", "")
		require.NoError(t, err)
		require.NoError(t, live.Create(ctx, job))
		podLabels := make(map[string]string, len(job.Spec.Template.Labels)+4)
		for k, v := range job.Spec.Template.Labels {
			podLabels[k] = v
		}
		// Mirror the labels the Job controller adds to Pods it creates.
		podLabels["job-name"] = job.Name
		podLabels["batch.kubernetes.io/job-name"] = job.Name
		podLabels["controller-uid"] = string(job.UID)
		podLabels["batch.kubernetes.io/controller-uid"] = string(job.UID)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: job.Namespace, Labels: podLabels},
			Spec:       job.Spec.Template.Spec,
		}
		require.NoError(t, ctrl.SetControllerReference(job, pod, r.Scheme))
		require.NoError(t, live.Create(ctx, pod))
		pod.Status.Phase = corev1.PodSucceeded
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: commitJobContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Message: fmt.Sprintf(`{"containers":[{"name":"main","digest":"%s"}]}`, digest),
			}},
		}}
		require.NoError(t, live.Status().Update(ctx, pod))
		job.Status.Succeeded = 1
		require.NoError(t, live.Status().Update(ctx, job))
		return job
	}
	old := commit("a-old-commit", "sha256:old")
	require.NoError(t, live.Delete(ctx, old, client.PropagationPolicy(metav1.DeletePropagationBackground)))
	current := commit("z-current-commit", "sha256:current")
	require.Equal(t, old.Name, current.Name)
	require.NotEqual(t, old.UID, current.UID)

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	require.True(t, mgr.GetCache().WaitForCacheSync(ctx))
	var cached corev1.PodList
	require.NoError(t, r.List(ctx, &cached, client.InNamespace(snapshot.Namespace)))
	require.Len(t, cached.Items, 1)
	require.True(t, metav1.IsControlledBy(&cached.Items[0], old))

	// The API server returns both Pods for the same label, with the previous
	// Job's Pod sorting first, so the scan must skip it and keep looking.
	var livePods corev1.PodList
	require.NoError(t, live.List(ctx, &livePods,
		client.InNamespace(snapshot.Namespace),
		client.MatchingLabels{"job-name": current.Name},
	))
	require.Len(t, livePods.Items, 2)
	require.Equal(t, "a-old-commit", livePods.Items[0].Name)
	require.True(t, metav1.IsControlledBy(&livePods.Items[0], old))
	require.Equal(t, "z-current-commit", livePods.Items[1].Name)
	require.True(t, metav1.IsControlledBy(&livePods.Items[1], current))

	_, err := r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, snapshot.Status.Phase)
	require.Len(t, snapshot.Status.Containers, 1)
	require.Equal(t, "sha256:current", snapshot.Status.Containers[0].ImageDigest)
}

func TestSnapshotSourceLookup(t *testing.T) {
	live, mgr := newSnapshotEnvtest(t, cache.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cases := []struct{ name, failReason string }{
		{"sandbox", ""}, {"allocated", ""}, {"list", ""}, {"fallback", ""},
		{"missing-sandbox", "BatchSandboxLookupFailed"}, {"missing-pod", "SourcePodNotFound"},
	}
	// Seed acknowledged Pending snapshots before starting the manager. This
	// keeps finalizer and generation updates from masking a missing retry.
	for _, tc := range cases {
		bs := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: "default"}}
		podName := tc.name + "-0"
		if tc.name == "allocated" {
			bs.Spec.PoolRef = "pool"
			podName = "pool-pod"
			setSandboxAllocation(bs, sandboxAllocation{Pods: []string{podName}})
		}
		if tc.name != "missing-sandbox" {
			require.NoError(t, live.Create(ctx, bs))
		}
		if tc.failReason == "" {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: bs.Namespace},
				Spec:       corev1.PodSpec{NodeName: "node", Containers: []corev1.Container{{Name: "main", Image: "test"}}},
			}
			require.NoError(t, live.Create(ctx, pod))
			pod.Status.Phase = corev1.PodRunning
			require.NoError(t, live.Status().Update(ctx, pod))
		}
		snap := &sandboxv1alpha1.SandboxSnapshot{
			ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: bs.Namespace, Finalizers: []string{sandboxSnapshotFinalizer}},
			Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
		}
		require.NoError(t, live.Create(ctx, snap))
		snap.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhasePending
		snap.Status.ObservedGeneration = snap.Generation
		require.NoError(t, live.Status().Update(ctx, snap))
	}

	var sandboxReads, allocatedReads, listReads, fallbackReads atomic.Int32
	readErr := apierrors.NewServiceUnavailable("temporary source read failure")
	faults := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj.(type) {
			case *sandboxv1alpha1.BatchSandbox:
				if key.Name == "sandbox" && sandboxReads.Add(1) == 1 {
					return readErr
				}
			case *corev1.Pod:
				if key.Name == "pool-pod" && allocatedReads.Add(1) == 1 {
					return readErr
				}
				if key.Name == "fallback-0" && fallbackReads.Add(1) == 1 {
					return readErr
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				selector := (&client.ListOptions{}).ApplyOptions(opts).LabelSelector
				if selector != nil && selector.Matches(labels.Set{labelBatchSandboxNameKey: "list"}) && listReads.Add(1) == 1 {
					return readErr
				}
			}
			return c.List(ctx, list, opts...)
		},
	}
	r := &SandboxSnapshotReconciler{
		Client:           interceptor.NewClient(live, faults),
		Scheme:           mgr.GetScheme(),
		Recorder:         mgr.GetEventRecorderFor("snapshot-test"),
		SnapshotRegistry: "registry.example.com",
	}
	require.NoError(t, r.SetupWithManager(mgr))
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := &sandboxv1alpha1.SandboxSnapshot{}
			require.EventuallyWithT(t, func(check *assert.CollectT) {
				require.NoError(check, live.Get(ctx, client.ObjectKey{Namespace: "default", Name: tc.name}, snap))
				if tc.failReason != "" {
					require.Equal(check, sandboxv1alpha1.SandboxSnapshotPhaseFailed, snap.Status.Phase)
					cond := findSnapshotCondition(snap.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
					require.NotNil(check, cond)
					require.Equal(check, tc.failReason, cond.Reason)
					return
				}
				require.Equal(check, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snap.Status.Phase)
			}, 15*time.Second, 100*time.Millisecond)
		})
	}
	for _, reads := range []*atomic.Int32{&sandboxReads, &allocatedReads, &listReads, &fallbackReads} {
		require.GreaterOrEqual(t, reads.Load(), int32(2), "expected the injected failure and a subsequent read")
	}
	var jobs batchv1.JobList
	require.NoError(t, live.List(ctx, &jobs))
	var names []string
	for _, job := range jobs.Items {
		names = append(names, job.Name)
	}
	require.ElementsMatch(t, []string{"sandbox-commit", "allocated-commit", "list-commit", "fallback-commit"}, names)
}

func TestSandboxSnapshotHandleCommitting_ReportsUnpauseOutcome(t *testing.T) {
	for _, outcome := range []struct {
		name      string
		condition batchv1.JobConditionType
		reaped    bool
		want      string
	}{
		{name: "recovered", condition: batchv1.JobComplete},
		{name: "failed", condition: batchv1.JobFailed, want: "source recovery failed"},
		{name: "expired commit job", condition: batchv1.JobComplete, reaped: true},
		{name: "expired both jobs", reaped: true, want: "recovery Job is no longer available"},
	} {
		t.Run(outcome.name, func(t *testing.T) {
			ctx := context.Background()
			r, snapshot, commit := failedCommitSnapshotFixture(t)
			_, err := r.handleCommitting(ctx, snapshot)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)

			cleanup := &batchv1.Job{}
			require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "test-snapshot-unpause", Namespace: "default"}, cleanup))
			if outcome.reaped {
				// A generation ACK cannot forget recovery before completed jobs expire.
				require.NoError(t, r.ackGeneration(ctx, snapshot))
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
				assert.Equal(t, snapshot.Generation, snapshot.Status.ObservedGeneration)
				assert.NotNil(t, findSnapshotRecovery(snapshot))
				require.NoError(t, r.Delete(ctx, commit))
			}
			if outcome.condition == "" {
				require.NoError(t, r.Delete(ctx, cleanup))
			} else {
				cleanup.Status.Conditions = []batchv1.JobCondition{{Type: outcome.condition, Status: corev1.ConditionTrue}}
				require.NoError(t, r.Status().Update(ctx, cleanup))
			}
			result, err := r.handleCommitting(ctx, snapshot)
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, result)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
			assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, snapshot.Status.Phase)
			failed := findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
			require.NotNil(t, failed)
			assert.Equal(t, "CommitJobFailed", failed.Reason)
			assert.Equal(t, sandboxv1alpha1.ConditionTrue, failed.Status)
			assert.Nil(t, findSnapshotRecovery(snapshot))
			message := "Job was active longer than specified deadline"
			if outcome.want == "" {
				assert.Equal(t, message, failed.Message)
			} else {
				assert.Contains(t, failed.Message, message)
				assert.Contains(t, failed.Message, outcome.want)
			}
		})
	}
}

func TestSandboxSnapshotHandleCommitting_RecoversAfterCommitJobExpiresBeforeUnpauseCreate(t *testing.T) {
	ctx := context.Background()
	r, snapshot, commit := failedCommitSnapshotFixture(t)
	baseClient := r.Client
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
			return apierrors.NewTimeoutError("unpause Job create interrupted", 0)
		},
	})
	_, err := r.handleCommitting(ctx, snapshot)
	require.True(t, apierrors.IsTimeout(err))
	require.NoError(t, r.Delete(ctx, commit))
	r.Client = baseClient
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
	_, err = r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	cleanup := &batchv1.Job{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Name: r.getUnpauseJobName(snapshot), Namespace: snapshot.Namespace}, cleanup))
	assert.Equal(t, "source-pod-uid", imageCommitterEnvValue(cleanup, "SOURCE_POD_UID"))
}

func TestSandboxSnapshotHandleCommitting_DelaysUnpauseJobTTLUntilSubmissionIsPersisted(t *testing.T) {
	ctx := context.Background()
	r, snapshot, commit := failedCommitSnapshotFixture(t)
	base := r.Client
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if ss, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok && subResource == "status" {
				if recovery := findSnapshotRecovery(ss); recovery != nil && recovery.Reason == sourceRecoverySubmitted {
					return context.DeadlineExceeded
				}
			}
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
	})
	_, err := r.handleCommitting(ctx, snapshot)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	key := types.NamespacedName{Name: r.getUnpauseJobName(snapshot), Namespace: snapshot.Namespace}
	cleanup := &batchv1.Job{}
	require.NoError(t, r.Get(ctx, key, cleanup))
	assert.Nil(t, cleanup.Spec.TTLSecondsAfterFinished, "unrecorded recovery Job must survive controller downtime")
	require.NoError(t, r.Delete(ctx, commit))

	r.Client = base
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
	_, err = r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
	require.Equal(t, sourceRecoverySubmitted, findSnapshotRecovery(snapshot).Reason)
	require.NoError(t, r.Get(ctx, key, cleanup))
	require.NotNil(t, cleanup.Spec.TTLSecondsAfterFinished)
	assert.Equal(t, int32(defaultTTLSecondsAfterFinished), *cleanup.Spec.TTLSecondsAfterFinished)
}

func TestSandboxSnapshotHandleCommitting_BoundsUnpauseCreateErrors(t *testing.T) {
	for _, name := range []string{"transient timeout", "transient server error", "transport deadline", "persistent timeout", "forbidden"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, snapshot, _ := failedCommitSnapshotFixture(t)
			calls := 0
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					calls++
					if name == "forbidden" {
						return apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, obj.GetName(), fmt.Errorf("quota rejected the job"))
					}
					if calls == 1 && name == "transport deadline" {
						return context.DeadlineExceeded
					}
					if calls == 1 && name == "transient server error" {
						return apierrors.NewInternalError(fmt.Errorf("API temporarily unavailable"))
					}
					if calls == 1 || name == "persistent timeout" {
						return apierrors.NewTimeoutError("job create timed out", 0)
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			_, err := r.handleCommitting(ctx, snapshot)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
			if name == "forbidden" {
				require.NoError(t, err)
				assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, snapshot.Status.Phase)
				failed := findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
				require.NotNil(t, failed)
				assert.Contains(t, failed.Message, "quota rejected the job")
				assert.Equal(t, 1, calls)
				return
			}
			if name == "transient server error" {
				require.True(t, apierrors.IsInternalError(err))
			} else if name == "transport deadline" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.True(t, apierrors.IsTimeout(err))
			}
			assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)
			if name == "persistent timeout" {
				recovery := findSnapshotRecovery(snapshot)
				require.NotNil(t, recovery)
				recovery.LastTransitionTime = ptrToTime(metav1.NewTime(time.Now().Add(-r.getCommitJobTimeout())))
				require.NoError(t, r.Status().Update(ctx, snapshot))
			}
			_, err = r.handleCommitting(ctx, snapshot)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
			if name == "persistent timeout" {
				assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, snapshot.Status.Phase)
				failed := findSnapshotCondition(snapshot.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
				require.NotNil(t, failed)
				assert.Contains(t, failed.Message, "job create timed out")
			} else {
				assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)
				cleanup := &batchv1.Job{}
				require.NoError(t, r.Get(ctx, types.NamespacedName{Name: "test-snapshot-unpause", Namespace: "default"}, cleanup))
			}
			assert.Equal(t, 2, calls)
		})
	}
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

func snapshotFilterFixture(names ...string) (*sandboxv1alpha1.BatchSandbox, *corev1.Pod, *sandboxv1alpha1.SandboxSnapshot) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "default", Generation: 2, UID: "sandbox-uid"},
		Spec:       sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{}},
	}
	for _, name := range names {
		bs.Spec.Template.Spec.Containers = append(bs.Spec.Template.Spec.Containers, corev1.Container{Name: name, Image: name + ":v1"})
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: bs.Name + "-0", Namespace: bs.Namespace, UID: "source-uid"},
		Spec:       corev1.PodSpec{NodeName: "node-a", Containers: bs.Spec.Template.Spec.Containers},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "osb-snap-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Namespace: bs.Namespace},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: bs.Name},
		Status:     sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhasePending},
	}
	return bs, pod, snapshot
}

func useSnapshotPool(bs *sandboxv1alpha1.BatchSandbox, pod *corev1.Pod) {
	bs.Spec.Template = nil
	bs.Spec.PoolRef = "pool"
	pod.Name = "pool-pod"
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: sandboxv1alpha1.SchemeBuilder.GroupVersion.String(),
		Kind:       "Pool",
		Name:       bs.Spec.PoolRef,
		UID:        "pool-uid",
	}}
	setSandboxAllocation(bs, sandboxAllocation{Pods: []string{pod.Name}})
}

func useSnapshotQEMU(pod *corev1.Pod, vm string) {
	pod.Annotations = map[string]string{
		snapshotcontract.AnnotationCheckpointProvider: snapshotcontract.ProviderQEMU,
		snapshotcontract.AnnotationQEMUContainer:      vm,
		"sandbox.opensandbox.io/qemu-qmp-socket":      "/run/qemu/qmp.sock",
		"sandbox.opensandbox.io/qemu-launch-manifest": "/run/qemu/launch.json",
	}
}

func snapshotExcludeSet(names ...string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	return set
}

func requireSnapshotFilterFailure(t *testing.T, r *SandboxSnapshotReconciler, snapshot *sandboxv1alpha1.SandboxSnapshot, message string) {
	t.Helper()
	ctx := context.Background()
	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), updated))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	failed := findSnapshotCondition(updated.Status.Conditions, sandboxv1alpha1.SandboxSnapshotConditionFailed)
	require.NotNil(t, failed)
	assert.Equal(t, "InvalidSnapshotContainerFilter", failed.Reason)
	assert.Contains(t, failed.Message, message)
	assert.Equal(t, snapshot.Status.Containers, updated.Status.Containers)
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(ctx, jobs))
	assert.Empty(t, jobs.Items, "neither a commit nor an unpause Job should be created")
}

func TestSandboxSnapshotHandlePending_ContainerExclusions(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		containers []string
		exclude    []string
		pooled     bool
		inject     bool
		want       []string
	}{
		{
			name: "default keeps all declared containers", containers: []string{"sandbox", "egress"},
			inject: true, want: []string{"sandbox", "egress"},
		},
		{
			name: "nonmatching names leave targets alone", containers: []string{"worker", "metrics"},
			exclude: []string{"egress"}, want: []string{"worker", "metrics"},
		},
		{
			name: "multiple exclusions preserve target order", containers: []string{"worker", "egress", "db", "metrics"},
			exclude: []string{"egress", "metrics"}, want: []string{"worker", "db"},
		},
		{
			name: "webhook prepends a sidecar", containers: []string{"worker", "egress"},
			inject: true, exclude: []string{"egress"}, want: []string{"worker"},
		},
		{
			name: "detached pool template preserves sandbox after sidecar", containers: []string{"egress", "sandbox"},
			exclude: []string{"egress"}, want: []string{"sandbox"},
		},
		{
			name: "pooled sandbox after sidecar", containers: []string{"egress", "sandbox"},
			pooled: true, exclude: []string{"egress"}, want: []string{"sandbox"},
		},
		{
			name: "custom pool without Pool object", containers: []string{"worker", "egress"},
			pooled: true, exclude: []string{"egress"}, want: []string{"worker"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs, pod, snapshot := snapshotFilterFixture(tc.containers...)
			if tc.pooled {
				useSnapshotPool(bs, pod)
			}
			if tc.inject {
				pod.Spec.Containers = append([]corev1.Container{{Name: "proxy"}}, pod.Spec.Containers...)
			}
			r := newTestSnapshotReconciler(bs, pod, snapshot)
			r.SnapshotRegistry = "registry.internal/snapshots"
			r.SnapshotExcludeContainers = snapshotExcludeSet(tc.exclude...)
			_, err := r.handlePending(ctx, snapshot)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)
			require.Len(t, snapshot.Status.Containers, len(tc.want))
			args := []string{pod.Name, pod.Namespace}
			for i, name := range tc.want {
				uri := "registry.internal/snapshots/workload-" + name + ":snap-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
				assert.Equal(t, sandboxv1alpha1.ContainerSnapshot{ContainerName: name, ImageURI: uri}, snapshot.Status.Containers[i])
				args = append(args, name+":"+uri)
			}
			job := &batchv1.Job{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: r.getJobName(snapshot)}, job))
			assert.Equal(t, args, job.Spec.Template.Spec.Containers[0].Args)
		})
	}
}

func TestSandboxSnapshotHandlePending_RejectsExcludedWorkload(t *testing.T) {
	for _, tc := range []struct {
		name       string
		containers []string
		exclude    []string
		pooled     bool
		inject     bool
		vm         string
	}{
		{
			name: "primary workload", containers: []string{"sandbox", "egress"}, exclude: []string{"sandbox"},
		},
		{
			name: "all excluded", containers: []string{"worker", "egress"}, exclude: []string{"worker", "egress"},
		},
		{
			name: "custom template with injected first sidecar", containers: []string{"worker", "egress"},
			inject: true, exclude: []string{"worker"},
		},
		{
			name: "detached pool template protects sandbox", containers: []string{"egress", "sandbox"},
			exclude: []string{"sandbox"},
		},
		{
			name: "pool prefers sandbox", containers: []string{"egress", "sandbox"},
			pooled: true, exclude: []string{"sandbox"},
		},
		{
			name: "pool falls back to first", containers: []string{"worker", "egress"},
			pooled: true, exclude: []string{"worker"},
		},
		{
			name: "QEMU VM takes precedence over template", containers: []string{"sandbox", "vm"},
			vm: "vm", exclude: []string{"vm"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs, pod, snapshot := snapshotFilterFixture(tc.containers...)
			if tc.pooled {
				useSnapshotPool(bs, pod)
			}
			if tc.inject {
				pod.Spec.Containers = append([]corev1.Container{{Name: "proxy"}}, pod.Spec.Containers...)
			}
			if tc.vm != "" {
				useSnapshotQEMU(pod, tc.vm)
			}
			r := newTestSnapshotReconciler(bs, pod, snapshot)
			r.SnapshotRegistry = "registry.internal/snapshots"
			r.SnapshotExcludeContainers = snapshotExcludeSet(tc.exclude...)
			_, err := r.handlePending(context.Background(), snapshot)
			require.NoError(t, err)
			requireSnapshotFilterFailure(t, r, snapshot, fmt.Sprintf("primary workload container %q", tc.exclude[0]))
		})
	}
}

func TestSandboxSnapshotHandlePending_SingleContainerURITemplateAndExistingJob(t *testing.T) {
	ctx := context.Background()
	bs, pod, snapshot := snapshotFilterFixture("sandbox", "egress")
	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	tmpl, err := ParseSnapshotImageURITemplate("{{.Registry}}/{{.SandboxName}}:{{.SnapshotTag}}")
	require.NoError(t, err)
	r.SnapshotImageURITemplate = tmpl
	r.SnapshotExcludeContainers = snapshotExcludeSet("egress")
	_, err = r.handlePending(ctx, snapshot)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
	require.Len(t, snapshot.Status.Containers, 1)
	assert.Equal(t, "registry.internal/snapshots/workload:snap-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snapshot.Status.Containers[0].ImageURI)

	// Changing or clearing exclusions while the commit Job still exists preserves the Job and recorded targets.
	r.SnapshotExcludeContainers = nil
	_, err = r.handlePending(ctx, snapshot)
	require.NoError(t, err)
	_, err = r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, snapshot.Status.Phase)
	require.Len(t, snapshot.Status.Containers, 1)
}

func commitFilteredSnapshot(t *testing.T, bs *sandboxv1alpha1.BatchSandbox, pod *corev1.Pod, snapshot *sandboxv1alpha1.SandboxSnapshot, digest string) {
	t.Helper()
	ctx := context.Background()
	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = snapshotExcludeSet("egress")
	_, err := r.handlePending(ctx, snapshot)
	require.NoError(t, err)
	key := client.ObjectKeyFromObject(snapshot)
	require.NoError(t, r.Get(ctx, key, snapshot))
	require.Len(t, snapshot.Status.Containers, 1)
	require.Equal(t, "sandbox", snapshot.Status.Containers[0].ContainerName)

	job := &batchv1.Job{}
	require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: r.getJobName(snapshot)}, job))
	job.Status.Succeeded = 1
	require.NoError(t, r.Status().Update(ctx, job))
	require.NoError(t, r.Create(ctx, controlledByCommitJob(job, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-pod", Namespace: bs.Namespace, Labels: map[string]string{"job-name": job.Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: commitJobContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Message: fmt.Sprintf(`{"containers":[{"name":"sandbox","digest":%q}]}`, digest),
			}},
		}}},
	})))
	_, err = r.handleCommitting(ctx, snapshot)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, key, snapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, snapshot.Status.Phase)
	require.Equal(t, digest, snapshot.Status.Containers[0].ImageDigest)
}

func TestSandboxSnapshotHandleCommitting_FilteredJobFailureUsesOriginalUID(t *testing.T) {
	ctx := context.Background()
	for _, qemu := range []bool{false, true} {
		t.Run(fmt.Sprintf("qemu=%t", qemu), func(t *testing.T) {
			bs, pod, snapshot := snapshotFilterFixture("vm", "egress")
			if qemu {
				useSnapshotQEMU(pod, "vm")
			}
			r := newTestSnapshotReconciler(bs, pod, snapshot)
			r.SnapshotRegistry = "registry.internal/snapshots"
			r.SnapshotExcludeContainers = snapshotExcludeSet("egress")
			_, err := r.handlePending(ctx, snapshot)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(snapshot), snapshot))
			require.Len(t, snapshot.Status.Containers, 1)
			assert.Equal(t, "vm", snapshot.Status.Containers[0].ContainerName)
			job := &batchv1.Job{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: r.getJobName(snapshot)}, job))
			want := []string{"unpause", pod.Name, pod.Namespace, "vm"}
			if qemu {
				require.Equal(t, sandboxv1alpha1.SandboxSnapshotFormatQEMUV1, snapshot.Status.Format)
				args := job.Spec.Template.Spec.Containers[0].Args
				require.Len(t, args, 3)
				data, err := base64.StdEncoding.DecodeString(args[2])
				require.NoError(t, err)
				var request snapshotcontract.Request
				require.NoError(t, json.Unmarshal(data, &request))
				require.Len(t, request.Containers, 1)
				assert.Equal(t, "vm", request.Containers[0].Name)
				assert.Equal(t, "registry.internal/snapshots/workload-vmstate:snap-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", request.VMStateImageURI)
				want = []string{"recover-qemu", pod.Name, pod.Namespace, "vm", "/run/qemu/qmp.sock", "vm"}
			}
			require.NoError(t, r.Delete(ctx, pod))
			replacement := pod.DeepCopy()
			replacement.ResourceVersion = ""
			replacement.UID = "replacement-uid"
			require.NoError(t, r.Create(ctx, replacement))
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
			require.NoError(t, r.Status().Update(ctx, job))
			_, err = r.handleCommitting(ctx, snapshot)
			require.NoError(t, err)
			unpause := &batchv1.Job{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: r.getUnpauseJobName(snapshot)}, unpause))
			assert.Equal(t, string(pod.UID), imageCommitterEnvValue(unpause, "SOURCE_POD_UID"))
			assert.Equal(t, want, unpause.Spec.Template.Spec.Containers[0].Args)
		})
	}
}

func TestSandboxSnapshotHandlePending_RetriesFilterFailureStatusUpdateError(t *testing.T) {
	bs, pod, snapshot := snapshotFilterFixture("sandbox", "egress")
	r := newTestSnapshotReconciler(bs, pod, snapshot)
	r.SnapshotRegistry = "registry.internal/snapshots"
	r.SnapshotExcludeContainers = snapshotExcludeSet("sandbox")
	live := r.Client
	r.Client = interceptor.NewClient(live.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return fmt.Errorf("transient status update error")
		},
	})
	_, err := r.handlePending(context.Background(), snapshot)
	require.ErrorContains(t, err, "transient status update error")
	r.Client = live
	_, err = r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)
	requireSnapshotFilterFailure(t, r, snapshot, "primary workload")
}

func TestBuildUnpauseJob_AppliesImageCommitterPodTemplateAndFIFOMount(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName: "test-sandbox",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			SourcePodName:  "test-pod",
			SourceNodeName: "node-1",
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry.example.com/test:tag"},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot)
	r.ImageCommitterPodTemplate = &corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      map[string]string{"identity.example/use": "true"},
			Annotations: map[string]string{"example.com/template": "enabled"},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: "snapshot-committer",
			NodeName:           "must-be-overridden",
			RestartPolicy:      corev1.RestartPolicyAlways,
			HostPID:            true,
			Tolerations:        []corev1.Toleration{{Key: "sandbox-node", Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{
				{
					Name:    commitJobContainerName,
					Image:   "must-be-overridden",
					Command: []string{"must-be-overridden"},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
					},
					Env: []corev1.EnvVar{
						{Name: "CONTAINERD_NAMESPACE", Value: "custom-ns"},
						{Name: "CONTAINERD_SOCKET", Value: "/wrong.sock"},
						{Name: "SOURCE_POD_UID", Value: "must-be-overridden"},
					},
				},
				{Name: "audit-sidecar", Image: "example.com/audit:latest"},
			},
		},
	}

	job, err := r.buildUnpauseJob(snapshot, "source-pod-uid")
	require.NoError(t, err)
	require.Len(t, job.Spec.Template.Spec.Containers, 2)

	container := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"/usr/local/bin/image-committer"}, container.Command)
	assert.Equal(t, []string{"unpause", "test-pod", "default", "main"}, container.Args)
	assert.Equal(t, r.imageCommitterImage(), container.Image)
	assert.Contains(t, container.Env, corev1.EnvVar{Name: "CONTAINERD_NAMESPACE", Value: "custom-ns"})
	assert.Contains(t, container.Env, corev1.EnvVar{Name: "CONTAINERD_SOCKET", Value: ContainerdSocketPath})
	assert.Contains(t, container.Env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "source-pod-uid"})
	assert.NotContains(t, container.Env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "must-be-overridden"})
	assert.Equal(t, resource.MustParse("250m"), container.Resources.Requests[corev1.ResourceCPU])
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "containerd-fifo", MountPath: containerdFIFODir})
	assert.Equal(t, "snapshot-committer", job.Spec.Template.Spec.ServiceAccountName)
	assert.Equal(t, "node-1", job.Spec.Template.Spec.NodeName)
	assert.Equal(t, corev1.RestartPolicyNever, job.Spec.Template.Spec.RestartPolicy)
	assert.False(t, job.Spec.Template.Spec.HostPID)
	assert.Equal(t, map[string]string{"identity.example/use": "true"}, job.Spec.Template.Labels)
	assert.Equal(t, map[string]string{"example.com/template": "enabled"}, job.Spec.Template.Annotations)
	assert.Contains(t, job.Spec.Template.Spec.Tolerations, corev1.Toleration{Key: "sandbox-node", Operator: corev1.TolerationOpExists})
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
}

func TestBuildUnpauseJob_QEMURecoveryAppliesTemplateAndPreservesHostPID(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-qemu",
			Namespace: "default",
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName: "test-sandbox",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Format:         sandboxv1alpha1.SandboxSnapshotFormatQEMUV1,
			SourcePodName:  "test-pod",
			SourceNodeName: "node-qemu",
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "vm", ImageURI: "registry.example.com/test:tag"},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot)
	r.ImageCommitterPodTemplate = &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			HostPID:     false,
			Tolerations: []corev1.Toleration{{Key: "qemu-node", Operator: corev1.TolerationOpExists}},
		},
	}

	contract := snapshotcontract.WorkloadContract{
		Provider: snapshotcontract.ProviderQEMU,
		QEMU: &snapshotcontract.QEMUContract{
			ContainerName: "vm",
			QMPSocketPath: "/run/qemu/qmp.sock",
		},
	}
	job, err := r.buildUnpauseJob(snapshot, "qemu-pod-uid", contract)
	require.NoError(t, err)

	container := job.Spec.Template.Spec.Containers[0]
	assert.True(t, job.Spec.Template.Spec.HostPID)
	assert.Contains(t, job.Spec.Template.Spec.Tolerations, corev1.Toleration{Key: "qemu-node", Operator: corev1.TolerationOpExists})
	assert.Equal(t, []string{"recover-qemu", "test-pod", "default", "vm", "/run/qemu/qmp.sock", "vm"}, container.Args)
	assert.Contains(t, container.Env, corev1.EnvVar{Name: "SOURCE_POD_UID", Value: "qemu-pod-uid"})
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "containerd-sock", MountPath: filepath.Dir(ContainerdSocketPath)})
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "containerd-fifo", MountPath: containerdFIFODir})
}

func TestBuildImageCommitterJobs_RejectsDuplicateCommitContainer(t *testing.T) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot-dup",
			Namespace: "default",
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName: "test-sandbox",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			SourcePodName:  "test-pod",
			SourceNodeName: "node-1",
			Containers: []sandboxv1alpha1.ContainerSnapshot{
				{ContainerName: "main", ImageURI: "registry.example.com/test:tag"},
			},
		},
	}

	r := newTestSnapshotReconciler(snapshot)
	r.ImageCommitterPodTemplate = &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: commitJobContainerName, Image: "example.com/first:latest"},
				{Name: commitJobContainerName, Image: "example.com/second:latest"},
			},
		},
	}

	cases := []struct {
		name  string
		build func() (*batchv1.Job, error)
	}{
		{
			name: "buildCommitJob",
			build: func() (*batchv1.Job, error) {
				return r.buildCommitJob(snapshot, "source-pod-uid", "")
			},
		},
		{
			name: "buildUnpauseJob",
			build: func() (*batchv1.Job, error) {
				return r.buildUnpauseJob(snapshot, "source-pod-uid")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, err := tc.build()
			require.Nil(t, job)
			require.Error(t, err)
			assert.Contains(t, err.Error(), fmt.Sprintf("multiple %q containers", commitJobContainerName))
		})
	}
}
