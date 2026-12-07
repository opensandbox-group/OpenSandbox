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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	taskscheduler "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/scheduler"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

func replacementTestSandbox(name string, mutate func(*sandboxv1alpha1.BatchSandbox)) *sandboxv1alpha1.BatchSandbox {
	sbx := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Annotations: map[string]string{
			annoAllocStatusKey: `{"pods":[],"poolRef":"pool","poolUID":"pool-uid"}`,
		}},
		Spec: sandboxv1alpha1.BatchSandboxSpec{TaskTemplate: &sandboxv1alpha1.TaskTemplateSpec{}},
	}
	if mutate != nil {
		mutate(sbx)
	}
	return sbx
}

func TestReplacementCandidates(t *testing.T) {
	recreate := finishedTestPool(t, intstr.FromString("100%"))
	recreate.Spec.AllocatedPodReplacementPolicy = sandboxv1alpha1.AllocatedPodReplacementRecreate
	now := metav1.Now()
	sandboxes := []*sandboxv1alpha1.BatchSandbox{
		replacementTestSandbox("running", nil),
		replacementTestSandbox("deleting", func(s *sandboxv1alpha1.BatchSandbox) {
			s.DeletionTimestamp = &now
			s.Finalizers = []string{"test"}
		}),
		replacementTestSandbox("paused", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePaused
		}),
		replacementTestSandbox("failed", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Status.Conditions = []sandboxv1alpha1.BatchSandboxCondition{{
				Type: sandboxv1alpha1.BatchSandboxConditionPodFailed, Status: sandboxv1alpha1.ConditionTrue, Reason: terminalPodDisruptedReason,
			}}
		}),
		replacementTestSandbox("succeeded", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseSucceed
		}),
		replacementTestSandbox("releasing", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Annotations[annoAllocReleaseKey] = `{"pods":["pod-releasing"]}`
		}),
		replacementTestSandbox("released", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Annotations[annoAllocReleasedKey] = `{"pods":["pod-released"]}`
		}),
		replacementTestSandbox("unreadable", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Annotations[annoAllocReleaseKey] = `{`
		}),
		replacementTestSandbox("taskless", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Spec.TaskTemplate = nil
		}),
		replacementTestSandbox("moved", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Annotations[annoAllocStatusKey] = `{"pods":["pod-moved"],"poolRef":"other-pool"}`
		}),
		replacementTestSandbox("recreated-pool", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Annotations[annoAllocStatusKey] = `{"pods":["pod-recreated-pool"],"poolRef":"pool","poolUID":"old-pool-uid"}`
		}),
		replacementTestSandbox("unverified", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Annotations[annoAllocStatusKey] = `{"pods":["pod-unverified"],"poolRef":"pool"}`
		}),
		replacementTestSandbox("legacy", func(s *sandboxv1alpha1.BatchSandbox) {
			s.Annotations[annoAllocStatusKey] = `{"pods":["pod-legacy"]}`
		}),
	}
	allocation := map[string]string{
		"pod-running":        "running",
		"pod-deleting":       "deleting",
		"pod-paused":         "paused",
		"pod-failed":         "failed",
		"pod-succeeded":      "succeeded",
		"pod-releasing":      "releasing",
		"pod-released":       "released",
		"pod-unreadable":     "unreadable",
		"pod-orphan":         "gone",
		"pod-taskless":       "taskless",
		"pod-moved":          "moved",
		"pod-legacy":         "legacy",
		"pod-recreated-pool": "recreated-pool",
		"pod-unverified":     "unverified",
	}
	missing := []string{"pod-running", "pod-deleting", "pod-paused", "pod-failed", "pod-succeeded", "pod-releasing", "pod-released", "pod-unreadable", "pod-orphan", "pod-taskless", "pod-moved", "pod-legacy", "pod-recreated-pool", "pod-unverified"}

	assert.Equal(t, []string{"pod-running"}, replacementCandidates(recreate, missing, allocation, sandboxes))

	never := finishedTestPool(t, intstr.FromString("100%"))
	assert.Empty(t, replacementCandidates(never, missing, allocation, sandboxes), "the default policy keeps the handback")
}

