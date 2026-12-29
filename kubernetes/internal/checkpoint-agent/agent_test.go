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
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

type fakeCheckpointClient struct {
	called  bool
	request ShimCheckpointRequest
	err     error
}

func (f *fakeCheckpointClient) Checkpoint(_ context.Context, request ShimCheckpointRequest) error {
	f.called = true
	f.request = request
	return f.err
}
func (f *fakeCheckpointClient) Close() error { return nil }

func agentTestClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := k8sruntime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(sandboxv1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.SandboxSnapshot{}).WithObjects(objects...).Build()
}

func TestAgentProcessSnapshotClaimsAndPublishesArtifact(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	checkpointRoot := filepath.Join(tmp, "checkpoints")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "sandbox-0", Namespace: "default", UID: types.UID("pod-uid"), Labels: map[string]string{"batch-sandbox.sandbox.opensandbox.io/name": "sandbox"}}, Spec: corev1.PodSpec{NodeName: "node-221", RuntimeClassName: strptr("kata-fc"), Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi")}}}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "main", ContainerID: "containerd://task-123", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	cpu := resource.MustParse("500m")
	mem := resource.MustParse("128Mi")
	bs := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default"}, Spec: sandboxv1alpha1.BatchSandboxSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: mem}}}}}}}}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "default", UID: types.UID("snap-uid"), Generation: 2}, Spec: sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "sandbox", Policy: sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot}, RuntimeClassName: "kata-fc"}, Status: sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting}}
	client := agentTestClient(t, bs, pod, snapshot)
	shim := &fakeCheckpointClient{}
	a := &Agent{Client: client, NodeName: "node-221", AgentPodUID: "agent-uid", ScratchDir: checkpointRoot, DialShim: func(context.Context, string) (ShimAPI, error) { return shim, nil }, Now: func() time.Time { return time.Date(2026, 11, 17, 1, 0, 0, 0, time.UTC) }}
	a.RuntimeFingerprint = validTestFingerprint
	a.ResolveTaskID = func(context.Context, *corev1.Pod) (string, error) { return "pod-sandbox-456", nil }
	var dialed string
	a.DialShim = func(_ context.Context, socket string) (ShimAPI, error) { dialed = socket; return shim, nil }
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatalf("ProcessSnapshot() error = %v", err)
	}
	if !shim.called || shim.request.ID != "task-123" {
		t.Fatalf("checkpoint request = %+v, called=%v", shim.request, shim.called)
	}
	wantSocket, _ := ShimSocketPath(DefaultContainerdSocket, "k8s.io", "pod-sandbox-456", DefaultContainerdStateDir)
	if dialed != wantSocket {
		t.Fatalf("dialed %q, want Pod sandbox shim %q", dialed, wantSocket)
	}
	got := &sandboxv1alpha1.SandboxSnapshot{}
	if err := client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "snap"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseSucceed {
		t.Fatalf("phase = %s", got.Status.Phase)
	}
	if got.Status.ArtifactURI == "" || got.Status.ArchiveSha256 == "" || got.Status.ArtifactSizeBytes <= 0 {
		t.Fatalf("artifact metadata incomplete: %+v", got.Status)
	}
	if got.Status.RestoreManifestDigest != "" || got.Status.RestoreImageRef != "" {
		t.Fatal("archive-only publication invented resolver metadata")
	}
	if got.Status.SourcePodName != "sandbox-0" || got.Status.SourceNodeName != "node-221" {
		t.Fatalf("source metadata = %s/%s", got.Status.SourcePodName, got.Status.SourceNodeName)
	}
	if got.Status.RestoreWorkloadTemplate == nil {
		t.Fatal("VM snapshot did not record RestoreWorkloadTemplate; prebuilt restore Pod fast path would never trigger")
	}
	if len(got.Status.RestoreWorkloadTemplate.Spec.Containers) != 1 || got.Status.RestoreWorkloadTemplate.Spec.Containers[0].Name != "main" {
		t.Fatalf("restore workload template = %+v", got.Status.RestoreWorkloadTemplate.Spec)
	}
	if got.Status.Resources == nil || got.Status.Resources.CPU != 500 || got.Status.Resources.Memory != 128 {
		t.Fatalf("resources = %+v", got.Status.Resources)
	}
	if got.Annotations[ClaimAgentAnnotation] != "agent-uid" {
		t.Fatalf("claim annotation = %q", got.Annotations[ClaimAgentAnnotation])
	}
}

