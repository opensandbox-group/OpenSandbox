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
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// ctr imports can create additional image names from descriptor annotations.
// Resealing the transport proves this is a semantic ownership check rather
// than another test of a stale top-level digest.
func TestWarmOCIRejectsDescriptorAliasesBeforeRuntimeImport(t *testing.T) {
	for _, key := range []string{"org.opencontainers.image.ref.name", "io.containerd.image.name"} {
		t.Run(key, func(t *testing.T) {
			_, _, _, _, record, _ := warmPublicationFixture(t)
			artifact := *record.OCI
			path, err := FileArtifactPath(artifact)
			require.NoError(t, err)
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			var index v1.Index
			require.NoError(t, json.Unmarshal(raw, &index))
			index.Manifests[0].Annotations = map[string]string{key: "foreign/image:existing"}
			raw, err = json.Marshal(index)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			artifact.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
			artifact.SizeBytes = int64(len(raw))
			_, err = verifyWarmOCIContent(context.Background(), artifact, record.Files)
			require.Error(t, err, "a transport descriptor could create a foreign image alias")
		})
	}
}

func warmPublicationFixture(t *testing.T, namespaces ...string) (*WarmAgent, WarmOwner, *sandboxv1alpha1.SandboxSnapshot, PublicationJournal, PublicationRecord, *adoptionLeases) {
	return warmPublicationFixtureWithRuntime(t, PublicationRuntime{Namespace: "cleanup-test", Snapshotter: "devmapper"}, namespaces...)
}

func warmPublicationFixtureWithRuntime(t *testing.T, runtimeConfig PublicationRuntime, namespaces ...string) (*WarmAgent, WarmOwner, *sandboxv1alpha1.SandboxSnapshot, PublicationJournal, PublicationRecord, *adoptionLeases) {
	return warmPublicationFixtureWithSource(t, runtimeConfig, nil, namespaces...)
}

