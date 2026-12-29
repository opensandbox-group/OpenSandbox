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
	"strings"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	containertypes "github.com/containerd/containerd/api/types"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

func cleanupAgentFixture(t *testing.T) (*Agent, *sandboxv1alpha1.SandboxSnapshot, PublicationJournal, PublicationRecord, string) {
	t.Helper()
	snapshot, _ := claimFixture()
	snapshot.Finalizers = []string{"sandboxsnapshot.sandbox.opensandbox.io/cleanup"}
	now := metav1.Now()
	snapshot.DeletionTimestamp = &now
	snapshot.Annotations = map[string]string{ClaimAgentAnnotation: "previous-agent", ClaimNodeAnnotation: "node-221", ClaimOperationAnnotation: "snapshot-uid-1", ClaimDeadlineAnnotation: time.Now().Add(-time.Minute).Format(time.RFC3339Nano)}
	snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseSucceed
	snapshot.Status.SourceNodeName = "node-221"
	root := t.TempDir()
	store := NewFileArtifactStore(filepath.Join(root, "store"))
	a := &Agent{Client: agentTestClient(t, snapshot), NodeName: "node-221", AgentPodUID: "replacement-agent", ScratchDir: filepath.Join(root, "scratch"), ArtifactStore: store, Namespace: "default", RuntimeClassAllowList: []string{"kata-fc"}}
	journal, record, err := a.publicationIntent(snapshot, store)
	require.NoError(t, err)
	source := filepath.Join(root, "source")
	writeFile(t, filepath.Join(source, "payload"), "preserve source")
	artifact, err := store.Publish(context.Background(), string(snapshot.UID), source)
	require.NoError(t, err)
	record.Archive = &artifact
	record.PublisherFinished = true
	require.NoError(t, journal.Save(context.Background(), record))
	snapshot.Status.ArtifactURI = artifact.URI
	snapshot.Status.ArchiveSha256 = artifact.Digest
	snapshot.Status.ArtifactSizeBytes = artifact.SizeBytes
	require.NoError(t, a.Client.Status().Update(context.Background(), snapshot))
	path, err := FileArtifactPath(artifact)
	require.NoError(t, err)
	return a, snapshot, journal, record, path
}

func TestAgentDeletionCleansOwnedPublicationBeforeAcknowledging(t *testing.T) {
	a, snapshot, journal, record, path := cleanupAgentFixture(t)
	other := filepath.Join(record.Owner.ArtifactRoot, "other.tar.gz")
	writeFile(t, other, "foreign")
	require.NoError(t, a.ProcessSnapshot(context.Background(), snapshot))
	_, err := os.Stat(path)
	require.True(t, os.IsNotExist(err), "owned archive remains after cleanup acknowledgment")
	current := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
	require.True(t, snapshotuse.CleanupAcknowledged(current, time.Now()))
	require.Contains(t, current.Finalizers, "sandboxsnapshot.sandbox.opensandbox.io/cleanup", "agent must leave finalizer release to the controller")
	completed, err := journal.Load(context.Background(), record.Owner.Identity)
	require.NoError(t, err)
	require.True(t, completed.CleanupComplete)
	require.FileExists(t, other)
	require.FileExists(t, filepath.Join(filepath.Dir(record.Owner.ScratchRoot), "source", "payload"))
	require.NoError(t, a.ProcessSnapshot(context.Background(), current), "cleanup retry must remain idempotent")
}