func TestAgentUsesNodeRuntimeFingerprintProvider(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "sandbox-0", Namespace: "default", UID: types.UID("pod-uid"), Labels: map[string]string{"batch-sandbox.sandbox.opensandbox.io/name": "sandbox"}}, Spec: corev1.PodSpec{NodeName: "node-221", RuntimeClassName: strptr("kata-fc-restore-canary"), Containers: []corev1.Container{{Name: "main"}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "main", ContainerID: "containerd://task-123", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	bs := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default"}}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "default", UID: types.UID("snap-uid"), Generation: 2}, Spec: sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "sandbox", Policy: sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot}, RuntimeClassName: "kata-fc-restore-canary"}, Status: sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting}}
	shim := &fakeCheckpointClient{}
	a := &Agent{Client: agentTestClient(t, bs, pod, snapshot), NodeName: "node-221", AgentPodUID: "agent-uid", ScratchDir: tmp, DialShim: func(context.Context, string) (ShimAPI, error) { return shim, nil }, ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "pod-sandbox-456", nil }, RuntimeFingerprint: func(context.Context, *corev1.Pod) (*sandboxv1alpha1.RuntimeFingerprint, error) {
		return validTestFingerprint(context.Background(), pod)
	}}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatalf("ProcessSnapshot() error = %v", err)
	}
	got := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.Client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "snap"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.RuntimeFingerprint == nil || got.Status.RuntimeFingerprint.KataCommit != "kata-commit" || got.Status.RuntimeFingerprint.RuntimeConfigDigest != "sha256:"+strings.Repeat("c", 64) {
		t.Fatalf("runtime fingerprint = %+v", got.Status.RuntimeFingerprint)
	}
}

func TestAgentFailsClosedWhenRestoreRootHasNoPublisher(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "sandbox-0", Namespace: "default", UID: types.UID("pod-uid"), Labels: map[string]string{"batch-sandbox.sandbox.opensandbox.io/name": "sandbox"}}, Spec: corev1.PodSpec{NodeName: "node-221", RuntimeClassName: strptr("kata-fc"), Containers: []corev1.Container{{Name: "main"}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "main", ContainerID: "containerd://task-123", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	bs := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default"}}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "default", UID: types.UID("snap-uid"), Generation: 1}, Spec: sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "sandbox", Policy: sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot}, RuntimeClassName: "kata-fc"}, Status: sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting}}
	shim := &fakeCheckpointClient{}
	a := &Agent{Client: agentTestClient(t, bs, pod, snapshot), NodeName: "node-221", AgentPodUID: "agent-uid", ScratchDir: tmp, RestoreArtifactRoot: filepath.Join(tmp, "resolver"), DialShim: func(context.Context, string) (ShimAPI, error) { return shim, nil }, ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "pod-sandbox-456", nil }, RuntimeFingerprint: validTestFingerprint}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatalf("ProcessSnapshot() error = %v", err)
	}
	if shim.called {
		t.Fatal("checkpoint runtime must not run without a trusted restore publisher")
	}
	got := loadClaimSnapshot(t, a.Client)
	if got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseFailed || got.Status.ErrorCode != ErrorCapabilityUnsupported {
		t.Fatalf("phase/error = %s/%s, want Failed/%s", got.Status.Phase, got.Status.ErrorCode, ErrorCapabilityUnsupported)
	}
}

func validTestFingerprint(_ context.Context, pod *corev1.Pod) (*sandboxv1alpha1.RuntimeFingerprint, error) {
	digest := "sha256:" + strings.Repeat("c", 64)
	return &sandboxv1alpha1.RuntimeFingerprint{RuntimeClassName: derefString(pod.Spec.RuntimeClassName), RuntimeHandler: "kata-fc-restore-canary", RuntimeType: "io.containerd.kata.v2", RuntimePath: "/opt/kata/bin/containerd-shim-kata-v2", RuntimeConfigPath: "/opt/kata/share/defaults/kata-containers/configuration-fc-noshare.toml", RuntimeSnapshotter: "devmapper", RuntimeSandboxer: "podsandbox", ContainerdNamespace: "k8s.io", KataCommit: "kata-commit", KataPatchSetDigest: digest, FirecrackerVersion: "1.12.1", GuestKernelDigest: digest, GuestRootfsDigest: digest, KataAgentDigest: digest, ContainerdVersion: "1.6.16", RuntimeConfigDigest: digest, CPUFeatureSet: digest}, nil
}