func warmPublicationFixtureWithSource(t *testing.T, runtimeConfig PublicationRuntime, prepareSource func(string), namespaces ...string) (*WarmAgent, WarmOwner, *sandboxv1alpha1.SandboxSnapshot, PublicationJournal, PublicationRecord, *adoptionLeases) {
	t.Helper()
	ctx := context.Background()
	runtimeNamespace := runtimeConfig.Namespace
	if runtimeNamespace == "" {
		runtimeNamespace = "cleanup-test"
	}
	if len(namespaces) > 0 {
		runtimeNamespace = namespaces[0]
	}
	runtimeConfig.Namespace = runtimeNamespace
	if runtimeConfig.Snapshotter == "" {
		runtimeConfig.Snapshotter = "devmapper"
	}
	snapshot, pod := claimFixture()
	snapshot.Spec.RuntimeClassName = "kata-fc-restore-canary"
	snapshot.Annotations = map[string]string{ClaimAgentAnnotation: "publisher", ClaimNodeAnnotation: "node-221", ClaimOperationAnnotation: fmt.Sprintf("%s-%d", snapshot.UID, snapshot.Generation), ClaimSourcePodAnnotation: snapshot.Status.SourcePodName, ClaimSourceUIDAnnotation: snapshot.Status.SourcePodUID, ClaimSourceTaskAnnotation: "workload-1"}
	root := t.TempDir()
	store := NewOCIFileArtifactStore(filepath.Join(root, "store"))
	service := &adoptionLeases{namespace: runtimeNamespace, items: map[string]*leaseEvidenceService{}}
	for _, key := range []string{"snap-infra", "snap-workload"} {
		id := snapshotLeaseID(string(snapshot.UID), key)
		service.items[id] = &leaseEvidenceService{lease: &leases.Lease{ID: id, Labels: map[string]string{"sandbox.opensandbox.io/snapshot-uid": string(snapshot.UID), "sandbox.opensandbox.io/snapshot-key": key}}, resources: []*leases.Resource{{Type: "snapshots/devmapper", ID: key}}}
	}
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	leases.RegisterLeasesServer(server, service)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	conn, err := grpc.NewClient("passthrough:///warm-source-leases", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	a := &Agent{NodeName: "node-221", AgentPodUID: "warm-agent", ContainerdSocket: runtimeConfig.Address, ContainerdNamespace: runtimeNamespace, ScratchDir: filepath.Join(root, "scratch"), RestoreArtifactRoot: filepath.Join(root, "resolver"),
		ArtifactStore: store, OCIImporter: &ContainerdOCIImporter{Address: runtimeConfig.Address, Namespace: runtimeNamespace}, RuntimeClassAllowList: []string{snapshot.Spec.RuntimeClassName},
		RestoreLeaseEvidence: &RestoreLeaseEvidenceWriter{LeaseRoot: filepath.Join(root, "leases"), Runtime: &ContainerdSnapshotLeaseBinder{ContainerdSnapshotLeaseReader: ContainerdSnapshotLeaseReader{Address: runtimeConfig.Address, Namespace: runtimeNamespace, Snapshotter: runtimeConfig.Snapshotter, Client: leases.NewLeasesClient(conn)}}},
	}
	journal, record, err := a.publicationIntent(snapshot, store)
	require.NoError(t, err)
	source, _ := flatKataCheckpointFixture(t)
	if prepareSource != nil {
		prepareSource(source)
	}
	archive, err := store.Publish(ctx, string(snapshot.UID), source)
	require.NoError(t, err)
	oci, err := store.PublishOCI(ctx, string(snapshot.UID), warmImageRef(record.Owner.Identity), source, "io.containerd.kata.v2")
	require.NoError(t, err)
	input := validRestoreManifestInput(source)
	// The logical restore template is a runtime-owned template identifier;
	// it is deliberately different from the Kubernetes RuntimeClass name.
	input.LogicalTemplate = "firecracker-x86-v1"
	input.Architecture = "amd64"
	for i := range input.Disks {
		input.Disks[i].LeaseID = snapshotLeaseID(string(snapshot.UID), input.Disks[i].SnapshotKey)
	}
	pod.Spec.RuntimeClassName = strptr(snapshot.Spec.RuntimeClassName)
	fp, err := validTestFingerprint(ctx, pod)
	require.NoError(t, err)
	fp.ContainerdNamespace = runtimeNamespace
	fp.GuestKernelDigest, fp.GuestRootfsDigest, fp.KataAgentDigest = input.BOM.Kernel, input.BOM.Rootfs, input.BOM.Agent
	input.ProfileEvidence, err = profileEvidenceDigest(input.CPUTemplate, input.ProfileID, input.Architecture, input.BOM, fp)
	require.NoError(t, err)
	digest, _, err := StageRestoreArtifacts(ctx, a.RestoreArtifactRoot, source, input)
	require.NoError(t, err)
	record.Archive, record.OCI, record.ManifestDigest, record.PublisherFinished = &archive, &oci, digest, true
	record.Files, err = BuildCheckpointInventory(ctx, source)
	require.NoError(t, err)
	require.NoError(t, journal.Save(ctx, record))
	snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseSucceed
	snapshot.Status.ObservedGeneration = snapshot.Generation
	snapshot.Status.SourceNodeName = a.NodeName
	snapshot.Status.ArtifactURI, snapshot.Status.ArchiveSha256, snapshot.Status.ArtifactSizeBytes, snapshot.Status.ArtifactMediaType = oci.URI, oci.Digest, oci.SizeBytes, oci.MediaType
	snapshot.Status.RestoreManifestDigest, snapshot.Status.RestoreImageRef, snapshot.Status.RuntimeFingerprint = digest, record.Owner.ImageRef, fp
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, nodev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))
	a.Client = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sandboxv1alpha1.SandboxSnapshot{}, &sandboxv1alpha1.WarmMapping{}).
		WithObjects(snapshot, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: snapshot.Spec.RuntimeClassName}, Handler: fp.RuntimeHandler}).Build()
	a.APIReader = a.Client
	start := time.Now().UTC()
	owner := WarmOwner{Identity: OperationIdentity{CRUID: "warm-uid", Generation: 1, Operation: OperationWarm, OperationID: "attempt-a"}, Namespace: snapshot.Namespace, MappingName: "warm-a", NodeName: a.NodeName,
		Binding:  sandboxv1alpha1.WarmSnapshotBinding{SnapshotName: snapshot.Name, SnapshotUID: string(snapshot.UID), SnapshotGeneration: snapshot.Generation, SourceNodeName: a.NodeName, RuntimeClassName: snapshot.Spec.RuntimeClassName, ManifestDigest: digest, ArtifactDigest: oci.Digest, ArtifactSizeBytes: oci.SizeBytes},
		WorkRoot: a.ScratchDir, Runtime: record.Owner.ImportRuntime, StartedAt: start, Deadline: start.Add(warmTimeout)}
	owner.Runtime.Snapshotter = record.Owner.LeaseRuntime.Snapshotter
	owner.ImageRef, owner.LeaseID = warmImageRef(owner.Identity), warmLeaseID(owner.Identity)
	w := &WarmAgent{Checkpoint: a, BOM: NodeRestoreManifestInputProvider{LogicalTemplate: input.LogicalTemplate}, MeasureRuntime: func(context.Context, string) (WarmRuntimeMeasurement, error) {
		return WarmRuntimeMeasurement{Fingerprint: fp.DeepCopy(), BOM: input.BOM, Architecture: input.Architecture}, nil
	}}
	return w, owner, snapshot, journal, record, service
}

