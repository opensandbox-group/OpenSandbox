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

package checkpointagent

import (
	"context"
	"errors"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func claimFixture() (*sandboxv1alpha1.SandboxSnapshot, *corev1.Pod) {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "default", UID: "snapshot-uid", Generation: 1},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName: "source", RuntimeClassName: "kata-fc",
			Policy: sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot},
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting, SourcePodName: "source-0", SourcePodUID: "source-pod-uid",
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "source-0", Namespace: "default", UID: "source-pod-uid"},
		Spec:       corev1.PodSpec{NodeName: "node-221", RuntimeClassName: strptr("kata-fc"), Containers: []corev1.Container{{Name: "sandbox"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "sandbox", ContainerID: "containerd://workload-task", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}},
	}
	return snapshot, pod
}

func TestAgentRejectsRecordedSourcePodUIDMismatchBeforeClaim(t *testing.T) {
	snapshot, pod := claimFixture()
	pod.UID = "replacement-pod-uid"
	c := agentTestClient(t, snapshot, pod)
	a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", Timeout: time.Minute}

	if err := a.ProcessSnapshot(context.Background(), snapshot); err == nil {
		t.Fatal("ProcessSnapshot() unexpectedly claimed a replacement source Pod")
	}
	got := loadClaimSnapshot(t, c)
	if got.Annotations[ClaimAgentAnnotation] != "" || got.Annotations[ClaimOperationAnnotation] != "" || got.Annotations[ClaimDeadlineAnnotation] != "" {
		t.Fatalf("replacement source Pod was claimed: %v", got.Annotations)
	}
}

func loadClaimSnapshot(t *testing.T, c client.Client) *sandboxv1alpha1.SandboxSnapshot {
	t.Helper()
	got := &sandboxv1alpha1.SandboxSnapshot{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "snap"}, got); err != nil {
		t.Fatal(err)
	}
	return got
}

// The first reconciler to see a CR is not necessarily on the source node.
// It must leave the operation available for that node instead of stealing it.
func TestAgentOnlySourceNodeClaimsCheckpoint(t *testing.T) {
	snapshot, pod := claimFixture()
	c := agentTestClient(t, snapshot, pod)
	wrongNode := &Agent{Client: c, NodeName: "node-219", AgentPodUID: "agent-219"}
	if err := wrongNode.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	got := loadClaimSnapshot(t, c)
	if got.Annotations[ClaimAgentAnnotation] != "" {
		t.Fatalf("non-source node claimed checkpoint: %v", got.Annotations)
	}
	shim := &fakeCheckpointClient{err: errors.New("snapshot is not supported with vsock filesystem sharing")}
	sourceNode := &Agent{
		Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: t.TempDir(),
		RuntimeFingerprint: validTestFingerprint,
		ResolveTaskID:      func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
		DialShim:           func(context.Context, string) (ShimAPI, error) { return shim, nil },
	}
	if err := sourceNode.ProcessSnapshot(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	got = loadClaimSnapshot(t, c)
	if got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseFailed || got.Status.ErrorCode != ErrorCapabilityUnsupported || got.Annotations[ClaimAgentAnnotation] != "agent-221" {
		t.Fatalf("source node could not consume its operation: %+v", got)
	}
}

// A persisted claim means an earlier checkpoint may already have run. Even
// its owner cannot repeat it merely because a watch redelivers the CR.
func TestAgentUncertainClaimDoesNotReplayCheckpoint(t *testing.T) {
	now := time.Date(2026, 11, 17, 2, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name        string
		annotations map[string]string
	}{
		{"same-agent", map[string]string{ClaimAgentAnnotation: "agent-221", ClaimOperationAnnotation: "snapshot-uid-1", ClaimDeadlineAnnotation: now.Add(time.Minute).Format(time.RFC3339Nano)}},
		{"expired", map[string]string{ClaimAgentAnnotation: "agent-221", ClaimOperationAnnotation: "snapshot-uid-1", ClaimDeadlineAnnotation: now.Add(-time.Minute).Format(time.RFC3339Nano)}},
		{"partial-owner", map[string]string{ClaimAgentAnnotation: "agent-221"}},
		{"partial-operation", map[string]string{ClaimOperationAnnotation: "snapshot-uid-1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot, pod := claimFixture()
			snapshot.Annotations = test.annotations
			c := agentTestClient(t, snapshot, pod)
			shim := &fakeCheckpointClient{err: errors.New("runtime result unknown")}
			a := &Agent{
				Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: t.TempDir(),
				Now:           func() time.Time { return now },
				ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
				DialShim:      func(context.Context, string) (ShimAPI, error) { return shim, nil },
			}
			if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
				t.Fatal(err)
			}
			got := loadClaimSnapshot(t, c)
			if got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseCommitting || got.Status.ErrorCode != "" || got.Annotations[ClaimDeadlineAnnotation] != test.annotations[ClaimDeadlineAnnotation] || shim.called {
				t.Fatalf("uncertain operation was replayed or rewritten: phase=%s, annotations=%v, runtimeCalled=%v", got.Status.Phase, got.Annotations, shim.called)
			}
		})
	}
}

