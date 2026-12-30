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

	"k8s.io/apimachinery/pkg/util/strategicpatch"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

// defaultTaskSchedulingStrategy implements the default task scheduling strategy.
type defaultTaskSchedulingStrategy struct {
	*sandboxv1alpha1.BatchSandbox
}

// newDefaultTaskSchedulingStrategy creates a new default task scheduling strategy.
func newDefaultTaskSchedulingStrategy(batchSbx *sandboxv1alpha1.BatchSandbox) *defaultTaskSchedulingStrategy {
	return &defaultTaskSchedulingStrategy{
		BatchSandbox: batchSbx,
	}
}

// NeedTaskScheduling determines whether task scheduling is needed based on TaskTemplate.
func (s *defaultTaskSchedulingStrategy) NeedTaskScheduling() bool {
	return s.Spec.TaskTemplate != nil
}

// GenerateTaskSpecs generates task specifications for all replicas.
func (s *defaultTaskSchedulingStrategy) GenerateTaskSpecs() ([]*api.Task, error) {
	replicas := int(*s.Spec.Replicas)
	ret := make([]*api.Task, replicas)
	var baseTemplateJSON []byte
	if replicas > 0 && len(s.Spec.ShardTaskPatches) > 0 && s.DeletionTimestamp == nil {
		baseTemplateJSON, _ = json.Marshal(s.Spec.TaskTemplate)
	}
	for idx := range replicas {
		task, err := s.getTaskSpec(idx, baseTemplateJSON)
		if err != nil {
			return ret, err
		}
		ret[idx] = task
	}
	return ret, nil
}

// getTaskSpec generates a single task specification for the given index.
// It applies ShardTaskPatches if available, otherwise uses the base TaskTemplate.
func (s *defaultTaskSchedulingStrategy) getTaskSpec(idx int, baseTemplateJSON []byte) (*api.Task, error) {
	task := &api.Task{
		Name: fmt.Sprintf("%s-%d", s.Name, idx),
	}
	// Cleanup recovers and stops tasks by name. A malformed launch patch
	// must not prevent deletion of a sandbox that was already admitted.
	if s.DeletionTimestamp != nil {
		return task, nil
	}
	if idx < len(s.Spec.ShardTaskPatches) {
		patch := s.Spec.ShardTaskPatches[idx]
		modified, err := strategicpatch.StrategicMergePatch(baseTemplateJSON, patch.Raw, &sandboxv1alpha1.TaskTemplateSpec{})
		if err != nil {
			return nil, fmt.Errorf("batchsandbox: failed to merge patch raw %s, idx %d, err %w", patch.Raw, idx, err)
		}
		newTaskTemplate := &sandboxv1alpha1.TaskTemplateSpec{}
		if err = json.Unmarshal(modified, newTaskTemplate); err != nil {
			return nil, fmt.Errorf("batchsandbox: failed to unmarshal %s to TaskTemplateSpec, idx %d, err %w", modified, idx, err)
		}
		task.Process = convertProcessSpec(newTaskTemplate.Spec.Process, s.Spec.TaskTemplate.Spec.TimeoutSeconds)
	} else if s.Spec.TaskTemplate != nil && s.Spec.TaskTemplate.Spec.Process != nil {
		task.Process = convertProcessSpec(s.Spec.TaskTemplate.Spec.Process, s.Spec.TaskTemplate.Spec.TimeoutSeconds)
	}
	return task, nil
}

// convertProcessSpec converts sandboxv1alpha1.ProcessTask to api.Process.
func convertProcessSpec(src *sandboxv1alpha1.ProcessTask, timeoutSeconds *int64) *api.Process {
	if src == nil {
		return nil
	}
	return &api.Process{
		Command:        src.Command,
		Args:           src.Args,
		Env:            src.Env,
		WorkingDir:     src.WorkingDir,
		TimeoutSeconds: timeoutSeconds,
		ExecMode:       api.ExecMode(src.ExecMode),
		Lifecycle:      convertLifecycle(src.Lifecycle),
	}
}

// convertLifecycle converts sandboxv1alpha1.ProcessLifecycle to api.ProcessLifecycle.
func convertLifecycle(src *sandboxv1alpha1.ProcessLifecycle) *api.ProcessLifecycle {
	if src == nil {
		return nil
	}
	return &api.ProcessLifecycle{
		PreStart: convertLifecycleHandler(src.PreStart),
		PostStop: convertLifecycleHandler(src.PostStop),
	}
}

// convertLifecycleHandler converts sandboxv1alpha1.LifecycleHandler to api.LifecycleHandler.
func convertLifecycleHandler(src *sandboxv1alpha1.LifecycleHandler) *api.LifecycleHandler {
	if src == nil {
		return nil
	}
	return &api.LifecycleHandler{
		Exec:           convertExecAction(src.Exec),
		ExecMode:       api.ExecMode(src.ExecMode),
		TimeoutSeconds: src.TimeoutSeconds,
	}
}

// convertExecAction converts sandboxv1alpha1.ExecAction to api.ExecAction.
func convertExecAction(src *sandboxv1alpha1.ExecAction) *api.ExecAction {
	if src == nil {
		return nil
	}
	return &api.ExecAction{
		Command: src.Command,
	}
}
