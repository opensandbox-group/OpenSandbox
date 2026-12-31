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
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
)

func readySandboxPod(name string, uid types.UID) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       uid,
		},
		Spec: corev1.PodSpec{
			NodeName:      "node-1",
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers:    []corev1.Container{{Name: "main", Image: "sandbox:test"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.0.0.10",
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "main",
				Ready: true,
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{},
				},
			}},
		},
	}
}

func crashLoopPod(name string, uid types.UID) *corev1.Pod {
	pod := readySandboxPod(name, uid)
	pod.Status.Conditions = []corev1.PodCondition{{
		Type:   corev1.PodReady,
		Status: corev1.ConditionFalse,
	}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "main",
		State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{
				Reason:  "CrashLoopBackOff",
				Message: "back-off restarting failed container",
			},
		},
	}}
	return pod
}

func terminalFailedPod(name string, uid types.UID) *corev1.Pod {
	pod := readySandboxPod(name, uid)
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	pod.Status.Phase = corev1.PodFailed
	pod.Status.Conditions = nil
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "main",
		State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 1,
				Reason:   "Error",
			},
		},
	}}
	return pod
}

func TestBuildRuntimeView_RecoversSamePodAfterSteadyFailure(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "steady-recovery", Namespace: "default", Generation: 1},
		Status:     sandboxv1alpha1.BatchSandboxStatus{Phase: sandboxv1alpha1.BatchSandboxPhaseSucceed},
	}

	failedView := buildRuntimeView(bs, []*corev1.Pod{crashLoopPod("sbx-0", "uid-1")})
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, failedView.status.Phase)
	assert.Equal(t, []string{"uid-1"}, failedView.status.FailedPodUIDs)
	assert.True(t, hasTrueBatchSandboxCondition(failedView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionPodFailed))

	bs.Status = *failedView.status
	recoveredView := buildRuntimeView(bs, []*corev1.Pod{readySandboxPod("sbx-0", "uid-1")})
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, recoveredView.status.Phase)
	assert.Nil(t, recoveredView.status.FailedPodUIDs)
	assert.False(t, hasTrueBatchSandboxCondition(recoveredView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionPodFailed))
	assert.True(t, hasTrueBatchSandboxCondition(recoveredView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionReady))
}

func TestBuildRuntimeView_RecoversSamePodAfterTerminalDetectorFailure(t *testing.T) {
	for _, initialPhase := range []sandboxv1alpha1.BatchSandboxPhase{
		"",
		sandboxv1alpha1.BatchSandboxPhasePending,
	} {
		name := string(initialPhase)
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "terminal-recovery", Namespace: "default", Generation: 1},
				Status:     sandboxv1alpha1.BatchSandboxStatus{Phase: initialPhase},
			}

			failedView := buildRuntimeView(bs, []*corev1.Pod{terminalFailedPod("sbx-0", "uid-term-1")})
			require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, failedView.status.Phase)
			assert.Equal(t, []string{"uid-term-1"}, failedView.status.FailedPodUIDs)
			assert.True(t, hasTrueBatchSandboxCondition(failedView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionPodFailed))

			bs.Status = *failedView.status
			recoveredView := buildRuntimeView(bs, []*corev1.Pod{readySandboxPod("sbx-0", "uid-term-1")})
			assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, recoveredView.status.Phase)
			assert.Nil(t, recoveredView.status.FailedPodUIDs)
			assert.False(t, hasTrueBatchSandboxCondition(recoveredView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionPodFailed))
			assert.True(t, hasTrueBatchSandboxCondition(recoveredView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionReady))
		})
	}
}

func TestBuildRuntimeView_RejectsRecoveryForReplacementPodWithSameName(t *testing.T) {
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "replacement-pod", Namespace: "default", Generation: 1},
		Status:     sandboxv1alpha1.BatchSandboxStatus{Phase: sandboxv1alpha1.BatchSandboxPhaseSucceed},
	}

	failedView := buildRuntimeView(bs, []*corev1.Pod{crashLoopPod("sbx-0", "uid-original")})
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, failedView.status.Phase)
	require.Equal(t, []string{"uid-original"}, failedView.status.FailedPodUIDs)

	bs.Status = *failedView.status
	replacementView := buildRuntimeView(bs, []*corev1.Pod{readySandboxPod("sbx-0", "uid-replacement")})
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, replacementView.status.Phase)
	assert.Equal(t, []string{"uid-original"}, replacementView.status.FailedPodUIDs)
	assert.True(t, hasTrueBatchSandboxCondition(replacementView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionPodFailed))
}

