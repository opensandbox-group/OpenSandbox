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
	"os"
	"path/filepath"
	"testing"
)

func TestRestoreLeaseEvidenceWriterBindsSnapshotKeysToMeasuredDMUUID(t *testing.T) {
	root := t.TempDir()
	checkpoint := filepath.Join(root, "checkpoint")
	stateRoot := filepath.Join(root, "sbs")
	leaseRoot := filepath.Join(root, "leases")
	if err := os.MkdirAll(filepath.Join(stateRoot, "sandbox-1"), 0o750); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(checkpoint, "config.dump"), `{"id":"workload-1","name":"workload-1","source":{"sandbox_id":"sandbox-1","infra":{"guest_id":"infra-1","init_exec_token":"infra-token"},"workload":{"guest_id":"workload-1","init_exec_token":"workload-token"}},"block_drives":[{"guest_id":"infra-1","block_drive_id":"drive_0","slot":"drive_0","file":"rootfs-diff.drive_0","format":"raw"},{"guest_id":"workload-1","block_drive_id":"drive_1","slot":"drive_1","file":"rootfs-diff.drive_1","format":"raw"}]}`)
	writeFile(t, filepath.Join(stateRoot, "sandbox-1", "persist.json"), `{"Devices":[{"BlockDrive":{"File":"/dev/dm-10","Index":0},"Major":253,"Minor":10},{"BlockDrive":{"File":"/dev/dm-11","Index":1},"Major":253,"Minor":11}],"SandboxContainer":"sandbox-1","Config":{"HypervisorType":"firecracker","HypervisorConfig":{"MemorySize":1024,"DefaultMaxVCPUs":2}}}`)
	writer := RestoreLeaseEvidenceWriter{
		StateRoot: stateRoot, LeaseRoot: leaseRoot,
		DeviceIdentity: func(_ context.Context, _, minor uint32, _ string) (RestoreDeviceIdentity, error) {
			return RestoreDeviceIdentity{DMUUID: "dm-verified-" + string(rune('0'+minor-10))}, nil
		},
		SnapshotKey: func(_ context.Context, guest string) (string, error) { return "snap-" + guest, nil },
		BindLease:   func(_ context.Context, uid, key string) (string, error) { return "lease-" + uid + "-" + key, nil },
	}
	if err := writer.Prepare(context.Background(), checkpoint, "snapshot-uid"); err != nil {
		t.Fatal(err)
	}
	for _, dm := range []string{"dm-verified-0", "dm-verified-1"} {
		if raw, err := os.ReadFile(filepath.Join(leaseRoot, "snapshot-uid", dm)); err != nil || len(raw) == 0 {
			t.Fatalf("lease evidence %s missing: %v", dm, err)
		}
	}
	// Multiple snapshots of one running VM retain the same source devices,
	// while each snapshot has its own durable retention leases.
	if err := writer.Prepare(context.Background(), checkpoint, "second-snapshot"); err != nil {
		t.Fatalf("second snapshot of the same source must not replace or conflict with the first: %v", err)
	}
	for _, snapshot := range []string{"snapshot-uid", "second-snapshot"} {
		for index, guest := range []string{"infra-1", "workload-1"} {
			path := filepath.Join(leaseRoot, snapshot, "dm-verified-"+string(rune('0'+index)))
			want := "lease-" + snapshot + "-snap-" + guest + "\n"
			if raw, err := os.ReadFile(path); err != nil || string(raw) != want {
				t.Fatalf("snapshot %s must retain its own %s lease: got %q, error %v", snapshot, guest, raw, err)
			}
		}
	}
}
