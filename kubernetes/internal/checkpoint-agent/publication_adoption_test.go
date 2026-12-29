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
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

type adoptionLeases struct {
	leases.UnimplementedLeasesServer
	items     map[string]*leaseEvidenceService
	namespace string
}

func (s *adoptionLeases) List(ctx context.Context, _ *leases.ListRequest) (*leases.ListResponse, error) {
	namespace := s.namespace
	if namespace == "" {
		namespace = "cleanup-test"
	}
	if md, ok := metadata.FromIncomingContext(ctx); !ok || len(md.Get("containerd-namespace")) != 1 || md.Get("containerd-namespace")[0] != namespace {
		return nil, status.Error(codes.InvalidArgument, "wrong namespace")
	}
	response := &leases.ListResponse{}
	for _, item := range s.items {
		if item.lease != nil {
			response.Leases = append(response.Leases, item.lease)
		}
	}
	return response, nil
}

func (s *adoptionLeases) ListResources(_ context.Context, req *leases.ListResourcesRequest) (*leases.ListResourcesResponse, error) {
	item := s.items[req.ID]
	if item == nil || item.lease == nil {
		return nil, status.Error(codes.NotFound, "lease missing")
	}
	return &leases.ListResourcesResponse{Resources: item.resources}, nil
}

func (s *adoptionLeases) Delete(_ context.Context, req *leases.DeleteRequest) (*emptypb.Empty, error) {
	item := s.items[req.ID]
	if item == nil || item.lease == nil {
		return nil, status.Error(codes.NotFound, "lease missing")
	}
	if !req.Sync {
		return nil, status.Error(codes.InvalidArgument, "synchronous delete required")
	}
	item.lease = nil
	return &emptypb.Empty{}, nil
}

