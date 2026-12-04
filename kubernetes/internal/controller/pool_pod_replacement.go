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
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	taskscheduler "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/scheduler"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

const (
	defaultPoolPodReplacementMaxAttempts = 3
	defaultPoolPodReplacementTimeout     = 10 * time.Minute

	eventReasonPodReplacementDisabled = "PodReplacementDisabled"
	eventReasonPodReplaced            = "PodReplaced"
)

// recreatesAllocatedPods reports whether the Pool recreates deleted allocated
// Pods. Recreate requires Delete recycling: Restart cannot recycle a
// replacement that never ran, and Restart or Noop would hand the
// Pod-name-keyed data to the next sandbox. The check lives in the controllers
// rather than in a CRD validation rule so that Kubernetes 1.22 stays supported.
func recreatesAllocatedPods(pool *sandboxv1alpha1.Pool) bool {
	if pool.Spec.AllocatedPodReplacementPolicy != sandboxv1alpha1.AllocatedPodReplacementRecreate {
		return false
	}
	return pool.Spec.RecycleStrategy == nil || pool.Spec.RecycleStrategy.Type == "" ||
		pool.Spec.RecycleStrategy.Type == sandboxv1alpha1.RecycleTypeDelete
}

func (r *BatchSandboxReconciler) poolPodReplacementMaxAttempts() int {
	if r.FeatureConfig != nil {
		return r.FeatureConfig.positiveInt(featureConfigKeyPoolPodReplacementMaxAttempts, defaultPoolPodReplacementMaxAttempts)
	}
	return defaultPoolPodReplacementMaxAttempts
}

func (r *BatchSandboxReconciler) poolPodReplacementTimeout() time.Duration {
	if r.FeatureConfig != nil {
		return r.FeatureConfig.duration(featureConfigKeyPoolPodReplacementTimeout, defaultPoolPodReplacementTimeout)
	}
	return defaultPoolPodReplacementTimeout
}

// podReplacementFor returns the rebind configuration for a pooled sandbox whose
// Pool recreates deleted allocated Pods, or nil when the sandbox is not pooled,
// the Pool keeps the default policy, or the Pool no longer exists.
func (r *BatchSandboxReconciler) podReplacementFor(ctx context.Context, batchSbx *sandboxv1alpha1.BatchSandbox, taskSpecs []*api.Task) (*taskscheduler.PodReplacement, error) {
	if batchSbx.Spec.PoolRef == "" || batchSbx.Spec.PoolRef == poolAutoAssignRef {
		return nil, nil
	}
	pool := &sandboxv1alpha1.Pool{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: batchSbx.Namespace, Name: batchSbx.Spec.PoolRef}, pool); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get pool %s/%s: %w", batchSbx.Namespace, batchSbx.Spec.PoolRef, err)
	}
	if !recreatesAllocatedPods(pool) {
		return nil, nil
	}
	alloc, err := parseSandboxAllocation(batchSbx)
	if err != nil {
		return nil, err
	}
	if !allocatedFromPool(alloc, pool) {
		return nil, nil
	}
	return &taskscheduler.PodReplacement{
		PinnedPods:  pinTasksToAllocatedPods(taskSpecs, alloc.Pods),
		PoolUID:     pool.UID,
		MaxAttempts: r.poolPodReplacementMaxAttempts(),
		Timeout:     r.poolPodReplacementTimeout(),
	}, nil
}

// pinTasksToAllocatedPods pins task i to the i-th allocated Pod. Task specs are
// generated in index order and alloc-status only appends, so the mapping can be
// rebuilt from the annotation after a controller restart.
func pinTasksToAllocatedPods(taskSpecs []*api.Task, allocatedPods []string) map[string]string {
	pinned := make(map[string]string, len(taskSpecs))
	for i, spec := range taskSpecs {
		if i < len(allocatedPods) {
			pinned[spec.Name] = allocatedPods[i]
		}
	}
	return pinned
}

// bindingsMatchPinnedPods reports whether every bound task already sits on its
// pinned Pod. A sandbox allocated under first-free assignment may not, and
// rebinding it would move a task to another Pod's data. Tasks without a pin,
// such as ones left over from a scale-in, are never rebound and do not count.
func bindingsMatchPinnedPods(tasks []taskscheduler.Task, pinned map[string]string) bool {
	for _, task := range tasks {
		pin, ok := pinned[task.GetName()]
		if podName := task.GetPodName(); ok && podName != "" && pin != podName {
			return false
		}
	}
	return true
}