type callbackCheckpointClient struct {
	checkpoint func() error
}

func (c *callbackCheckpointClient) Checkpoint(context.Context, ShimCheckpointRequest) error {
	return c.checkpoint()
}

func (*callbackCheckpointClient) Close() error { return nil }

func TestAgentExpiredClaimCannotPublishResult(t *testing.T) {
	snapshot, pod := claimFixture()
	c := agentTestClient(t, snapshot, pod)
	now := time.Date(2026, 11, 17, 2, 0, 0, 0, time.UTC)
	a := &Agent{
		Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: t.TempDir(), Timeout: time.Minute,
		RuntimeFingerprint: validTestFingerprint,
		Now:                func() time.Time { return now },
		ResolveTaskID:      func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
		DialShim: func(context.Context, string) (ShimAPI, error) {
			return &callbackCheckpointClient{checkpoint: func() error {
				now = now.Add(2 * time.Minute)
				return errors.New("late runtime result")
			}}, nil
		},
	}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	got := loadClaimSnapshot(t, c)
	if got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseCommitting || got.Status.ErrorCode != "" {
		t.Fatalf("expired result changed snapshot status: %+v", got.Status)
	}
}

func TestAgentDoesNotClaimWhenSourcePodIsUnavailable(t *testing.T) {
	snapshot, _ := claimFixture()
	c := agentTestClient(t, snapshot)
	a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", Timeout: time.Minute}

	err := a.ProcessSnapshot(context.Background(), snapshot)
	if err == nil {
		t.Fatal("ProcessSnapshot() unexpectedly succeeded without a source Pod")
	}
	got := loadClaimSnapshot(t, c)
	if got.Annotations[ClaimAgentAnnotation] != "" || got.Annotations[ClaimOperationAnnotation] != "" || got.Annotations[ClaimDeadlineAnnotation] != "" {
		t.Fatalf("source-unavailable snapshot was claimed: %v", got.Annotations)
	}
	if got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseCommitting {
		t.Fatalf("source-unavailable snapshot phase changed: %s", got.Status.Phase)
	}
}

func TestAgentRejectsSourceReplacementAfterClaim(t *testing.T) {
	for _, replacement := range []string{"pod", "container"} {
		t.Run(replacement, func(t *testing.T) {
			snapshot, pod := claimFixture()
			c := agentTestClient(t, snapshot, pod)
			shim := &fakeCheckpointClient{err: errors.New("checkpoint must not run")}
			a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: t.TempDir(),
				ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
				DialShim:      func(context.Context, string) (ShimAPI, error) { return shim, nil },
				RuntimeFingerprint: func(ctx context.Context, source *corev1.Pod) (*sandboxv1alpha1.RuntimeFingerprint, error) {
					if replacement == "pod" {
						if err := c.Delete(ctx, pod); err != nil {
							t.Fatal(err)
						}
						pod.ResourceVersion = ""
						pod.UID = "replacement-pod"
						if err := c.Create(ctx, pod); err != nil {
							t.Fatal(err)
						}
					} else {
						pod.Status.ContainerStatuses[0].ContainerID = "containerd://replacement-task"
						if err := c.Status().Update(ctx, pod); err != nil {
							t.Fatal(err)
						}
					}
					return validTestFingerprint(ctx, source)
				},
			}
			if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
				t.Fatal(err)
			}
			got := loadClaimSnapshot(t, c)
			if shim.called || got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseFailed || got.Status.ErrorCode != ErrorSourceNotFound {
				t.Fatalf("replacement was not rejected before checkpoint: called=%v status=%+v", shim.called, got.Status)
			}
		})
	}
}

func TestAgentDoesNotFallbackWhenRecordedSourcePodIsMissing(t *testing.T) {
	snapshot, _ := claimFixture()
	replacement := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "replacement-0",
			Namespace: "default",
			Labels:    map[string]string{"batch-sandbox.sandbox.opensandbox.io/name": "source"},
		},
		Spec:   corev1.PodSpec{NodeName: "node-221"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	c := agentTestClient(t, snapshot, replacement)
	a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", Timeout: time.Minute}

	if err := a.ProcessSnapshot(context.Background(), snapshot); err == nil {
		t.Fatal("ProcessSnapshot() unexpectedly fell back to a replacement Pod")
	}
	got := loadClaimSnapshot(t, c)
	if got.Annotations[ClaimAgentAnnotation] != "" || got.Annotations[ClaimOperationAnnotation] != "" || got.Annotations[ClaimDeadlineAnnotation] != "" {
		t.Fatalf("missing recorded source Pod was claimed through fallback: %v", got.Annotations)
	}
}
