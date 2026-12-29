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
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func TestNodeRestoreManifestInputProviderMeasuresCheckpointAndKataState(t *testing.T) {
	root := t.TempDir()
	checkpoint := filepath.Join(root, "checkpoint")
	stateRoot := filepath.Join(root, "sbs")
	if err := os.MkdirAll(checkpoint, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateRoot, "sandbox-1"), 0o750); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(checkpoint, "memory"), "memory")
	writeFile(t, filepath.Join(checkpoint, "state"), "state")
	writeFile(t, filepath.Join(checkpoint, "config.dump"), `{"id":"workload-1","name":"workload-1","source":{"sandbox_id":"sandbox-1","infra":{"guest_id":"infra-1","init_exec_token":"infra-token"},"workload":{"guest_id":"workload-1","init_exec_token":"workload-token"}},"block_drives":[{"guest_id":"infra-1","block_drive_id":"drive_0","slot":"drive_0","file":"rootfs-diff.drive_0","format":"raw"},{"guest_id":"workload-1","block_drive_id":"drive_1","slot":"drive_1","file":"rootfs-diff.drive_1","format":"raw"}]}`)
	writeFile(t, filepath.Join(checkpoint, "rootfs-diff.drive_0"), "infra-drive")
	writeFile(t, filepath.Join(checkpoint, "rootfs-diff.drive_1"), "workload-drive")
	writeFile(t, filepath.Join(stateRoot, "sandbox-1", "persist.json"), `{"Devices":[{"BlockDrive":{"File":"/dev/dm-10","ID":"drive-infra","Index":0},"Major":253,"Minor":10},{"BlockDrive":{"File":"/dev/dm-11","ID":"drive-workload","Index":1},"Major":253,"Minor":11}],"SandboxContainer":"sandbox-1","Config":{"HypervisorType":"firecracker","HypervisorConfig":{"KernelPath":"/tmp/kernel","ImagePath":"/tmp/rootfs","HypervisorPath":"/tmp/firecracker","JailerPath":"/tmp/jailer","MemorySize":1024,"DefaultMaxVCPUs":2,"SharedFS":"","VsockFSDaemon":"","VirtioFSDaemon":"","InitrdPath":"","BootFromTemplate":false,"BootToBeTemplate":false}}}`)

	bom := map[string]string{}
	for _, name := range []string{"firecracker", "jailer", "kernel", "rootfs", "shim", "agent"} {
		path := filepath.Join(root, name)
		writeFile(t, path, name+"-binary")
		bom[name] = path
	}
	provider := NodeRestoreManifestInputProvider{
		KataStateRoot:   stateRoot,
		FirecrackerPath: bom["firecracker"],
		JailerPath:      bom["jailer"],
		KernelPath:      bom["kernel"],
		RootfsPath:      bom["rootfs"],
		ShimPath:        bom["shim"],
		AgentPath:       bom["agent"],
		CPUProfile:      "T2",
		ProfileID:       "intel-t2-v1",
		SnapshotKey:     func(_ context.Context, guest string) (string, error) { return "source-snapshot-" + guest, nil },
		DeviceIdentity: func(_ context.Context, _, minor uint32, _ string) (RestoreDeviceIdentity, error) {
			guest := "infra-1"
			if minor == 11 {
				guest = "workload-1"
			}
			return RestoreDeviceIdentity{DMUUID: fmt.Sprintf("dm-verified-%d", minor), LeaseID: snapshotLeaseID("snapshot-uid", "source-snapshot-"+guest)}, nil
		},
		SnapshotLease: func(_ context.Context, uid, key string) (string, error) { return snapshotLeaseID(uid, key), nil },
	}
	fingerprint := &sandboxv1alpha1.RuntimeFingerprint{CPUFeatureSet: "sha256:cpu", RuntimeConfigDigest: "sha256:config"}
	input, err := provider.Provide(context.Background(), checkpoint, &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{UID: "snapshot-uid"}}, &corev1.Pod{}, fingerprint)
	if err != nil {
		t.Fatalf("Provide() error = %v", err)
	}
	if input.Source.SandboxID != "sandbox-1" || input.Source.Workload.GuestID != "workload-1" {
		t.Fatalf("source = %+v", input.Source)
	}
	if input.Resources.VCPUs != 2 || input.Resources.MemoryMiB != 1024 {
		t.Fatalf("resources = %+v", input.Resources)
	}
	if len(input.Disks) != 2 || input.Disks[0].Device.DMUUID != "dm-verified-10" || input.Disks[0].LeaseID != snapshotLeaseID("snapshot-uid", input.Disks[0].SnapshotKey) {
		t.Fatalf("disks = %+v", input.Disks)
	}
	for _, disk := range input.Disks {
		if disk.SnapshotKey != "source-snapshot-"+disk.OwnerID {
			t.Fatalf("snapshot key %q does not match containerd ownership evidence for %q", disk.SnapshotKey, disk.OwnerID)
		}
	}
	if !strings.HasPrefix(input.ProfileEvidence, "sha256:") || input.MemoryPath != filepath.Join(checkpoint, "memory") {
		t.Fatalf("evidence/path = %q/%q", input.ProfileEvidence, input.MemoryPath)
	}
	provider.SnapshotKey = func(context.Context, string) (string, error) {
		return "", fmt.Errorf("source container metadata unavailable")
	}
	if _, err := provider.Provide(context.Background(), checkpoint, nil, nil, fingerprint); err == nil || !strings.Contains(err.Error(), "snapshot key evidence") {
		t.Fatalf("missing source snapshot key must fail closed: %v", err)
	}
}

