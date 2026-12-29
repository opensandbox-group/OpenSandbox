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

// Package snapshotuse contains the shared control-plane gate for node artifact
// deletion. Its reader must bypass controller caches in production.
package snapshotuse

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

const (
	RestoreConsumerFinalizer     = "sandbox.opensandbox.io/restore-consumer"
	RestoreSnapshotUIDAnnotation = "sandbox.opensandbox.io/restore-snapshot-uid"
	RestorePodAnnotation         = "sandbox.opensandbox.io/restore-pod"
)

// HasConsumers deliberately includes pending, failed, and terminating restore
// requests. A failed status does not prove that its runtime effects have ended.
// Source retention remains necessary even for a successful restored Pod until
// independent source-disk cloning has real restore evidence.
func HasConsumers(ctx context.Context, reader client.Reader, snapshot *sandboxv1alpha1.SandboxSnapshot) (bool, error) {
	if reader == nil || snapshot == nil || snapshot.Namespace == "" || snapshot.Name == "" || snapshot.UID == "" {
		return false, errors.New("snapshot consumer check requires a reader and namespaced snapshot identity")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	requests := &sandboxv1alpha1.BatchSandboxList{}
	if err := reader.List(ctx, requests, client.InNamespace(snapshot.Namespace)); err != nil {
		return false, err
	}
	for i := range requests.Items {
		request := &requests.Items[i]
		binding, err := ReadRestoreConsumerBinding(request)
		if err != nil {
			return false, err
		}
		if binding != nil && binding.SnapshotUID == string(snapshot.UID) {
			return true, nil
		}
		uid := request.Annotations[RestoreSnapshotUIDAnnotation]
		if request.Spec.RestoreFromSnapshot == snapshot.Name && (uid == "" || uid == string(snapshot.UID)) {
			return true, nil
		}
	}
	if used, err := hasWarmConsumers(ctx, reader, snapshot); err != nil || used {
		return used, err
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(snapshot.Namespace)); err != nil {
		return false, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		uid := pod.Annotations[RestoreSnapshotUIDAnnotation]
		if uid == string(snapshot.UID) || (uid == "" && pod.Annotations[RestorePodAnnotation] == "true") {
			return true, nil
		}
	}
	return false, ctx.Err()
}
