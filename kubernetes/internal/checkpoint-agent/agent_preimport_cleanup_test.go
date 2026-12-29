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
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

func TestAgentDeletionAfterLocalPublicationFailure(t *testing.T) {
	for _, importFailure := range []bool{false, true} {
		name := "local OCI publication failed"
		if importFailure {
			name = "uncertain import result"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			snapshot, pod := claimFixture()
			snapshot.Finalizers = []string{nodeSnapshotCleanupFinalizer}
			clock := time.Now().UTC()
			root := t.TempDir()
			store := NewOCIFileArtifactStore(filepath.Join(root, "store"))
			_, files := flatKataCheckpointFixture(t)
			a := &Agent{Client: agentTestClient(t, snapshot, pod), NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: filepath.Join(root, "scratch"), ArtifactStore: store,
				Now: func() time.Time { return clock }, Timeout: time.Minute, RuntimeFingerprint: validTestFingerprint,
				ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
			}
			owned := filepath.Join(a.ScratchDir, string(snapshot.UID), "checkpoint")
			foreign := filepath.Join(a.ScratchDir, "another-snapshot", "checkpoint", "memory")
			writeFile(t, foreign, "preserve other operations")
			a.DialShim = func(context.Context, string) (ShimAPI, error) {
				return &callbackCheckpointClient{checkpoint: func() error {
					for name, contents := range files {
						if name == "spec.dump" && !importFailure {
							continue
						} // archive succeeds, OCI validation requires the spec
						writeFile(t, filepath.Join(owned, name), contents)
					}
					return nil
				}}, nil
			}
			imported := false
			a.OCIImporter = &ContainerdOCIImporter{Namespace: "k8s.io", Runner: func(context.Context, string, ...string) ([]byte, error) {
				imported = true
				return nil, context.DeadlineExceeded
			}}
			require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
			current := loadClaimSnapshot(t, a.Client)
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, current.Status.Phase)
			require.Equal(t, importFailure, imported)
			journal, intent, err := a.publicationIntent(current, store)
			require.NoError(t, err)
			record, err := journal.Load(ctx, intent.Owner.Identity)
			require.NoError(t, err)
			require.NotNil(t, record.Archive)
			require.Equal(t, importFailure, record.OCI != nil)
			require.Equal(t, !importFailure, record.PublisherFinished, "only a joined, local publisher can authorize normal deletion")
			archive, err := FileArtifactPath(*record.Archive)
			require.NoError(t, err)
			key := client.ObjectKeyFromObject(current)
			require.NoError(t, a.Client.Delete(ctx, current))
			require.NoError(t, a.Client.Get(ctx, key, current))
			require.ErrorIs(t, a.ProcessSnapshot(ctx, current), errSnapshotCleanupPending)
			require.FileExists(t, archive)
			clock = clock.Add(2 * time.Minute)
			if importFailure {
				require.ErrorIs(t, a.ProcessSnapshot(ctx, current), errSnapshotCleanupPending)
				require.FileExists(t, archive)
			} else {
				require.NoError(t, a.ProcessSnapshot(ctx, current))
				require.NoFileExists(t, archive)
				require.NoDirExists(t, owned)
			}
			require.FileExists(t, foreign)
			require.NoError(t, a.Client.Get(ctx, key, current))
			require.Equal(t, !importFailure, snapshotuse.CleanupAcknowledged(current, clock))
			require.Contains(t, current.Finalizers, nodeSnapshotCleanupFinalizer)
		})
	}
}