// A target node cannot query the source node's local containerd. It must rely
// on the source publication's shared, sealed lease evidence instead.
func TestWarmTargetNodeVerifiesSourceLeaseEvidence(t *testing.T) {
	w, owner, _, _, record, leaseService := warmPublicationFixture(t)
	// The target's local containerd has none of the source leases.
	leaseService.items = map[string]*leaseEvidenceService{}
	target := *w.Checkpoint
	target.NodeName = "node-219"
	w.Checkpoint = &target
	cross := owner
	cross.NodeName = "node-219"
	_, err := w.verifyPublication(context.Background(), cross)
	require.Error(t, err, "target trusted a publication without shared lease evidence")
	manifest, err := verifyCompleteResolverPublication(context.Background(), record)
	require.NoError(t, err)
	require.NotEmpty(t, manifest.Disks)
	for _, disk := range manifest.Disks {
		dir := filepath.Join(target.RestoreLeaseEvidence.LeaseRoot, cross.Binding.SnapshotUID)
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, disk.Device.DMUUID), []byte(disk.LeaseID+"\n"), 0o640))
	}
	_, err = w.verifyPublication(context.Background(), cross)
	require.NoError(t, err)
}

// A warm target reads the source publication without claiming to be its
// publisher. The recorded source node remains the expected journal owner.
func TestPublicationReadIntentUsesRecordedSourceNode(t *testing.T) {
	w, _, snapshot, journal, record, _ := warmPublicationFixture(t)
	target := *w.Checkpoint
	target.NodeName = "node-219"
	w.Checkpoint = &target
	readJournal, intent, err := target.publicationReadIntent(snapshot, target.ArtifactStore)
	require.NoError(t, err)
	require.Equal(t, "node-221", intent.Owner.NodeName)
	require.Equal(t, record.Owner, intent.Owner)
	require.Equal(t, journal.RootDir, readJournal.RootDir)
	_, err = readJournal.Load(context.Background(), intent.Owner.Identity)
	require.NoError(t, err)
	_, _, err = target.publicationIntent(snapshot, target.ArtifactStore)
	require.Error(t, err, "the target must not claim the source publication")
}

// Omitting archive/OCI/resolver validation must permit one of the independently
// corrupted representations below. The valid case measures real temporary files.
func TestWarmPublicationVerifiesCompleteSealedSourceWithoutRuntimeMutation(t *testing.T) {
	w, owner, _, _, record, _ := warmPublicationFixture(t)
	require.Equal(t, "kata-fc-restore-canary", owner.Binding.RuntimeClassName)
	require.Equal(t, "firecracker-x86-v1", w.BOM.LogicalTemplate)
	verified, err := w.verifyPublication(context.Background(), owner)
	require.NoError(t, err)
	path, err := FileArtifactPath(*record.OCI)
	require.NoError(t, err)
	require.Equal(t, filepath.Dir(path), verified.LayoutDir)
	require.Len(t, verified.Content, 3)
	var total int64
	for i, descriptor := range verified.Content {
		total += descriptor.SizeBytes
		if i > 0 {
			require.Less(t, verified.Content[i-1].Digest, descriptor.Digest)
		}
	}
	require.Equal(t, total, verified.SizeBytes)
	require.NoError(t, validateWarmRecord(WarmRecord{Version: 1, Owner: owner, Content: verified.Content}))
	// This API server implements read-only lease RPCs; mutation calls are
	// unimplemented and would fail the valid path above.
	for _, ref := range []*ArtifactRef{record.Archive, record.OCI} {
		path, err := FileArtifactPath(*ref)
		require.NoError(t, err)
		require.FileExists(t, path)
	}
}

