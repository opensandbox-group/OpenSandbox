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
	oci, err := store.PublishOCI(context.Background(), string(snapshot.UID), source, "io.containerd.kata.v2")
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
