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
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

// Keep the consumer until its deadline and precisely owned Pods have ended.
// A Create that commits after this list is scheduling-gated; its activation
// requires a live non-deleting consumer and therefore cannot start a runtime.
func (r *BatchSandboxReconciler) reconcileRestoreConsumerDeletion(ctx context.Context, observed *sandboxv1alpha1.BatchSandbox) (ctrl.Result, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	current := &sandboxv1alpha1.BatchSandbox{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if current.UID != observed.UID || current.Generation != observed.Generation || current.DeletionTimestamp.IsZero() || !slices.Contains(current.Finalizers, snapshotuse.RestoreConsumerFinalizer) {
		return ctrl.Result{}, nil
	}
	deadline, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(current.Annotations[AnnotationRestoreDeadline]))
	if err != nil || deadline.IsZero() {
		return ctrl.Result{}, fmt.Errorf("restore consumer has no valid operation deadline")
	}
	if remaining := time.Until(deadline); remaining > 0 {
		return ctrl.Result{RequeueAfter: min(remaining, time.Second)}, nil
	}
	binding, err := snapshotuse.ReadRestoreConsumerBinding(current)
	if err != nil {
		return ctrl.Result{}, err
	}
	expectedUID, expectedGeneration := current.Annotations[AnnotationRestoreSnapshotUID], current.Annotations[AnnotationRestoreSnapshotGeneration]
	if binding != nil {
		expectedUID = binding.SnapshotUID
		expectedGeneration = fmt.Sprint(binding.SnapshotGeneration)
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(current.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	owned := []*corev1.Pod{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.UID != current.UID {
			continue
		}
		if owner.Name != current.Name || owner.Kind != "BatchSandbox" || owner.APIVersion != sandboxv1alpha1.GroupVersion.String() || pod.UID == "" || pod.Annotations[annotationRestorePod] != "true" {
			return ctrl.Result{}, fmt.Errorf("restore consumer owns a Pod without verified restore identity")
		}
		if expectedUID == "" || expectedGeneration == "" || pod.Annotations[AnnotationRestoreSnapshotUID] != expectedUID || pod.Annotations[AnnotationRestoreSnapshotGeneration] != expectedGeneration {
			return ctrl.Result{}, fmt.Errorf("restore consumer Pod snapshot identity does not match")
		}
		owned = append(owned, pod)
	}
	// Validate every owned Pod before deleting any; a malformed or unrelated
	// Pod is not an excuse to partially mutate the request's runtime resources.
	for _, pod := range owned {
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if err := r.Client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}); err != nil {
			if err = client.IgnoreNotFound(err); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	if len(owned) > 0 {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	base := current.DeepCopy()
	current.Finalizers = slices.DeleteFunc(current.Finalizers, func(value string) bool { return value == snapshotuse.RestoreConsumerFinalizer })
	if err := r.Client.Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}