func TestCollectRuntimeFingerprintUsesNodeFilesAndVersions(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "configuration.toml")
	if err := os.WriteFile(configPath, []byte("vsock_fs_daemon = \"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KATA_RUNTIME_CONFIG_PATH", configPath)
	t.Setenv("CONTAINERD_VERSION", "1.6.16")
	t.Setenv("RUNTIME_HANDLER", "kata-fc-restore-canary")
	t.Setenv("RUNTIME_SNAPSHOTTER", "devmapper")
	t.Setenv("RUNTIME_SANDBOXER", "podsandbox")
	t.Setenv("CONTAINERD_NAMESPACE", "k8s.io")
	t.Setenv("KATA_COMMIT", "kata-commit")
	pod := &corev1.Pod{Spec: corev1.PodSpec{RuntimeClassName: strptr("kata-fc-restore-canary")}}
	fingerprint, err := collectRuntimeFingerprint(context.Background(), pod)
	if err != nil {
		t.Fatal(err)
	}
	if fingerprint.RuntimeConfigDigest == "" || fingerprint.KataCommit != "kata-commit" || fingerprint.ContainerdVersion != "1.6.16" || fingerprint.RuntimeHandler != "kata-fc-restore-canary" || fingerprint.RuntimeConfigPath != configPath || fingerprint.RuntimeSnapshotter != "devmapper" || fingerprint.RuntimeSandboxer != "podsandbox" || fingerprint.ContainerdNamespace != "k8s.io" {
		t.Fatalf("fingerprint = %+v", fingerprint)
	}
}

func TestValidateRuntimeFingerprintRequiresHandlerBinding(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{RuntimeClassName: strptr("kata-fc-restore-canary")}}
	fingerprint, _ := validTestFingerprint(context.Background(), pod)
	fingerprint.RuntimeHandler = ""
	if err := validateRuntimeFingerprint(fingerprint, "kata-fc-restore-canary"); err == nil || !strings.Contains(err.Error(), "runtimeHandler") {
		t.Fatalf("validateRuntimeFingerprint() error = %v, want runtimeHandler failure", err)
	}
}

func TestCollectRuntimeFingerprintDoesNotUseWorkloadImageAsGuestRootfs(t *testing.T) {
	t.Setenv("GUEST_ROOTFS_DIGEST", "")
	t.Setenv("GUEST_ROOTFS_PATH", "")
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "main", ImageID: "docker-pullable://user-image@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}}
	fingerprint, _ := collectRuntimeFingerprint(context.Background(), pod)
	if fingerprint != nil && fingerprint.GuestRootfsDigest != "" {
		t.Fatalf("guest rootfs was inferred from the workload image: %s", fingerprint.GuestRootfsDigest)
	}
}

func TestCollectRuntimeFingerprintHashesSelectedConfigPath(t *testing.T) {
	dir := t.TempDir()
	selected := filepath.Join(dir, "selected.toml")
	legacy := filepath.Join(dir, "legacy.toml")
	if err := os.WriteFile(selected, []byte("selected config"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("legacy config"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNTIME_CONFIG_PATH", selected)
	t.Setenv("KATA_RUNTIME_CONFIG_PATH", legacy)
	t.Setenv("RUNTIME_CONFIG_DIGEST", "")
	pod := &corev1.Pod{}
	fingerprint, err := collectRuntimeFingerprint(context.Background(), pod)
	if err != nil {
		t.Fatal(err)
	}
	// SHA-256 of the literal selected-file content, independent of fileDigest.
	want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("selected config")))
	if fingerprint.RuntimeConfigPath != selected || fingerprint.RuntimeConfigDigest != want {
		t.Fatalf("selected config fingerprint = %+v, want digest %s", fingerprint, want)
	}
}

func TestAgentFingerprintFailurePreventsRuntimeCheckpoint(t *testing.T) {
	snapshot, pod := claimFixture()
	c := agentTestClient(t, snapshot, pod)
	shim := &fakeCheckpointClient{}
	a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: t.TempDir(), ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil }, DialShim: func(context.Context, string) (ShimAPI, error) { return shim, nil }, RuntimeFingerprint: func(context.Context, *corev1.Pod) (*sandboxv1alpha1.RuntimeFingerprint, error) {
		return nil, errors.New("runtime inventory missing")
	}}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	got := loadClaimSnapshot(t, c)
	if got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseFailed || got.Status.ErrorCode != ErrorRuntimeIncompatible || shim.called {
		t.Fatalf("phase=%s, code=%s, runtimeCalled=%v", got.Status.Phase, got.Status.ErrorCode, shim.called)
	}
}