func TestPinTasksToAllocatedPods(t *testing.T) {
	specs := []*api.Task{{Name: "sbx-0"}, {Name: "sbx-1"}, {Name: "sbx-2"}}
	pinned := pinTasksToAllocatedPods(specs, []string{"pool-a", "pool-b"})
	assert.Equal(t, map[string]string{"sbx-0": "pool-a", "sbx-1": "pool-b"}, pinned)

	assert.True(t, bindingsMatchPinnedPods([]taskscheduler.Task{
		fakeSchedulerTask{name: "sbx-0", podName: "pool-a"},
		fakeSchedulerTask{name: "sbx-1"},
	}, pinned))
	assert.False(t, bindingsMatchPinnedPods([]taskscheduler.Task{
		fakeSchedulerTask{name: "sbx-0", podName: "pool-b"},
		fakeSchedulerTask{name: "sbx-1", podName: "pool-a"},
	}, pinned), "first-free bindings must not be rebound")
	assert.True(t, bindingsMatchPinnedPods([]taskscheduler.Task{
		fakeSchedulerTask{name: "sbx-0", podName: "pool-a"},
		fakeSchedulerTask{name: "sbx-9", podName: "pool-z"},
	}, pinned), "a task left over from a scale-in has no pin and does not disable rebind")
}

func TestApplyPodReplacementDisablesMismatchedBindings(t *testing.T) {
	recorder := record.NewFakeRecorder(5)
	r := &BatchSandboxReconciler{Recorder: recorder}
	sbx := replacementTestSandbox("sbx", func(s *sandboxv1alpha1.BatchSandbox) { s.Spec.PoolRef = "pool" })
	cfg := &taskscheduler.PodReplacement{PinnedPods: map[string]string{"sbx-0": "pool-a"}}

	matching := &replacementRecordingScheduler{recordingTaskScheduler: recordingTaskScheduler{tasks: []taskscheduler.Task{fakeSchedulerTask{name: "sbx-0", podName: "pool-a"}}}}
	r.applyPodReplacement(sbx, matching, cfg)
	assert.Same(t, cfg, matching.replacement)

	mismatched := &replacementRecordingScheduler{recordingTaskScheduler: recordingTaskScheduler{tasks: []taskscheduler.Task{fakeSchedulerTask{name: "sbx-0", podName: "pool-b"}}}, replacement: cfg}
	r.applyPodReplacement(sbx, mismatched, cfg)
	assert.Nil(t, mismatched.replacement)
	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, eventReasonPodReplacementDisabled)
}

type replacementRecordingScheduler struct {
	recordingTaskScheduler
	replacement *taskscheduler.PodReplacement
}

func (s *replacementRecordingScheduler) ListTask() []taskscheduler.Task {
	return s.tasks
}

func (s *replacementRecordingScheduler) SetPodReplacement(cfg *taskscheduler.PodReplacement) {
	s.replacement = cfg
}

// TestScalePoolRecreatesReplacementsFirst checks a deleted allocated Pod is
// recreated under its name before any buffer Pod, within PoolMax.
func TestScalePoolRecreatesReplacementsFirst(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	allocated := stabilityTestPod("pool-b", true, time.Now())
	r := stabilityTestReconciler(t, allocated)
	pool := finishedTestPool(t, intstr.FromString("100%"))
	pool.Spec.CapacitySpec.PoolMax = 2
	pool.Spec.CapacitySpec.BufferMin = 1
	pool.Spec.CapacitySpec.BufferMax = 1

	_, err := r.scalePool(context.Background(), pool, &scaleArgs{
		pods:         []*corev1.Pod{allocated},
		totalPodCnt:  1,
		allocatedCnt: 1, // pool-b; the replacement is not counted as allocated
		replacePods:  []string{"pool-a"},
	})
	require.NoError(t, err)

	var podList corev1.PodList
	require.NoError(t, r.List(context.Background(), &podList))
	names := make([]string, 0, len(podList.Items))
	for _, pod := range podList.Items {
		names = append(names, pod.Name)
	}
	assert.ElementsMatch(t, []string{"pool-a", "pool-b"}, names, "PoolMax leaves room only for the replacement")
}

