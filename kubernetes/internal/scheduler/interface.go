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
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	apis "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

type TaskScheduler interface {
	Schedule() error
	UpdatePods(pod []*corev1.Pod)
	ListTask() []Task
	StopTask() []Task
	// AddTasks registers task specs that are not yet tracked by the scheduler.
	// Tasks whose names are already tracked are silently skipped, making this
	// safe to call with the full task list during a scale-out reconciliation.
	AddTasks(tasks []*apis.Task) error
	// SetPodReplacement enables rebind mode, or disables it when cfg is nil.
	SetPodReplacement(cfg *PodReplacement)
}

// PodReplacement configures rebind mode for pooled sandboxes whose Pool
// recreates deleted allocated Pods under their reserved names.
type PodReplacement struct {
	// PinnedPods maps each task name to the only Pod name it may be bound to.
	PinnedPods map[string]string
	// PoolUID is the Pool that must control a Pod before a task is bound to it.
	PoolUID types.UID
	// MaxAttempts limits how often a task may lose its Pod and wait for a replacement.
	MaxAttempts int
	// Timeout limits how long a task may wait until the task is dispatched to the replacement.
	Timeout time.Duration
}

func NewTaskScheduler(name string, tasks []*apis.Task, pods []*corev1.Pod, resPolicyWhenTaskCompleted sandboxv1alpha1.TaskResourcePolicy, replacement *PodReplacement, logger logr.Logger) (TaskScheduler, error) {
	return newTaskScheduler(name, tasks, pods, resPolicyWhenTaskCompleted, replacement, logger)
}