func TestAgentRecordsLocalWriterEndAfterOperationDeadline(t *testing.T) {
	ctx := context.Background()
	snapshot, pod := claimFixture()
	store := NewFileArtifactStore(filepath.Join(t.TempDir(), "store"))
	clock := time.Now()
	a := &Agent{
		Client: agentTestClient(t, snapshot, pod), NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: t.TempDir(), ArtifactStore: store, Timeout: time.Second, RuntimeFingerprint: validTestFingerprint,
		Now:           func() time.Time { return clock },
		ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
		DialShim: func(opCtx context.Context, _ string) (ShimAPI, error) {
			return &callbackCheckpointClient{checkpoint: func() error {
				// A confirmed checkpoint result delivered at the deadline. The next
				// local store call returns DeadlineExceeded; this is not an RPC error.
				<-opCtx.Done()
				require.ErrorIs(t, opCtx.Err(), context.DeadlineExceeded)
				clock = clock.Add(time.Second)
				return nil
			}}, nil
		},
	}
	require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
	current := loadClaimSnapshot(t, a.Client)
	// Once the claim expires, only the controller may report CHECKPOINT_TIMEOUT.
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, current.Status.Phase)
	require.Empty(t, current.Status.ErrorCode)
	journal, intent, err := a.publicationIntent(current, store)
	require.NoError(t, err)
	record, err := journal.Load(ctx, intent.Owner.Identity)
	require.NoError(t, err)
	require.True(t, record.PublisherFinished)
	require.Nil(t, record.Archive)
	require.Nil(t, record.OCI)
	require.Empty(t, current.Status.ArtifactURI)
}

func TestAgentPreservesPreexistingOutputAfterLocalPublicationFailure(t *testing.T) {
	for _, path := range []string{"archive", "oci", "scratch", "staging", "lease"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			snapshot, pod := claimFixture()
			snapshot.Finalizers = []string{nodeSnapshotCleanupFinalizer}
			clock := time.Now().UTC()
			root := t.TempDir()
			uid := string(snapshot.UID)
			store := NewOCIFileArtifactStore(filepath.Join(root, "store"))
			_, files := flatKataCheckpointFixture(t)
			a := &Agent{Client: agentTestClient(t, snapshot, pod), NodeName: "node-221", AgentPodUID: "agent-221", ScratchDir: filepath.Join(root, "scratch"), ArtifactStore: store,
				Now: func() time.Time { return clock }, Timeout: time.Minute, RuntimeFingerprint: validTestFingerprint,
				ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
			}
			foreign := filepath.Join(store.RootDir, uid+".tar.gz")
			switch path {
			case "oci":
				foreign = filepath.Join(store.RootDir, "oci", uid, "unattributed")
			case "scratch":
				foreign = filepath.Join(a.ScratchDir, uid, "unattributed")
			case "staging":
				foreign = filepath.Join(store.RootDir, ".staging", uid, uid+"-1", "archive", "unattributed")
			case "lease":
				a.RestoreLeaseEvidence = &RestoreLeaseEvidenceWriter{LeaseRoot: filepath.Join(root, "leases"), Runtime: &ContainerdSnapshotLeaseBinder{ContainerdSnapshotLeaseReader: ContainerdSnapshotLeaseReader{Snapshotter: "devmapper"}}}
				foreign = filepath.Join(a.RestoreLeaseEvidence.LeaseRoot, uid, "unattributed")
			}
			writeFile(t, foreign, "not produced by this operation")
			checkpointed := false
			a.DialShim = func(context.Context, string) (ShimAPI, error) {
				return &callbackCheckpointClient{checkpoint: func() error {
					checkpointed = true
					for name, contents := range files {
						if path == "oci" || name != "spec.dump" {
							writeFile(t, filepath.Join(a.ScratchDir, uid, "checkpoint", name), contents)
						}
					}
					return nil
				}}, nil
			}
			require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
			current := loadClaimSnapshot(t, a.Client)
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, current.Status.Phase)
			clock = clock.Add(2 * time.Minute)
			require.NoError(t, a.Client.Delete(ctx, current))
			require.NoError(t, a.Client.Get(ctx, client.ObjectKeyFromObject(current), current))
			require.Error(t, a.ProcessSnapshot(ctx, current), "UID naming alone does not authorize cleanup of preexisting output")
			require.FileExists(t, foreign)
			require.False(t, checkpointed, "unattributed local output must be detected before checkpoint")
			require.NoError(t, a.Client.Get(ctx, client.ObjectKeyFromObject(current), current))
			require.Empty(t, current.Annotations[snapshotuse.CleanupAckAnnotation])
		})
	}
}