func TestBuildRuntimeView_MultiReplicaRecoveryAndIncrementalFailure(t *testing.T) {
	t.Run("requires every recorded failed UID to recover", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "multi-replica", Namespace: "default", Generation: 1},
			Status:     sandboxv1alpha1.BatchSandboxStatus{Phase: sandboxv1alpha1.BatchSandboxPhaseSucceed},
		}

		failedView := buildRuntimeView(bs, []*corev1.Pod{
			crashLoopPod("sbx-1", "uid-b"),
			crashLoopPod("sbx-0", "uid-a"),
		})
		require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, failedView.status.Phase)
		assert.Equal(t, []string{"uid-a", "uid-b"}, failedView.status.FailedPodUIDs)

		// Only uid-a recovers while uid-b is missing or replaced.
		bs.Status = *failedView.status
		partialView := buildRuntimeView(bs, []*corev1.Pod{
			readySandboxPod("sbx-0", "uid-a"),
			readySandboxPod("sbx-1", "uid-b-replacement"),
		})
		assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, partialView.status.Phase)
		assert.Equal(t, []string{"uid-a", "uid-b"}, partialView.status.FailedPodUIDs)

		// Once both original UIDs are Running and Ready, the sandbox recovers.
		fullView := buildRuntimeView(bs, []*corev1.Pod{
			readySandboxPod("sbx-0", "uid-a"),
			readySandboxPod("sbx-1", "uid-b"),
		})
		assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, fullView.status.Phase)
		assert.Nil(t, fullView.status.FailedPodUIDs)
		assert.False(t, hasTrueBatchSandboxCondition(fullView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionPodFailed))
	})

	t.Run("tracks additional failing UID observed while already Failed", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "incremental-failure", Namespace: "default", Generation: 1},
			Status:     sandboxv1alpha1.BatchSandboxStatus{Phase: sandboxv1alpha1.BatchSandboxPhaseSucceed},
		}

		firstFailure := buildRuntimeView(bs, []*corev1.Pod{
			crashLoopPod("sbx-0", "uid-a"),
			readySandboxPod("sbx-1", "uid-b"),
		})
		require.Equal(t, []string{"uid-a"}, firstFailure.status.FailedPodUIDs)

		bs.Status = *firstFailure.status
		secondFailure := buildRuntimeView(bs, []*corev1.Pod{
			crashLoopPod("sbx-0", "uid-a"),
			crashLoopPod("sbx-1", "uid-b"),
		})
		require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, secondFailure.status.Phase)
		assert.Equal(t, []string{"uid-a", "uid-b"}, secondFailure.status.FailedPodUIDs)

		bs.Status = *secondFailure.status
		replacedSecond := buildRuntimeView(bs, []*corev1.Pod{
			readySandboxPod("sbx-0", "uid-a"),
			readySandboxPod("sbx-1", "uid-b-new"),
		})
		assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, replacedSecond.status.Phase)
	})
}