func TestNodeRestoreManifestInputProviderFailsClosedWithoutDMUUID(t *testing.T) {
	root := t.TempDir()
	checkpoint := filepath.Join(root, "checkpoint")
	stateRoot := filepath.Join(root, "sbs")
	if err := os.MkdirAll(filepath.Join(stateRoot, "sandbox-1"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"memory", "state", "rootfs-diff.drive_0", "rootfs-diff.drive_1"} {
		writeFile(t, filepath.Join(checkpoint, name), name)
	}
	writeFile(t, filepath.Join(checkpoint, "config.dump"), `{"id":"workload-1","name":"workload-1","source":{"sandbox_id":"sandbox-1","infra":{"guest_id":"infra-1","init_exec_token":"infra-token"},"workload":{"guest_id":"workload-1","init_exec_token":"workload-token"}},"block_drives":[{"guest_id":"infra-1","block_drive_id":"drive_0","slot":"drive_0","file":"rootfs-diff.drive_0","format":"raw"},{"guest_id":"workload-1","block_drive_id":"drive_1","slot":"drive_1","file":"rootfs-diff.drive_1","format":"raw"}]}`)
	writeFile(t, filepath.Join(stateRoot, "sandbox-1", "persist.json"), `{"Devices":[{"BlockDrive":{"File":"/dev/dm-10","ID":"drive-infra","Index":0},"Major":253,"Minor":10},{"BlockDrive":{"File":"/dev/dm-11","ID":"drive-workload","Index":1},"Major":253,"Minor":11}],"SandboxContainer":"sandbox-1","Config":{"HypervisorType":"firecracker","HypervisorConfig":{"KernelPath":"/tmp/kernel","ImagePath":"/tmp/rootfs","HypervisorPath":"/tmp/firecracker","JailerPath":"/tmp/jailer","MemorySize":1024,"DefaultMaxVCPUs":2,"SharedFS":"","VsockFSDaemon":"","VirtioFSDaemon":"","InitrdPath":"","BootFromTemplate":false,"BootToBeTemplate":false}}}`)
	provider := NodeRestoreManifestInputProvider{
		KataStateRoot: stateRoot,
		CPUProfile:    "T2",
		ProfileID:     "intel-t2-v1",
		DeviceIdentity: func(context.Context, uint32, uint32, string) (RestoreDeviceIdentity, error) {
			return RestoreDeviceIdentity{LeaseID: "lease"}, nil
		},
	}
	_, err := provider.Provide(context.Background(), checkpoint, nil, nil, &sandboxv1alpha1.RuntimeFingerprint{})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "dm_uuid") {
		t.Fatalf("Provide() error = %v, want DM_UUID failure", err)
	}
}

