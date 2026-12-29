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
	"time"

	leases "github.com/containerd/containerd/api/services/leases/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestSnapshotLeaseIDIsStableAndSeparatedPerSnapshotKey(t *testing.T) {
	uid := "614b03ff-52a8-46f9-9d95-0fd53bf264af"
	a := snapshotLeaseID(uid, "infra-key")
	b := snapshotLeaseID(uid, "workload-key")
	if a == b || !strings.HasPrefix(a, "osb-snap-") || !strings.HasPrefix(b, "osb-snap-") {
		t.Fatalf("lease IDs must be stable, scoped and unique: %q %q", a, b)
	}
	if snapshotLeaseID(uid, "infra-key") != a {
		t.Fatalf("lease ID changed across calls: %q != %q", snapshotLeaseID(uid, "infra-key"), a)
	}
}

func TestContainerdSnapshotLeaseBinderCreatesAndBindsExactResource(t *testing.T) {
	service := &leaseEvidenceService{}
	client := leaseEvidenceClient(t, service)
	binder := ContainerdSnapshotLeaseBinder{ContainerdSnapshotLeaseReader: ContainerdSnapshotLeaseReader{Namespace: "test-namespace", Snapshotter: "devmapper", Client: client}}
	leaseID, err := binder.Ensure(context.Background(), "snapshot-uid", "source-key")
	if err != nil {
		t.Fatal(err)
	}
	if leaseID != snapshotLeaseID("snapshot-uid", "source-key") {
		t.Fatalf("lease ID = %q", leaseID)
	}
	if service.lease == nil || service.lease.ID != leaseID || len(service.resources) != 1 || service.resources[0].ID != "source-key" {
		t.Fatalf("lease state = %+v resources=%+v", service.lease, service.resources)
	}
	if again, err := binder.Ensure(context.Background(), "snapshot-uid", "source-key"); err != nil || again != leaseID {
		t.Fatalf("idempotent Ensure() = %q, %v", again, err)
	}
}

func TestContainerdSnapshotLeaseBinderDeletesLeaseWhenBindingFails(t *testing.T) {
	service := &leaseEvidenceService{rejectAdd: true}
	binder := ContainerdSnapshotLeaseBinder{ContainerdSnapshotLeaseReader: ContainerdSnapshotLeaseReader{Namespace: "test-namespace", Snapshotter: "devmapper", Client: leaseEvidenceClient(t, service)}}
	if _, err := binder.Ensure(context.Background(), "snapshot-uid", "source-key"); err == nil || !strings.Contains(err.Error(), "bind snapshot lease") {
		t.Fatalf("Ensure() = %v, want binding failure", err)
	}
	if service.lease != nil || service.deletedID == "" {
		t.Fatalf("failed binding left lease behind: lease=%+v deleted=%q", service.lease, service.deletedID)
	}
}

