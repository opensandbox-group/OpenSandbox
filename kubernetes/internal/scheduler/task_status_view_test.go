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

package scheduler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/config"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/manager"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/server"
	executortypes "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/types"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

type taskStatusViewManager struct {
	manager.TaskManager
	tasks []*executortypes.Task
}

func (m taskStatusViewManager) List(context.Context) ([]*executortypes.Task, error) {
	return m.tasks, nil
}

func TestTaskStatusViewCompatibility(t *testing.T) {
	for _, versions := range []struct {
		name              string
		requestStatusView bool
		serveStatusView   bool
	}{
		{"legacy-scheduler/legacy-executor", false, false},
		{"legacy-scheduler/new-executor", false, true},
		{"new-scheduler/legacy-executor", true, false},
		{"new-scheduler/new-executor", true, true},
	} {
		t.Run(versions.name, func(t *testing.T) {
			t.Parallel()
			for _, scenario := range []struct {
				name          string
				recoveryError string
				respond       http.HandlerFunc
			}{
				{name: "unknown-task"},
				{name: "empty-list"},
				{"http-500", "status=500", func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, "executor error", http.StatusInternalServerError)
				}},
				{"bad-json", "failed to decode response", func(w http.ResponseWriter, r *http.Request) {
					io.WriteString(w, "invalid JSON")
				}},
				{"timeout", "context deadline exceeded", func(w http.ResponseWriter, r *http.Request) {
					<-r.Context().Done()
				}},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					finished := time.Unix(100, 0).UTC()
					task := &executortypes.Task{
						Name:    "task-1",
						Process: &api.Process{Command: []string{"true"}},
						Status: executortypes.Status{
							State:       executortypes.TaskStateSucceeded,
							SubStatuses: []executortypes.SubStatus{{FinishedAt: &finished}},
						},
					}
					var otherTasks []*executortypes.Task
					if scenario.name == "unknown-task" {
						unknown := *task
						unknown.Name = "unknown"
						otherTasks = []*executortypes.Task{&unknown}
					}
					query := ""
					if versions.requestStatusView {
						query = "view=status"
					}
					first := newStatusViewEndpoint(t, query, versions.serveStatusView, []*executortypes.Task{task}, nil)
					second := newStatusViewEndpoint(t, query, versions.serveStatusView, otherTasks, scenario.respond)
					pods := []*corev1.Pod{
						{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", UID: "uid-1"}, Status: corev1.PodStatus{PodIP: "192.0.2.1"}},
						{ObjectMeta: metav1.ObjectMeta{Name: "pod-2", UID: "uid-2"}, Status: corev1.PodStatus{PodIP: "192.0.2.2"}},
					}
					endpoints := map[string]string{pods[0].Status.PodIP: first.url, pods[1].Status.PodIP: second.url}
					createClient := func(ip string) taskClient {
						client := api.NewClient(endpoints[ip])
						if versions.requestStatusView {
							return statusTaskClient{client}
						}
						return client
					}
					newScheduler := func() *defaultTaskScheduler {
						t.Helper()
						nodes, err := initTaskNodes([]*api.Task{{Name: "task-1", Process: task.Process}, {Name: "task-2"}})
						require.NoError(t, err)
						logger := logr.Discard()
						return &defaultTaskScheduler{
							allPods:             pods,
							taskNodes:           nodes,
							taskNodeByNameIndex: indexByName(nodes),
							maxConcurrency:      defaultSchConcurrency,
							logger:              logger,
							taskClientCreator:   createClient,
							taskStatusCollector: newTaskStatusCollector(createClient, logger),
						}
					}
					wantFull := !(versions.requestStatusView && versions.serveStatusView)
					checkStatus := func(node *taskNode) {
						t.Helper()
						assert.Equal(t, SucceedTaskState, node.GetState())
						require.NotNil(t, node.Status)
						require.NotNil(t, node.Status.ProcessStatus)
						require.NotNil(t, node.Status.ProcessStatus.Terminated)
						assert.Zero(t, node.Status.ProcessStatus.Terminated.ExitCode)
						assert.Equal(t, wantFull, node.Status.Process != nil)
					}

					recovered := newScheduler()
					initialNodes := newScheduler().taskNodes
					err := recovered.recover()
					if scenario.recoveryError == "" {
						require.NoError(t, err)
						node := recovered.taskNodes[0]
						checkStatus(node)
						assert.Equal(t, pods[0].Name, node.PodName)
						assert.Equal(t, pods[0].Status.PodIP, node.IP)
						assert.Equal(t, pods[0].UID, node.PodUID)
					} else {
						require.ErrorContains(t, err, scenario.recoveryError)
						assert.Equal(t, initialNodes[0], recovered.taskNodes[0])
					}
					assert.Equal(t, initialNodes[1], recovered.taskNodes[1])
					assert.Equal(t, int32(1), first.gets.Load())
					assert.Equal(t, int32(1), second.gets.Load())
					if scenario.name == "unknown-task" {
						return
					}

					polling := newScheduler()
					for i, node := range polling.taskNodes {
						node.PodName, node.PodUID, node.IP = pods[i].Name, pods[i].UID, pods[i].Status.PodIP
					}
					releasing := polling.taskNodes[1]
					previous := &api.Task{Name: releasing.Name, ProcessStatus: &api.ProcessStatus{Running: &api.Running{}}}
					releasing.Status = previous
					releasing.tState = RunningTaskState
					releasing.sState = stateReleasing
					releasing.DeletionTimestamp = &metav1.Time{Time: finished}
					require.NoError(t, polling.Schedule())
					checkStatus(polling.taskNodes[0])
					assert.Equal(t, int32(2), first.gets.Load())
					assert.Equal(t, int32(2), second.gets.Load())
					if scenario.recoveryError == "" {
						assert.Nil(t, releasing.Status)
						assert.True(t, releasing.IsResourceReleased())
						assert.Zero(t, second.deletes.Load())
					} else {
						assert.Same(t, previous, releasing.Status)
						assert.Equal(t, RunningTaskState, releasing.GetState())
						assert.Equal(t, stateReleasing, releasing.sState)
						assert.Equal(t, int32(1), second.deletes.Load())
					}
					assert.Zero(t, first.deletes.Load())
				})
			}
		})
	}
}

type statusViewEndpoint struct {
	url     string
	gets    atomic.Int32
	deletes atomic.Int32
}

func newStatusViewEndpoint(t *testing.T, query string, serveStatusView bool, tasks []*executortypes.Task, respond http.HandlerFunc) *statusViewEndpoint {
	t.Helper()
	endpoint := &statusViewEndpoint{}
	router := server.NewRouter(server.NewHandler(taskStatusViewManager{tasks: tasks}, &config.Config{}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/getTasks":
			endpoint.gets.Add(1)
			assert.Equal(t, query, r.URL.RawQuery)
			if respond != nil {
				respond.ServeHTTP(w, r)
				return
			}
			if !serveStatusView {
				// Legacy executors ignore the query and return the full task.
				r.URL.RawQuery = ""
			}
			router.ServeHTTP(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/setTasks":
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.JSONEq(t, "[]", string(body))
			endpoint.deletes.Add(1)
			io.WriteString(w, "[]")
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	endpoint.url = srv.URL
	t.Cleanup(srv.Close)
	return endpoint
}
