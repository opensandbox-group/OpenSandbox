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
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

// mockLogger is a simple logger implementation for testing
type mockLogger struct{}

func (m mockLogger) Init(info logr.RuntimeInfo)                                {}
func (m mockLogger) Info(level int, msg string, keysAndValues ...interface{})  {}
func (m mockLogger) Error(err error, msg string, keysAndValues ...interface{}) {}
func (m mockLogger) Enabled(level int) bool                                    { return false }
func (m mockLogger) WithValues(keysAndValues ...interface{}) logr.LogSink      { return m }
func (m mockLogger) WithName(name string) logr.LogSink                         { return m }

var testLogger = logr.New(mockLogger{})

type deadlineRecordingTaskClient struct {
	hasDeadline bool
	deadline    time.Time
}

func (c *deadlineRecordingTaskClient) Set(ctx context.Context, task *api.Task) (*api.Task, error) {
	c.deadline, c.hasDeadline = ctx.Deadline()
	return task, nil
}

func (c *deadlineRecordingTaskClient) Get(context.Context) (*api.Task, error) {
	return nil, nil
}

func TestSetTaskUsesPreStartHookTimeoutForDeadline(t *testing.T) {
	timeoutSeconds := int64(30)
	client := &deadlineRecordingTaskClient{}

	_, err := setTask(client, &api.Task{
		Name: "slow-prestart",
		Process: &api.Process{
			Command: []string{"echo", "main"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"sleep", "20"},
					},
					TimeoutSeconds: &timeoutSeconds,
				},
			},
		},
	}, testLogger)

	if err != nil {
		t.Fatalf("setTask returned error: %v", err)
	}
	if !client.hasDeadline {
		t.Fatal("setTask should pass a deadline-bound context")
	}
	if remaining := time.Until(client.deadline); remaining < 25*time.Second {
		t.Fatalf("setTask deadline = %v from now, want at least the preStart hook timeout", remaining)
	}
}

func TestSetTaskUsesFallbackDeadlineWhenPreStartHookHasNoTimeout(t *testing.T) {
	client := &deadlineRecordingTaskClient{}

	_, err := setTask(client, &api.Task{
		Name: "unbounded-prestart",
		Process: &api.Process{
			Command: []string{"echo", "main"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"sleep", "20"},
					},
				},
			},
		},
	}, testLogger)

	if err != nil {
		t.Fatalf("setTask returned error: %v", err)
	}
	if !client.hasDeadline {
		t.Fatalf("setTask should apply a fallback deadline to an unbounded preStart hook")
	}
	if remaining := time.Until(client.deadline); remaining < 30*time.Minute-defaultTimeout {
		t.Fatalf("setTask deadline = %v from now, want the fallback preStart timeout", remaining)
	}
}

func Test_scheduleSingleTaskNode(t *testing.T) {
	ctl := gomock.NewController(t)
	defer ctl.Finish()
	mockTimeNow := time.Now()
	o := timeNow
	timeNow = func() time.Time {
		return mockTimeNow
	}
	defer func() {
		timeNow = o
	}()
	type args struct {
		tNode             *taskNode
		taskClientCreator func(endpoint string) taskClient
	}
	tests := []struct {
		name           string
		args           args
		expectTaskNode *taskNode
	}{
		{
			name: "pending task node, deleting ",
			args: args{
				tNode: &taskNode{
					ObjectMeta: v1.ObjectMeta{
						Name:              "test-batch-sandbox-0",
						DeletionTimestamp: &metav1.Time{Time: mockTimeNow},
					},
				},
			},
			expectTaskNode: &taskNode{
				ObjectMeta: v1.ObjectMeta{
					Name:              "test-batch-sandbox-0",
					DeletionTimestamp: &metav1.Time{Time: mockTimeNow},
				},
				sState:              stateReleased,
				sStateLastTransTime: &mockTimeNow,
			},
		},
		{
			name: "assigned task node, task state=Running, deleting; setTask(nil)",
			args: args{
				tNode: &taskNode{
					ObjectMeta: v1.ObjectMeta{
						Name:              "test-batch-sandbox-0",
						DeletionTimestamp: &metav1.Time{Time: mockTimeNow},
					},
					IP: "1.2.3.4",
					Status: &api.Task{
						ProcessStatus: &api.ProcessStatus{
							Running: &api.Running{
								StartedAt: metav1.NewTime(mockTimeNow),
							},
						},
					},
					tState: RunningTaskState,
				},
				taskClientCreator: func(endpoint string) taskClient {
					mock := NewMocktaskClient(ctl)
					mock.EXPECT().Set(gomock.Any(), nil).Return(nil, nil).Times(1)
					return mock
				},
			},
			expectTaskNode: &taskNode{
				ObjectMeta: v1.ObjectMeta{
					Name:              "test-batch-sandbox-0",
					DeletionTimestamp: &metav1.Time{Time: mockTimeNow},
				},
				IP: "1.2.3.4",
				Status: &api.Task{
					ProcessStatus: &api.ProcessStatus{
						Running: &api.Running{
							StartedAt: metav1.NewTime(mockTimeNow),
						},
					},
				},
				tState:              RunningTaskState,
				sState:              stateReleasing,
				sStateLastTransTime: &mockTimeNow,
			},
		},
		{
			name: "assigned task node, task state=Running; setTask(task)",
			args: args{
				tNode: &taskNode{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-batch-sandbox-0",
					},
					IP: "1.2.3.4",
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"hello"},
						},
					},
					Status: &api.Task{
						ProcessStatus: &api.ProcessStatus{
							Running: &api.Running{
								StartedAt: metav1.NewTime(mockTimeNow),
							},
						},
					},
					tState: RunningTaskState,
				},
				taskClientCreator: func(endpoint string) taskClient {
					mock := NewMocktaskClient(ctl)
					mock.EXPECT().Set(gomock.Any(), &api.Task{
						Name: "test-batch-sandbox-0",
						Process: &api.Process{
							Command: []string{"hello"},
						},
					}).Return(nil, nil).Times(1)
					return mock
				},
			},
			expectTaskNode: &taskNode{
				ObjectMeta: v1.ObjectMeta{
					Name: "test-batch-sandbox-0",
				},
				IP: "1.2.3.4",
				Spec: taskSpec{
					Process: &api.Process{
						Command: []string{"hello"},
					},
				},
				Status: &api.Task{
					ProcessStatus: &api.ProcessStatus{
						Running: &api.Running{
							StartedAt: metav1.NewTime(mockTimeNow),
						},
					},
				},
				tState: RunningTaskState,
			},
		},
		{
			name: "assigned task node, task state=Succeed, endpoint return nil task; sState trans from releasing -> released ",
			args: args{
				tNode: &taskNode{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-batch-sandbox-0",
					},
					IP: "1.2.3.4",
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"hello"},
						},
					},
					Status: nil,
					tState: SucceedTaskState,
					sState: stateReleasing,
				},
			},
			expectTaskNode: &taskNode{
				ObjectMeta: v1.ObjectMeta{
					Name: "test-batch-sandbox-0",
				},
				IP: "1.2.3.4",
				Spec: taskSpec{
					Process: &api.Process{
						Command: []string{"hello"},
					},
				},
				Status:              nil,
				tState:              SucceedTaskState,
				sState:              stateReleased,
				sStateLastTransTime: &mockTimeNow,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheduleSingleTaskNode(tt.args.tNode, tt.args.taskClientCreator, "", testLogger)
			if !reflect.DeepEqual(tt.expectTaskNode, tt.args.tNode) {
				t.Errorf("scheduleSingleTaskNode, want %+v, got %+v", tt.expectTaskNode, tt.args.tNode)
			}
		})
	}
}

