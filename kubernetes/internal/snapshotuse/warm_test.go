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

package snapshotuse

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func warmConsumer() *sandboxv1alpha1.WarmMapping {
	return &sandboxv1alpha1.WarmMapping{ObjectMeta: metav1.ObjectMeta{Name: "warm", Namespace: "test", UID: "warm-uid", Generation: 1}, Spec: sandboxv1alpha1.WarmMappingSpec{SnapshotName: "snapshot", NodeName: "node-221"}}
}

func warmBinding() *sandboxv1alpha1.WarmSnapshotBinding {
	return &sandboxv1alpha1.WarmSnapshotBinding{SnapshotName: "snapshot", SnapshotUID: "snapshot-uid", SnapshotGeneration: 1, SourceNodeName: "node-221", RuntimeClassName: "kata-fc", ManifestDigest: "sha256:" + strings.Repeat("a", 64), ArtifactDigest: "sha256:" + strings.Repeat("b", 64), ArtifactSizeBytes: 123}
}

func TestWarmConsumersProtectEveryLifecycleAndPreviousBinding(t *testing.T) {
	for _, mode := range []string{"pending", "ready", "failed", "deleting", "spec-changed", "new-generation", "foreign-uid", "foreign-name", "foreign-namespace", "unknown-binding"} {
		t.Run(mode, func(t *testing.T) {
			mapping := warmConsumer()
			mapping.Status = sandboxv1alpha1.WarmMappingStatus{Phase: sandboxv1alpha1.WarmMappingPhasePending, OperationGeneration: 1, Binding: warmBinding()}
			want := true
			switch mode {
			case "ready":
				mapping.Status.Phase = sandboxv1alpha1.WarmMappingPhaseReady
			case "failed":
				mapping.Status.Phase = sandboxv1alpha1.WarmMappingPhaseFailed
			case "deleting":
				now := metav1.Now()
				mapping.DeletionTimestamp = &now
				mapping.Finalizers = []string{WarmConsumerFinalizer}
			case "spec-changed":
				mapping.Spec.SnapshotName = "other"
				mapping.Spec.NodeName = "other-node"
				mapping.Generation++
			case "new-generation":
				mapping.Status.Binding.SnapshotUID = "previous-uid"
				mapping.Generation++
			case "foreign-uid":
				mapping.Status.Binding.SnapshotUID = "other"
				want = false
			case "foreign-name":
				mapping.Spec.SnapshotName = "other"
				mapping.Status.Binding = nil
				mapping.Status.OperationGeneration = 0
				want = false
			case "foreign-namespace":
				mapping.Namespace = "other"
				want = false
			case "unknown-binding":
				mapping.Status.Binding = nil
				mapping.Status.OperationGeneration = 0
			}
			got, err := HasConsumers(context.Background(), consumerClient(t, mapping), consumerSnapshot())
			if err != nil || got != want {
				t.Fatalf("in use=%v, err=%v; want %v", got, err, want)
			}
		})
	}
}

func TestWarmConsumerMissingBindingAfterEffectsFailsClosed(t *testing.T) {
	for _, evidence := range []string{"generation", "operation", "agent", "node", "image", "lease", "size", "ready", "cleanup"} {
		t.Run(evidence, func(t *testing.T) {
			mapping := warmConsumer()
			mapping.Spec.SnapshotName = "another-source"
			switch evidence {
			case "generation":
				mapping.Status.OperationGeneration = 1
			case "operation":
				mapping.Status.OperationID = "operation"
			case "agent":
				mapping.Status.AgentPodUID = "agent-uid"
			case "node":
				mapping.Status.NodeName = "node-221"
			case "image":
				mapping.Status.ImageRef = "warm/image"
			case "lease":
				mapping.Status.LeaseID = "warm-lease"
			case "size":
				mapping.Status.SizeBytes = 123
			case "ready":
				mapping.Status.Phase = sandboxv1alpha1.WarmMappingPhaseReady
			case "cleanup":
				mapping.Status.CleanupPending = true
			}
			if _, err := HasConsumers(context.Background(), consumerClient(t, mapping), consumerSnapshot()); err == nil {
				t.Fatal("lost binding allowed previous source cleanup")
			}
		})
	}
}

func TestWarmConsumerIncompleteOwnershipFailsClosed(t *testing.T) {
	for _, field := range []string{"name", "uid", "generation", "node", "runtime", "manifest", "artifact", "size"} {
		t.Run(field, func(t *testing.T) {
			mapping := warmConsumer()
			mapping.Status.Binding = warmBinding()
			switch field {
			case "name":
				mapping.Status.Binding.SnapshotName = ""
			case "uid":
				mapping.Status.Binding.SnapshotUID = ""
			case "generation":
				mapping.Status.Binding.SnapshotGeneration = 0
			case "node":
				mapping.Status.Binding.SourceNodeName = ""
			case "runtime":
				mapping.Status.Binding.RuntimeClassName = ""
			case "manifest":
				mapping.Status.Binding.ManifestDigest = "invalid"
			case "artifact":
				mapping.Status.Binding.ArtifactDigest = "invalid"
			case "size":
				mapping.Status.Binding.ArtifactSizeBytes = -1
			}
			if _, err := HasConsumers(context.Background(), consumerClient(t, mapping), consumerSnapshot()); err == nil {
				t.Fatal("incomplete warm ownership permitted snapshot cleanup")
			}
		})
	}
}

func TestWarmConsumerListFailureAndCancellationFailClosed(t *testing.T) {
	base := consumerClient(t)
	called := false
	c := interceptor.NewClient(base, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*sandboxv1alpha1.WarmMappingList); ok {
			called = true
			return errors.New("warm reader unavailable")
		}
		return c.List(ctx, list, opts...)
	}})
	if _, err := HasConsumers(context.Background(), c, consumerSnapshot()); err == nil || !called {
		t.Fatal("warm List error did not fence cleanup")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := HasConsumers(ctx, base, consumerSnapshot()); err == nil {
		t.Fatal("canceled check allowed cleanup")
	}
}