func TestBuildRuntimeView_RejectsRecoveryForUnhealthyOrIncompletePod(t *testing.T) {
	now := metav1.Now()

	tests := []struct {
		name string
		pod  func() *corev1.Pod
	}{
		{
			name: "deleting pod",
			pod: func() *corev1.Pod {
				p := readySandboxPod("sbx-0", "uid-1")
				p.DeletionTimestamp = &now
				return p
			},
		},
		{
			name: "empty spec containers",
			pod: func() *corev1.Pod {
				p := readySandboxPod("sbx-0", "uid-1")
				p.Spec.Containers = nil
				return p
			},
		},
		{
			name: "missing main container status",
			pod: func() *corev1.Pod {
				p := readySandboxPod("sbx-0", "uid-1")
				p.Status.ContainerStatuses = nil
				return p
			},
		},
		{
			name: "only sidecar container running",
			pod: func() *corev1.Pod {
				p := readySandboxPod("sbx-0", "uid-1")
				p.Spec.Containers = []corev1.Container{
					{Name: "main", Image: "sandbox:test"},
					{Name: "egress", Image: "egress:test"},
				}
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name:  "egress",
					Ready: true,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}}
				return p
			},
		},
		{
			name: "main container waiting despite ready condition",
			pod: func() *corev1.Pod {
				p := readySandboxPod("sbx-0", "uid-1")
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name:  "main",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}},
				}}
				return p
			},
		},
		{
			name: "main container cleanly terminated does not become Completed",
			pod: func() *corev1.Pod {
				p := readySandboxPod("sbx-0", "uid-1")
				p.Spec.RestartPolicy = corev1.RestartPolicyNever
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name:  "main",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
				}}
				return p
			},
		},
		{
			name: "pod not ready",
			pod: func() *corev1.Pod {
				p := readySandboxPod("sbx-0", "uid-1")
				p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
				return p
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "unhealthy-pod", Namespace: "default", Generation: 1},
				Status: sandboxv1alpha1.BatchSandboxStatus{
					Phase:         sandboxv1alpha1.BatchSandboxPhaseFailed,
					FailedPodUIDs: []string{"uid-1"},
					Conditions: []sandboxv1alpha1.BatchSandboxCondition{{
						Type:   sandboxv1alpha1.BatchSandboxConditionPodFailed,
						Status: sandboxv1alpha1.ConditionTrue,
						Reason: "CrashLoopBackOff",
					}},
				},
			}

			view := buildRuntimeView(bs, []*corev1.Pod{tt.pod()})
			assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, view.status.Phase)
			assert.Equal(t, []string{"uid-1"}, view.status.FailedPodUIDs)
			assert.True(t, hasTrueBatchSandboxCondition(view.status.Conditions, sandboxv1alpha1.BatchSandboxConditionPodFailed))
		})
	}
}

func TestBuildRuntimeView_ResumeFailureRemainsTerminal(t *testing.T) {
	t.Run("resuming phase clears provenance and stays terminal", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "resume-failed", Namespace: "default", Generation: 2},
			Spec:       sandboxv1alpha1.BatchSandboxSpec{Pause: ptr.To(false)},
			Status: sandboxv1alpha1.BatchSandboxStatus{
				Phase:                   sandboxv1alpha1.BatchSandboxPhaseResuming,
				PauseObservedGeneration: 2,
				FailedPodUIDs:           []string{"stale-uid"},
			},
		}

		failedView := buildRuntimeView(bs, []*corev1.Pod{crashLoopPod("sbx-0", "uid-resume")})
		require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, failedView.status.Phase)
		assert.Nil(t, failedView.status.FailedPodUIDs)
		assert.True(t, hasTrueBatchSandboxCondition(failedView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed))

		// Subsequent reconcile while still failing must NOT repopulate FailedPodUIDs.
		bs.Status = *failedView.status
		stillFailedView := buildRuntimeView(bs, []*corev1.Pod{crashLoopPod("sbx-0", "uid-resume")})
		assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, stillFailedView.status.Phase)
		assert.Nil(t, stillFailedView.status.FailedPodUIDs)

		// Even if the exact same Pod UID later becomes Running and Ready, resume failure stays terminal.
		bs.Status = *stillFailedView.status
		afterReadyView := buildRuntimeView(bs, []*corev1.Pod{readySandboxPod("sbx-0", "uid-resume")})
		assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, afterReadyView.status.Phase)
		assert.Nil(t, afterReadyView.status.FailedPodUIDs)
		assert.True(t, hasTrueBatchSandboxCondition(afterReadyView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed))
	})

	t.Run("resume in flight under informer lag stays terminal", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "resume-lag", Namespace: "default", Generation: 4},
			Spec:       sandboxv1alpha1.BatchSandboxSpec{Pause: ptr.To(false)},
			Status: sandboxv1alpha1.BatchSandboxStatus{
				Phase:                   sandboxv1alpha1.BatchSandboxPhaseSucceed,
				PauseObservedGeneration: 3,
			},
		}

		failedView := buildRuntimeView(bs, []*corev1.Pod{crashLoopPod("sbx-0", "uid-lag")})
		require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, failedView.status.Phase)
		assert.Nil(t, failedView.status.FailedPodUIDs)
		assert.True(t, hasTrueBatchSandboxCondition(failedView.status.Conditions, sandboxv1alpha1.BatchSandboxConditionResumeFailed))

		bs.Status = *failedView.status
		afterReadyView := buildRuntimeView(bs, []*corev1.Pod{readySandboxPod("sbx-0", "uid-lag")})
		assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, afterReadyView.status.Phase)
		assert.Nil(t, afterReadyView.status.FailedPodUIDs)
	})

	t.Run("ResumeFailed condition blocks recovery even if FailedPodUIDs is populated", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "resume-defense", Namespace: "default", Generation: 2},
			Status: sandboxv1alpha1.BatchSandboxStatus{
				Phase:         sandboxv1alpha1.BatchSandboxPhaseFailed,
				FailedPodUIDs: []string{"uid-1"},
				Conditions: []sandboxv1alpha1.BatchSandboxCondition{
					{Type: sandboxv1alpha1.BatchSandboxConditionPodFailed, Status: sandboxv1alpha1.ConditionTrue, Reason: "CrashLoopBackOff"},
					{Type: sandboxv1alpha1.BatchSandboxConditionResumeFailed, Status: sandboxv1alpha1.ConditionTrue, Reason: "CrashLoopBackOff"},
				},
			},
		}

		view := buildRuntimeView(bs, []*corev1.Pod{readySandboxPod("sbx-0", "uid-1")})
		assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, view.status.Phase)
	})
}