func Test_assignTaskNodes(t *testing.T) {
	type args struct {
		taskNodes []*taskNode
		freePods  []*corev1.Pod
	}
	tests := []struct {
		name            string
		args            args
		want            []*corev1.Pod
		expectTaskNodes []*taskNode
	}{
		{
			name: "empty free pods, no assignment",
			args: args{
				taskNodes: []*taskNode{
					{
						ObjectMeta: v1.ObjectMeta{Name: "test-0"},
					},
				},
			},
			expectTaskNodes: []*taskNode{
				{
					ObjectMeta: v1.ObjectMeta{Name: "test-0"},
				},
			},
		},
		{
			name: "free pods, assign",
			args: args{
				taskNodes: []*taskNode{
					{
						ObjectMeta: v1.ObjectMeta{Name: "test-0"},
					},
				},
				freePods: []*corev1.Pod{
					{
						ObjectMeta: v1.ObjectMeta{Name: "pod-hello-world"},
						Status:     corev1.PodStatus{PodIP: "1.2.3.4"},
					},
				},
			},
			want: []*corev1.Pod{},
			expectTaskNodes: []*taskNode{
				{
					ObjectMeta:    v1.ObjectMeta{Name: "test-0"},
					IP:            "1.2.3.4",
					newAssignment: true,
					PodName:       "pod-hello-world",
				},
			},
		},
		{
			name: "free pods, no unassigned task nodes, no assignment",
			args: args{
				taskNodes: []*taskNode{
					{
						ObjectMeta: v1.ObjectMeta{Name: "test-0"},
						IP:         "4.3.2.1",
						PodName:    "pod-foo-bar",
					},
				},
				freePods: []*corev1.Pod{
					{
						ObjectMeta: v1.ObjectMeta{Name: "pod-hello-world"},
						Status:     corev1.PodStatus{PodIP: "1.2.3.4"},
					},
				},
			},
			want: []*corev1.Pod{
				{
					ObjectMeta: v1.ObjectMeta{Name: "pod-hello-world"},
					Status:     corev1.PodStatus{PodIP: "1.2.3.4"},
				},
			},
			expectTaskNodes: []*taskNode{
				{
					ObjectMeta: v1.ObjectMeta{Name: "test-0"},
					IP:         "4.3.2.1",
					PodName:    "pod-foo-bar",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := assignTaskNodes(tt.args.taskNodes, tt.args.freePods, testLogger); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("assignTaskNodes() = %v, want %v", got, tt.want)
			}
			if !reflect.DeepEqual(tt.expectTaskNodes, tt.args.taskNodes) {
				t.Errorf("assignTaskNodes() = %v, want %v", tt.expectTaskNodes, tt.args.taskNodes)
			}
		})
	}
}

