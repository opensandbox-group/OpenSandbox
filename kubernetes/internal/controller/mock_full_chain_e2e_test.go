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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	checkpointagent "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/checkpoint-agent"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils/expectations"
)

type mockChainShim struct {
	checkpointCalls int
}

func (m *mockChainShim) Checkpoint(_ context.Context, request checkpointagent.ShimCheckpointRequest) error {
	m.checkpointCalls++
	if request.ID == "" || request.Path == "" {
		return fmt.Errorf("mock checkpoint request is incomplete")
	}
	if err := os.MkdirAll(request.Path, 0o750); err != nil {
		return err
	}
	files := map[string]string{
		"spec.dump":   `{"ociVersion":"1.0.2","process":{"args":["/bin/sh"]}}`,
		"status.dump": `{"id":"workload-1","metadata":{"name":"main"},"state":1}`,
		"config.dump": `{"id":"workload-1","name":"workload-1","source":{"sandbox_id":"sandbox-1","infra":{"guest_id":"infra-1","init_exec_token":"infra-token"},"workload":{"guest_id":"workload-1","init_exec_token":"workload-token"}},"block_drives":[{"guest_id":"infra-1","block_drive_id":"drive_0","slot":"drive_0","file":"rootfs-diff.drive_0","format":"raw"},{"guest_id":"workload-1","block_drive_id":"drive_1","slot":"drive_1","file":"rootfs-diff.drive_1","format":"raw"}]}`,
		"memory":      "continuity-state", "state": "device-state", "rootfs-diff.drive_0": "infra-disk", "rootfs-diff.drive_1": "workload-disk",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(request.Path, name), []byte(body), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func chainManifestInput(source, runtimeClass string) checkpointagent.RestoreManifestInput {
	digest := "sha256:" + strings.Repeat("a", 64)
	return checkpointagent.RestoreManifestInput{
		LogicalTemplate: runtimeClass, ProfileID: "profile-1", Architecture: "x86_64", CPUTemplate: "T2", ProfileStatus: "verified", ProfileEvidence: "component-test",
		BOM:       checkpointagent.RestoreBOM{Firecracker: digest, Jailer: digest, Kernel: digest, Rootfs: digest, Shim: digest, Agent: digest},
		Resources: checkpointagent.RestoreResources{VCPUs: 1, MemoryMiB: 128},
		Source:    checkpointagent.RestoreSource{SandboxID: "sandbox-1", Infra: checkpointagent.RestoreGuest{GuestID: "infra-1", InitExecToken: "infra-token"}, Workload: checkpointagent.RestoreGuest{GuestID: "workload-1", InitExecToken: "workload-token"}},
		Disks: []checkpointagent.RestoreDisk{
			{Role: "infra", Slot: "drive_0", SnapshotKey: "infra-key", LeaseID: "infra-lease", OwnerID: "infra-1", Device: checkpointagent.RestoreDeviceDeclaration{Major: 8, Minor: 1, DMUUID: "infra-device"}},
			{Role: "workload", Slot: "drive_1", SnapshotKey: "workload-key", LeaseID: "workload-lease", OwnerID: "workload-1", Device: checkpointagent.RestoreDeviceDeclaration{Major: 8, Minor: 2, DMUUID: "workload-device"}},
		},
		MemoryPath: filepath.Join(source, "memory"), StatePath: filepath.Join(source, "state"), ConfigDumpPath: filepath.Join(source, "config.dump"),
	}
}

func (m *mockChainShim) Close() error {
	return nil
}

func mockChainFingerprint(runtimeClass string) *sandboxv1alpha1.RuntimeFingerprint {
	digest := "sha256:" + strings.Repeat("a", 64)
	return &sandboxv1alpha1.RuntimeFingerprint{
		RuntimeClassName:    runtimeClass,
		RuntimeHandler:      runtimeClass,
		RuntimeType:         "firecracker",
		RuntimePath:         "/opt/kata/bin/kata-runtime",
		RuntimeConfigPath:   "/opt/kata/configuration.toml",
		RuntimeSnapshotter:  "devmapper",
		RuntimeSandboxer:    "podsandbox",
		ContainerdNamespace: "k8s.io",
		KataCommit:          "mock-kata",
		KataPatchSetDigest:  digest,
		FirecrackerVersion:  "mock-firecracker",
		GuestKernelDigest:   digest,
		GuestRootfsDigest:   digest,
		KataAgentDigest:     digest,
		ContainerdVersion:   "mock-containerd",
		RuntimeConfigDigest: digest,
		CPUFeatureSet:       digest,
	}
}

func mockChainScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))
	return scheme
}