func TestBuildRuntimeView_LegacyAndUnidentifiedFailuresRemainTerminal(t *testing.T) {
	t.Run("legacy failure without FailedPodUIDs", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "legacy-failed", Namespace: "default", Generation: 1},
			Status: sandboxv1alpha1.BatchSandboxStatus{
				Phase: sandboxv1alpha1.BatchSandboxPhaseFailed,
				Conditions: []sandboxv1alpha1.BatchSandboxCondition{{
					Type:   sandboxv1alpha1.BatchSandboxConditionPodFailed,
					Status: sandboxv1alpha1.ConditionTrue,
					Reason: "CrashLoopBackOff",
				}},
			},
		}

		view := buildRuntimeView(bs, []*corev1.Pod{readySandboxPod("sbx-0", "uid-1")})
		assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, view.status.Phase)
	})

	t.Run("failing pod without UID records no provenance", func(t *testing.T) {
		bs := &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "no-uid-failed", Namespace: "default", Generation: 1},
			Status:     sandboxv1alpha1.BatchSandboxStatus{Phase: sandboxv1alpha1.BatchSandboxPhaseSucceed},
		}

		failedView := buildRuntimeView(bs, []*corev1.Pod{crashLoopPod("sbx-0", "")})
		require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, failedView.status.Phase)
		assert.Nil(t, failedView.status.FailedPodUIDs)
	})
}

