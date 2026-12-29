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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func consumerClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sandboxv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func consumerSnapshot() *sandboxv1alpha1.SandboxSnapshot {
	return &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: "test", UID: "snapshot-uid", Generation: 1}}
}

func TestSnapshotConsumerIdentityAndLifecycle(t *testing.T) {
	for _, mode := range []string{"empty", "pending", "failed", "deleting", "missing-uid", "foreign-uid", "foreign-namespace", "changed-spec", "corrupt-binding", "orphan-pod", "terminating-pod", "foreign-pod", "unknown-restore-pod"} {
		t.Run(mode, func(t *testing.T) {
			snapshot := consumerSnapshot()
			request := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "restore", Namespace: "test", UID: "restore-uid", Annotations: map[string]string{RestoreSnapshotUIDAnnotation: string(snapshot.UID)}}, Spec: sandboxv1alpha1.BatchSandboxSpec{RestoreFromSnapshot: snapshot.Name}}
			objects := []client.Object{}
			want, wantErr := true, false
			switch mode {
			case "empty":
				want = false
			case "failed":
				request.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseFailed
			case "deleting":
				now := metav1.Now()
				request.DeletionTimestamp = &now
				request.Finalizers = []string{RestoreConsumerFinalizer}
			case "missing-uid":
				delete(request.Annotations, RestoreSnapshotUIDAnnotation)
			case "foreign-uid":
				request.Annotations[RestoreSnapshotUIDAnnotation] = "other"
				want = false
			case "foreign-namespace":
				request.Namespace = "other"
				want = false
			case "changed-spec":
				request.Spec.RestoreFromSnapshot = "other"
				request.Annotations[RestoreSnapshotUIDAnnotation] = "other"
				request.Annotations[RestoreConsumerBindingAnnotation] = `{"snapshotName":"snapshot","snapshotUID":"snapshot-uid","snapshotGeneration":1}`
			case "corrupt-binding":
				request.Annotations[RestoreConsumerBindingAnnotation] = "broken"
				wantErr = true
			case "orphan-pod", "terminating-pod", "foreign-pod", "unknown-restore-pod":
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "orphan", Namespace: "test", UID: "pod-uid", Annotations: map[string]string{RestoreSnapshotUIDAnnotation: string(snapshot.UID), RestorePodAnnotation: "true"}}}
				if mode == "terminating-pod" {
					now := metav1.Now()
					pod.DeletionTimestamp = &now
					pod.Finalizers = []string{"test/hold"}
					pod.Status.Phase = corev1.PodFailed
				}
				if mode == "foreign-pod" {
					pod.Annotations[RestoreSnapshotUIDAnnotation] = "other"
					want = false
				}
				if mode == "unknown-restore-pod" {
					delete(pod.Annotations, RestoreSnapshotUIDAnnotation)
				}
				objects = append(objects, pod)
			}
			if mode != "empty" && len(objects) == 0 {
				objects = append(objects, request)
			}
			got, err := HasConsumers(context.Background(), consumerClient(t, objects...), snapshot)
			if wantErr {
				if err == nil {
					t.Fatal("corrupt consumer binding permitted cleanup")
				}
				return
			}
			if err != nil || got != want {
				t.Fatalf("in use=%v, error=%v; want %v", got, err, want)
			}
		})
	}
}

func TestSnapshotConsumerListErrorsAndCancellationFailClosed(t *testing.T) {
	for _, kind := range []string{"requests", "pods", "canceled"} {
		t.Run(kind, func(t *testing.T) {
			base := consumerClient(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if kind == "canceled" {
				cancel()
			}
			called := false
			c := interceptor.NewClient(base, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				_, requests := list.(*sandboxv1alpha1.BatchSandboxList)
				if (kind == "requests" && requests) || (kind == "pods" && !requests) {
					called = true
					return errors.New("list failed")
				}
				return c.List(ctx, list, opts...)
			}})
			if _, err := HasConsumers(ctx, c, consumerSnapshot()); err == nil {
				t.Fatal("missing authoritative state permitted cleanup")
			}
			if kind != "canceled" && !called {
				t.Fatal("expected list failure not exercised")
			}
		})
	}
}

func TestCleanupAcknowledgmentRejectsAmbiguousRecords(t *testing.T) {
	snapshot := consumerSnapshot()
	snapshot.Annotations = map[string]string{CheckpointNodeAnnotation: "node-221", CheckpointOperationAnnotation: "operation", CheckpointDeadlineAnnotation: time.Now().Add(-time.Minute).Format(time.RFC3339Nano)}
	valid := `{"snapshotUID":"snapshot-uid","generation":1,"nodeName":"node-221","operationID":"operation"}`
	for _, raw := range []string{"", "broken", valid + " {}", `{"snapshotUID":"snapshot-uid","generation":1,"nodeName":"node-221","operationID":"operation","unexpected":true}`} {
		snapshot.Annotations[CleanupAckAnnotation] = raw
		if CleanupAcknowledged(snapshot, time.Now()) {
			t.Fatal("ambiguous acknowledgment accepted")
		}
	}
	snapshot.Annotations[CleanupAckAnnotation] = valid
	if !CleanupAcknowledged(snapshot, time.Now()) {
		t.Fatal("valid exact acknowledgment rejected")
	}
}
