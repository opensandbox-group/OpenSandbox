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
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	content "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	containertypes "github.com/containerd/containerd/api/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type warmRuntimeStore struct {
	mu                                                       sync.Mutex
	namespace                                                string
	images                                                   map[string]*images.Image
	leases                                                   map[string]*leases.Lease
	resources                                                map[string][]*leases.Resource
	blobs                                                    map[string][]byte
	reject                                                   string
	beforeImageCreate                                        func(context.Context, *images.CreateImageRequest) error
	afterImageCreate                                         func(*images.Image)
	badReadOffset, wrongInfoSize, replaceImage, replaceLease bool
	contentReadCount                                         int
}

func (s *warmRuntimeStore) check(ctx context.Context, operation string) error {
	md, _ := metadata.FromIncomingContext(ctx)
	if !reflect.DeepEqual(md.Get("containerd-namespace"), []string{s.namespace}) {
		return status.Error(codes.InvalidArgument, "wrong namespace")
	}
	if s.reject == operation {
		return status.Error(codes.Unavailable, "runtime unavailable")
	}
	return nil
}

type warmImagesService struct {
	images.UnimplementedImagesServer
	s *warmRuntimeStore
}

func (v warmImagesService) Get(ctx context.Context, r *images.GetImageRequest) (*images.GetImageResponse, error) {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx, "image-get"); err != nil {
		return nil, err
	}
	item := s.images[r.Name]
	if item == nil {
		return nil, status.Error(codes.NotFound, "missing image")
	}
	return &images.GetImageResponse{Image: proto.Clone(item).(*images.Image)}, nil
}
func (v warmImagesService) Create(ctx context.Context, r *images.CreateImageRequest) (*images.CreateImageResponse, error) {
	s := v.s
	s.mu.Lock()
	before := s.beforeImageCreate
	s.mu.Unlock()
	if before != nil {
		if err := before(ctx, r); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx, "image-create"); err != nil {
		return nil, err
	}
	if s.images[r.Image.Name] != nil {
		return nil, status.Error(codes.AlreadyExists, "existing image")
	}
	s.images[r.Image.Name] = proto.Clone(r.Image).(*images.Image)
	if s.afterImageCreate != nil {
		s.afterImageCreate(r.Image)
	}
	return &images.CreateImageResponse{Image: proto.Clone(r.Image).(*images.Image)}, nil
}
func (v warmImagesService) Delete(ctx context.Context, r *images.DeleteImageRequest) (*emptypb.Empty, error) {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx, "image-delete"); err != nil {
		return nil, err
	}
	item := s.images[r.Name]
	if item == nil {
		return nil, status.Error(codes.NotFound, "missing image")
	}
	if s.replaceImage {
		item.Target.Digest = "sha256:" + strings.Repeat("f", 64)
	}
	if r.Target == nil || !proto.Equal(item.Target, r.Target) {
		return nil, status.Error(codes.NotFound, "target changed")
	}
	if !r.Sync {
		return nil, status.Error(codes.InvalidArgument, "delete must sync")
	}
	delete(s.images, r.Name)
	if s.replaceLease {
		for _, l := range s.leases {
			if strings.HasPrefix(l.ID, "osb-warm-") {
				l.Labels = map[string]string{"foreign": "owner"}
			}
		}
	}
	return &emptypb.Empty{}, nil
}

type warmLeasesService struct {
	leases.UnimplementedLeasesServer
	s *warmRuntimeStore
}

