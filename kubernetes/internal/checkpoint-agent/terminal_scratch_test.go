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
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type scratchTestShim struct{ err error }

func (s scratchTestShim) Checkpoint(_ context.Context, r ShimCheckpointRequest) error {
	if err := os.WriteFile(filepath.Join(r.Path, "memory"), []byte("checkpoint data"), 0o600); err != nil {
		return err
	}
	return s.err
}

func (scratchTestShim) Close() error { return nil }

type scratchTestCRI struct {
	criapi.RuntimeServiceClient
	ip string
}

func (s scratchTestCRI) PodSandboxStatus(_ context.Context, _ *criapi.PodSandboxStatusRequest, _ ...grpc.CallOption) (*criapi.PodSandboxStatusResponse, error) {
	return &criapi.PodSandboxStatusResponse{Status: &criapi.PodSandboxStatus{
		Id: "sandbox-task", Metadata: &criapi.PodSandboxMetadata{Name: "source-0", Namespace: "default", Uid: "source-pod-uid"},
		State: criapi.PodSandboxState_SANDBOX_READY, Network: &criapi.PodSandboxNetworkStatus{Ip: s.ip},
	}}, nil
}

func (scratchTestCRI) ListContainers(_ context.Context, _ *criapi.ListContainersRequest, _ ...grpc.CallOption) (*criapi.ListContainersResponse, error) {
	return &criapi.ListContainersResponse{Containers: []*criapi.Container{{Id: "workload-task", PodSandboxId: "sandbox-task", State: criapi.ContainerState_CONTAINER_RUNNING}}}, nil
}

func createScratchTestSnapshot(t *testing.T, enabled bool, shimErr error) (*Agent, *sandboxv1alpha1.SandboxSnapshot, *corev1.Pod, string) {
	t.Helper()
	snapshot, pod := claimFixture()
	pod.Status.PodIP = "192.0.2.10"
	c := agentTestClient(t, snapshot, pod)
	a := &Agent{
		Client: c, APIReader: c, NodeName: "node-221", Namespace: "default", ScratchDir: t.TempDir(),
		ResolveTaskID:      func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
		RuntimeFingerprint: validTestFingerprint,
		terminalScratchCRI: scratchTestCRI{ip: pod.Status.PodIP},
		DialShim:           func(context.Context, string) (ShimAPI, error) { return scratchTestShim{err: shimErr}, nil },
	}
	a.CleanupTerminalScratch = enabled
	require.NoError(t, a.ProcessSnapshot(context.Background(), snapshot))
	return a, loadClaimSnapshot(t, c), pod, filepath.Join(a.ScratchDir, "snapshot-uid", "checkpoint")
}

func TestTerminalScratchReapsNewSuccessOnly(t *testing.T) {
	ctx := context.Background()
	a, snapshot, _, dir := createScratchTestSnapshot(t, true, nil)
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, snapshot.Status.Phase)
	require.DirExists(t, dir)
	archive, err := FileArtifactPath(ArtifactRef{URI: snapshot.Status.ArtifactURI, Digest: snapshot.Status.ArchiveSha256, SizeBytes: snapshot.Status.ArtifactSizeBytes})
	require.NoError(t, err)
	journal, record, err := a.publicationIntent(snapshot, NewFileArtifactStore(a.ScratchDir))
	require.NoError(t, err)
	foreign := filepath.Join(a.ScratchDir, "older-snapshot", "checkpoint", "memory")
	writeFile(t, foreign, "historical data")
	require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
	require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
	require.NoDirExists(t, dir)
	require.FileExists(t, archive)
	require.FileExists(t, foreign)
	sealed, err := journal.Load(ctx, record.Owner.Identity)
	require.NoError(t, err)
	require.True(t, sealed.PublisherFinished)
	require.False(t, sealed.CleanupStarted)
	require.False(t, sealed.CleanupComplete)
}

func TestTerminalScratchRequiresEnrollment(t *testing.T) {
	a, snapshot, _, dir := createScratchTestSnapshot(t, false, nil)
	a.CleanupTerminalScratch = true
	require.NoError(t, a.ProcessSnapshot(context.Background(), snapshot))
	require.DirExists(t, dir)
}