// TestScalePoolRecreatesReplacementDespiteSurplusIdlePod checks a surplus idle
// Pod neither takes the replacement's place nor survives the scale-in.
func TestScalePoolRecreatesReplacementDespiteSurplusIdlePod(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	allocated := stabilityTestPod("pool-c", true, time.Now())
	idle := stabilityTestPod("pool-b", true, time.Now())
	r := stabilityTestReconciler(t, allocated, idle)
	pool := finishedTestPool(t, intstr.FromString("100%"))

	_, err := r.scalePool(context.Background(), pool, &scaleArgs{
		pods:         []*corev1.Pod{allocated, idle},
		totalPodCnt:  2,
		allocatedCnt: 1,
		idlePods:     []string{"pool-b"},
		replacePods:  []string{"pool-a"},
	})
	require.NoError(t, err)

	var podList corev1.PodList
	require.NoError(t, r.List(context.Background(), &podList))
	names := make([]string, 0, len(podList.Items))
	for _, pod := range podList.Items {
		names = append(names, pod.Name)
	}
	assert.ElementsMatch(t, []string{"pool-a", "pool-c"}, names)
}

// TestScalePoolEvictsIdlePodForDeferredReplacement checks a Pool at PoolMax
// makes room for a replacement instead of keeping an idle Pod in its place.
func TestScalePoolEvictsIdlePodForDeferredReplacement(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	allocated := stabilityTestPod("pool-c", true, time.Now())
	idle := stabilityTestPod("pool-b", true, time.Now())
	r := stabilityTestReconciler(t, allocated, idle)
	pool := finishedTestPool(t, intstr.FromString("100%"))
	pool.Spec.CapacitySpec.PoolMax = 2
	pool.Spec.CapacitySpec.BufferMin = 1
	pool.Spec.CapacitySpec.BufferMax = 1

	_, err := r.scalePool(context.Background(), pool, &scaleArgs{
		pods:         []*corev1.Pod{allocated, idle},
		totalPodCnt:  2,
		allocatedCnt: 1,
		idlePods:     []string{"pool-b"},
		replacePods:  []string{"pool-a"},
	})
	require.NoError(t, err)

	var podList corev1.PodList
	require.NoError(t, r.List(context.Background(), &podList))
	names := make([]string, 0, len(podList.Items))
	for _, pod := range podList.Items {
		names = append(names, pod.Name)
	}
	assert.ElementsMatch(t, []string{"pool-c"}, names, "the idle Pod gives its slot to the replacement")
}