func (v warmLeasesService) List(ctx context.Context, _ *leases.ListRequest) (*leases.ListResponse, error) {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx, "lease-list"); err != nil {
		return nil, err
	}
	r := &leases.ListResponse{}
	for _, l := range s.leases {
		r.Leases = append(r.Leases, proto.Clone(l).(*leases.Lease))
	}
	return r, nil
}
func (v warmLeasesService) Create(ctx context.Context, r *leases.CreateRequest) (*leases.CreateResponse, error) {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx, "lease-create"); err != nil {
		return nil, err
	}
	if s.leases[r.ID] != nil {
		return nil, status.Error(codes.AlreadyExists, "existing lease")
	}
	l := &leases.Lease{ID: r.ID, Labels: r.Labels}
	s.leases[r.ID] = l
	return &leases.CreateResponse{Lease: proto.Clone(l).(*leases.Lease)}, nil
}
func (v warmLeasesService) ListResources(ctx context.Context, r *leases.ListResourcesRequest) (*leases.ListResourcesResponse, error) {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx, "lease-resources"); err != nil {
		return nil, err
	}
	if s.leases[r.ID] == nil {
		return nil, status.Error(codes.NotFound, "missing lease")
	}
	response := &leases.ListResourcesResponse{}
	for _, item := range s.resources[r.ID] {
		response.Resources = append(response.Resources, proto.Clone(item).(*leases.Resource))
	}
	return response, nil
}
func (v warmLeasesService) AddResource(ctx context.Context, r *leases.AddResourceRequest) (*emptypb.Empty, error) {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx, "lease-add"); err != nil {
		return nil, err
	}
	if s.leases[r.ID] == nil {
		return nil, status.Error(codes.NotFound, "missing lease")
	}
	if r.Resource.Type != "content" || s.blobs[r.Resource.ID] == nil {
		return nil, status.Error(codes.InvalidArgument, "not imported content")
	}
	for _, item := range s.resources[r.ID] {
		if proto.Equal(item, r.Resource) {
			return &emptypb.Empty{}, nil
		}
	}
	s.resources[r.ID] = append(s.resources[r.ID], proto.Clone(r.Resource).(*leases.Resource))
	return &emptypb.Empty{}, nil
}
func (v warmLeasesService) Delete(ctx context.Context, r *leases.DeleteRequest) (*emptypb.Empty, error) {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx, "lease-delete"); err != nil {
		return nil, err
	}
	if s.leases[r.ID] == nil {
		return nil, status.Error(codes.NotFound, "missing lease")
	}
	if !r.Sync {
		return nil, status.Error(codes.InvalidArgument, "delete must sync")
	}
	delete(s.leases, r.ID)
	delete(s.resources, r.ID)
	return &emptypb.Empty{}, nil
}

type warmContentService struct {
	content.UnimplementedContentServer
	s *warmRuntimeStore
}

func (v warmContentService) Info(ctx context.Context, r *content.InfoRequest) (*content.InfoResponse, error) {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx, "content-info"); err != nil {
		return nil, err
	}
	b := s.blobs[r.Digest]
	if b == nil {
		return nil, status.Error(codes.NotFound, "missing content")
	}
	size := int64(len(b))
	if s.wrongInfoSize {
		size++
	}
	return &content.InfoResponse{Info: &content.Info{Digest: r.Digest, Size: size}}, nil
}
func (v warmContentService) Read(r *content.ReadContentRequest, stream content.Content_ReadServer) error {
	s := v.s
	s.mu.Lock()
	if err := s.check(stream.Context(), "content-read"); err != nil {
		s.mu.Unlock()
		return err
	}
	b, ok := s.blobs[r.Digest]
	s.contentReadCount++
	b = append([]byte(nil), b...)
	badOffset := s.badReadOffset
	s.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "missing content")
	}
	for offset := 0; offset < len(b); offset += 512 {
		end := offset + 512
		if end > len(b) {
			end = len(b)
		}
		at := int64(offset)
		if badOffset {
			at++
		}
		if err := stream.Send(&content.ReadContentResponse{Offset: at, Data: b[offset:end]}); err != nil {
			return err
		}
	}
	return nil
}

func TestWarmRuntimePrepareAvoidsRedundantPreCommitRead(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	require.NoError(t, x.Prepare(context.Background(), r, layout))
	require.Equal(t, 2*len(r.Content), s.contentReadCount, "hash imported bytes and perform a final full hash without a redundant pre-commit pass")
}

func TestWarmRuntimePrepareRejectsCorruptionAtCompletionFence(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	r.CompletionFenceVersion = 1
	s.beforeImageCreate = func(_ context.Context, request *images.CreateImageRequest) error {
		if strings.HasPrefix(request.Image.Name, "osb-warm-completed/") {
			s.mu.Lock()
			s.blobs[r.Content[0].Digest][0] ^= 1
			s.mu.Unlock()
		}
		return nil
	}
	require.ErrorContains(t, x.Prepare(context.Background(), r, layout), "bytes differ", "completion metadata must not replace the final full-byte fence")
}

type warmAfterAddLeaseClient struct {
	leases.LeasesClient
	after func()
}

