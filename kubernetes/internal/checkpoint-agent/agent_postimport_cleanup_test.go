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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	containertypes "github.com/containerd/containerd/api/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

func TestAgentDeletionAfterPostImportFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
	}{
		{"provider-error", ErrorRuntimeIncompatible},
		{"provider-capability", ErrorCapabilityUnsupported},
		{"manifest-deadline", ""},
		{"resolver-inventory", ErrorArtifactUploadFailed},
		{"uncertain-import", ErrorArtifactUploadFailed},
		{"journal-conflict", ErrorRuntimeIncompatible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, output := warmTimingContext()
			snapshot, pod := claimFixture()
			snapshot.Finalizers = []string{nodeSnapshotCleanupFinalizer}
			clock := time.Now().UTC()
			root := t.TempDir()
			store := NewOCIFileArtifactStore(filepath.Join(root, "store"))
			_, files := flatKataCheckpointFixture(t)
			scratch := filepath.Join(root, "scratch")
			checkpoint := filepath.Join(scratch, string(snapshot.UID), "checkpoint")
			foreign := filepath.Join(scratch, "other-snapshot", "checkpoint", "memory")
			writeFile(t, foreign, "belongs to another operation")
			importAttempted, providerCalled := false, false
			a := &Agent{Client: agentTestClient(t, snapshot, pod), NodeName: "node-221", AgentPodUID: "agent-221",
				ScratchDir: scratch, ArtifactStore: store, RestoreArtifactRoot: filepath.Join(root, "resolver"),
				RuntimeFingerprint: validTestFingerprint, TrustedRestoreManifestInput: true,
				Now: func() time.Time { return clock }, Timeout: time.Minute,
				ResolveTaskID: func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
				DialShim: func(context.Context, string) (ShimAPI, error) {
					return &callbackCheckpointClient{checkpoint: func() error {
						for name, content := range files {
							writeFile(t, filepath.Join(checkpoint, name), content)
						}
						return nil
					}}, nil
				},
				OCIImporter: &ContainerdOCIImporter{Namespace: "cleanup-test", Runner: func(context.Context, string, ...string) ([]byte, error) {
					importAttempted = true
					if tc.name == "uncertain-import" {
						return nil, context.DeadlineExceeded
					}
					return nil, nil
				}},
			}
			if tc.name == "manifest-deadline" {
				a.Timeout = 5 * time.Second
			}
			a.RestoreManifestInput = func(opCtx context.Context, _ string, claimed *sandboxv1alpha1.SandboxSnapshot, _ *corev1.Pod, _ *sandboxv1alpha1.RuntimeFingerprint) (RestoreManifestInput, error) {
				providerCalled = true
				require.True(t, importAttempted)
				switch tc.name {
				case "provider-error":
					return RestoreManifestInput{}, errors.New("local manifest input failed")
				case "provider-capability":
					return RestoreManifestInput{}, capabilityError("CPU profile evidence is unavailable")
				case "manifest-deadline":
					<-opCtx.Done()
					require.ErrorIs(t, opCtx.Err(), context.DeadlineExceeded)
					clock = clock.Add(a.Timeout)
				case "resolver-inventory":
					writeFile(t, filepath.Join(checkpoint, "rootfs-diff.drive_1"), "changed after import")
				case "journal-conflict":
					journal, intent, err := a.publicationIntent(claimed, store)
					require.NoError(t, err)
					record, err := journal.Load(ctx, intent.Owner.Identity)
					require.NoError(t, err)
					_, _, digest, err := BuildRestoreManifest(ctx, validRestoreManifestInput(checkpoint))
					require.NoError(t, err)
					record.ManifestDigest = digest
					require.NoError(t, journal.Save(ctx, record))
					return RestoreManifestInput{}, errors.New("local manifest input failed")
				}
				return validRestoreManifestInput(checkpoint), nil
			}
			require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
			require.True(t, importAttempted)
			require.Equal(t, tc.name != "uncertain-import", providerCalled)
			assertCheckpointPublishTiming(t, output, loadClaimSnapshot(t, a.Client), tc.name)
			current := loadClaimSnapshot(t, a.Client)
			if tc.name == "manifest-deadline" {
				require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, current.Status.Phase)
			} else {
				require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, current.Status.Phase)
			}
			require.Equal(t, tc.code, current.Status.ErrorCode)
			require.Empty(t, current.Status.ArtifactURI)
			require.Empty(t, current.Status.RestoreManifestDigest)
			journal, intent, err := a.publicationIntent(current, store)
			require.NoError(t, err)
			record, err := journal.Load(ctx, intent.Owner.Identity)
			require.NoError(t, err)
			require.Equal(t, intent.Owner, record.Owner)
			require.NotNil(t, record.Archive)
			require.NotNil(t, record.OCI)
			require.Equal(t, tc.name == "resolver-inventory" || tc.name == "journal-conflict", record.ManifestDigest != "")
			finished := tc.name != "uncertain-import" && tc.name != "journal-conflict"
			require.Equal(t, finished, record.PublisherFinished, "only confirmed import plus a joined local writer can be recorded")
			require.False(t, record.CleanupStarted)
			require.False(t, record.CleanupComplete)
			require.Empty(t, current.Annotations[snapshotuse.CleanupAckAnnotation])

			image := &cleanupImageService{image: &images.Image{Name: record.Owner.ImageRef, Target: &containertypes.Descriptor{
				Digest: record.OCI.Digest, Size: record.OCI.SizeBytes, MediaType: record.OCI.MediaType,
			}}}
			a.ImageCleaner = &ContainerdImageCleaner{Namespace: "cleanup-test", Client: cleanupImagesClient(t, image)}
			archive, err := FileArtifactPath(*record.Archive)
			require.NoError(t, err)
			key := client.ObjectKeyFromObject(current)
			require.NoError(t, a.Client.Delete(ctx, current))
			require.NoError(t, a.Client.Get(ctx, key, current))
			if tc.name != "manifest-deadline" {
				require.ErrorIs(t, a.ProcessSnapshot(ctx, current), errSnapshotCleanupPending)
				require.FileExists(t, archive)
			}
			clock = clock.Add(2 * a.Timeout)
			consumer := &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "consumer", Namespace: current.Namespace},
				Spec: sandboxv1alpha1.BatchSandboxSpec{RestoreFromSnapshot: current.Name}}
			require.NoError(t, a.Client.Create(ctx, consumer))
			require.ErrorIs(t, a.ProcessSnapshot(ctx, current), errSnapshotCleanupPending)
			require.FileExists(t, archive)
			require.NoError(t, a.Client.Delete(ctx, consumer))
			if finished {
				require.NoError(t, a.ProcessSnapshot(ctx, current))
				require.NoFileExists(t, archive)
				require.NoDirExists(t, checkpoint)
			} else {
				require.ErrorIs(t, a.ProcessSnapshot(ctx, current), errSnapshotCleanupPending)
				require.FileExists(t, archive)
			}
			imageCtx := metadata.AppendToOutgoingContext(ctx, "containerd-namespace", "cleanup-test")
			_, err = a.ImageCleaner.Client.Get(imageCtx, &images.GetImageRequest{Name: record.Owner.ImageRef})
			if finished {
				require.Equal(t, codes.NotFound, status.Code(err))
			} else {
				require.NoError(t, err)
			}
			require.FileExists(t, foreign)
			require.NoError(t, a.Client.Get(ctx, key, current))
			require.Equal(t, finished, snapshotuse.CleanupAcknowledged(current, clock))
			require.Contains(t, current.Finalizers, nodeSnapshotCleanupFinalizer)
			record, err = journal.Load(ctx, intent.Owner.Identity)
			require.NoError(t, err)
			require.Equal(t, finished, record.CleanupComplete)
		})
	}
}

