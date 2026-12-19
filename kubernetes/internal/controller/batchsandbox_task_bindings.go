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
	"maps"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	taskscheduler "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/scheduler"
)

// parseTaskBindings returns a non-nil map even without the annotation, so
// sandboxes created before it also start recording bindings.
func parseTaskBindings(obj metav1.Object) (map[string]string, error) {
	bindings := map[string]string{}
	if raw := obj.GetAnnotations()[annoTaskBindingsKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &bindings); err != nil {
			return nil, fmt.Errorf("parse %s: %w", annoTaskBindingsKey, err)
		}
	}
	return bindings, nil
}

// persistTaskBindings records new task-to-Pod bindings before dispatching
// them: otherwise only task-executor knows them, and after a controller
// restart a task on an evicted or deleted Pod could never be released.
func (r *BatchSandboxReconciler) persistTaskBindings(ctx context.Context, tSch taskscheduler.TaskScheduler, batchSbx *sandboxv1alpha1.BatchSandbox) error {
	newBindings := tSch.NewBindings()
	if len(newBindings) == 0 {
		return nil
	}
	bindings, err := parseTaskBindings(batchSbx)
	if err != nil {
		return err
	}
	maps.Copy(bindings, newBindings)
	raw, err := json.Marshal(bindings)
	if err != nil {
		return err
	}
	if err := r.patchFencedAnnotation(ctx, batchSbx, annoTaskBindingsKey, string(raw)); err != nil {
		return fmt.Errorf("persist task bindings: %w", err)
	}
	tSch.Dispatch(slices.Collect(maps.Keys(newBindings)))
	return nil
}

func (r *BatchSandboxReconciler) clearTaskBindings(ctx context.Context, batchSbx *sandboxv1alpha1.BatchSandbox) error {
	if _, ok := batchSbx.GetAnnotations()[annoTaskBindingsKey]; !ok {
		return nil
	}
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:null}}}`, annoTaskBindingsKey)
	if err := r.Patch(ctx, batchSbx, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("clear task bindings: %w", err)
	}
	return nil
}