func TestAgentDeletionAfterCheckpointWithFailedSourceResume(t *testing.T) {
	checkpointErr := errors.New("checkpoint transport closed before a reply")
	resumeErr := errors.New("ttrpc: closed")
	for _, tc := range []struct {
		name          string
		checkpointErr error
		wantCleanup   bool
	}{
		{name: "checkpoint completed", wantCleanup: true},
		{name: "checkpoint outcome unknown", checkpointErr: checkpointErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			snapshot, pod := claimFixture()
			snapshot.Finalizers = []string{nodeSnapshotCleanupFinalizer}
			clock := time.Now().UTC()
			shim := &lifecycleShimTask{fakeShimTask: fakeShimTask{err: tc.checkpointErr}, status: tasktypes.Status_RUNNING, resumeErr: resumeErr}
			a := &Agent{
				Client: agentTestClient(t, snapshot, pod), NodeName: "node-221", ScratchDir: t.TempDir(),
				Now: func() time.Time { return clock }, Timeout: time.Minute,
				ResolveTaskID:      func(context.Context, *corev1.Pod) (string, error) { return "sandbox-task", nil },
				RuntimeFingerprint: validTestFingerprint,
				DialShim:           func(context.Context, string) (ShimAPI, error) { return NewShimClientForRPC(shim), nil },
			}
			require.NoError(t, a.ProcessSnapshot(ctx, snapshot))
			current := &sandboxv1alpha1.SandboxSnapshot{}
			key := client.ObjectKeyFromObject(snapshot)
			require.NoError(t, a.Client.Get(ctx, key, current))
			require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, current.Status.Phase)
			require.Equal(t, ErrorCheckpointFailed, current.Status.ErrorCode)
			require.Empty(t, current.Status.ArtifactURI)
			require.NotNil(t, shim.request)
			owned := filepath.Join(shim.request.Path, "memory")
			foreign := filepath.Join(a.ScratchDir, "different-snapshot", "checkpoint", "memory")
			writeFile(t, owned, "partial data from the runtime")
			writeFile(t, foreign, "preserve historical data")
			journal, intent, err := a.publicationIntent(current, NewFileArtifactStore(a.ScratchDir))
			require.NoError(t, err)
			record, err := journal.Load(ctx, intent.Owner.Identity)
			require.NoError(t, err)
			require.Nil(t, record.Archive)
			require.Nil(t, record.OCI)
			require.Equal(t, tc.wantCleanup, record.PublisherFinished)

			require.NoError(t, a.Client.Delete(ctx, current))
			require.NoError(t, a.Client.Get(ctx, key, current))
			require.ErrorIs(t, a.ProcessSnapshot(ctx, current), errSnapshotCleanupPending)
			require.FileExists(t, owned, "cleanup crossed the active claim deadline")
			clock = clock.Add(2 * time.Minute)
			if tc.wantCleanup {
				require.NoError(t, a.ProcessSnapshot(ctx, current))
				require.NoFileExists(t, owned)
			} else {
				require.ErrorIs(t, a.ProcessSnapshot(ctx, current), errSnapshotCleanupPending)
				require.FileExists(t, owned, "unknown checkpoint outcome must not authorize deletion")
			}
			require.FileExists(t, foreign)
			require.NoError(t, a.Client.Get(ctx, key, current))
			require.Equal(t, tc.wantCleanup, snapshotuse.CleanupAcknowledged(current, clock))
			require.Contains(t, current.Finalizers, nodeSnapshotCleanupFinalizer)
			record, err = journal.Load(ctx, intent.Owner.Identity)
			require.NoError(t, err)
			require.Equal(t, tc.wantCleanup, record.CleanupComplete)
			if tc.wantCleanup {
				require.NoError(t, a.ProcessSnapshot(ctx, current), "cleanup retry must remain idempotent")
			}
		})
	}
}