func (c warmAfterAddLeaseClient) AddResource(ctx context.Context, request *leases.AddResourceRequest, options ...grpc.CallOption) (*emptypb.Empty, error) {
	response, err := c.LeasesClient.AddResource(ctx, request, options...)
	if err == nil {
		c.after()
	}
	return response, err
}

func TestWarmRuntimeRefusesCompletionAfterProtectionDrift(t *testing.T) {
	for _, mode := range []string{"size", "missing", "lease-owner", "lease-resource"} {
		t.Run(mode, func(t *testing.T) {
			x, r, layout, s := warmRuntimeFixture(t)
			r.CompletionFenceVersion = 1
			added := 0
			x.Leases = warmAfterAddLeaseClient{LeasesClient: x.Leases, after: func() {
				added++
				if added != len(r.Content) {
					return
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				switch mode {
				case "size":
					s.wrongInfoSize = true
				case "missing":
					delete(s.blobs, r.Content[0].Digest)
				case "lease-owner":
					s.leases[r.Owner.LeaseID].Labels["sandbox.opensandbox.io/warm-uid"] = "foreign"
				case "lease-resource":
					s.resources[r.Owner.LeaseID] = s.resources[r.Owner.LeaseID][:1]
				}
			}}
			require.Error(t, x.Prepare(context.Background(), r, layout))
			require.NotContains(t, s.images, warmCompletionRef(r), "changed protection must not authorize the final write")
			require.Contains(t, s.images, r.Owner.ImageRef)
			require.Contains(t, s.leases, r.Owner.LeaseID)
		})
	}
}

func warmRuntimeFixture(t *testing.T) (*ContainerdWarmRuntime, WarmRecord, string, *warmRuntimeStore) {
	t.Helper()
	_, owner, _, _, publication, _ := warmPublicationFixture(t)
	verified, err := verifyWarmOCIContent(context.Background(), *publication.OCI, publication.Files)
	require.NoError(t, err)
	r := WarmRecord{Version: 1, Owner: owner, Content: verified.Content, MutationsStarted: true}
	x, s := warmRuntimeClientFixture(t, owner.Runtime)
	return x, r, verified.LayoutDir, s
}

func warmRuntimeClientFixture(t *testing.T, runtime PublicationRuntime) (*ContainerdWarmRuntime, *warmRuntimeStore) {
	t.Helper()
	s := &warmRuntimeStore{namespace: runtime.Namespace, images: map[string]*images.Image{}, leases: map[string]*leases.Lease{"source-retention": {ID: "source-retention", Labels: map[string]string{"snapshot": "source"}}}, resources: map[string][]*leases.Resource{"source-retention": {{Type: "snapshots/devmapper", ID: "source-disk"}}}, blobs: map[string][]byte{}}
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	images.RegisterImagesServer(server, warmImagesService{s: s})
	leases.RegisterLeasesServer(server, warmLeasesService{s: s})
	content.RegisterContentServer(server, warmContentService{s: s})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	conn, err := grpc.NewClient("passthrough:///warm-runtime", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	importer := &ContainerdOCIImporter{Address: runtime.Address, Namespace: runtime.Namespace}
	importer.Runner = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		if err := contextError(ctx); err != nil {
			return nil, err
		}
		if !strings.Contains(strings.Join(args, " "), "images import --no-unpack --index-name osb-warm/") {
			return nil, errors.New("unsafe import arguments")
		}
		file, err := os.Open(args[len(args)-1])
		if err != nil {
			return nil, err
		}
		defer file.Close()
		reader := tar.NewReader(file)
		objects := map[string][]byte{}
		for {
			h, err := reader.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if h.Typeflag == tar.TypeDir {
				continue
			}
			raw, err := io.ReadAll(reader)
			if err != nil {
				return nil, err
			}
			if h.Name == "oci-layout" {
				continue
			}
			objects[fmt.Sprintf("sha256:%x", sha256.Sum256(raw))] = raw
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.reject == "import" {
			return nil, errors.New("import interrupted")
		}
		for digest, raw := range objects {
			s.blobs[digest] = raw
		}
		return nil, nil
	}
	return &ContainerdWarmRuntime{Importer: importer, Images: images.NewImagesClient(conn), Leases: leases.NewLeasesClient(conn), Content: content.NewContentClient(conn)}, s
}

// Missing index/blob protection or a broader import must break this complete
// runtime outcome; source disk-retention resources are independently preserved.
func TestWarmRuntimePreparesExactImageAndThreeContentResources(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	ctx := context.Background()
	require.NoError(t, x.Prepare(ctx, r, layout))
	require.NoError(t, x.Verify(ctx, r))
	require.Len(t, s.images, 1)
	require.Equal(t, r.Owner.Binding.ArtifactDigest, s.images[r.Owner.ImageRef].Target.Digest)
	require.Equal(t, r.Owner.Identity.CRUID, s.images[r.Owner.ImageRef].Labels["sandbox.opensandbox.io/warm-uid"])
	want := map[string]bool{}
	for _, d := range r.Content {
		want[d.Digest] = true
	}
	got := map[string]bool{}
	for _, item := range s.resources[r.Owner.LeaseID] {
		require.Equal(t, "content", item.Type)
		got[item.ID] = true
	}
	require.Equal(t, want, got)
	require.Equal(t, []*leases.Resource{{Type: "snapshots/devmapper", ID: "source-disk"}}, s.resources["source-retention"])
	x.Importer.Runner = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("a complete mapping must not import again")
	}
	require.NoError(t, x.Prepare(ctx, r, layout))
}

func TestWarmRuntimeRejectsForeignAssetsBeforeAnyMutation(t *testing.T) {
	for _, mode := range []string{"foreign-image", "wrong-target", "foreign-lease", "extra-resource", "invalid-content", "missing-start", "expired", "runtime-address", "runtime-namespace", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			x, r, layout, s := warmRuntimeFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "foreign-image", "wrong-target":
				s.images[r.Owner.ImageRef] = &images.Image{Name: r.Owner.ImageRef, Target: &containertypes.Descriptor{Digest: r.Owner.Binding.ArtifactDigest, Size: r.Owner.Binding.ArtifactSizeBytes, MediaType: MediaTypeOCIIndex}, Labels: map[string]string{"foreign": "owner"}}
				if mode == "wrong-target" {
					s.images[r.Owner.ImageRef].Labels = warmRuntimeLabels(r.Owner)
					s.images[r.Owner.ImageRef].Target.Digest = "sha256:" + strings.Repeat("f", 64)
				}
			case "foreign-lease", "extra-resource":
				s.leases[r.Owner.LeaseID] = &leases.Lease{ID: r.Owner.LeaseID, Labels: map[string]string{"foreign": "owner"}}
				if mode == "extra-resource" {
					s.leases[r.Owner.LeaseID].Labels = warmRuntimeLabels(r.Owner)
					s.resources[r.Owner.LeaseID] = []*leases.Resource{{Type: "snapshots/devmapper", ID: "foreign-disk"}}
				}
			case "invalid-content":
				r.Content[0].SizeBytes++
			case "missing-start":
				r.MutationsStarted = false
			case "expired":
				r.Owner.StartedAt = time.Now().Add(-10 * time.Minute)
				r.Owner.Deadline = time.Now().Add(-time.Minute)
			case "runtime-address":
				x.Importer.Address = "/foreign/containerd.sock"
			case "runtime-namespace":
				x.Importer.Namespace = "foreign"
			case "canceled":
				cancel()
			}
			beforeImages, beforeLeases, beforeResources := fmt.Sprint(s.images), fmt.Sprint(s.leases), fmt.Sprint(s.resources)
			require.Error(t, x.Prepare(ctx, r, layout))
			require.Empty(t, s.blobs)
			require.Equal(t, beforeImages, fmt.Sprint(s.images))
			require.Equal(t, beforeLeases, fmt.Sprint(s.leases))
			require.Equal(t, beforeResources, fmt.Sprint(s.resources))
		})
	}
}