// Omitting the trusted logical-template check would accept a template outside
// this node's configuration even though all payload hashes remain valid.
func TestWarmPublicationRejectsUnconfiguredLogicalTemplate(t *testing.T) {
	for _, configured := range []string{"", "foreign-template"} {
		t.Run(configured, func(t *testing.T) {
			w, owner, _, _, _, _ := warmPublicationFixture(t)
			w.BOM.LogicalTemplate = configured
			_, err := w.verifyPublication(context.Background(), owner)
			require.ErrorContains(t, err, "warm manifest differs")
		})
	}
}

func TestWarmPublicationUsesTrustedAgentTemplate(t *testing.T) {
	w, owner, _, _, _, _ := warmPublicationFixture(t)
	w.Checkpoint.RestoreLogicalTemplate = "firecracker-x86-v1"
	w.BOM.LogicalTemplate = ""
	_, err := w.verifyPublication(context.Background(), owner)
	require.NoError(t, err)
	// An explicit Agent setting must not be bypassed by a permissive BOM field.
	w.Checkpoint.RestoreLogicalTemplate = "foreign-template"
	w.BOM.LogicalTemplate = "firecracker-x86-v1"
	_, err = w.verifyPublication(context.Background(), owner)
	require.ErrorContains(t, err, "warm manifest differs")
}

func TestWarmPublicationRejectsManifestWithoutResolverRoot(t *testing.T) {
	w, owner, snapshot, journal, record, _ := warmPublicationFixture(t)
	w.Checkpoint.RestoreArtifactRoot = ""
	_, expected, err := w.Checkpoint.publicationIntent(snapshot, w.Checkpoint.ArtifactStore)
	require.NoError(t, err)
	record.Owner = expected.Owner
	// Replace only the temporary fixture journal: Save correctly forbids
	// rebinding an existing publication owner.
	path, err := journal.recordPath(record.Owner.Identity)
	require.NoError(t, err)
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	_, err = planPublicationPaths(context.Background(), record)
	require.ErrorContains(t, err, "resolver root")
	_, err = w.verifyPublication(context.Background(), owner)
	require.ErrorContains(t, err, "resolver root")
}