func TestNodeRestoreManifestInputProviderBindsDevicesBySlotRatherThanArrayOrder(t *testing.T) {
	root := t.TempDir()
	checkpoint := filepath.Join(root, "checkpoint")
	stateRoot := filepath.Join(root, "sbs")
	for _, name := range []string{"memory", "state", "rootfs-diff.drive_0", "rootfs-diff.drive_1"} {
		writeFile(t, filepath.Join(checkpoint, name), name)
	}
	// Kata's real checkpoint emits the workload entry first; device indexes
	// still identify the infra disk as 0 and the workload disk as 1.
	writeFile(t, filepath.Join(checkpoint, "config.dump"), `{"id":"workload-1","name":"workload-1","source":{"sandbox_id":"sandbox-1","infra":{"guest_id":"infra-1","init_exec_token":"infra-token"},"workload":{"guest_id":"workload-1","init_exec_token":"workload-token"}},"block_drives":[{"guest_id":"workload-1","block_drive_id":"drive_1","slot":"drive_1","file":"rootfs-diff.drive_1","format":"raw"},{"guest_id":"infra-1","block_drive_id":"drive_0","slot":"drive_0","file":"rootfs-diff.drive_0","format":"raw"}]}`)
	writeFile(t, filepath.Join(stateRoot, "sandbox-1", "persist.json"), `{"Devices":[{"BlockDrive":{"File":"/dev/dm-10","Index":0},"Major":253,"Minor":10},{"BlockDrive":{"File":"/dev/dm-11","Index":1},"Major":253,"Minor":11}],"SandboxContainer":"sandbox-1","Config":{"HypervisorType":"firecracker","HypervisorConfig":{"MemorySize":1024,"DefaultMaxVCPUs":2}}}`)
	asset := filepath.Join(root, "runtime-asset")
	writeFile(t, asset, "runtime-asset")
	provider := NodeRestoreManifestInputProvider{
		KataStateRoot:   stateRoot,
		FirecrackerPath: asset, JailerPath: asset, KernelPath: asset,
		RootfsPath: asset, ShimPath: asset, AgentPath: asset,
		CPUProfile: "T2", ProfileID: "intel-t2-v1",
		SnapshotKey: func(_ context.Context, guest string) (string, error) { return "source-snapshot-" + guest, nil },
		DeviceIdentity: func(_ context.Context, major, minor uint32, path string) (RestoreDeviceIdentity, error) {
			if major != 253 || path != fmt.Sprintf("/dev/dm-%d", minor) {
				t.Fatalf("inconsistent device identity: %d:%d %q", major, minor, path)
			}
			guest := "infra-1"
			if minor == 11 {
				guest = "workload-1"
			}
			return RestoreDeviceIdentity{DMUUID: fmt.Sprintf("dm-%d", minor), LeaseID: snapshotLeaseID("snapshot-uid", "source-snapshot-"+guest)}, nil
		},
		SnapshotLease: func(_ context.Context, uid, key string) (string, error) { return snapshotLeaseID(uid, key), nil },
	}
	input, err := provider.Provide(context.Background(), checkpoint, &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{UID: "snapshot-uid"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, disk := range input.Disks {
		wantMinor := uint32(10)
		if disk.Role == "workload" {
			wantMinor = 11
		}
		if disk.Device.Minor != wantMinor || disk.Device.DMUUID != fmt.Sprintf("dm-%d", wantMinor) || disk.LeaseID != snapshotLeaseID("snapshot-uid", disk.SnapshotKey) {
			t.Fatalf("%s slot %s is bound to wrong device: %+v", disk.Role, disk.Slot, disk)
		}
	}
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}