func Test_refreshFreePods(t *testing.T) {
	deletingSince := metav1.Now()
	tests := []struct {
		name          string
		allPods       []*corev1.Pod
		taskNodes     []*taskNode
		expectedFree  int
		expectedNames []string
	}{
		{
			name: "no assigned pods",
			allPods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-2"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.2"},
				},
			},
			taskNodes: []*taskNode{
				{ObjectMeta: metav1.ObjectMeta{Name: "task-1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "task-2"}},
			},
			expectedFree:  2,
			expectedNames: []string{"pod-1", "pod-2"},
		},
		{
			name: "some assigned pods",
			allPods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-2"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.2"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-3"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.3"},
				},
			},
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					IP:         "1.1.1.1",
					PodName:    "pod-1",
				},
				{ObjectMeta: metav1.ObjectMeta{Name: "task-2"}},
			},
			expectedFree:  2,
			expectedNames: []string{"pod-2", "pod-3"},
		},
		{
			name: "all pods assigned",
			allPods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-2"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.2"},
				},
			},
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					IP:         "1.1.1.1",
					PodName:    "pod-1",
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					IP:         "1.1.1.2",
					PodName:    "pod-2",
				},
			},
			expectedFree:  0,
			expectedNames: []string{},
		},
		{
			name: "pods without IP addresses or marked for deletion are not free",
			allPods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-2"},
					Status:     corev1.PodStatus{PodIP: ""},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-3", DeletionTimestamp: &deletingSince},
					Status:     corev1.PodStatus{PodIP: "1.1.1.3"},
				},
			},
			taskNodes: []*taskNode{
				{ObjectMeta: metav1.ObjectMeta{Name: "task-1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "task-2"}},
			},
			expectedFree:  1,
			expectedNames: []string{"pod-1"},
		},
		{
			name:    "empty pods list",
			allPods: []*corev1.Pod{},
			taskNodes: []*taskNode{
				{ObjectMeta: metav1.ObjectMeta{Name: "task-1"}},
			},
			expectedFree:  0,
			expectedNames: []string{},
		},
		{
			name: "pods explicitly marked NotReady are not free",
			allPods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-ready"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-notready"},
					Status: corev1.PodStatus{
						PodIP: "1.1.1.2",
						Conditions: []corev1.PodCondition{
							{Type: corev1.PodReady, Status: corev1.ConditionFalse},
						},
					},
				},
				{
					// ConditionUnknown means the node is degraded or partitioned
					// (lease expired, probe undetermined) while the pod may still
					// hold its IP: kubelet's own verdict, so the pod is blocked.
					ObjectMeta: metav1.ObjectMeta{Name: "pod-ready-unknown"},
					Status: corev1.PodStatus{
						PodIP: "1.1.1.3",
						Conditions: []corev1.PodCondition{
							{Type: corev1.PodReady, Status: corev1.ConditionUnknown},
						},
					},
				},
				{
					// No PodReady condition at all: readiness simply has not been
					// observed, which is not a verdict, so the pod stays free.
					// This is deliberate.
					ObjectMeta: metav1.ObjectMeta{Name: "pod-unobserved-readiness"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.4"},
				},
			},
			taskNodes: []*taskNode{
				{ObjectMeta: metav1.ObjectMeta{Name: "task-1"}},
			},
			expectedFree:  2,
			expectedNames: []string{"pod-ready", "pod-unobserved-readiness"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sch := &defaultTaskScheduler{
				allPods:   tt.allPods,
				taskNodes: tt.taskNodes,
			}

			sch.refreshFreePods()

			if len(sch.freePods) != tt.expectedFree {
				t.Errorf("refreshFreePods() freePods length = %v, want %v", len(sch.freePods), tt.expectedFree)
			}

			actualNames := make([]string, len(sch.freePods))
			for i, pod := range sch.freePods {
				actualNames[i] = pod.Name
			}

			if !reflect.DeepEqual(actualNames, tt.expectedNames) {
				t.Errorf("refreshFreePods() freePods names = %v, want %v", actualNames, tt.expectedNames)
			}
		})
	}
}