func TestWarmRuntimeVerificationRejectsMissingCorruptAndUnprotectedContent(t *testing.T) {
	for _, mode := range []string{"missing-index", "missing-blob", "changed-byte", "truncated", "info-size", "read-offset", "read-error", "lease-label", "image-label", "image-target", "lease-missing", "resource-missing", "resource-extra", "lease-expiry"} {
		t.Run(mode, func(t *testing.T) {
			x, r, layout, s := warmRuntimeFixture(t)
			ctx := context.Background()
			require.NoError(t, x.Prepare(ctx, r, layout))
			digest := r.Content[0].Digest
			switch mode {
			case "missing-index":
				delete(s.blobs, r.Owner.Binding.ArtifactDigest)
			case "missing-blob":
				for _, d := range r.Content {
					if d.MediaType != MediaTypeOCIIndex {
						delete(s.blobs, d.Digest)
						break
					}
				}
			case "changed-byte":
				s.blobs[digest][0] ^= 1
			case "truncated":
				s.blobs[digest] = s.blobs[digest][:len(s.blobs[digest])-1]
			case "info-size":
				s.wrongInfoSize = true
			case "read-offset":
				s.badReadOffset = true
			case "read-error":
				s.reject = "content-read"
			case "lease-label":
				s.leases[r.Owner.LeaseID].Labels["sandbox.opensandbox.io/warm-uid"] = "foreign"
			case "image-label":
				s.images[r.Owner.ImageRef].Labels["sandbox.opensandbox.io/warm-uid"] = "foreign"
			case "image-target":
				s.images[r.Owner.ImageRef].Target.Digest = "sha256:" + strings.Repeat("f", 64)
			case "lease-missing":
				delete(s.leases, r.Owner.LeaseID)
			case "resource-missing":
				s.resources[r.Owner.LeaseID] = s.resources[r.Owner.LeaseID][:2]
			case "resource-extra":
				s.resources[r.Owner.LeaseID] = append(s.resources[r.Owner.LeaseID], &leases.Resource{Type: "content", ID: "foreign"})
			case "lease-expiry":
				s.leases[r.Owner.LeaseID].Labels["containerd.io/gc.expire"] = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
			}
			require.Error(t, x.Verify(ctx, r))
		})
	}
}