func TestWarmPublicationRejectsUnusableOrReboundSource(t *testing.T) {
	for _, mode := range []string{"missing", "deleting", "failed", "rootfs", "generation", "observed-generation", "uid", "node", "runtime-class", "disallowed-class", "manifest", "artifact-digest", "artifact-size", "artifact-uri", "media-type", "source-uid", "source-task", "runtime-class-handler", "source-fingerprint", "missing-authoritative-reader"} {
		t.Run(mode, func(t *testing.T) {
			w, owner, snapshot, _, _, _ := warmPublicationFixture(t)
			switch mode {
			case "missing":
				owner.Binding.SnapshotName = "missing"
			case "deleting":
				now := metav1.Now()
				snapshot.DeletionTimestamp = &now
				snapshot.Finalizers = []string{"preserve"}
			case "failed":
				snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseFailed
			case "rootfs":
				snapshot.Spec.Policy.Type = sandboxv1alpha1.SnapshotPolicyTypeRootfs
			case "generation":
				snapshot.Generation++
			case "observed-generation":
				snapshot.Status.ObservedGeneration++
			case "uid":
				snapshot.UID = "replacement"
			case "node":
				snapshot.Status.SourceNodeName = "node-219"
			case "runtime-class":
				snapshot.Spec.RuntimeClassName = "other"
			case "disallowed-class":
				w.Checkpoint.RuntimeClassAllowList = []string{"other"}
			case "manifest":
				snapshot.Status.RestoreManifestDigest = "sha256:" + strings.Repeat("e", 64)
			case "artifact-digest":
				snapshot.Status.ArchiveSha256 = "sha256:" + strings.Repeat("e", 64)
			case "artifact-size":
				snapshot.Status.ArtifactSizeBytes++
			case "artifact-uri":
				snapshot.Status.ArtifactURI = "file:///foreign/index.json"
			case "media-type":
				snapshot.Status.ArtifactMediaType = "foreign"
			case "source-uid":
				snapshot.Status.SourcePodUID = "replacement"
			case "source-task":
				snapshot.Annotations[ClaimSourceTaskAnnotation] = "replacement"
			case "runtime-class-handler":
				class := &nodev1.RuntimeClass{}
				require.NoError(t, w.Checkpoint.Client.Get(context.Background(), client.ObjectKey{Name: snapshot.Spec.RuntimeClassName}, class))
				class.Handler = "other"
				require.NoError(t, w.Checkpoint.Client.Update(context.Background(), class))
			case "source-fingerprint":
				snapshot.Status.RuntimeFingerprint.RuntimeConfigDigest = ""
			case "missing-authoritative-reader":
				w.Checkpoint.APIReader = nil
			}
			// Rebuild the source object as authoritative fixture state, including
			// replacements/deletion timestamps, without mutating any real cluster.
			if mode != "runtime-class-handler" && mode != "missing-authoritative-reader" {
				w.Checkpoint.APIReader = interceptor.NewClient(w.Checkpoint.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if current, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok && key.Name == snapshot.Name {
						snapshot.DeepCopyInto(current)
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				}})
			}
			_, err := w.verifyPublication(context.Background(), owner)
			require.Error(t, err)
		})
	}
}