func Test_collectTaskStatus(t *testing.T) {
	ctl := gomock.NewController(t)
	defer ctl.Finish()

	mockTimeNow := time.Now()
	o := timeNow
	timeNow = func() time.Time {
		return mockTimeNow
	}
	defer func() {
		timeNow = o
	}()

	tests := []struct {
		name               string
		taskNodes          []*taskNode
		expectedCollectIPs []string
		mockReturnTasks    map[string]*api.Task
		expectedTaskNodes  []*taskNode
	}{
		{
			name: "no assigned task nodes",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
				},
			},
			expectedCollectIPs: []string{},
			mockReturnTasks:    map[string]*api.Task{},
			expectedTaskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
				},
			},
		},
		{
			name: "assigned task nodes with task status",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					IP:         "1.1.1.1",
					PodName:    "pod-1",
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					IP:         "1.1.1.2",
					PodName:    "pod-2",
				},
			},
			expectedCollectIPs: []string{"1.1.1.1", "1.1.1.2"},
			mockReturnTasks: map[string]*api.Task{
				"1.1.1.1": {
					Name: "task-1",
					ProcessStatus: &api.ProcessStatus{
						Running: &api.Running{
							StartedAt: metav1.NewTime(mockTimeNow),
						},
					},
				},
				"1.1.1.2": {
					Name: "task-2",
					ProcessStatus: &api.ProcessStatus{
						Terminated: &api.Terminated{
							ExitCode:   0,
							FinishedAt: metav1.NewTime(mockTimeNow),
						},
					},
				},
			},
			expectedTaskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					IP:         "1.1.1.1",
					PodName:    "pod-1",
					Status: &api.Task{
						Name: "task-1",
						ProcessStatus: &api.ProcessStatus{
							Running: &api.Running{
								StartedAt: metav1.NewTime(mockTimeNow),
							},
						},
					},
					tState:              RunningTaskState,
					tStateLastTransTime: &mockTimeNow,
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					IP:         "1.1.1.2",
					PodName:    "pod-2",
					Status: &api.Task{
						Name: "task-2",
						ProcessStatus: &api.ProcessStatus{
							Terminated: &api.Terminated{
								ExitCode:   0,
								FinishedAt: metav1.NewTime(mockTimeNow),
							},
						},
					},
					tState:              SucceedTaskState,
					tStateLastTransTime: &mockTimeNow,
				},
			},
		},
		{
			name: "assigned task nodes with nil task status",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					IP:         "1.1.1.1",
					PodName:    "pod-1",
				},
			},
			expectedCollectIPs: []string{"1.1.1.1"},
			mockReturnTasks: map[string]*api.Task{
				"1.1.1.1": nil,
			},
			expectedTaskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					IP:         "1.1.1.1",
					PodName:    "pod-1",
				},
			},
		},
		{
			name: "mixed assigned and unassigned task nodes",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					IP:         "1.1.1.1",
					PodName:    "pod-1",
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
				},
			},
			expectedCollectIPs: []string{"1.1.1.1"},
			mockReturnTasks: map[string]*api.Task{
				"1.1.1.1": {
					Name: "task-1",
					ProcessStatus: &api.ProcessStatus{
						Running: &api.Running{
							StartedAt: metav1.NewTime(mockTimeNow),
						},
					},
				},
			},
			expectedTaskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					IP:         "1.1.1.1",
					PodName:    "pod-1",
					Status: &api.Task{
						Name: "task-1",
						ProcessStatus: &api.ProcessStatus{
							Running: &api.Running{
								StartedAt: metav1.NewTime(mockTimeNow),
							},
						},
					},
					tState:              RunningTaskState,
					tStateLastTransTime: &mockTimeNow,
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCollector := NewMocktaskStatusCollector(ctl)
			if len(tt.expectedCollectIPs) > 0 {
				mockCollector.EXPECT().Collect(gomock.Any(), tt.expectedCollectIPs).Return(tt.mockReturnTasks, nil).Times(1)
			}

			sch := &defaultTaskScheduler{
				taskNodes:           tt.taskNodes,
				taskStatusCollector: mockCollector,
				logger:              testLogger,
			}
			for _, node := range tt.taskNodes {
				if node.IP != "" {
					sch.allPods = append(sch.allPods, &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{Name: node.PodName, UID: node.PodUID},
						Status:     corev1.PodStatus{PodIP: node.IP},
					})
				}
			}

			sch.collectTaskStatus(tt.taskNodes)

			for i, expectedNode := range tt.expectedTaskNodes {
				actualNode := tt.taskNodes[i]

				if actualNode.Name != expectedNode.Name {
					t.Errorf("taskNode[%d].Name = %v, want %v", i, actualNode.Name, expectedNode.Name)
				}

				if actualNode.IP != expectedNode.IP {
					t.Errorf("taskNode[%d].IP = %v, want %v", i, actualNode.IP, expectedNode.IP)
				}

				if actualNode.PodName != expectedNode.PodName {
					t.Errorf("taskNode[%d].PodName = %v, want %v", i, actualNode.PodName, expectedNode.PodName)
				}

				if expectedNode.Status == nil {
					if actualNode.Status != nil {
						t.Errorf("taskNode[%d].Status = %v, want nil", i, actualNode.Status)
					}
				} else {
					if actualNode.Status == nil {
						t.Errorf("taskNode[%d].Status = nil, want %v", i, expectedNode.Status)
					} else if actualNode.Status.Name != expectedNode.Status.Name {
						t.Errorf("taskNode[%d].Status.Name = %v, want %v", i, actualNode.Status.Name, expectedNode.Status.Name)
					}
				}

				if actualNode.tState != expectedNode.tState {
					t.Errorf("taskNode[%d].tState = %v, want %v", i, actualNode.tState, expectedNode.tState)
				}

				// Compare time pointers
				if expectedNode.tStateLastTransTime == nil {
					if actualNode.tStateLastTransTime != nil {
						t.Errorf("taskNode[%d].tStateLastTransTime = %v, want nil", i, actualNode.tStateLastTransTime)
					}
				} else {
					if actualNode.tStateLastTransTime == nil {
						t.Errorf("taskNode[%d].tStateLastTransTime = nil, want %v", i, expectedNode.tStateLastTransTime)
					} else if !actualNode.tStateLastTransTime.Equal(*expectedNode.tStateLastTransTime) {
						t.Errorf("taskNode[%d].tStateLastTransTime = %v, want %v", i, actualNode.tStateLastTransTime, expectedNode.tStateLastTransTime)
					}
				}
			}
		})
	}
}

