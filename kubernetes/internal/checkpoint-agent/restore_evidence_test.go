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
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileRestoreManifestInputProviderRequiresMeasuredEvidence(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"memory", "state", "config.dump"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	evidence := restoreManifestEvidence{
		LogicalTemplate: "kata-fc", ProfileID: "profile-1", Architecture: "amd64", CPUTemplate: "T2A",
		ProfileStatus: "verified", ProfileEvidence: "node-inventory",
		BOM:       RestoreBOM{Firecracker: "sha256:" + strings.Repeat("a", 64), Jailer: "sha256:" + strings.Repeat("b", 64), Kernel: "sha256:" + strings.Repeat("c", 64), Rootfs: "sha256:" + strings.Repeat("d", 64), Shim: "sha256:" + strings.Repeat("e", 64), Agent: "sha256:" + strings.Repeat("f", 64)},
		Resources: RestoreResources{VCPUs: 2, MemoryMiB: 512},
		Source:    RestoreSource{SandboxID: "sandbox-1", Infra: RestoreGuest{GuestID: "infra", InitExecToken: "infra-token"}, Workload: RestoreGuest{GuestID: "workload", InitExecToken: "workload-token"}},
		Disks: []RestoreDisk{
			{Role: "infra", Slot: "0", SnapshotKey: "snap-infra", LeaseID: "lease-infra", OwnerID: "owner-infra", Device: RestoreDeviceDeclaration{Major: 253, Minor: 1, DMUUID: "dm-infra"}},
			{Role: "workload", Slot: "1", SnapshotKey: "snap-workload", LeaseID: "lease-workload", OwnerID: "owner-workload", Device: RestoreDeviceDeclaration{Major: 253, Minor: 2, DMUUID: "dm-workload"}},
		},
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "restore-manifest-input.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	input, err := (FileRestoreManifestInputProvider{}).Provide(context.Background(), root, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if input.ProfileID != "profile-1" || input.Source.SandboxID != "sandbox-1" || len(input.Disks) != 2 || input.MemoryPath != filepath.Join(root, "memory") {
		t.Fatalf("input = %+v", input)
	}
}

func TestFileRestoreManifestInputProviderRejectsPathEscape(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "restore-manifest-input.json"), []byte(`{"logical_template":"kata","profile_id":"p","architecture":"amd64","cpu_template":"cpu","status":"verified","evidence":"e","disks":[{}],"memory_path":"../outside"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (FileRestoreManifestInputProvider{}).Provide(context.Background(), root, nil, nil, nil); err == nil {
		t.Fatal("expected path escape rejection")
	}
}