func TestUpdateStatus_ClearsFailedPodUIDsWithExplicitNullInEnvtest(t *testing.T) {
	testEnvironment := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
	}
	config, err := testEnvironment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, testEnvironment.Stop()) })

	apiClient, err := client.NewWithWatch(config, client.Options{Scheme: testscheme})
	require.NoError(t, err)
	ctx := context.Background()

	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "failed-uid-clear-"}}
	require.NoError(t, apiClient.Create(ctx, namespace))
	t.Cleanup(func() { require.NoError(t, apiClient.Delete(ctx, namespace)) })

	for _, tc := range []struct {
		name              string
		desiredFailedUIDs []string
		viaPersistRuntime bool
	}{
		{name: "nil-slice", desiredFailedUIDs: nil},
		{name: "empty-slice", desiredFailedUIDs: []string{}},
		{name: "persist-runtime-recovery", viaPersistRuntime: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs := &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      tc.name,
					Namespace: namespace.Name,
				},
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					Replicas: ptr.To(int32(1)),
				},
			}
			require.NoError(t, apiClient.Create(ctx, bs))

			pauseFailed := sandboxv1alpha1.BatchSandboxCondition{
				Type:    sandboxv1alpha1.BatchSandboxConditionPauseFailed,
				Status:  sandboxv1alpha1.ConditionTrue,
				Reason:  "SnapshotFailed",
				Message: "previous pause failed",
			}
			bs.Status = sandboxv1alpha1.BatchSandboxStatus{
				ObservedGeneration:      bs.Generation,
				PauseObservedGeneration: bs.Generation,
				Replicas:                1,
				Allocated:               1,
				Ready:                   0,
				Phase:                   sandboxv1alpha1.BatchSandboxPhaseFailed,
				FailedPodUIDs:           []string{"uid-persisted-1"},
				Conditions: []sandboxv1alpha1.BatchSandboxCondition{
					{
						Type:   sandboxv1alpha1.BatchSandboxConditionPodFailed,
						Status: sandboxv1alpha1.ConditionTrue,
						Reason: "CrashLoopBackOff",
					},
					pauseFailed,
				},
			}
			require.NoError(t, apiClient.Status().Update(ctx, bs))

			// Verify CRD schema persisted failedPodUIDs server-side.
			stored := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(bs), stored))
			require.Equal(t, []string{"uid-persisted-1"}, stored.Status.FailedPodUIDs)

			var capturedPatch []byte
			intercepted := interceptor.NewClient(apiClient, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if subResourceName == "status" {
						data, dataErr := patch.Data(obj)
						require.NoError(t, dataErr)
						capturedPatch = append([]byte(nil), data...)
					}
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			})
			r := &BatchSandboxReconciler{
				Client:              intercepted,
				StatusRVExpectation: expectations.NewResourceVersionExpectation(),
			}

			if tc.viaPersistRuntime {
				view := buildRuntimeView(stored, []*corev1.Pod{readySandboxPod("sbx-0", "uid-persisted-1")})
				require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, view.status.Phase)
				require.Nil(t, view.status.FailedPodUIDs)
				_, errs := r.persistRuntimeView(ctx, stored, view)
				require.Empty(t, errs)
			} else {
				desired := stored.Status.DeepCopy()
				desired.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
				desired.Ready = 1
				desired.FailedPodUIDs = tc.desiredFailedUIDs
				setConditionInStatus(desired, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionFalse, "", "")
				applyBatchSandboxPhaseConditions(desired)
				require.NoError(t, r.updateStatus(ctx, stored, desired))
			}

			// Verify the raw JSON merge patch explicitly contains `"failedPodUIDs": null`.
			require.NotEmpty(t, capturedPatch)
			var payload map[string]any
			require.NoError(t, json.Unmarshal(capturedPatch, &payload))
			statusObj, ok := payload["status"].(map[string]any)
			require.True(t, ok, "patch must include status object: %s", string(capturedPatch))
			rawUIDs, exists := statusObj["failedPodUIDs"]
			assert.True(t, exists, "merge patch must explicitly include failedPodUIDs key: %s", string(capturedPatch))
			assert.Nil(t, rawUIDs, "merge patch must set failedPodUIDs to JSON null: %s", string(capturedPatch))

			// Verify server-side apiserver state actually removed failedPodUIDs and preserved other status fields.
			latest := &sandboxv1alpha1.BatchSandbox{}
			require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(bs), latest))
			assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, latest.Status.Phase)
			assert.Equal(t, int32(1), latest.Status.Ready)
			assert.Equal(t, stored.Generation, latest.Status.ObservedGeneration)
			assert.Equal(t, stored.Generation, latest.Status.PauseObservedGeneration)
			assert.Nil(t, latest.Status.FailedPodUIDs)
			assert.False(t, hasTrueBatchSandboxCondition(latest.Status.Conditions, sandboxv1alpha1.BatchSandboxConditionPodFailed))
			assert.Contains(t, latest.Status.Conditions, pauseFailed)
		})
	}
}