func Test_collectTaskStatus_queryFailure(t *testing.T) {
	runningTask := &api.Task{
		Name: "task-1",
		ProcessStatus: &api.ProcessStatus{
			Running: &api.Running{StartedAt: metav1.Now()},
		},
	}
	pod := func(name, ip string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     corev1.PodStatus{PodIP: ip},
		}
	}

	tests := []struct {
		name       string
		allPods    []*corev1.Pod
		wantStatus *api.Task
	}{
		{
			name:       "pod still exists; keep last known status",
			allPods:    []*corev1.Pod{pod("pod-1", "1.1.1.1")},
			wantStatus: runningTask,
		},
		{
			name:       "pod is gone; treat task as deleted",
			allPods:    nil,
			wantStatus: nil,
		},
		{
			name:       "pod recreated with a new IP; treat task as deleted",
			allPods:    []*corev1.Pod{pod("pod-1", "2.2.2.2")},
			wantStatus: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctl := gomock.NewController(t)
			mockCollector := NewMocktaskStatusCollector(ctl)
			if tt.wantStatus != nil {
				mockCollector.EXPECT().Collect(gomock.Any(), []string{"1.1.1.1"}).
					Return(map[string]*api.Task{}, errors.New("timeout")).Times(1)
			}

			tNode := &taskNode{
				ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				IP:         "1.1.1.1",
				PodName:    "pod-1",
				Status:     runningTask,
				tState:     RunningTaskState,
			}
			sch := &defaultTaskScheduler{
				allPods:             tt.allPods,
				taskStatusCollector: mockCollector,
				logger:              testLogger,
			}

			sch.collectTaskStatus([]*taskNode{tNode})

			if tNode.Status != tt.wantStatus {
				t.Errorf("Status = %v, want %v", tNode.Status, tt.wantStatus)
			}
			wantState := RunningTaskState
			if tt.wantStatus == nil {
				wantState = FailedTaskState
				if !tNode.IsResourceReleased() {
					t.Error("missing pod's task must be released without a query")
				}
			}
			if tNode.tState != wantState {
				t.Errorf("tState = %v, want %v", tNode.tState, wantState)
			}
		})
	}
}

// A failed status query while a task is being released must not mark it
// released: the executor still has to be told to stop the task.
func Test_defaultTaskScheduler_ScheduleKeepsReleasingOnQueryFailure(t *testing.T) {
	ctl := gomock.NewController(t)
	mockCollector := NewMocktaskStatusCollector(ctl)
	mockCollector.EXPECT().Collect(gomock.Any(), []string{"1.1.1.1"}).
		Return(map[string]*api.Task{}, errors.New("timeout")).Times(1)
	mockClient := NewMocktaskClient(ctl)
	mockClient.EXPECT().Set(gomock.Any(), nil).Return(nil, nil).Times(1)

	tNode := &taskNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "task-1",
			DeletionTimestamp: &metav1.Time{Time: time.Now()},
		},
		IP:      "1.1.1.1",
		PodName: "pod-1",
		Status: &api.Task{
			Name: "task-1",
			ProcessStatus: &api.ProcessStatus{
				Running: &api.Running{StartedAt: metav1.Now()},
			},
		},
		tState: RunningTaskState,
		sState: stateReleasing,
	}
	sch := &defaultTaskScheduler{
		allPods: []*corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
			Status:     corev1.PodStatus{PodIP: "1.1.1.1"},
		}},
		taskNodes:           []*taskNode{tNode},
		maxConcurrency:      1,
		taskStatusCollector: mockCollector,
		taskClientCreator:   func(string) taskClient { return mockClient },
		logger:              testLogger,
	}

	if err := sch.Schedule(); err != nil {
		t.Fatalf("Schedule() error = %v", err)
	}
	if tNode.sState != stateReleasing {
		t.Errorf("sState = %q, want %q", tNode.sState, stateReleasing)
	}
}

func Test_indexByName(t *testing.T) {
	tests := []struct {
		name      string
		taskNodes []*taskNode
		expected  map[string]*taskNode
	}{
		{
			name:      "empty task nodes",
			taskNodes: []*taskNode{},
			expected:  map[string]*taskNode{},
		},
		{
			name: "single task node",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				},
			},
			expected: map[string]*taskNode{
				"task-1": {
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				},
			},
		},
		{
			name: "multiple task nodes",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-3"},
				},
			},
			expected: map[string]*taskNode{
				"task-1": {
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				},
				"task-2": {
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
				},
				"task-3": {
					ObjectMeta: metav1.ObjectMeta{Name: "task-3"},
				},
			},
		},
		{
			name: "duplicate task node names",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				},
			},
			expected: map[string]*taskNode{
				"task-1": {
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := indexByName(tt.taskNodes)

			if len(result) != len(tt.expected) {
				t.Errorf("indexByName() map length = %v, want %v", len(result), len(tt.expected))
			}

			for key, expectedNode := range tt.expected {
				actualNode, ok := result[key]
				if !ok {
					t.Errorf("indexByName() missing key %v", key)
					continue
				}

				if actualNode.Name != expectedNode.Name {
					t.Errorf("indexByName()[%v].Name = %v, want %v", key, actualNode.Name, expectedNode.Name)
				}
			}
		})
	}
}