func TestTerminalScratchStartupChecksAllNamespaces(t *testing.T) {
	for _, scenario := range []string{"orphan", "inaccessible", "active-in-another-namespace", "no-api-reader"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			a, snapshot, _, dir := createScratchTestSnapshot(t, true, nil)
			a.terminalScratchProbe = func(context.Context, string, string) bool { return true }
			require.NoError(t, a.Client.Delete(ctx, snapshot))
			var list sandboxv1alpha1.SandboxSnapshotList
			require.NoError(t, a.APIReader.List(ctx, &list))
			require.Empty(t, list.Items)
			switch scenario {
			case "inaccessible":
				a.APIReader = interceptor.NewClient(a.Client.(client.WithWatch), interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errors.New("cluster-wide snapshot list denied")
				}})
			case "active-in-another-namespace":
				snapshot.Namespace = "other-namespace"
				snapshot.ResourceVersion = ""
				snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseCommitting
				require.NoError(t, a.Client.Create(ctx, snapshot))
			case "no-api-reader":
				a.APIReader = nil
			}
			err := a.sweepTerminalScratch(ctx)
			switch scenario {
			case "orphan":
				require.NoError(t, err)
				require.NoDirExists(t, dir)
			case "inaccessible", "no-api-reader":
				require.Error(t, err)
				require.DirExists(t, dir)
			default:
				require.NoError(t, err)
				require.DirExists(t, dir)
			}
		})
	}
}

func TestTerminalScratchFailedSourceStillRunning(t *testing.T) {
	a, snapshot, _, dir := createScratchTestSnapshot(t, true, &checkpointCompletedResumeError{cause: errors.New("source reconnected after deadline")})
	a.terminalScratchProbe = func(context.Context, string, string) bool { return true }
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, snapshot.Status.Phase)
	require.NoError(t, a.ProcessSnapshot(context.Background(), snapshot))
	require.NoDirExists(t, dir)
}

func TestTerminalScratchProbesAuthenticatedSource(t *testing.T) {
	ctx := context.Background()
	a, snapshot, pod, dir := createScratchTestSnapshot(t, true, &checkpointCompletedResumeError{cause: errors.New("unconfirmed resume")})
	pod = pod.DeepCopy()
	require.NoError(t, a.Client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "EXECD_ACCESS_TOKEN", Value: "fixture-token"}}
	require.NoError(t, a.Client.Update(ctx, pod))
	a.terminalScratchProbe = func(_ context.Context, ip, token string) bool {
		return ip == "192.0.2.10" && token == "fixture-token"
	}
	require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
	require.NoDirExists(t, dir)
}

func TestTerminalScratchPreservesNewlyConfiguredArtifactRoot(t *testing.T) {
	a, snapshot, _, dir := createScratchTestSnapshot(t, true, nil)
	root := filepath.Join(dir, "new-oci")
	artifact := filepath.Join(root, "other-snapshot.tar.gz")
	writeFile(t, artifact, "durable artifact")
	a.ArtifactStore = NewFileArtifactStore(root)
	require.Error(t, a.ProcessSnapshot(context.Background(), snapshot))
	require.FileExists(t, artifact)
}

func TestTerminalScratchDoesNotProbeAReassignedIP(t *testing.T) {
	a, snapshot, _, dir := createScratchTestSnapshot(t, true, &checkpointCompletedResumeError{cause: errors.New("unconfirmed resume")})
	a.terminalScratchCRI = scratchTestCRI{ip: "192.0.2.20"}
	var probed bool
	a.terminalScratchProbe = func(context.Context, string, string) bool { probed = true; return true }
	require.ErrorContains(t, a.ProcessSnapshot(context.Background(), snapshot), "recorded Pod IP")
	require.False(t, probed)
	require.DirExists(t, dir)
}

func TestTerminalScratchDoesNotTrustPodStatusAndPingWithoutCRI(t *testing.T) {
	a, snapshot, _, dir := createScratchTestSnapshot(t, true, &checkpointCompletedResumeError{cause: errors.New("unconfirmed resume")})
	a.terminalScratchCRI = nil
	a.ContainerdSocket = filepath.Join(t.TempDir(), "unavailable.sock")
	a.terminalScratchProbe = func(context.Context, string, string) bool { return true }
	require.Error(t, a.ProcessSnapshot(context.Background(), snapshot))
	require.DirExists(t, dir)
}