func TestOSEP0015MockFullChainCheckpointToRestore(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	stage := func(name string, began time.Time) {
		t.Logf("timing stage=%s duration_ms=%d elapsed_ms=%d", name, time.Since(began).Milliseconds(), time.Since(start).Milliseconds())
	}

	const (
		namespace    = "osep0015-mock"
		sourceName   = "source-sbx"
		snapshotName = "snap-mock-full-chain"
		runtimeClass = "kata-fc-restore-canary"
		nodeName     = "node-mock"
	)
	scheme := mockChainScheme(t)
	sourceUID := types.UID("source-pod-uid")
	snapshotUID := types.UID("snapshot-uid")
	restoreUID := types.UID("restore-sandbox-uid")

	source := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "source-sbx-pod",
			Namespace: namespace,
			UID:       sourceUID,
			Labels: map[string]string{
				"batch-sandbox.sandbox.opensandbox.io/name": sourceName,
			},
		},
		Spec: corev1.PodSpec{
			RuntimeClassName: ptr.To(runtimeClass),
			NodeName:         nodeName,
			Containers: []corev1.Container{{
				Name:  "workload",
				Image: "mock/source",
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        "workload",
				ContainerID: "containerd://source-task",
				State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       snapshotName,
			Namespace:  namespace,
			UID:        snapshotUID,
			Generation: 1,
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName:      sourceName,
			RuntimeClassName: runtimeClass,
			Policy: sandboxv1alpha1.SnapshotPolicy{
				Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot,
			},
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting,
		},
	}
	store := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&corev1.Pod{}, &sandboxv1alpha1.SandboxSnapshot{}, &sandboxv1alpha1.BatchSandbox{}).
		WithObjects(source, snapshot).
		Build()

	scratch := t.TempDir()
	shim := &mockChainShim{}
	manifestInputCalls, importCalls := 0, 0
	var expectedManifestDigest string
	agent := &checkpointagent.Agent{
		Client:                      store,
		NodeName:                    nodeName,
		AgentPodUID:                 "agent-pod-uid",
		ContainerdSocket:            "/run/mock/containerd.sock",
		ContainerdStateDir:          "/run/mock",
		ContainerdNamespace:         "k8s.io",
		ScratchDir:                  scratch,
		Namespace:                   namespace,
		RuntimeClassAllowList:       []string{runtimeClass},
		ArtifactStore:               checkpointagent.NewOCIFileArtifactStore(filepath.Join(scratch, "store")),
		RestoreArtifactRoot:         filepath.Join(scratch, "resolver"),
		TrustedRestoreManifestInput: true,
		OCIImporter:                 &checkpointagent.ContainerdOCIImporter{Namespace: "k8s.io", Runner: func(context.Context, string, ...string) ([]byte, error) { importCalls++; return nil, nil }},
		Timeout:                     time.Minute,
		ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) {
			return "source-task", nil
		},
		DialShim: func(context.Context, string) (checkpointagent.ShimAPI, error) {
			return shim, nil
		},
		RuntimeFingerprint: func(context.Context, *corev1.Pod) (*sandboxv1alpha1.RuntimeFingerprint, error) {
			return mockChainFingerprint(runtimeClass), nil
		},
		RestoreManifestInput: func(ctx context.Context, source string, _ *sandboxv1alpha1.SandboxSnapshot, _ *corev1.Pod, _ *sandboxv1alpha1.RuntimeFingerprint) (checkpointagent.RestoreManifestInput, error) {
			manifestInputCalls++
			input := chainManifestInput(source, runtimeClass)
			_, _, digest, err := checkpointagent.BuildRestoreManifest(ctx, input)
			expectedManifestDigest = digest
			return input, err
		},
		Now: func() time.Time { return time.Now() },
	}

	checkpointStarted := time.Now()
	require.NoError(t, agent.ProcessSnapshot(ctx, snapshot))
	stage("checkpoint-agent", checkpointStarted)
	readySnapshot := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: snapshotName}, readySnapshot))
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, readySnapshot.Status.Phase, "publication code=%s conditions=%v", readySnapshot.Status.ErrorCode, readySnapshot.Status.Conditions)
	require.Equal(t, 1, shim.checkpointCalls)
	require.Equal(t, 1, manifestInputCalls)
	require.Equal(t, 1, importCalls)

	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, readySnapshot.Status.Phase)
	require.NotEmpty(t, readySnapshot.Status.ArtifactURI)
	require.Greater(t, readySnapshot.Status.ArtifactSizeBytes, int64(0))
	require.NotEmpty(t, expectedManifestDigest)
	require.Equal(t, expectedManifestDigest, readySnapshot.Status.RestoreManifestDigest)
	require.Equal(t, "docker.io/osb-vm-snap/"+string(snapshotUID)+":latest", readySnapshot.Status.RestoreImageRef)
	require.NotNil(t, readySnapshot.Status.RuntimeFingerprint)
	require.Equal(t, nodeName, readySnapshot.Status.SourceNodeName)
	require.Equal(t, string(sourceUID), readySnapshot.Status.SourcePodUID)

	artifactStarted := time.Now()
	require.NoError(t, checkpointagent.VerifyArtifact(checkpointagent.ArtifactRef{
		URI:       readySnapshot.Status.ArtifactURI,
		Digest:    readySnapshot.Status.ArchiveSha256,
		SizeBytes: readySnapshot.Status.ArtifactSizeBytes,
		MediaType: readySnapshot.Status.ArtifactMediaType,
	}))
	stage("artifact-verify", artifactStarted)

	restore := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "restore-sbx",
			Namespace:  namespace,
			UID:        restoreUID,
			Generation: 1,
			Annotations: map[string]string{
				AnnotationRestoreSnapshotUID:        string(snapshotUID),
				AnnotationRestoreSnapshotGeneration: "1",
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			RestoreFromSnapshot: snapshotName,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RuntimeClassName: ptr.To(runtimeClass),
					Containers: []corev1.Container{{
						Name:  "workload",
						Image: "placeholder",
					}},
				},
			},
		},
	}
	require.NoError(t, store.Create(ctx, restore))

	healthCalls := 0
	executor := &KubernetesRestoreExecutor{RuntimeInfoVerifier: restoreFixtureRuntimeInfo,
		Client:  store,
		Scheme:  scheme,
		Timeout: time.Minute,
		HealthProbe: func(_ context.Context, pod *corev1.Pod) error {
			healthCalls++
			if pod.Annotations[AnnotationKataRestoreManifest] != readySnapshot.Status.RestoreManifestDigest {
				return fmt.Errorf("restore manifest was not propagated to Pod")
			}
			return nil
		},
	}
	reconciler := &BatchSandboxReconciler{
		Client:              store,
		Scheme:              scheme,
		RestoreExecutor:     executor,
		StatusRVExpectation: expectations.NewResourceVersionExpectation(),
	}

	restoreStarted := time.Now()
	currentRestore := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: restore.Name}, currentRestore))
	dispatchRestoreForTest(t, reconciler, currentRestore)
	stage("restore-pod-create", restoreStarted)

	restorePod := &corev1.Pod{}
	require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "restore-sbx-0"}, restorePod))
	require.Equal(t, runtimeClass, *restorePod.Spec.RuntimeClassName)
	require.Equal(t, corev1.PullNever, restorePod.Spec.Containers[0].ImagePullPolicy)
	require.Equal(t, readySnapshot.Status.RestoreImageRef, restorePod.Spec.Containers[0].Image)
	require.Equal(t, readySnapshot.Status.RestoreManifestDigest, restorePod.Annotations[AnnotationKataRestoreManifest])

	restorePod.Status = corev1.PodStatus{
		Phase: corev1.PodRunning,
		PodIP: "10.250.0.42",
		Conditions: []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: corev1.ConditionTrue,
		}},
	}
	require.NoError(t, store.Status().Update(ctx, restorePod))

	restoreReadyStarted := time.Now()
	currentRestore = &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: restore.Name}, currentRestore))
	dispatchRestoreForTest(t, reconciler, currentRestore)
	stage("restore-ready-execd", restoreReadyStarted)

	finalRestore := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: restore.Name}, finalRestore))
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, finalRestore.Status.Phase)
	require.Equal(t, "[\"10.250.0.42\"]", finalRestore.Annotations[annotationSandboxEndpoints])
	require.Equal(t, 1, healthCalls)
	t.Logf("timing total_ms=%d source_uid=%s artifact_digest=%s", time.Since(start).Milliseconds(), sourceUID, readySnapshot.Status.ArchiveSha256)
}