func Test_scheduleTaskNodes(t *testing.T) {
	ctl := gomock.NewController(t)
	defer ctl.Finish()

	// Mock time for consistent testing
	mockTimeNow := time.Now()
	o := timeNow
	timeNow = func() time.Time {
		return mockTimeNow
	}
	defer func() {
		timeNow = o
	}()

	tests := []struct {
		name                      string
		taskNodes                 []*taskNode
		freePods                  []*corev1.Pod
		batchSbx                  *sandboxv1alpha1.BatchSandbox
		expectedTaskNodes         []*taskNode
		expectedRemainingFreePods int
		expectedSetCalls          map[string]*api.Task // IP -> Expected Task
	}{
		{
			name: "assign free pods to unassigned task nodes",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
				},
			},
			freePods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-2"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.2"},
				},
			},
			batchSbx: &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: v1.ObjectMeta{Name: "test-batch"},
			},
			expectedTaskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						},
					},
					IP:      "1.1.1.1",
					PodName: "pod-1",
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
					IP:      "1.1.1.2",
					PodName: "pod-2",
				},
			},
			expectedRemainingFreePods: 0,
			expectedSetCalls: map[string]*api.Task{
				"1.1.1.1": {
					Name: "task-1",
					Process: &api.Process{
						Command: []string{"echo", "hello"},
					},
				},
				"1.1.1.2": {
					Name: "task-2",
					Process: &api.Process{
						Command: []string{"echo", "world"},
					},
				},
			},
		},
		{
			name: "no free pods available",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
				},
			},
			freePods: []*corev1.Pod{},
			batchSbx: &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: v1.ObjectMeta{Name: "test-batch"},
			},
			expectedTaskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
				},
			},
			expectedRemainingFreePods: 0,
			expectedSetCalls:          map[string]*api.Task{},
		},
		{
			name: "some task nodes already assigned",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						},
					},
					IP:      "1.1.1.1",
					PodName: "pod-1",
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
				},
			},
			freePods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-2"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.2"},
				},
			},
			batchSbx: &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: v1.ObjectMeta{Name: "test-batch"},
			},
			expectedTaskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						},
					},
					IP:      "1.1.1.1",
					PodName: "pod-1",
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
					IP:      "1.1.1.2",
					PodName: "pod-2",
				},
			},
			expectedRemainingFreePods: 0,
			expectedSetCalls: map[string]*api.Task{
				"1.1.1.1": {
					Name: "task-1",
					Process: &api.Process{
						Command: []string{"echo", "hello"},
					},
				},
				"1.1.1.2": {
					Name: "task-2",
					Process: &api.Process{
						Command: []string{"echo", "world"},
					},
				},
			},
		},
		{
			name: "more free pods than unassigned tasks",
			taskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						},
					},
					IP:      "1.1.1.1",
					PodName: "pod-1",
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
				},
			},
			freePods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-2"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.2"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-3"},
					Status:     corev1.PodStatus{PodIP: "1.1.1.3"},
				},
			},
			batchSbx: &sandboxv1alpha1.BatchSandbox{
				ObjectMeta: v1.ObjectMeta{Name: "test-batch"},
			},
			expectedTaskNodes: []*taskNode{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-1"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						},
					},
					IP:      "1.1.1.1",
					PodName: "pod-1",
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "task-2"},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
					IP:      "1.1.1.2",
					PodName: "pod-2",
				},
			},
			expectedRemainingFreePods: 1,
			expectedSetCalls: map[string]*api.Task{
				"1.1.1.1": {
					Name: "task-1",
					Process: &api.Process{
						Command: []string{"echo", "hello"},
					},
				},
				"1.1.1.2": {
					Name: "task-2",
					Process: &api.Process{
						Command: []string{"echo", "world"},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClients := make(map[string]*MocktaskClient)

			taskClientCreator := func(ip string) taskClient {
				if mockClient, ok := mockClients[ip]; ok {
					return mockClient
				}
				mockClient := NewMocktaskClient(ctl)
				mockClients[ip] = mockClient
				return mockClient
			}

			for ip, expectedTask := range tt.expectedSetCalls {
				mockClient := mockClients[ip]
				if mockClient == nil {
					mockClient = NewMocktaskClient(ctl)
					mockClients[ip] = mockClient
				}
				mockClient.EXPECT().Set(gomock.Any(), expectedTask).Return(expectedTask, nil).Times(1)
			}

			sch := &defaultTaskScheduler{
				taskNodes:         tt.taskNodes,
				freePods:          tt.freePods,
				maxConcurrency:    defaultSchConcurrency,
				taskClientCreator: taskClientCreator,
				logger:            testLogger,
			}
			sch.allPods = append(sch.allPods, tt.freePods...)
			for _, node := range tt.taskNodes {
				if node.IP != "" {
					sch.allPods = append(sch.allPods, &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{Name: node.PodName, UID: node.PodUID},
						Status:     corev1.PodStatus{PodIP: node.IP},
					})
				}
			}

			err := sch.scheduleTaskNodes()

			if err != nil {
				t.Errorf("scheduleTaskNodes() error = %v, want nil", err)
			}

			for i, expectedNode := range tt.expectedTaskNodes {
				actualNode := tt.taskNodes[i]

				if actualNode.Name != expectedNode.Name {
					t.Errorf("taskNode[%d].Name = %v, want %v", i, actualNode.Name, expectedNode.Name)
				}

				if actualNode.IP != expectedNode.IP {
					t.Errorf("taskNode[%d].IP = %v, want %v", i, actualNode.IP, expectedNode.IP)
				}

				if actualNode.PodName != expectedNode.PodName {
					t.Errorf("taskNode[%d].PodName = %v, want %v", i, actualNode.PodName, expectedNode.PodName)
				}
			}

			if len(sch.freePods) != tt.expectedRemainingFreePods {
				t.Errorf("scheduleTaskNodes() remaining freePods length = %v, want %v", len(sch.freePods), tt.expectedRemainingFreePods)
			}
		})
	}
}