func TestWarmRuntimeCleanupPreservesSourceAndHandlesPartialRetries(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	ctx := context.Background()
	require.NoError(t, x.Prepare(ctx, r, layout))
	require.Error(t, x.Cleanup(ctx, r), "unfinished runtime mutation must not authorize cleanup")
	r.MutationsFinished = true
	r.CleanupStarted = true
	s.reject = "lease-delete"
	require.Error(t, x.Cleanup(ctx, r))
	require.Nil(t, s.images[r.Owner.ImageRef])
	require.NotNil(t, s.leases[r.Owner.LeaseID])
	s.reject = ""
	require.NoError(t, x.Cleanup(ctx, r))
	require.NoError(t, x.Cleanup(ctx, r))
	require.Len(t, s.images, 0)
	require.Len(t, s.leases, 1)
	require.NotNil(t, s.leases["source-retention"])
	require.Len(t, s.blobs, 3)
}

func TestWarmRuntimeCleanupRejectsForeignAndReplacedAssets(t *testing.T) {
	for _, mode := range []string{"image-label", "image-target", "lease-label", "extra-resource", "target-race", "lease-race"} {
		t.Run(mode, func(t *testing.T) {
			x, r, layout, s := warmRuntimeFixture(t)
			ctx := context.Background()
			require.NoError(t, x.Prepare(ctx, r, layout))
			r.MutationsFinished = true
			r.CleanupStarted = true
			switch mode {
			case "image-label":
				s.images[r.Owner.ImageRef].Labels = map[string]string{"foreign": "owner"}
			case "image-target":
				s.images[r.Owner.ImageRef].Target.Digest = "sha256:" + strings.Repeat("f", 64)
			case "lease-label":
				s.leases[r.Owner.LeaseID].Labels = map[string]string{"foreign": "owner"}
			case "extra-resource":
				s.resources[r.Owner.LeaseID] = append(s.resources[r.Owner.LeaseID], &leases.Resource{Type: "snapshots/devmapper", ID: "foreign"})
			case "target-race":
				s.replaceImage = true
			case "lease-race":
				s.replaceLease = true
			}
			require.Error(t, x.Cleanup(ctx, r))
			require.NotNil(t, s.leases[r.Owner.LeaseID])
			if mode != "lease-race" {
				require.NotNil(t, s.images[r.Owner.ImageRef])
			}
			require.Len(t, s.blobs, 3)
			require.NotNil(t, s.leases["source-retention"])
		})
	}
}
