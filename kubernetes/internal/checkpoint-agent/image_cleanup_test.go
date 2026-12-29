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
	"strings"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	containertypes "github.com/containerd/containerd/api/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
)

// The service implements containerd's target-conditional delete semantics,
// including NotFound for a concurrently replaced image target.
type cleanupImageService struct {
	images.UnimplementedImagesServer
	image                   *images.Image
	replaceOnDelete         bool
	rejectGet, rejectDelete bool
}

func (s *cleanupImageService) Get(ctx context.Context, req *images.GetImageRequest) (*images.GetImageResponse, error) {
	if md, ok := metadata.FromIncomingContext(ctx); !ok || len(md.Get("containerd-namespace")) != 1 || md.Get("containerd-namespace")[0] != "cleanup-test" {
		return nil, status.Error(codes.InvalidArgument, "wrong namespace")
	}
	if s.rejectGet {
		return nil, status.Error(codes.Unavailable, "images unavailable")
	}
	if s.image == nil || s.image.Name != req.Name {
		return nil, status.Error(codes.NotFound, "image missing")
	}
	return &images.GetImageResponse{Image: s.image}, nil
}

func (s *cleanupImageService) Delete(_ context.Context, req *images.DeleteImageRequest) (*emptypb.Empty, error) {
	if s.rejectDelete {
		return nil, status.Error(codes.Unavailable, "delete unavailable")
	}
	if s.replaceOnDelete {
		s.image.Target.Digest = "sha256:" + strings.Repeat("b", 64)
	}
	if s.image == nil || req.Name != s.image.Name || req.Target == nil || req.Target.Digest != s.image.Target.Digest {
		return nil, status.Error(codes.NotFound, "target no longer matches")
	}
	if !req.Sync {
		return nil, status.Error(codes.InvalidArgument, "cleanup must be synchronous")
	}
	s.image = nil
	return &emptypb.Empty{}, nil
}

func cleanupImagesClient(t *testing.T, service *cleanupImageService) images.ImagesClient {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	images.RegisterImagesServer(server, service)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	conn, err := grpc.NewClient("passthrough:///image-cleanup", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return images.NewImagesClient(conn)
}

func TestImageCleanupRequiresExactTargetAndRejectsReplacement(t *testing.T) {
	for _, mode := range []string{"exact", "absent", "wrong-digest", "wrong-size", "wrong-media-type", "replaced-during-delete", "get-error", "delete-error"} {
		t.Run(mode, func(t *testing.T) {
			artifact := ArtifactRef{URI: "file:///unused/index.json", Digest: "sha256:" + strings.Repeat("a", 64), SizeBytes: 123, MediaType: MediaTypeOCIIndex}
			s := &cleanupImageService{image: &images.Image{Name: "osb-vm-snap/snapshot-a", Target: &containertypes.Descriptor{Digest: artifact.Digest, Size: artifact.SizeBytes, MediaType: artifact.MediaType}}}
			switch mode {
			case "absent":
				s.image = nil
			case "wrong-digest":
				s.image.Target.Digest = "sha256:" + strings.Repeat("b", 64)
			case "wrong-size":
				s.image.Target.Size++
			case "wrong-media-type":
				s.image.Target.MediaType = "foreign"
			case "replaced-during-delete":
				s.replaceOnDelete = true
			case "get-error":
				s.rejectGet = true
			case "delete-error":
				s.rejectDelete = true
			}
			cleaner := ContainerdImageCleaner{Namespace: "cleanup-test", Client: cleanupImagesClient(t, s)}
			err := cleaner.Delete(context.Background(), "osb-vm-snap/snapshot-a", artifact)
			if mode == "exact" || mode == "absent" {
				require.NoError(t, err)
				require.Nil(t, s.image)
				require.NoError(t, cleaner.Delete(context.Background(), "osb-vm-snap/snapshot-a", artifact))
			} else {
				require.Error(t, err)
				require.NotNil(t, s.image, "foreign or unverified image was deleted")
			}
		})
	}
}

func TestImageCleanupRejectsInvalidInputBeforeRPC(t *testing.T) {
	artifact := ArtifactRef{URI: "file:///unused/index.json", Digest: "sha256:" + strings.Repeat("a", 64), SizeBytes: 123, MediaType: MediaTypeOCIIndex}
	for _, name := range []string{"", "../foreign", "osb image", ";unsafe"} {
		require.Error(t, (ContainerdImageCleaner{Namespace: "cleanup-test"}).Delete(context.Background(), name, artifact))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, (ContainerdImageCleaner{Namespace: "cleanup-test"}).Delete(ctx, "osb-vm-snap/snapshot-a", artifact), context.Canceled)
	artifact.MediaType = "archive"
	require.Error(t, (ContainerdImageCleaner{Namespace: "cleanup-test"}).Delete(context.Background(), "osb-vm-snap/snapshot-a", artifact))
}