func Test_parseTaskState(t *testing.T) {
	mockTimeNow := time.Now()

	tests := []struct {
		name     string
		task     *api.Task
		expected TaskState
	}{
		{
			name: "running task",
			task: &api.Task{
				ProcessStatus: &api.ProcessStatus{
					Running: &api.Running{
						StartedAt: metav1.NewTime(mockTimeNow),
					},
				},
			},
			expected: RunningTaskState,
		},
		{
			name: "succeed task",
			task: &api.Task{
				ProcessStatus: &api.ProcessStatus{
					Terminated: &api.Terminated{
						ExitCode:   0,
						FinishedAt: metav1.NewTime(mockTimeNow),
					},
				},
			},
			expected: SucceedTaskState,
		},
		{
			name: "failed task",
			task: &api.Task{
				ProcessStatus: &api.ProcessStatus{
					Terminated: &api.Terminated{
						ExitCode:   1,
						FinishedAt: metav1.NewTime(mockTimeNow),
					},
				},
			},
			expected: FailedTaskState,
		},
		{
			name: "unknown task state",
			task: &api.Task{
				ProcessStatus: &api.ProcessStatus{},
			},
			expected: UnknownTaskState,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseTaskState(tt.task)
			if result != tt.expected {
				t.Errorf("parseTaskState() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func Test_initTaskNodes(t *testing.T) {
	type args struct {
		tasks []*api.Task
	}
	tests := []struct {
		name    string
		args    args
		want    []*taskNode
		wantErr bool
	}{
		{
			name: "init success",
			args: args{
				tasks: []*api.Task{
					{
						Name: "test-task-0",
						Process: &api.Process{
							Command: []string{"tail", "-f", "/dev/null"},
						},
					},
				},
			},
			want: []*taskNode{
				{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-task-0",
					},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"tail", "-f", "/dev/null"},
						}},
				},
			},
		},
		{
			name: "init multiple tasks",
			args: args{
				tasks: []*api.Task{
					{
						Name: "test-task-0",
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						},
					},
					{
						Name: "test-task-1",
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
				},
			},
			want: []*taskNode{
				{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-task-0",
					},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "hello"},
						}},
				},
				{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-task-1",
					},
					Spec: taskSpec{
						Process: &api.Process{
							Command: []string{"echo", "world"},
						},
					},
				},
			},
		},
		{
			name: "init empty tasks",
			args: args{
				tasks: []*api.Task{},
			},
			want: []*taskNode{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := initTaskNodes(tt.args.tasks)
			if (err != nil) != tt.wantErr {
				t.Errorf("initTaskNodes() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("initTaskNodes() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_addTasks(t *testing.T) {
	first := &api.Task{Name: "sandbox-0", Process: &api.Process{Command: []string{"echo", "0"}}}
	second := &api.Task{Name: "sandbox-1", PodTemplateSpec: &corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"original": "true"}},
	}}
	third := &api.Task{Name: "sandbox-2", Process: &api.Process{Command: []string{"echo", "2"}}}
	fourth := &api.Task{Name: "sandbox-3"}
	tests := []struct {
		name     string
		initial  []*api.Task
		addTasks []*api.Task
		want     []*api.Task
	}{
		{
			name:    "scale out and retry",
			initial: []*api.Task{first, second},
			addTasks: []*api.Task{
				{Name: "sandbox-1"},
				third,
				{Name: "sandbox-0", Process: &api.Process{Command: []string{"replacement"}}},
				{Name: "sandbox-2", Process: &api.Process{Command: []string{"duplicate"}}},
				fourth,
			},
			want: []*api.Task{first, second, third, fourth},
		},
		{
			name:     "all names already registered",
			initial:  []*api.Task{first, second},
			addTasks: []*api.Task{{Name: "sandbox-0"}, {Name: "sandbox-1"}},
			want:     []*api.Task{first, second},
		},
		{
			name:     "add to empty scheduler",
			addTasks: []*api.Task{first},
			want:     []*api.Task{first},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initialNodes, err := initTaskNodes(tt.initial)
			require.NoError(t, err)
			sch := &defaultTaskScheduler{
				taskNodes:           initialNodes,
				taskNodeByNameIndex: indexByName(initialNodes),
				logger:              testLogger,
			}
			originals := make([]taskNode, len(initialNodes))
			deleted := metav1.Now()
			for i, node := range initialNodes {
				node.Status = &api.Task{Name: node.Name, ProcessStatus: &api.ProcessStatus{Running: &api.Running{StartedAt: deleted}}}
				node.tState = RunningTaskState
				node.sState = stateReleasing
				node.PodName = fmt.Sprintf("pod-%d", i)
				node.PodUID = "pod-uid"
				node.IP = "10.0.0.1"
				node.DeletionTimestamp = &deleted
				originals[i] = *node
			}
			for range 2 {
				require.NoError(t, sch.AddTasks(tt.addTasks))
				require.Len(t, sch.taskNodes, len(tt.want))
				require.Len(t, sch.taskNodeByNameIndex, len(tt.want))
				for i, want := range tt.want {
					node := sch.taskNodes[i]
					require.Equal(t, want.Name, node.Name)
					require.Equal(t, want.Process, node.Spec.Process)
					require.Equal(t, want.PodTemplateSpec, node.Spec.PodTemplateSpec)
					require.Same(t, node, sch.taskNodeByNameIndex[want.Name])
				}
				for i, original := range originals {
					require.Same(t, initialNodes[i], sch.taskNodes[i])
					require.Equal(t, original, *sch.taskNodes[i])
				}
				initialNodes = append([]*taskNode(nil), sch.taskNodes...)
				for _, node := range initialNodes[len(originals):] {
					originals = append(originals, *node)
				}
			}
		})
	}
}