func TestWarmPublicationRejectsCorruptionAndDiskLeaseDrift(t *testing.T) {
	for _, mode := range []string{"missing-journal", "corrupt-journal", "unfinished", "cleanup-started", "archive", "inventory-resealed", "oci-index", "oci-extra-blob", "oci-layout-trailing", "oci-layout-oversize", "resolver-memory", "resolver-config", "resolver-disk", "resolver-missing-manifest", "resolver-extra-file", "infra-lease", "workload-lease", "lease-label", "lease-resource", "lease-shared", "root-drift", "runtime-drift"} {
		t.Run(mode, func(t *testing.T) {
			w, owner, _, journal, record, service := warmPublicationFixture(t)
			path, err := journal.recordPath(record.Owner.Identity)
			require.NoError(t, err)
			dir := filepath.Join(record.Owner.ResolverRoot, "artifacts", strings.TrimPrefix(record.ManifestDigest, "sha256:"))
			switch mode {
			case "missing-journal":
				require.NoError(t, os.Remove(path))
			case "corrupt-journal":
				writeFile(t, path, "corrupt")
			case "unfinished", "cleanup-started":
				if mode == "unfinished" {
					record.PublisherFinished = false
				} else {
					record.CleanupStarted = true
				}
				raw, err := json.Marshal(record)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, raw, 0o600))
			case "archive":
				p, err := FileArtifactPath(*record.Archive)
				require.NoError(t, err)
				writeFile(t, p, "corrupt")
			case "inventory-resealed":
				for i := range record.Files {
					if record.Files[i].Name == "spec.dump" {
						record.Files[i].Digest = "sha256:" + strings.Repeat("e", 64)
					}
				}
				raw, err := json.Marshal(record)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, raw, 0o600))
			case "oci-index":
				p, err := FileArtifactPath(*record.OCI)
				require.NoError(t, err)
				writeFile(t, p, "corrupt")
			case "oci-extra-blob":
				p, err := FileArtifactPath(*record.OCI)
				require.NoError(t, err)
				writeFile(t, filepath.Join(filepath.Dir(p), "blobs", "sha256", strings.Repeat("e", 64)), "foreign")
			case "oci-layout-trailing", "oci-layout-oversize":
				p, err := FileArtifactPath(*record.OCI)
				require.NoError(t, err)
				layout := `{"imageLayoutVersion":"1.0.0"}`
				if mode == "oci-layout-trailing" {
					layout += `{}`
				} else {
					layout = strings.Repeat(" ", 4096) + layout
				}
				writeFile(t, filepath.Join(filepath.Dir(p), "oci-layout"), layout)
			case "resolver-memory":
				writeFile(t, filepath.Join(dir, "memory"), "corrupt")
			case "resolver-config":
				writeFile(t, filepath.Join(dir, "config.dump"), "corrupt")
			case "resolver-disk":
				writeFile(t, filepath.Join(dir, "rootfs-diff.drive_1"), "corrupt")
			case "resolver-missing-manifest":
				require.NoError(t, os.Remove(filepath.Join(dir, ".manifest")))
			case "resolver-extra-file":
				writeFile(t, filepath.Join(dir, "foreign"), "preserve")
			case "infra-lease":
				delete(service.items, snapshotLeaseID(owner.Binding.SnapshotUID, "snap-infra"))
			case "workload-lease":
				delete(service.items, snapshotLeaseID(owner.Binding.SnapshotUID, "snap-workload"))
			case "lease-label":
				service.items[snapshotLeaseID(owner.Binding.SnapshotUID, "snap-workload")].lease.Labels["sandbox.opensandbox.io/snapshot-uid"] = "foreign"
			case "lease-resource":
				service.items[snapshotLeaseID(owner.Binding.SnapshotUID, "snap-workload")].resources[0].ID = "foreign"
			case "lease-shared":
				item := service.items[snapshotLeaseID(owner.Binding.SnapshotUID, "snap-workload")]
				item.resources = append(item.resources, &leases.Resource{Type: "content", ID: "foreign"})
			case "root-drift":
				w.Checkpoint.RestoreArtifactRoot += "-other"
			case "runtime-drift":
				w.Checkpoint.OCIImporter.Address = "/other.sock"
			}
			_, err = w.verifyPublication(context.Background(), owner)
			require.Error(t, err)
			p, err := FileArtifactPath(*record.Archive)
			require.NoError(t, err)
			require.FileExists(t, p, "verification removed source archive")
		})
	}
}

func TestWarmPublicationRechecksMeasuredRuntimeAndAuthority(t *testing.T) {
	for _, mode := range []string{"measurement-error", "fingerprint", "bom", "architecture", "late-source-generation", "late-source-deletion", "late-source-claim", "expired", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			w, owner, snapshot, _, _, _ := warmPublicationFixture(t)
			measure := w.MeasureRuntime
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w.MeasureRuntime = func(ctx context.Context, class string) (WarmRuntimeMeasurement, error) {
				measurement, err := measure(ctx, class)
				switch mode {
				case "measurement-error":
					return WarmRuntimeMeasurement{}, errors.New("measurement unavailable")
				case "fingerprint":
					measurement.Fingerprint.CPUFeatureSet = "sha256:" + strings.Repeat("e", 64)
				case "bom":
					measurement.BOM.Firecracker = "sha256:" + strings.Repeat("e", 64)
				case "architecture":
					measurement.Architecture = "arm64"
				case "late-source-generation", "late-source-deletion", "late-source-claim":
					current := snapshot.DeepCopy()
					if mode == "late-source-generation" {
						current.Generation++
					}
					if mode == "late-source-deletion" {
						now := metav1.Now()
						current.DeletionTimestamp = &now
					}
					if mode == "late-source-claim" {
						current.Annotations[ClaimSourceTaskAnnotation] = "replacement"
					}
					w.Checkpoint.APIReader = interceptor.NewClient(w.Checkpoint.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if s, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok {
							current.DeepCopyInto(s)
							return nil
						}
						return c.Get(ctx, key, obj, opts...)
					}})
				case "expired":
					w.Checkpoint.Now = func() time.Time { return owner.Deadline }
				case "canceled":
					cancel()
				}
				return measurement, err
			}
			_, err := w.verifyPublication(ctx, owner)
			require.Error(t, err)
		})
	}
}