func TestAgentRejectsIncompleteFingerprintBeforeCheckpoint(t *testing.T) {
	snapshot, pod := claimFixture()
	c := agentTestClient(t, snapshot, pod)
	shim := &fakeCheckpointClient{}
	a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: t.TempDir(), ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil }, DialShim: func(context.Context, string) (ShimAPI, error) { return shim, nil }, RuntimeFingerprint: func(context.Context, *corev1.Pod) (*sandboxv1alpha1.RuntimeFingerprint, error) {
		return &sandboxv1alpha1.RuntimeFingerprint{RuntimeClassName: "kata-fc", ContainerdVersion: "unknown"}, nil
	}}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	got := loadClaimSnapshot(t, c)
	if got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseFailed || got.Status.ErrorCode != ErrorRuntimeIncompatible || shim.called || got.Status.ArtifactURI != "" {
		t.Fatalf("incomplete fingerprint admitted: status=%+v, runtimeCalled=%v", got.Status, shim.called)
	}
}

func TestAgentWatchScopeDoesNotClaimOtherRuntimeOrNamespace(t *testing.T) {
	for _, tc := range []struct {
		name, namespace string
		classes         []string
	}{
		{"namespace", "isolated-canary", []string{"kata-fc"}},
		{"runtime", "default", []string{"kata-fc-restore-canary"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, pod := claimFixture()
			c := agentTestClient(t, snapshot, pod)
			a := &Agent{Client: c, NodeName: "node-221", AgentPodUID: "agent-221", Namespace: tc.namespace, RuntimeClassAllowList: tc.classes}
			if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
				t.Fatal(err)
			}
			got := loadClaimSnapshot(t, c)
			if got.Annotations[ClaimAgentAnnotation] != "" || got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseCommitting {
				t.Fatalf("out-of-scope request was claimed or mutated: %+v", got)
			}
		})
	}
}

func TestCPUFingerprintIgnoresFrequencyAndFlagOrdering(t *testing.T) {
	first, err := cpuFingerprint([]byte("processor : 0\nvendor_id : GenuineIntel\ncpu family : 6\nmodel : 165\nstepping : 5\ncpu MHz : 800.1\nflags : sse vmx fpu\n"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := cpuFingerprint([]byte("processor : 0\nvendor_id : GenuineIntel\ncpu family : 6\nmodel : 165\nstepping : 5\ncpu MHz : 3100.0\nflags : vmx fpu sse\n"))
	if err != nil || first != second {
		t.Fatalf("CPU fingerprint is unstable: %s vs %s (%v)", first, second, err)
	}
	different, err := cpuFingerprint([]byte("processor : 0\nvendor_id : GenuineIntel\ncpu family : 6\nmodel : 165\nstepping : 5\nflags : fpu sse\n"))
	if err != nil || different == first {
		t.Fatalf("CPU feature mismatch was ignored: %s (%v)", different, err)
	}
}

func TestFingerprintFileDigestHonorsCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(path, []byte("runtime-identity"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fileDigest(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v, want context cancellation", err)
	}
}

func TestAgentProcessSnapshotSkipsOtherNodeAndFencesExistingClaim(t *testing.T) {
	t.Parallel()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "sandbox-0", Namespace: "default", Labels: map[string]string{"batch-sandbox.sandbox.opensandbox.io/name": "sandbox"}}, Spec: corev1.PodSpec{NodeName: "node-other", RuntimeClassName: strptr("kata-fc")}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	bs := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default"}}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "default", UID: types.UID("snap-uid"), Generation: 1, Annotations: map[string]string{ClaimAgentAnnotation: "other-agent"}}, Spec: sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "sandbox", Policy: sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot}}, Status: sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting}}
	a := &Agent{Client: agentTestClient(t, bs, pod, snapshot), NodeName: "node-221", AgentPodUID: "agent-uid"}
	if err := a.ProcessSnapshot(context.Background(), snapshot); err != nil {
		t.Fatalf("ProcessSnapshot() error = %v", err)
	}
	got := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.Client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "snap"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseCommitting {
		t.Fatalf("phase changed for foreign node/claim: %s", got.Status.Phase)
	}
}

func TestClassifyCheckpointErrorMarksRuntimeCapabilityFailures(t *testing.T) {
	if got := classifyCheckpointError(errors.New("snapshot is not supported with vsock filesystem sharing")); got != ErrorCapabilityUnsupported {
		t.Fatalf("classifyCheckpointError() = %q", got)
	}
	if got := classifyCheckpointError(errors.New("rpc timeout")); got != ErrorCheckpointFailed {
		t.Fatalf("classifyCheckpointError() = %q", got)
	}
}

func strptr(v string) *string { return &v }
