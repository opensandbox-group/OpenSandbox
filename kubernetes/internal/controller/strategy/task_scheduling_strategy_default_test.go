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

package strategy

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/mergepatch"
	"k8s.io/utils/ptr"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

func TestDefaultTaskSchedulingStrategy_NeedTaskScheduling(t *testing.T) {
	tests := []struct {
		name     string
		batchSbx *sandboxv1alpha1.BatchSandbox
		want     bool
	}{
		{
			name: "with task template",
			batchSbx: &sandboxv1alpha1.BatchSandbox{
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					TaskTemplate: &sandboxv1alpha1.TaskTemplateSpec{},
				},
			},
			want: true,
		},
		{
			name: "without task template",
			batchSbx: &sandboxv1alpha1.BatchSandbox{
				Spec: sandboxv1alpha1.BatchSandboxSpec{
					TaskTemplate: nil,
				},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			strategy := newDefaultTaskSchedulingStrategy(tt.batchSbx)
			if got := strategy.NeedTaskScheduling(); got != tt.want {
				t.Errorf("defaultTaskSchedulingStrategy.NeedTaskScheduling() = %v, want %v", got, tt.want)
			}
		})
	}
}

func taskSchedulingSandbox(replicas int32, patches ...runtime.RawExtension) *sandboxv1alpha1.BatchSandbox {
	return &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox"},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas: ptr.To(replicas),
			TaskTemplate: &sandboxv1alpha1.TaskTemplateSpec{Spec: sandboxv1alpha1.TaskSpec{
				TimeoutSeconds: ptr.To(int64(120)),
				Process: &sandboxv1alpha1.ProcessTask{
					Command:    []string{"run"},
					Args:       []string{"base"},
					Env:        []corev1.EnvVar{{Name: "MODE", Value: "base"}},
					WorkingDir: "/workspace",
					ExecMode:   sandboxv1alpha1.ExecModeRemote,
					Lifecycle: &sandboxv1alpha1.ProcessLifecycle{
						PreStart: &sandboxv1alpha1.LifecycleHandler{
							Exec:           &sandboxv1alpha1.ExecAction{Command: []string{"prepare"}},
							ExecMode:       sandboxv1alpha1.ExecModeLocal,
							TimeoutSeconds: ptr.To(int64(5)),
						},
					},
				},
			}},
			ShardTaskPatches: patches,
		},
	}
}