func TestTerminalScratchRetriesSourceProbe(t *testing.T) {
	for _, orphan := range []bool{false, true} {
		name := "failed snapshot"
		if orphan {
			name = "startup orphan"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			a, snapshot, _, dir := createScratchTestSnapshot(t, true, &checkpointCompletedResumeError{cause: errors.New("unconfirmed resume")})
			a.terminalScratchProbe = func(context.Context, string, string) bool { return false }
			attempt := func() error { return a.ProcessSnapshot(ctx, snapshot) }
			if orphan {
				require.NoError(t, a.Client.Delete(ctx, snapshot))
				attempt = func() error { return a.sweepTerminalScratch(ctx) }
			}
			require.Error(t, attempt(), "temporary probe failure must request a retry")
			require.DirExists(t, dir)
			a.terminalScratchProbe = func(context.Context, string, string) bool { return true }
			require.NoError(t, attempt())
			require.NoDirExists(t, dir)
		})
	}
}

type scratchDeadlineShim struct{ scratchTestShim }

func (s scratchDeadlineShim) Checkpoint(ctx context.Context, req ShimCheckpointRequest) error {
	<-ctx.Done()
	return s.scratchTestShim.Checkpoint(ctx, req)
}

func TestTerminalScratchRecordsCompletedCheckpointAfterDeadline(t *testing.T) {
	ctx := context.Background()
	snapshot, pod := claimFixture()
	c := agentTestClient(t, snapshot, pod)
	a := &Agent{
		Client: c, APIReader: c, NodeName: "node-221", ScratchDir: t.TempDir(), CleanupTerminalScratch: true,
		Timeout: 300 * time.Millisecond, Now: func() time.Time { return time.Unix(1730000000, 0) },
		ResolveTaskID:      func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
		RuntimeFingerprint: validTestFingerprint,
		DialShim: func(context.Context, string) (ShimAPI, error) {
			return scratchDeadlineShim{scratchTestShim{err: &checkpointCompletedResumeError{cause: errors.New("resume timed out")}}}, nil
		},
	}
	require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
	current := loadClaimSnapshot(t, c)
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, current.Status.Phase)
	journal, intent, err := a.publicationIntent(current, NewFileArtifactStore(a.ScratchDir))
	require.NoError(t, err)
	receipt, err := journal.Load(ctx, intent.Owner.Identity)
	require.NoError(t, err)
	require.True(t, receipt.PublisherFinished, "checkpoint RPC completed despite a late resume failure")
}

func TestTerminalScratchOrphanRetriesParentSync(t *testing.T) {
	ctx := context.Background()
	a, snapshot, _, dir := createScratchTestSnapshot(t, true, nil)
	a.terminalScratchProbe = func(context.Context, string, string) bool { return true }
	require.NoError(t, a.Client.Delete(ctx, snapshot))
	parent := filepath.Dir(dir)
	a.cleanupSync = func(string) error { return errors.New("temporary parent sync error") }
	require.ErrorContains(t, a.sweepTerminalScratch(ctx), "temporary parent sync error")
	require.NoDirExists(t, dir)
	var synced string
	a.cleanupSync = func(path string) error { synced = path; return nil }
	require.NoError(t, a.sweepTerminalScratch(ctx))
	require.Equal(t, parent, synced)
}

func TestTerminalScratchRejectsSymlink(t *testing.T) {
	a, snapshot, _, dir := createScratchTestSnapshot(t, true, nil)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "keep"), "not checkpoint data")
	require.NoError(t, os.Rename(dir, dir+"-original"))
	if err := os.Symlink(outside, dir); err != nil {
		t.Skipf("requires directory symlink support: %v", err)
	}
	require.ErrorContains(t, a.ProcessSnapshot(context.Background(), snapshot), "symlink")
	require.FileExists(t, filepath.Join(outside, "keep"))
	require.DirExists(t, dir+"-original")
}

func TestTerminalScratchRetainsUnknownWriterOrDeadSource(t *testing.T) {
	for _, failure := range []error{errors.New("unknown checkpoint outcome"), &checkpointCompletedResumeError{cause: errors.New("source resume failed")}} {
		t.Run(failure.Error(), func(t *testing.T) {
			ctx := context.Background()
			a, snapshot, pod, dir := createScratchTestSnapshot(t, true, failure)
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, snapshot.Status.Phase)
			pod.Status.Phase = corev1.PodFailed
			require.NoError(t, a.Client.Status().Update(ctx, pod))
			require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
			require.DirExists(t, dir)
			var current sandboxv1alpha1.SandboxSnapshot
			require.NoError(t, a.Client.Get(ctx, client.ObjectKeyFromObject(snapshot), &current))
			require.NotEmpty(t, current.Annotations["sandbox.opensandbox.io/terminal-scratch-review"])
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, current.Status.Phase)
		})
	}
}
