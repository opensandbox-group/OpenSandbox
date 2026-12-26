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

package scheduler

import (
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

func terminalTestPod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)},
		Status: corev1.PodStatus{Phase: phase, PodIP: "192.0.2." + name[len(name)-1:],
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func terminalTestTasks(names ...string) []*api.Task {
	tasks := make([]*api.Task, 0, len(names))
	for _, name := range names {
		tasks = append(tasks, &api.Task{Name: name, Process: &api.Process{Command: []string{"sleep", "3600"}}})
	}
	return tasks
}

// A recorded Pod that no longer exists cannot report its task on recovery.
func TestRecoveryReleasesTaskBoundToDeletedPod(t *testing.T) {
	sch, err := newTaskScheduler("ns/sbx", terminalTestTasks("sbx-0"), nil,
		sandboxv1alpha1.TaskResourcePolicyRetain, map[string]string{"sbx-0": "pod-0"}, testLogger)
	require.NoError(t, err)

	task := sch.taskNodeByNameIndex["sbx-0"]
	require.True(t, task.IsResourceReleased())
	require.Equal(t, FailedTaskState, task.GetState())
}

// Only the task recorded against the dead Pod is failed.
func TestRecoveryReleasesOnlyTheTaskOnTheDeadPod(t *testing.T) {
	live, dead := terminalTestPod("pod-1", corev1.PodRunning), terminalTestPod("pod-0", corev1.PodFailed)
	collector := NewMocktaskStatusCollector(gomock.NewController(t))
	collector.EXPECT().Collect(gomock.Any(), []string{live.Status.PodIP}).Return(map[string]*api.Task{
		live.Status.PodIP: {Name: "sbx-0", ProcessStatus: &api.ProcessStatus{Running: &api.Running{}}},
	}, nil)
	sch := &defaultTaskScheduler{allPods: []*corev1.Pod{dead, live}, taskStatusCollector: collector, logger: testLogger}
	sch.taskNodes, _ = initTaskNodes(terminalTestTasks("sbx-0", "sbx-1"))
	sch.taskNodeByNameIndex = indexByName(sch.taskNodes)

	require.NoError(t, sch.recover(map[string]string{"sbx-0": "pod-1", "sbx-1": "pod-0"}))

	onLive, onDead := sch.taskNodeByNameIndex["sbx-0"], sch.taskNodeByNameIndex["sbx-1"]
	require.Equal(t, RunningTaskState, onLive.GetState())
	require.False(t, onLive.IsResourceReleased())
	require.Equal(t, FailedTaskState, onDead.GetState())
	require.True(t, onDead.IsResourceReleased())
}

// A task released during recovery must not take a free Pod from a pending one.
func TestRecoveredReleasedTaskIsNotReassigned(t *testing.T) {
	free := terminalTestPod("pod-2", corev1.PodRunning)
	collector := NewMocktaskStatusCollector(gomock.NewController(t))
	collector.EXPECT().Collect(gomock.Any(), []string{free.Status.PodIP}).Return(map[string]*api.Task{free.Status.PodIP: nil}, nil)
	sch := &defaultTaskScheduler{allPods: []*corev1.Pod{free}, taskStatusCollector: collector, logger: testLogger}
	sch.taskNodes, _ = initTaskNodes(terminalTestTasks("sbx-0", "sbx-1"))
	sch.taskNodeByNameIndex = indexByName(sch.taskNodes)
	require.NoError(t, sch.recover(map[string]string{"sbx-0": "pod-0"}))

	sch.refreshFreePods()
	assignTaskNodes(sch.taskNodes, sch.freePods, testLogger)

	require.Equal(t, "pod-0", sch.taskNodeByNameIndex["sbx-0"].PodName)
	require.Equal(t, "pod-2", sch.taskNodeByNameIndex["sbx-1"].PodName)
}