func TestDefaultTaskSchedulingStrategy_GenerateTaskSpecs(t *testing.T) {
	base := api.Process{
		Command:        []string{"run"},
		Args:           []string{"base"},
		Env:            []corev1.EnvVar{{Name: "MODE", Value: "base"}},
		WorkingDir:     "/workspace",
		TimeoutSeconds: ptr.To(int64(120)),
		ExecMode:       api.ExecModeRemote,
		Lifecycle: &api.ProcessLifecycle{
			PreStart: &api.LifecycleHandler{
				Exec:           &api.ExecAction{Command: []string{"prepare"}},
				ExecMode:       api.ExecModeLocal,
				TimeoutSeconds: ptr.To(int64(5)),
			},
		},
	}
	first := base
	first.Command = []string{"run-first"}
	first.Env = []corev1.EnvVar{{Name: "MODE", Value: "first"}}
	first.Lifecycle = &api.ProcessLifecycle{
		PreStart: &api.LifecycleHandler{
			Exec:           &api.ExecAction{Command: []string{"prepare-first"}},
			ExecMode:       api.ExecModeLocal,
			TimeoutSeconds: ptr.To(int64(5)),
		},
	}
	second := base
	second.Args = []string{"second"}
	second.Lifecycle = &api.ProcessLifecycle{
		PostStop: &api.LifecycleHandler{Exec: &api.ExecAction{Command: []string{"cleanup"}}},
	}
	firstPatch := runtime.RawExtension{Raw: []byte(`{"spec":{"timeoutSeconds":1,"process":{"command":["run-first"],"env":[{"name":"MODE","value":"first"}],"lifecycle":{"preStart":{"exec":{"command":["prepare-first"]}}}}}}`)}
	secondPatch := runtime.RawExtension{Raw: []byte(`{"spec":{"process":{"args":["second"],"lifecycle":{"preStart":null,"postStop":{"exec":{"command":["cleanup"]}}}}}}`)}
	badPatch := runtime.RawExtension{Raw: []byte(`{"spec":`)}
	deleting := taskSchedulingSandbox(2, badPatch)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now

	tests := []struct {
		name    string
		sandbox *sandboxv1alpha1.BatchSandbox
		want    []*api.Task
	}{
		{"without patches", taskSchedulingSandbox(1), []*api.Task{{Name: "sandbox-0", Process: &base}}},
		{"one shard", taskSchedulingSandbox(1, firstPatch), []*api.Task{{Name: "sandbox-0", Process: &first}}},
		{
			"multiple shards and tail fallback",
			taskSchedulingSandbox(5, firstPatch, secondPatch, runtime.RawExtension{}, runtime.RawExtension{Raw: []byte(`{}`)}),
			[]*api.Task{
				{Name: "sandbox-0", Process: &first},
				{Name: "sandbox-1", Process: &second},
				{Name: "sandbox-2", Process: &base},
				{Name: "sandbox-3", Process: &base},
				{Name: "sandbox-4", Process: &base},
			},
		},
		{"zero replicas", taskSchedulingSandbox(0, badPatch), []*api.Task{}},
		{
			"deleting with malformed patch",
			deleting,
			[]*api.Task{{Name: "sandbox-0"}, {Name: "sandbox-1"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newDefaultTaskSchedulingStrategy(tt.sandbox).GenerateTaskSpecs()
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestDefaultTaskSchedulingStrategy_GenerateTaskSpecsErrors(t *testing.T) {
	tests := []struct {
		name  string
		raw   []byte
		stage string
	}{
		{"malformed JSON", []byte(`{"spec":`), "merge patch"},
		{"empty bytes", []byte{}, "merge patch"},
		{"invalid args", []byte(`{"spec":{"process":{"args":[3600]}}}`), "unmarshal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := taskSchedulingSandbox(3,
				runtime.RawExtension{Raw: []byte(`{"spec":{"process":null}}`)},
				runtime.RawExtension{Raw: tt.raw},
			)
			got, err := newDefaultTaskSchedulingStrategy(sandbox).GenerateTaskSpecs()
			require.ErrorContains(t, err, tt.stage)
			require.ErrorContains(t, err, "idx 1")
			if tt.stage == "unmarshal" {
				var typeErr *json.UnmarshalTypeError
				require.ErrorAs(t, err, &typeErr)
			} else {
				require.ErrorIs(t, err, mergepatch.ErrBadJSONDoc)
			}
			require.Equal(t, []*api.Task{{Name: "sandbox-0"}, nil, nil}, got)
		})
	}
}

func BenchmarkGenerateTaskSpecs(b *testing.B) {
	patch := runtime.RawExtension{Raw: []byte(`{"spec":{"process":{"args":["shard"],"env":[{"name":"MODE","value":"shard"}]}}}`)}
	for _, replicas := range []int32{10, 100, 1000} {
		for _, scenario := range []struct {
			name    string
			patches int32
		}{
			{"no-patch", 0},
			{"one-patch", 1},
			{"all-patched", replicas},
		} {
			b.Run(fmt.Sprintf("%d/%s", replicas, scenario.name), func(b *testing.B) {
				patches := make([]runtime.RawExtension, scenario.patches)
				for i := range patches {
					patches[i] = patch
				}
				strategy := newDefaultTaskSchedulingStrategy(taskSchedulingSandbox(replicas, patches...))
				b.ReportAllocs()
				for b.Loop() {
					if _, err := strategy.GenerateTaskSpecs(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