func sealedSuccessFixture(t *testing.T) (*Agent, *sandboxv1alpha1.SandboxSnapshot, PublicationJournal, PublicationRecord, *cleanupImageService, *adoptionLeases) {
	t.Helper()
	a, snapshot, journal, record, imageService, _ := completeCleanupFixture(t)
	path, err := journal.recordPath(record.Owner.Identity)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	record.PublisherFinished = false
	a.RestoreLeaseEvidence.Runtime.Namespace = "cleanup-test"
	record.Owner.LeaseRuntime.Namespace = "cleanup-test"
	archivePath, err := FileArtifactPath(*record.Archive)
	require.NoError(t, err)
	require.NoError(t, os.Remove(archivePath))
	source, _ := flatKataCheckpointFixture(t)
	archive, err := a.ArtifactStore.Publish(context.Background(), string(snapshot.UID), source)
	require.NoError(t, err)
	record.Archive = &archive
	require.NoError(t, journal.Save(context.Background(), record))
	service := &adoptionLeases{items: map[string]*leaseEvidenceService{}}
	for _, key := range []string{"snap-infra", "snap-workload"} {
		id := snapshotLeaseID(string(snapshot.UID), key)
		service.items[id] = &leaseEvidenceService{lease: &leases.Lease{ID: id, Labels: map[string]string{"sandbox.opensandbox.io/snapshot-uid": string(snapshot.UID), "sandbox.opensandbox.io/snapshot-key": key}}, resources: []*leases.Resource{{Type: "snapshots/devmapper", ID: key}}}
	}
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	leases.RegisterLeasesServer(server, service)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	conn, err := grpc.NewClient("passthrough:///adoption-leases", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	a.RestoreLeaseEvidence.Runtime.Client = leases.NewLeasesClient(conn)
	snapshot.Spec.RuntimeClassName = "kata-fc-restore-canary"
	a.RuntimeClassAllowList = []string{"kata-fc-restore-canary"}
	snapshot.Annotations[ClaimSourcePodAnnotation] = snapshot.Status.SourcePodName
	snapshot.Annotations[ClaimSourceUIDAnnotation] = snapshot.Status.SourcePodUID
	snapshot.Annotations[ClaimSourceTaskAnnotation] = "workload-1"
	require.NoError(t, a.Client.Update(context.Background(), snapshot))
	snapshot.Status.ObservedGeneration = snapshot.Generation
	snapshot.Status.ArtifactMediaType = MediaTypeOCIIndex
	snapshot.Status.RuntimeFingerprint = &sandboxv1alpha1.RuntimeFingerprint{RuntimeClassName: snapshot.Spec.RuntimeClassName, RuntimeHandler: snapshot.Spec.RuntimeClassName, ContainerdNamespace: "cleanup-test", RuntimeSnapshotter: "devmapper"}
	require.NoError(t, a.Client.Status().Update(context.Background(), snapshot))
	return a, snapshot, journal, record, imageService, service
}

// Without verified recovery, a successful legacy publication can never finish
// deletion even when all of its exact owned assets are still verifiable.
func TestAgentDeletionRecoversSuccessfulSealedPublication(t *testing.T) {
	for _, deletingGenerationBumped := range []bool{false, true} {
		name := "equal-generation"
		if deletingGenerationBumped {
			name = "bumped-delete-generation"
		}
		t.Run(name, func(t *testing.T) {
			a, snapshot, journal, record, _, _ := sealedSuccessFixture(t)
			if deletingGenerationBumped {
				snapshot.Generation++
				require.NoError(t, a.Client.Update(context.Background(), snapshot))
			}
			require.NoError(t, a.ProcessSnapshot(context.Background(), snapshot))
			completed, err := journal.Load(context.Background(), record.Owner.Identity)
			require.NoError(t, err)
			require.True(t, completed.PublisherFinished)
			require.True(t, completed.CleanupComplete)
			path, err := FileArtifactPath(*record.Archive)
			require.NoError(t, err)
			_, err = os.Stat(path)
			require.True(t, os.IsNotExist(err))
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
			require.True(t, snapshotuse.CleanupAcknowledged(current, a.clock()))
		})
	}
}

// RuntimeClass equality cannot authorize a distinct logical restore template.
// Recovery must retain the sealed assets when trusted template config differs.
func TestAgentDeletionRecoveryRejectsUnconfiguredLogicalTemplate(t *testing.T) {
	for _, configured := range []string{"", "foreign-template"} {
		t.Run(configured, func(t *testing.T) {
			a, snapshot, journal, record, _, _ := sealedSuccessFixture(t)
			a.RestoreLogicalTemplate = configured
			require.Error(t, a.ProcessSnapshot(context.Background(), snapshot))
			unchanged, err := journal.Load(context.Background(), record.Owner.Identity)
			require.NoError(t, err)
			require.False(t, unchanged.PublisherFinished)
			require.False(t, unchanged.CleanupStarted)
			path, err := FileArtifactPath(*record.Archive)
			require.NoError(t, err)
			require.FileExists(t, path)
		})
	}
}

func TestAgentDeletionRecoveryRejectsIncompleteOrConflictingEvidence(t *testing.T) {
	for _, mode := range []string{"failed", "committing", "generation", "source-pod", "source-uid", "source-task", "media-type", "fingerprint-namespace", "fingerprint-snapshotter", "image-missing", "image-target", "archive-corrupt", "oci-corrupt", "resolver-missing-memory", "resolver-missing-manifest", "resolver-extra-file", "workload-lease-missing", "workload-lease-owner", "workload-lease-extra-resource"} {
		t.Run(mode, func(t *testing.T) {
			a, snapshot, journal, record, imageService, leaseService := sealedSuccessFixture(t)
			dir := filepath.Join(record.Owner.ResolverRoot, "artifacts", strings.TrimPrefix(record.ManifestDigest, "sha256:"))
			switch mode {
			case "failed":
				snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseFailed
			case "committing":
				snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseCommitting
			case "generation":
				snapshot.Status.ObservedGeneration++
			case "source-pod":
				snapshot.Status.SourcePodName = "foreign-pod"
			case "source-uid":
				snapshot.Status.SourcePodUID = "foreign-uid"
			case "source-task":
				snapshot.Annotations[ClaimSourceTaskAnnotation] = "foreign-task"
			case "media-type":
				snapshot.Status.ArtifactMediaType = "foreign"
			case "fingerprint-namespace":
				snapshot.Status.RuntimeFingerprint.ContainerdNamespace = "foreign"
			case "fingerprint-snapshotter":
				snapshot.Status.RuntimeFingerprint.RuntimeSnapshotter = "overlayfs"
			case "image-missing":
				imageService.image = nil
			case "image-target":
				imageService.image.Target.Size++
			case "archive-corrupt":
				path, err := FileArtifactPath(*record.Archive)
				require.NoError(t, err)
				writeFile(t, path, "corrupt")
			case "oci-corrupt":
				path, err := FileArtifactPath(*record.OCI)
				require.NoError(t, err)
				writeFile(t, path, "corrupt")
			case "resolver-missing-memory":
				require.NoError(t, os.Remove(filepath.Join(dir, "memory")))
			case "resolver-missing-manifest":
				require.NoError(t, os.Remove(filepath.Join(dir, ".manifest")))
			case "resolver-extra-file":
				writeFile(t, filepath.Join(dir, "foreign"), "preserve")
			case "workload-lease-missing":
				delete(leaseService.items, snapshotLeaseID(string(snapshot.UID), "snap-workload"))
			case "workload-lease-owner":
				leaseService.items[snapshotLeaseID(string(snapshot.UID), "snap-workload")].lease.Labels["sandbox.opensandbox.io/snapshot-uid"] = "foreign"
			case "workload-lease-extra-resource":
				item := leaseService.items[snapshotLeaseID(string(snapshot.UID), "snap-workload")]
				item.resources = append(item.resources, &leases.Resource{Type: "content", ID: "foreign-content"})
			}
			changed := snapshot.DeepCopy()
			require.NoError(t, a.Client.Update(context.Background(), snapshot))
			snapshot.Status = changed.Status
			require.NoError(t, a.Client.Status().Update(context.Background(), snapshot))
			require.Error(t, a.ProcessSnapshot(context.Background(), snapshot))
			unchanged, err := journal.Load(context.Background(), record.Owner.Identity)
			require.NoError(t, err)
			require.False(t, unchanged.PublisherFinished, "unverified completion was persisted")
			require.False(t, unchanged.CleanupStarted, "cleanup began before full verification")
			path, err := FileArtifactPath(*record.Archive)
			require.NoError(t, err)
			require.FileExists(t, path, "rejected recovery removed a publication")
			current := &sandboxv1alpha1.SandboxSnapshot{}
			require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
			require.Empty(t, current.Annotations[snapshotuse.CleanupAckAnnotation])
		})
	}
}

type adoptionImageClient struct {
	images.ImagesClient
	afterGet func()
}

func (c adoptionImageClient) Get(ctx context.Context, req *images.GetImageRequest, opts ...grpc.CallOption) (*images.GetImageResponse, error) {
	response, err := c.ImagesClient.Get(ctx, req, opts...)
	if err == nil {
		c.afterGet()
	}
	return response, err
}

// A consumer or status change after payload verification must stop the first
// completion receipt, rather than merely stopping the later deletion step.
func TestAgentDeletionRecoveryRechecksAuthorityBeforeReceipt(t *testing.T) {
	for _, mode := range []string{"consumer", "status", "source-claim", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			a, snapshot, journal, record, _, _ := sealedSuccessFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a.ImageCleaner.Client = adoptionImageClient{ImagesClient: a.ImageCleaner.Client, afterGet: func() {
				switch mode {
				case "consumer":
					require.NoError(t, a.Client.Create(context.Background(), &sandboxv1alpha1.BatchSandbox{ObjectMeta: metav1.ObjectMeta{Name: "late-consumer", Namespace: snapshot.Namespace}, Spec: sandboxv1alpha1.BatchSandboxSpec{RestoreFromSnapshot: snapshot.Name}}))
				case "status", "source-claim":
					latest := &sandboxv1alpha1.SandboxSnapshot{}
					require.NoError(t, a.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), latest))
					if mode == "status" {
						latest.Status.SourcePodUID = "replacement-source"
						require.NoError(t, a.Client.Status().Update(context.Background(), latest))
					} else {
						latest.Annotations[ClaimSourceTaskAnnotation] = "replacement-task"
						require.NoError(t, a.Client.Update(context.Background(), latest))
					}
				case "canceled":
					cancel()
				}
			}}
			require.Error(t, a.ProcessSnapshot(ctx, snapshot))
			progress, err := journal.Load(context.Background(), record.Owner.Identity)
			require.NoError(t, err)
			require.False(t, progress.PublisherFinished)
			require.False(t, progress.CleanupStarted)
			path, err := FileArtifactPath(*record.Archive)
			require.NoError(t, err)
			require.FileExists(t, path)
		})
	}
}
