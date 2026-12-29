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
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	leases "github.com/containerd/containerd/api/services/leases/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func TestNodeRestoreManifestRejectsUnboundLeaseEvidence(t *testing.T) {
	const uid = "snapshot-uid"
	for _, tc := range []struct {
		name   string
		change func(*NodeRestoreManifestInputProvider, *sandboxv1alpha1.SandboxSnapshot)
		want   string
	}{
		{name: "verified ownership"},
		{name: "stale device evidence", change: func(p *NodeRestoreManifestInputProvider, _ *sandboxv1alpha1.SandboxSnapshot) {
			p.DeviceIdentity = func(context.Context, uint32, uint32, string) (RestoreDeviceIdentity, error) {
				return RestoreDeviceIdentity{DMUUID: "dm-source", LeaseID: "stale-device-lease"}, nil
			}
		}, want: "lease"},
		{name: "verifier returns another lease", change: func(p *NodeRestoreManifestInputProvider, _ *sandboxv1alpha1.SandboxSnapshot) {
			p.SnapshotLease = func(context.Context, string, string) (string, error) { return "another-lease", nil }
		}, want: "lease"},
		{name: "no lease verifier", change: func(p *NodeRestoreManifestInputProvider, _ *sandboxv1alpha1.SandboxSnapshot) {
			p.SnapshotLease = nil
		}, want: "lease"},
		{name: "missing snapshot UID", change: func(_ *NodeRestoreManifestInputProvider, snapshot *sandboxv1alpha1.SandboxSnapshot) {
			snapshot.UID = ""
		}, want: "snapshot UID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkpoint, _ := flatKataCheckpointFixture(t)
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "sandbox-1", "persist.json"), `{"Devices":[{"BlockDrive":{"File":"/dev/dm-10","Index":0},"Major":253,"Minor":10},{"BlockDrive":{"File":"/dev/dm-11","Index":1},"Major":253,"Minor":11}],"SandboxContainer":"sandbox-1","Config":{"HypervisorType":"firecracker","HypervisorConfig":{"MemorySize":1024,"DefaultMaxVCPUs":2}}}`)
			asset := filepath.Join(root, "asset")
			writeFile(t, asset, "runtime-asset")
			provider := NodeRestoreManifestInputProvider{
				KataStateRoot: root, FirecrackerPath: asset, JailerPath: asset, KernelPath: asset,
				RootfsPath: asset, ShimPath: asset, AgentPath: asset, CPUProfile: "T2", ProfileID: "profile-1",
				SnapshotKey: func(_ context.Context, guest string) (string, error) { return "source-" + guest, nil },
				DeviceIdentity: func(_ context.Context, _, minor uint32, _ string) (RestoreDeviceIdentity, error) {
					guest := "infra-1"
					if minor == 11 {
						guest = "workload-1"
					}
					return RestoreDeviceIdentity{DMUUID: fmt.Sprintf("dm-%d", minor), LeaseID: snapshotLeaseID(uid, "source-"+guest)}, nil
				},
				SnapshotLease: func(_ context.Context, owner, key string) (string, error) { return snapshotLeaseID(owner, key), nil },
			}
			snapshot := &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{UID: uid}}
			if tc.change != nil {
				tc.change(&provider, snapshot)
			}
			input, err := provider.Provide(context.Background(), checkpoint, snapshot, nil, nil)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Provide() = %v, want %q failure before manifest publication", err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, disk := range input.Disks {
				if disk.LeaseID != snapshotLeaseID(uid, disk.SnapshotKey) {
					t.Fatalf("published lease is not bound to snapshot UID/key: %+v", disk)
				}
			}
		})
	}
}

func TestSnapshotLeaseVerifierRequiresUIDKeyOwnershipLabels(t *testing.T) {
	const uid, key = "snapshot-uid", "source-key"
	for _, tc := range []struct {
		name      string
		labels    map[string]string
		wantError bool
	}{
		{name: "exact labels", labels: map[string]string{"sandbox.opensandbox.io/snapshot-uid": uid, "sandbox.opensandbox.io/snapshot-key": key}},
		{name: "no labels", wantError: true},
		{name: "foreign UID", labels: map[string]string{"sandbox.opensandbox.io/snapshot-uid": "another-snapshot", "sandbox.opensandbox.io/snapshot-key": key}, wantError: true},
		{name: "foreign key", labels: map[string]string{"sandbox.opensandbox.io/snapshot-uid": uid, "sandbox.opensandbox.io/snapshot-key": "another-key"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &leaseEvidenceService{lease: &leases.Lease{ID: snapshotLeaseID(uid, key), Labels: tc.labels}, resources: []*leases.Resource{{Type: "snapshots/devmapper", ID: key}}}
			reader := ContainerdSnapshotLeaseReader{Namespace: "test-namespace", Snapshotter: "devmapper", Client: leaseEvidenceClient(t, service)}
			verifier, ok := interface{}(reader).(interface {
				VerifyOwned(context.Context, string, string) error
			})
			if !ok {
				t.Fatal("lease reader lacks ownership verification")
			}
			err := verifier.VerifyOwned(context.Background(), uid, key)
			if (err != nil) != tc.wantError {
				t.Fatalf("ownership verification = %v, wantError=%v", err, tc.wantError)
			}
		})
	}
}
