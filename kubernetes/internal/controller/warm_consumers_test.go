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
	"strings"
	"testing"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestWarmConsumerRetainsSnapshotControllerFinalizer(t *testing.T) {
	for _, mode := range []string{"unbound", "ready", "failed", "deleting", "spec-changed"} {
		t.Run(mode, func(t *testing.T) {
			_, snapshot, _ := restoreExecutorObjects(t, nil)
			snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
			snapshot.DeletionTimestamp = ptr.To(metav1.Now())
			mapping := &sandboxv1alpha1.WarmMapping{ObjectMeta: metav1.ObjectMeta{Name: "warm", Namespace: snapshot.Namespace, UID: "warm-uid", Generation: 1}, Spec: sandboxv1alpha1.WarmMappingSpec{SnapshotName: snapshot.Name, NodeName: "node-221"}}
			if mode != "unbound" {
				mapping.Status.Binding = &sandboxv1alpha1.WarmSnapshotBinding{SnapshotName: snapshot.Name, SnapshotUID: string(snapshot.UID), SnapshotGeneration: 1, SourceNodeName: "node-221", RuntimeClassName: "kata-fc", ManifestDigest: "sha256:" + strings.Repeat("a", 64), ArtifactDigest: "sha256:" + strings.Repeat("b", 64), ArtifactSizeBytes: 123}
			}
			switch mode {
			case "ready":
				mapping.Status.Phase = sandboxv1alpha1.WarmMappingPhaseReady
			case "failed":
				mapping.Status.Phase = sandboxv1alpha1.WarmMappingPhaseFailed
			case "deleting":
				mapping.Finalizers = []string{snapshotuse.WarmConsumerFinalizer}
				mapping.DeletionTimestamp = ptr.To(metav1.Now())
			case "spec-changed":
				mapping.Generation++
				mapping.Spec.SnapshotName = "other"
			}
			r := newTestSnapshotReconciler(snapshot, mapping)
			result, err := r.handleDeletion(context.Background(), snapshot)
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
			require.Contains(t, current.Finalizers, sandboxSnapshotFinalizer)
		})
	}
}