func TestPodReplacementForSkipsAllocationFromAnotherPool(t *testing.T) {
	pool := finishedTestPool(t, intstr.FromString("100%"))
	pool.Spec.AllocatedPodReplacementPolicy = sandboxv1alpha1.AllocatedPodReplacementRecreate
	r := &BatchSandboxReconciler{Client: stabilityTestReconciler(t, pool).Client}
	specs := []*api.Task{{Name: "sbx-0"}}

	for _, tc := range []struct {
		name       string
		allocation string
		wantPinned bool
	}{
		{"same Pool", `{"pods":["pool-a"],"poolRef":"pool","poolUID":"pool-uid"}`, true},
		{"same-name Pool recreated", `{"pods":["pool-a"],"poolRef":"pool","poolUID":"old-pool-uid"}`, false},
		{"record without UID", `{"pods":["pool-a"],"poolRef":"pool"}`, false},
		{"another Pool", `{"pods":["pool-a"],"poolRef":"other-pool"}`, false},
		{"legacy record", `{"pods":["pool-a"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sbx := replacementTestSandbox("sbx", func(s *sandboxv1alpha1.BatchSandbox) {
				s.Spec.PoolRef = "pool"
				s.Annotations[annoAllocStatusKey] = tc.allocation
			})
			cfg, err := r.podReplacementFor(context.Background(), sbx, specs)
			require.NoError(t, err)
			if !tc.wantPinned {
				assert.Nil(t, cfg)
				return
			}
			require.NotNil(t, cfg)
			assert.Equal(t, map[string]string{"sbx-0": "pool-a"}, cfg.PinnedPods)
		})
	}
}

func TestCreatePoolPodToleratesExistingReplacementName(t *testing.T) {
	poolScaleExpectations = expectations.NewScaleExpectations()
	t.Cleanup(func() { poolScaleExpectations = expectations.NewScaleExpectations() })

	pool := finishedTestPool(t, intstr.FromString("100%"))
	owned := stabilityTestPod("pool-a", true, time.Now())
	owned.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(pool, sandboxv1alpha1.GroupVersion.WithKind("Pool"))}
	foreign := stabilityTestPod("pool-x", true, time.Now())
	r := stabilityTestReconciler(t, owned, foreign)
	r.APIReader = r.Client
	recorder := record.NewFakeRecorder(5)
	r.Recorder = recorder

	require.NoError(t, r.createPoolPod(context.Background(), pool, "rev", "pool-a"))
	assert.Empty(t, recorder.Events, "the cache lagged behind our own create")

	require.NoError(t, r.createPoolPod(context.Background(), pool, "rev", "pool-x"))
	require.Len(t, recorder.Events, 1)
	event := <-recorder.Events
	assert.True(t, strings.Contains(event, eventReasonFailedCreate) && strings.Contains(event, "pool-x"), event)

	var pod corev1.Pod
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "pool-x"}, &pod))
	assert.Empty(t, pod.OwnerReferences, "a foreign Pod is left alone")
}

func TestScheduleTasksCountsAwaitingTaskAsPending(t *testing.T) {
	r := &BatchSandboxReconciler{}
	tSch := &recordingTaskScheduler{tasks: []taskscheduler.Task{
		fakeSchedulerTask{name: "sbx-0", podName: "pool-a", state: taskscheduler.RunningTaskState, awaiting: true},
		fakeSchedulerTask{name: "sbx-1", podName: "pool-b", state: taskscheduler.RunningTaskState},
	}}

	result, err := r.scheduleTasks(context.Background(), tSch, replacementTestSandbox("sbx", nil))

	require.NoError(t, err)
	assert.Equal(t, int32(1), result.Pending, "a task waiting for its replacement Pod is not running")
	assert.Equal(t, int32(1), result.Running)
}

func TestRecreatesAllocatedPodsRequiresDeleteRecycling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		recycle *sandboxv1alpha1.RecycleStrategy
		want    bool
	}{
		{"omitted recycle strategy", nil, true},
		{"empty type", &sandboxv1alpha1.RecycleStrategy{}, true},
		{"Delete", &sandboxv1alpha1.RecycleStrategy{Type: sandboxv1alpha1.RecycleTypeDelete}, true},
		{"Restart", &sandboxv1alpha1.RecycleStrategy{Type: sandboxv1alpha1.RecycleTypeRestart}, false},
		{"Noop", &sandboxv1alpha1.RecycleStrategy{Type: sandboxv1alpha1.RecycleTypeNoop}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := finishedTestPool(t, intstr.FromString("100%"))
			pool.Spec.AllocatedPodReplacementPolicy = sandboxv1alpha1.AllocatedPodReplacementRecreate
			pool.Spec.RecycleStrategy = tc.recycle
			assert.Equal(t, tc.want, recreatesAllocatedPods(pool))
			candidates := replacementCandidates(pool, []string{"pod-a"}, map[string]string{"pod-a": "sbx"},
				[]*sandboxv1alpha1.BatchSandbox{replacementTestSandbox("sbx", nil)})
			assert.Equal(t, tc.want, len(candidates) == 1)
		})
	}
}
