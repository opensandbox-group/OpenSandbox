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
	"strings"
	"testing"

	leases "github.com/containerd/containerd/api/services/leases/v1"
)

func TestSnapshotLeaseCleanupChecksOwnershipAndResources(t *testing.T) {
	const uid, key = "snapshot-uid", "source-key"
	for _, tc := range []struct {
		name      string
		change    func(*leaseEvidenceService)
		wantError string
		deleted   bool
	}{
		{name: "exact owner", deleted: true},
		{name: "owned unbound lease", change: func(s *leaseEvidenceService) { s.resources = nil }, deleted: true},
		{name: "other snapshot", change: func(s *leaseEvidenceService) {
			s.lease.Labels["sandbox.opensandbox.io/snapshot-uid"] = "other-snapshot"
		}},
		{name: "wrong lease ID", change: func(s *leaseEvidenceService) { s.lease.ID = "unrelated-lease" }, wantError: "ownership"},
		{name: "missing key label", change: func(s *leaseEvidenceService) { delete(s.lease.Labels, "sandbox.opensandbox.io/snapshot-key") }, wantError: "ownership"},
		{name: "wrong snapshot key", change: func(s *leaseEvidenceService) { s.resources[0].ID = "other-key" }, wantError: "resource"},
		{name: "wrong snapshotter", change: func(s *leaseEvidenceService) { s.resources[0].Type = "snapshots/overlayfs" }, wantError: "resource"},
		{name: "additional shared resource", change: func(s *leaseEvidenceService) {
			s.resources = append(s.resources, &leases.Resource{Type: "content", ID: "shared-content"})
		}, wantError: "resource"},
		{name: "resource API failure", change: func(s *leaseEvidenceService) { s.rpcError = true }, wantError: "resources"},
		{name: "delete API failure", change: func(s *leaseEvidenceService) { s.rejectDelete = true }, wantError: "release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &leaseEvidenceService{lease: &leases.Lease{ID: snapshotLeaseID(uid, key), Labels: map[string]string{
				"sandbox.opensandbox.io/snapshot-uid": uid,
				"sandbox.opensandbox.io/snapshot-key": key,
			}}, resources: []*leases.Resource{{Type: "snapshots/devmapper", ID: key}}}
			if tc.change != nil {
				tc.change(service)
			}
			binder := ContainerdSnapshotLeaseBinder{ContainerdSnapshotLeaseReader: ContainerdSnapshotLeaseReader{Namespace: "test-namespace", Snapshotter: "devmapper", Client: leaseEvidenceClient(t, service)}}
			cleanup, ok := interface{}(binder).(snapshotArtifactDeleter)
			if !ok {
				t.Fatal("lease binder lacks UID-scoped cleanup")
			}
			err := cleanup.DeleteSnapshot(context.Background(), uid)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("cleanup = %v, want %q", err, tc.wantError)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := service.deletedID != ""; got != tc.deleted {
				t.Fatalf("deleted=%v, want %v", got, tc.deleted)
			}
			if tc.deleted {
				if err := cleanup.DeleteSnapshot(context.Background(), uid); err != nil {
					t.Fatalf("retry after successful cleanup: %v", err)
				}
			}
		})
	}
}

func TestSnapshotLeaseCleanupRejectsInvalidAndCanceledInput(t *testing.T) {
	binder := ContainerdSnapshotLeaseBinder{ContainerdSnapshotLeaseReader: ContainerdSnapshotLeaseReader{Snapshotter: "devmapper"}}
	for _, uid := range []string{"", "../snapshot", " snapshot", "snapshot/other"} {
		if err := binder.DeleteSnapshot(context.Background(), uid); err == nil {
			t.Fatalf("accepted invalid snapshot UID %q", uid)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := binder.DeleteSnapshot(ctx, "snapshot-uid"); err != context.Canceled {
		t.Fatalf("canceled lease cleanup = %v", err)
	}
	binder.Snapshotter = ""
	if err := binder.DeleteSnapshot(context.Background(), "snapshot-uid"); err == nil {
		t.Fatal("accepted an empty snapshotter")
	}
}