func TestAgentDeletionRetainsArtifactsWithoutAuthorityOrConsumers(t *testing.T) {
	for _, mode := range []string{"pending-consumer", "orphan-pod", "active-deadline", "wrong-node", "unfinished-publisher", "missing-journal", "root-drift", "status-artifact-mismatch", "consumer-read-error", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			a, snapshot, journal, record, path := cleanupAgentFixture(t)
			ctx := context.Background()
			switch mode {
			case "pending-consumer":
				require.NoError(t, a.Client.Create(ctx, &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "consumer", Namespace: snapshot.Namespace}, Spec: sandboxv1alpha1.BatchSandboxSpec{RestoreFromSnapshot: snapshot.Name}}))
			case "orphan-pod":
				require.NoError(t, a.Client.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "orphan", Namespace: snapshot.Namespace, Annotations: map[string]string{snapshotuse.RestoreSnapshotUIDAnnotation: string(snapshot.UID)}}}))
			case "active-deadline":
				snapshot.Annotations[ClaimDeadlineAnnotation] = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
				require.NoError(t, a.Client.Update(ctx, snapshot))
			case "wrong-node":
				a.NodeName = "node-219"
			case "unfinished-publisher":
				p, err := journal.recordPath(record.Owner.Identity)
				require.NoError(t, err)
				require.NoError(t, os.Remove(p))
				record.PublisherFinished = false
				require.NoError(t, journal.Save(ctx, record))
			case "missing-journal":
				p, err := journal.recordPath(record.Owner.Identity)
				require.NoError(t, err)
				require.NoError(t, os.Remove(p))
			case "root-drift":
				a.ArtifactStore = NewFileArtifactStore(filepath.Join(t.TempDir(), "other-store"))
			case "status-artifact-mismatch":
				snapshot.Status.ArtifactURI = "file:///foreign.tar.gz"
				require.NoError(t, a.Client.Status().Update(ctx, snapshot))
			case "consumer-read-error":
				a.APIReader = interceptor.NewClient(a.Client.(client.WithWatch), interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errors.New("consumer API unavailable")
				}})
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			_ = a.ProcessSnapshot(ctx, snapshot)
			require.FileExists(t, path, "cleanup passed an authority/use fence")
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
			require.Empty(t, current.Annotations[snapshotuse.CleanupAckAnnotation])
		})
	}
}

func completeCleanupFixture(t *testing.T) (*Agent, *sandboxv1alpha1.SandboxSnapshot, PublicationJournal, PublicationRecord, *cleanupImageService, *leaseEvidenceService) {
	t.Helper()
	a, snapshot, journal, old, _ := cleanupAgentFixture(t)
	oldPath, err := journal.recordPath(old.Owner.Identity)
	require.NoError(t, err)
	require.NoError(t, os.Remove(oldPath))
	root := filepath.Dir(a.ScratchDir)
	store := NewOCIFileArtifactStore(filepath.Join(root, "store"))
	a.ArtifactStore = store
	a.RestoreArtifactRoot = filepath.Join(root, "resolver")
	a.OCIImporter = &ContainerdOCIImporter{Namespace: "cleanup-test"}
	leaseService := &leaseEvidenceService{lease: &leases.Lease{ID: snapshotLeaseID(string(snapshot.UID), "snap-infra"), Labels: map[string]string{"sandbox.opensandbox.io/snapshot-uid": string(snapshot.UID), "sandbox.opensandbox.io/snapshot-key": "snap-infra"}}, resources: []*leases.Resource{{Type: "snapshots/devmapper", ID: "snap-infra"}}}
	a.RestoreLeaseEvidence = &RestoreLeaseEvidenceWriter{LeaseRoot: filepath.Join(root, "leases"), Runtime: &ContainerdSnapshotLeaseBinder{ContainerdSnapshotLeaseReader: ContainerdSnapshotLeaseReader{Namespace: "test-namespace", Snapshotter: "devmapper", Client: leaseEvidenceClient(t, leaseService)}}}
	journal, record, err := a.publicationIntent(snapshot, store)
	require.NoError(t, err)
	source, _ := flatKataCheckpointFixture(t)
	archive, err := store.Publish(context.Background(), string(snapshot.UID), source)
	require.NoError(t, err)
	oci, err := store.PublishOCI(context.Background(), string(snapshot.UID), record.Owner.ImageRef, source, "io.containerd.kata.v2")
	require.NoError(t, err)
	record.Files, err = BuildCheckpointInventory(context.Background(), source)
	require.NoError(t, err)
	input := validRestoreManifestInput(source)
	input.LogicalTemplate = "firecracker-x86-v1"
	for i := range input.Disks {
		input.Disks[i].LeaseID = snapshotLeaseID(string(snapshot.UID), input.Disks[i].SnapshotKey)
	}
	digest, _, err := StageRestoreArtifacts(context.Background(), a.RestoreArtifactRoot, source, input)
	require.NoError(t, err)
	a.RestoreLogicalTemplate = input.LogicalTemplate
	record.Archive = &archive
	record.OCI = &oci
	record.ManifestDigest = digest
	record.PublisherFinished = true
	require.NoError(t, journal.Save(context.Background(), record))
	imageService := &cleanupImageService{image: &images.Image{Name: record.Owner.ImageRef, Target: &containertypes.Descriptor{Digest: oci.Digest, Size: oci.SizeBytes, MediaType: oci.MediaType}}}
	a.ImageCleaner = &ContainerdImageCleaner{Address: DefaultContainerdSocket, Namespace: "cleanup-test", Client: cleanupImagesClient(t, imageService)}
	writeFile(t, filepath.Join(a.ScratchDir, string(snapshot.UID), "checkpoint", "retained"), "checkpoint copy")
	writeFile(t, filepath.Join(a.RestoreLeaseEvidence.LeaseRoot, string(snapshot.UID), "dm-infra"), leaseService.lease.ID)
	snapshot.Status.ArtifactURI = oci.URI
	snapshot.Status.ArchiveSha256 = oci.Digest
	snapshot.Status.ArtifactSizeBytes = oci.SizeBytes
	snapshot.Status.RestoreManifestDigest = digest
	snapshot.Status.RestoreImageRef = record.Owner.ImageRef
	require.NoError(t, a.Client.Status().Update(context.Background(), snapshot))
	return a, snapshot, journal, record, imageService, leaseService
}