// applyPodReplacement enables rebind mode on the scheduler when the bindings
// allow it, and disables it otherwise.
func (r *BatchSandboxReconciler) applyPodReplacement(batchSbx *sandboxv1alpha1.BatchSandbox, tSch taskscheduler.TaskScheduler, cfg *taskscheduler.PodReplacement) {
	if cfg != nil && !bindingsMatchPinnedPods(tSch.ListTask(), cfg.PinnedPods) {
		r.Recorder.Eventf(batchSbx, corev1.EventTypeWarning, eventReasonPodReplacementDisabled,
			"Pool %s recreates deleted Pods, but the task bindings of this sandbox do not follow the allocation order", batchSbx.Spec.PoolRef)
		cfg = nil
	}
	tSch.SetPodReplacement(cfg)
}

// replacementCandidates returns the allocated Pods of the Pool that are gone
// and must be recreated under the same name for their sandbox.
func replacementCandidates(pool *sandboxv1alpha1.Pool, missing []string, allocation map[string]string, sandboxes []*sandboxv1alpha1.BatchSandbox) []string {
	if !recreatesAllocatedPods(pool) {
		return nil
	}
	sandboxByName := make(map[string]*sandboxv1alpha1.BatchSandbox, len(sandboxes))
	for _, sbx := range sandboxes {
		sandboxByName[sbx.Name] = sbx
	}
	var candidates []string
	for _, podName := range missing {
		sbx, ok := sandboxByName[allocation[podName]]
		if !ok || !acceptsPodReplacement(sbx) {
			continue
		}
		// An unreadable handback must not resurrect Pods the sandbox may have released.
		if released, err := releasedPodNames(sbx); err != nil || released.Has(podName) {
			continue
		}
		// Allocator recovery keys recorded Pods under the current poolRef, so a
		// sandbox moved to this Pool can still hold another Pool's Pod names.
		if alloc, err := parseSandboxAllocation(sbx); err != nil || !allocatedFromPool(alloc, pool) {
			continue
		}
		candidates = append(candidates, podName)
	}
	return candidates
}

// allocatedFromPool reports whether the allocation record identifies this Pool
// incarnation. Records without a UID are not trusted until rewritten or
// backfilled, because a deleted Pool can be recreated with the same name.
func allocatedFromPool(alloc sandboxAllocation, pool *sandboxv1alpha1.Pool) bool {
	return alloc.PoolRef == pool.Name && alloc.PoolUID != "" && alloc.PoolUID == string(pool.UID)
}

func acceptsPodReplacement(sbx *sandboxv1alpha1.BatchSandbox) bool {
	// Without a task template there is no task scheduler, and so no replacement
	// budget or give-up path to bound the recreation.
	if sbx.Spec.TaskTemplate == nil || sbx.DeletionTimestamp != nil || hasTerminalPodFailureCondition(sbx.Status.Conditions) {
		return false
	}
	switch sbx.Status.Phase {
	case sandboxv1alpha1.BatchSandboxPhasePausing, sandboxv1alpha1.BatchSandboxPhasePaused, sandboxv1alpha1.BatchSandboxPhaseCompleted,
		sandboxv1alpha1.BatchSandboxPhaseSucceed, sandboxv1alpha1.BatchSandboxPhaseFailed:
		return false
	}
	return true
}

// releasedPodNames returns the Pods the sandbox handed back or is handing back.
func releasedPodNames(sbx *sandboxv1alpha1.BatchSandbox) (sets.Set[string], error) {
	names := sets.New[string]()
	for _, key := range []string{annoAllocReleaseKey, annoAllocReleasedKey} {
		raw := sbx.GetAnnotations()[key]
		if raw == "" {
			continue
		}
		var release allocationRelease
		if err := json.Unmarshal([]byte(raw), &release); err != nil {
			return nil, fmt.Errorf("failed to parse %s: %w", key, err)
		}
		names.Insert(release.Pods...)
	}
	return names, nil
}