func TestContainerdSnapshotLeaseReaderRequiresDurableSnapshotResource(t *testing.T) {
	cases := []struct {
		name      string
		lease     *leases.Lease
		resources []*leases.Resource
		rpcError  bool
		want      string
	}{
		{name: "exact resource", lease: &leases.Lease{ID: "source-lease"}, resources: []*leases.Resource{{Type: "snapshots/devmapper", ID: "source-key"}}},
		{name: "lease missing", resources: []*leases.Resource{{Type: "snapshots/devmapper", ID: "source-key"}}, want: "not found"},
		{name: "no references", lease: &leases.Lease{ID: "source-lease"}, want: "does not reference"},
		{name: "wrong key", lease: &leases.Lease{ID: "source-lease"}, resources: []*leases.Resource{{Type: "snapshots/devmapper", ID: "other-key"}}, want: "does not reference"},
		{name: "wrong snapshotter", lease: &leases.Lease{ID: "source-lease"}, resources: []*leases.Resource{{Type: "snapshots/overlayfs", ID: "source-key"}}, want: "does not reference"},
		{name: "expiring lease", lease: &leases.Lease{ID: "source-lease", Labels: map[string]string{"containerd.io/gc.expire": "2000-01-01T00:00:00Z"}}, resources: []*leases.Resource{{Type: "snapshots/devmapper", ID: "source-key"}}, want: "expires"},
		{name: "resource RPC failure", lease: &leases.Lease{ID: "source-lease"}, rpcError: true, want: "resources"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := &leaseEvidenceService{lease: tc.lease, resources: tc.resources, rpcError: tc.rpcError}
			reader := ContainerdSnapshotLeaseReader{Namespace: "test-namespace", Snapshotter: "devmapper", Client: leaseEvidenceClient(t, service)}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			err := reader.Verify(ctx, "source-lease", "source-key")
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Verify()=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestContainerdSnapshotLeaseReaderRejectsInvalidAndCanceledInput(t *testing.T) {
	reader := ContainerdSnapshotLeaseReader{Namespace: "test-namespace", Snapshotter: "devmapper"}
	for _, ids := range [][2]string{{"", "source-key"}, {"../lease", "source-key"}, {"source-lease", ""}, {"source-lease", "../key"}} {
		if err := reader.Verify(context.Background(), ids[0], ids[1]); err == nil {
			t.Fatalf("accepted invalid IDs: %q", ids)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := reader.Verify(ctx, "source-lease", "source-key"); err != context.Canceled {
		t.Fatalf("canceled context: %v", err)
	}
	reader.Snapshotter = ""
	if err := reader.Verify(context.Background(), "source-lease", "source-key"); err == nil || !strings.Contains(err.Error(), "snapshotter") {
		t.Fatalf("missing snapshotter: %v", err)
	}
}

type leaseEvidenceService struct {
	leases.UnimplementedLeasesServer
	lease        *leases.Lease
	resources    []*leases.Resource
	rpcError     bool
	rejectAdd    bool
	rejectDelete bool
	deletedID    string
}

func (s *leaseEvidenceService) List(ctx context.Context, _ *leases.ListRequest) (*leases.ListResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if strings.Join(md.Get("containerd-namespace"), ",") != "test-namespace" {
		return nil, status.Error(codes.PermissionDenied, "wrong namespace")
	}
	r := &leases.ListResponse{}
	if s.lease != nil {
		r.Leases = []*leases.Lease{s.lease}
	}
	return r, nil
}

func (s *leaseEvidenceService) ListResources(ctx context.Context, req *leases.ListResourcesRequest) (*leases.ListResourcesResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if strings.Join(md.Get("containerd-namespace"), ",") != "test-namespace" || (s.lease != nil && req.ID != s.lease.ID) {
		return nil, status.Error(codes.PermissionDenied, "wrong identity")
	}
	if s.rpcError {
		return nil, status.Error(codes.Unavailable, "resource service unavailable")
	}
	return &leases.ListResourcesResponse{Resources: s.resources}, nil
}

func (s *leaseEvidenceService) Create(_ context.Context, req *leases.CreateRequest) (*leases.CreateResponse, error) {
	if s.lease != nil {
		return nil, status.Error(codes.AlreadyExists, "lease exists")
	}
	s.lease = &leases.Lease{ID: req.ID, Labels: req.Labels}
	return &leases.CreateResponse{Lease: s.lease}, nil
}

func (s *leaseEvidenceService) AddResource(_ context.Context, req *leases.AddResourceRequest) (*emptypb.Empty, error) {
	if s.rejectAdd {
		return nil, status.Error(codes.Unavailable, "resource bind failed")
	}
	if s.lease == nil || req.ID != s.lease.ID {
		return nil, status.Error(codes.NotFound, "lease not found")
	}
	s.resources = append(s.resources, req.Resource)
	return &emptypb.Empty{}, nil
}

func (s *leaseEvidenceService) Delete(_ context.Context, req *leases.DeleteRequest) (*emptypb.Empty, error) {
	if s.rejectDelete {
		return nil, status.Error(codes.Unavailable, "lease deletion unavailable")
	}
	s.deletedID = req.ID
	if s.lease != nil && s.lease.ID == req.ID {
		s.lease = nil
		s.resources = nil
	}
	return &emptypb.Empty{}, nil
}

func leaseEvidenceClient(t *testing.T, service *leaseEvidenceService) leases.LeasesClient {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	leases.RegisterLeasesServer(server, service)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	conn, err := grpc.NewClient("passthrough:///lease-evidence", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return leases.NewLeasesClient(conn)
}