func TestAgentDeletionCompletePublicationAndLeaseFailureRetry(t *testing.T) {
	for _, failLease := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "lease-retry"}[failLease], func(t *testing.T) {
			a, snapshot, journal, record, imageService, leaseService := completeCleanupFixture(t)
			leaseService.rejectDelete = failLease
			err := a.ProcessSnapshot(context.Background(), snapshot)
			if failLease {
				require.ErrorContains(t, err, "release")
				current := &sandboxv1alpha1.SandboxSnapshot{}
				require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
				require.Empty(t, current.Annotations[snapshotuse.CleanupAckAnnotation])
				progress, loadErr := journal.Load(context.Background(), record.Owner.Identity)
				require.NoError(t, loadErr)
				require.True(t, progress.CleanupStarted)
				require.False(t, progress.CleanupComplete)
				require.DirExists(t, filepath.Join(a.ScratchDir, string(snapshot.UID)))
				leaseService.rejectDelete = false
				require.NoError(t, a.ProcessSnapshot(context.Background(), current))
			} else {
				require.NoError(t, err)
			}
			require.Nil(t, imageService.image)
			require.Nil(t, leaseService.lease)
			for root, rel := range map[string]string{record.Owner.ArtifactRoot: filepath.Join("oci", string(snapshot.UID)), record.Owner.ResolverRoot: filepath.Join("artifacts", strings.TrimPrefix(record.ManifestDigest, "sha256:")), record.Owner.ScratchRoot: string(snapshot.UID), record.Owner.LeaseRoot: string(snapshot.UID)} {
				_, err := os.Stat(filepath.Join(root, rel))
				require.True(t, os.IsNotExist(err), "cleanup left %s", root)
			}
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
			require.True(t, snapshotuse.CleanupAcknowledged(current, time.Now()))
		})
	}
}

func TestAgentDeletionPreflightPreservesForeignOrCorruptPublications(t *testing.T) {
	for _, mode := range []string{"foreign-image", "corrupt-resolver", "unknown-resolver-file", "foreign-manifest-owner"} {
		t.Run(mode, func(t *testing.T) {
			a, snapshot, _, record, imageService, leaseService := completeCleanupFixture(t)
			dir := filepath.Join(record.Owner.ResolverRoot, "artifacts", strings.TrimPrefix(record.ManifestDigest, "sha256:"))
			switch mode {
			case "foreign-image":
				imageService.image.Target.Digest = "sha256:" + strings.Repeat("b", 64)
			case "corrupt-resolver":
				writeFile(t, filepath.Join(dir, "memory"), "unexpected bytes")
			case "unknown-resolver-file":
				writeFile(t, filepath.Join(dir, "foreign-data"), "preserve")
			case "foreign-manifest-owner":
				writeFile(t, filepath.Join(dir, ".manifest"), "foreign manifest")
			}
			require.Error(t, a.ProcessSnapshot(context.Background(), snapshot))
			require.NotNil(t, imageService.image)
			require.NotNil(t, leaseService.lease)
			path, err := FileArtifactPath(*record.Archive)
			require.NoError(t, err)
			require.FileExists(t, path)
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
			require.Empty(t, current.Annotations[snapshotuse.CleanupAckAnnotation])
		})
	}
}