// Logs describe observed operations, never grant status or cleanup authority.
func assertCheckpointPublishTiming(t *testing.T, output *bytes.Buffer, snapshot *sandboxv1alpha1.SandboxSnapshot, mode string) {
	t.Helper()
	starts, finishes := []string{}, []string{}
	open := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if line == "" {
			continue
		}
		var e map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &e))
		if e["msg"] != "checkpoint publication stage started" && e["msg"] != "checkpoint publication stage finished" {
			continue
		}
		require.Equal(t, string(snapshot.UID), e["snapshotUID"])
		require.Equal(t, float64(snapshot.Generation), e["generation"])
		require.Equal(t, snapshot.Annotations[ClaimOperationAnnotation], e["operationID"])
		require.Equal(t, snapshot.Annotations[ClaimDeadlineAnnotation], e["claimDeadlineUTC"])
		require.Equal(t, "node-221", e["node"])
		require.IsType(t, float64(0), e["claimDeadlineRemainingSeconds"])
		require.NotContains(t, e, "error", "do not log runtime paths or user data")
		stage := e["stage"].(string)
		started := e["startedAtUTC"].(string)
		_, err := time.Parse(time.RFC3339Nano, started)
		require.NoError(t, err)
		if e["msg"] == "checkpoint publication stage started" {
			require.NotContains(t, open, stage)
			open[stage] = started
			starts = append(starts, stage)
		} else {
			require.Equal(t, started, open[stage])
			delete(open, stage)
			require.GreaterOrEqual(t, e["elapsedSeconds"].(float64), 0.0)
			finishes = append(finishes, stage+":"+e["outcome"].(string))
		}
	}
	require.Empty(t, open)
	wantStarts := []string{"oci_import"}
	wantFinishes := []string{"oci_import:succeeded"}
	switch mode {
	case "uncertain-import":
		wantFinishes[0] = "oci_import:deadline_exceeded"
	case "provider-error", "provider-capability", "journal-conflict":
		wantStarts = append(wantStarts, "manifest_input")
		wantFinishes = append(wantFinishes, "manifest_input:failed")
	case "manifest-deadline":
		wantStarts = append(wantStarts, "manifest_input", "manifest_build")
		wantFinishes = append(wantFinishes, "manifest_input:succeeded", "manifest_build:deadline_exceeded")
	case "resolver-inventory", "success":
		wantStarts = append(wantStarts, "manifest_input", "manifest_build", "manifest_memory_hash", "manifest_state_hash", "manifest_seal", "resolver_staging")
		wantFinishes = append(wantFinishes, "manifest_input:succeeded", "manifest_memory_hash:succeeded", "manifest_state_hash:succeeded", "manifest_build:succeeded", "manifest_seal:succeeded")
		if mode == "success" {
			wantFinishes = append(wantFinishes, "resolver_staging:succeeded")
		} else {
			wantFinishes = append(wantFinishes, "resolver_staging:failed")
		}
	default:
		t.Fatalf("unknown test mode %q", mode)
	}
	require.Equal(t, wantStarts, starts)
	require.Equal(t, wantFinishes, finishes)
}