func TestStopTaskAfterNameOnlyRecovery(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "executor-pod", UID: "executor-uid"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}
	running := &api.Task{
		Name:          "sandbox-1",
		ProcessStatus: &api.ProcessStatus{Running: &api.Running{StartedAt: metav1.Now()}},
	}
	mockClient := NewMocktaskClient(gomock.NewController(t))
	gomock.InOrder(
		mockClient.EXPECT().Get(gomock.Any()).Return(running, nil),
		mockClient.EXPECT().Get(gomock.Any()).Return(running, nil),
		mockClient.EXPECT().Set(gomock.Any(), nil).Return(nil, nil),
		mockClient.EXPECT().Get(gomock.Any()).Return(nil, nil),
	)
	creator := func(ip string) taskClient {
		if ip != pod.Status.PodIP {
			t.Errorf("task client IP = %q, want %q", ip, pod.Status.PodIP)
		}
		return mockClient
	}
	nodes, err := initTaskNodes([]*api.Task{{Name: "sandbox-0"}, {Name: "sandbox-1"}})
	require.NoError(t, err)
	sch := &defaultTaskScheduler{
		allPods:             []*corev1.Pod{pod},
		taskNodes:           nodes,
		taskNodeByNameIndex: indexByName(nodes),
		maxConcurrency:      1,
		taskStatusCollector: newTaskStatusCollector(creator, testLogger),
		taskClientCreator:   creator,
		logger:              testLogger,
	}
	require.NoError(t, sch.recover())
	require.Empty(t, nodes[0].PodName)
	recovered := nodes[1]
	require.Same(t, running, recovered.Status)
	require.Equal(t, RunningTaskState, recovered.GetState())
	require.Equal(t, pod.Name, recovered.PodName)
	require.Equal(t, pod.UID, recovered.PodUID)
	require.Equal(t, pod.Status.PodIP, recovered.IP)
	require.Nil(t, recovered.Spec.Process)
	require.Nil(t, recovered.Spec.PodTemplateSpec)

	sch.StopTask()
	require.NoError(t, sch.Schedule())
	require.False(t, recovered.IsResourceReleased())
	require.NoError(t, sch.Schedule())
	require.True(t, recovered.IsResourceReleased())
	require.Nil(t, recovered.Status)
}

func BenchmarkAddTasks(b *testing.B) {
	for _, replicas := range []int{10, 100, 1000} {
		tasks := make([]*api.Task, replicas)
		for i := range tasks {
			tasks[i] = &api.Task{Name: fmt.Sprintf("sandbox-%d", i)}
		}
		for _, scenario := range []struct {
			name       string
			registered int
		}{
			{"all-registered", replicas},
			{"add-one", replicas - 1},
			{"all-new", 0},
		} {
			b.Run(fmt.Sprintf("%d/%s", replicas, scenario.name), func(b *testing.B) {
				benchmarkAddTasks(b, tasks, scenario.registered)
			})
		}
	}
}

func benchmarkAddTasks(b *testing.B, tasks []*api.Task, registered int) {
	initial, err := initTaskNodes(tasks[:registered])
	if err != nil {
		b.Fatal(err)
	}
	newScheduler := func() defaultTaskScheduler {
		sch := defaultTaskScheduler{
			taskNodes:           make([]*taskNode, registered, len(tasks)),
			taskNodeByNameIndex: make(map[string]*taskNode, len(tasks)),
		}
		copy(sch.taskNodes, initial)
		for _, node := range initial {
			sch.taskNodeByNameIndex[node.Name] = node
		}
		return sch
	}
	b.ReportAllocs()
	if registered == len(tasks) {
		sch := newScheduler()
		for b.Loop() {
			if err := sch.AddTasks(tasks); err != nil {
				b.Fatal(err)
			}
		}
		return
	}

	// Reset in batches so timer calls do not dominate the benchmark wall time.
	var schedulers [64]defaultTaskScheduler
	for i := range schedulers {
		schedulers[i] = newScheduler()
	}
	next := 0
	for b.Loop() {
		if next == len(schedulers) {
			b.StopTimer()
			for i := range schedulers {
				sch := &schedulers[i]
				for _, node := range sch.taskNodes[registered:] {
					delete(sch.taskNodeByNameIndex, node.Name)
				}
				clear(sch.taskNodes[registered:])
				sch.taskNodes = sch.taskNodes[:registered]
			}
			next = 0
			b.StartTimer()
		}
		if err := schedulers[next].AddTasks(tasks); err != nil {
			b.Fatal(err)
		}
		next++
	}
}