func TestAgentDeletionRequiresDurableRemovalBeforeCompletion(t *testing.T) {
	a, snapshot, journal, record, path := cleanupAgentFixture(t)
	syncFailure := errors.New("cleanup directory sync unavailable")
	var synced []string
	a.cleanupSync = func(dir string) error {
		synced = append(synced, dir)
		_, err := os.Stat(path)
		require.True(t, os.IsNotExist(err), "directory synced before archive deletion")
		return syncFailure
	}
	require.ErrorIs(t, a.ProcessSnapshot(context.Background(), snapshot), syncFailure)
	require.NotEmpty(t, synced)
	progress, err := journal.Load(context.Background(), record.Owner.Identity)
	require.NoError(t, err)
	require.True(t, progress.CleanupStarted)
	require.False(t, progress.CleanupComplete)
	current := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
	require.Empty(t, current.Annotations[snapshotuse.CleanupAckAnnotation])
	a.cleanupSync = nil
	require.NoError(t, a.ProcessSnapshot(context.Background(), current))
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
	require.True(t, snapshotuse.CleanupAcknowledged(current, time.Now()))
}

func TestAgentDeletionRejectsCleanerRuntimeDrift(t *testing.T) {
	for _, field := range []string{"address", "namespace"} {
		t.Run(field, func(t *testing.T) {
			a, snapshot, _, record, imageService, leaseService := completeCleanupFixture(t)
			if field == "address" {
				a.ImageCleaner.Address = "/run/foreign/containerd.sock"
			} else {
				a.ImageCleaner.Namespace = "foreign-namespace"
			}
			require.ErrorContains(t, a.ProcessSnapshot(context.Background(), snapshot), "image cleanup runtime")
			require.NotNil(t, imageService.image)
			require.NotNil(t, leaseService.lease)
			path, err := FileArtifactPath(*record.Archive)
			require.NoError(t, err)
			require.FileExists(t, path)
		})
	}
}

// Use the two metadata generations observed on the real API server, since
// the controller-runtime fake client does not model markAsDeleting.
func TestAgentCleanupBindsDeleteGenerationToCapture(t *testing.T) {
	for _, tc := range []struct {
		name        string
		generation  int64
		operation   string
		finished    bool
		wantCleanup bool
	}{
		{"delete increments generation", 2, "snapshot-uid-1", true, true},
		{"spec changed before delete", 3, "snapshot-uid-1", true, false},
		{"unfinished writer", 2, "snapshot-uid-1", false, false},
		{"foreign operation", 2, "other-uid-1", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, j, r, path := cleanupAgentFixture(t)
			ctx := context.Background()
			if !tc.finished {
				p, err := j.recordPath(r.Owner.Identity)
				require.NoError(t, err)
				require.NoError(t, os.Remove(p))
				r.PublisherFinished = false
				require.NoError(t, j.Save(ctx, r))
			}
			s.Generation = tc.generation
			s.Annotations[ClaimOperationAnnotation] = tc.operation
			a.Client = agentTestClient(t, s)
			err := a.ProcessSnapshot(ctx, s)
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, a.Client.Get(ctx, client.ObjectKeyFromObject(s), current))
			if !tc.wantCleanup {
				require.Error(t, err)
				if !tc.finished {
					require.ErrorIs(t, err, errSnapshotCleanupPending)
				}
				require.FileExists(t, path)
				require.Empty(t, current.Annotations[snapshotuse.CleanupAckAnnotation])
				return
			}
			require.NoError(t, err)
			require.NoFileExists(t, path)
			require.True(t, snapshotuse.CleanupAcknowledged(current, time.Now()))
			require.JSONEq(t, `{"snapshotUID":"snapshot-uid","generation":2,"nodeName":"node-221","operationID":"snapshot-uid-1"}`, current.Annotations[snapshotuse.CleanupAckAnnotation])
		})
	}
}
