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
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestStageRestoreArtifactsPublishesDigestAddressedManifestAndObjects(t *testing.T) {
	source, files := flatKataCheckpointFixture(t)
	input := validRestoreManifestInput(source)
	root := t.TempDir()
	digest, raw, err := StageRestoreArtifacts(context.Background(), root, source, input)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 || digest == "" {
		t.Fatalf("expected manifest bytes and digest, got %q/%d", digest, len(raw))
	}
	hash := sha256.Sum256(raw)
	want := "sha256:" + hex.EncodeToString(hash[:])
	if digest != want {
		t.Fatalf("digest=%s want %s", digest, want)
	}
	hexDigest := hex.EncodeToString(hash[:])
	// A staged resolver directory must remain self-contained after source loss.
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"memory", "state", "config.dump", "rootfs-diff.drive_0", "rootfs-diff.drive_1"} {
		body, err := os.ReadFile(filepath.Join(root, "artifacts", hexDigest, name))
		if err != nil || string(body) != files[name] {
			t.Fatalf("staged %s differs from checkpoint: body=%q err=%v", name, body, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "restore-manifests", hexDigest)); err != nil {
		t.Fatalf("missing manifest: %v", err)
	}
}

func TestStageRestoreArtifactsRejectsIncompleteOrConflictingDrives(t *testing.T) {
	for _, tc := range []struct {
		name, old, replacement, remove, empty string
		changeInput                           func(*RestoreManifestInput)
	}{
		{name: "missing infra", remove: "rootfs-diff.drive_0"},
		{name: "missing workload", remove: "rootfs-diff.drive_1"},
		{name: "empty workload", empty: "rootfs-diff.drive_1"},
		{name: "malformed config", old: `{`, replacement: `!`},
		{name: "escaping filename", old: `"file":"rootfs-diff.drive_1"`, replacement: `"file":"../rootfs-diff.drive_1"`},
		{name: "wrong format", old: `"format":"raw"`, replacement: `"format":"qcow2"`},
		{name: "duplicate guest", old: `"guest_id":"workload-1","block_drive_id"`, replacement: `"guest_id":"infra-1","block_drive_id"`},
		{name: "duplicate slot", old: `drive_1`, replacement: `drive_0`},
		{name: "unknown guest", old: `"guest_id":"workload-1","block_drive_id"`, replacement: `"guest_id":"other","block_drive_id"`},
		{name: "wrong drive id", old: `"block_drive_id":"drive_1"`, replacement: `"block_drive_id":"drive_2"`},
		{name: "slot outside pool", old: `drive_1`, replacement: `drive_8`},
		{name: "missing declarations", old: `"block_drives":`, replacement: `"ignored":`},
		{name: "config id differs", old: `"id":"workload-1"`, replacement: `"id":"other"`},
		{name: "config name differs", old: `"name":"workload-1"`, replacement: `"name":"other"`},
		{name: "source sandbox differs", old: `"sandbox_id":"sandbox-1"`, replacement: `"sandbox_id":"other"`},
		{name: "source token differs", old: `"init_exec_token":"workload-token"`, replacement: `"init_exec_token":"other"`},
		{name: "manifest slot differs", changeInput: func(in *RestoreManifestInput) { in.Disks[1].Slot = "drive_2" }},
		{name: "manifest roles swapped", changeInput: func(in *RestoreManifestInput) {
			in.Disks[0].Slot, in.Disks[1].Slot = in.Disks[1].Slot, in.Disks[0].Slot
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, files := flatKataCheckpointFixture(t)
			input := validRestoreManifestInput(source)
			if tc.changeInput != nil {
				tc.changeInput(&input)
			}
			if tc.old != "" {
				if !strings.Contains(files["config.dump"], tc.old) {
					t.Fatal("fixture does not contain replacement target")
				}
				if err := os.WriteFile(input.ConfigDumpPath, []byte(strings.ReplaceAll(files["config.dump"], tc.old, tc.replacement)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.remove != "" {
				if err := os.Remove(filepath.Join(source, tc.remove)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.empty != "" {
				if err := os.WriteFile(filepath.Join(source, tc.empty), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			root := t.TempDir()
			if digest, _, err := StageRestoreArtifacts(context.Background(), root, source, input); err == nil || digest != "" {
				t.Fatalf("invalid checkpoint published: digest=%q err=%v", digest, err)
			}
			assertNoRestorePublication(t, root)
		})
	}
}

func TestStageRestoreArtifactsRejectsCorruptExistingDirectory(t *testing.T) {
	for _, name := range []string{"memory", "state", "config.dump", "rootfs-diff.drive_0", "rootfs-diff.drive_1", ".manifest"} {
		t.Run(name, func(t *testing.T) {
			source, _ := flatKataCheckpointFixture(t)
			root := t.TempDir()
			input := validRestoreManifestInput(source)
			digest, _, err := StageRestoreArtifacts(context.Background(), root, source, input)
			if err != nil {
				t.Fatal(err)
			}
			manifestPath := filepath.Join(root, "restore-manifests", strings.TrimPrefix(digest, "sha256:"))
			if err := os.Remove(manifestPath); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "artifacts", strings.TrimPrefix(digest, "sha256:"), name)
			if err := os.WriteFile(path, []byte("corrupted"), 0o600); err != nil {
				t.Fatal(err)
			}
			if digest, _, err := StageRestoreArtifacts(context.Background(), root, source, input); err == nil || digest != "" {
				t.Fatalf("corrupt staging reused: digest=%q err=%v", digest, err)
			}
			if _, err := os.Stat(manifestPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("manifest published for corrupt staging: %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "corrupted" {
				t.Fatalf("existing staging was modified: %q %v", got, err)
			}
		})
	}
}

func TestStageRestoreArtifactsReusesIdenticalDirectory(t *testing.T) {
	source, _ := flatKataCheckpointFixture(t)
	root := t.TempDir()
	input := validRestoreManifestInput(source)
	digest, raw, err := StageRestoreArtifacts(context.Background(), root, source, input)
	if err != nil {
		t.Fatal(err)
	}
	again, repeated, err := StageRestoreArtifacts(context.Background(), root, source, input)
	if err != nil || again != digest || string(repeated) != string(raw) {
		t.Fatalf("identical retry failed: digest=%q err=%v", again, err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "artifacts"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("retry leaked staging directories: %v %v", entries, err)
	}
}

func TestStageRestoreArtifactsConcurrentIdenticalPublish(t *testing.T) {
	source, _ := flatKataCheckpointFixture(t)
	root := t.TempDir()
	input := validRestoreManifestInput(source)
	// Exercise publication, not just a serial retry with an existing manifest.
	digest, _, err := StageRestoreArtifacts(context.Background(), root, source, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "restore-manifests", strings.TrimPrefix(digest, "sha256:"))); err != nil {
		t.Fatal(err)
	}
	const publishers = 32
	start := make(chan struct{})
	results := make(chan error, publishers)
	var ready sync.WaitGroup
	ready.Add(publishers)
	for i := 0; i < publishers; i++ {
		go func() {
			ready.Done()
			<-start
			_, _, err := StageRestoreArtifacts(context.Background(), root, source, input)
			results <- err
		}()
	}
	ready.Wait()
	close(start)
	for i := 0; i < publishers; i++ {
		if err := <-results; err != nil {
			t.Errorf("identical concurrent publisher failed: %v", err)
		}
	}
}

func assertNoRestorePublication(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{"artifacts", "restore-manifests"} {
		entries, err := os.ReadDir(filepath.Join(root, name))
		if !errors.Is(err, os.ErrNotExist) && (err != nil || len(entries) != 0) {
			t.Fatalf("invalid checkpoint left %s: entries=%v err=%v", name, entries, err)
		}
	}
}

func TestStageRestoreArtifactsFailsClosedWhenRequiredObjectMissing(t *testing.T) {
	source := t.TempDir()
	for _, name := range []string{"memory", "config.dump"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := StageRestoreArtifacts(context.Background(), t.TempDir(), source, validRestoreManifestInput(source))
	if err == nil {
		t.Fatal("expected missing state object to fail closed")
	}
}

func TestBuildRestoreManifestRejectsIncompleteBOM(t *testing.T) {
	input := validRestoreManifestInput(t.TempDir())
	input.BOM.Agent = ""
	if _, _, _, err := BuildRestoreManifest(context.Background(), input); err == nil {
		t.Fatal("expected incomplete BOM to be rejected")
	}
}

func TestLoadRestoreSourceFromConfigDump(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.dump")
	raw := `{"id":"sandbox-1","name":"sandbox-1","source":{"sandbox_id":"sandbox-1","infra":{"guest_id":"infra-1","init_exec_token":"infra-token"},"workload":{"guest_id":"workload-1","init_exec_token":"workload-token"}}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := LoadRestoreSourceFromConfigDump(path)
	if err != nil {
		t.Fatal(err)
	}
	if source.SandboxID != "sandbox-1" || source.Workload.GuestID != "workload-1" {
		t.Fatalf("source=%+v", source)
	}
}

func validRestoreManifestInput(source string) RestoreManifestInput {
	digest := func(name string) string {
		sum := sha256.Sum256([]byte(name))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	return RestoreManifestInput{
		LogicalTemplate: "kata-fc-restore-canary",
		ProfileID:       "profile-1",
		Architecture:    "x86_64",
		CPUTemplate:     "T2",
		ProfileStatus:   "verified",
		ProfileEvidence: "node-221",
		BOM:             RestoreBOM{Firecracker: digest("firecracker"), Jailer: digest("jailer"), Kernel: digest("kernel"), Rootfs: digest("rootfs"), Shim: digest("shim"), Agent: digest("agent")},
		Resources:       RestoreResources{VCPUs: 2, MemoryMiB: 512},
		Source:          RestoreSource{SandboxID: "sandbox-1", Infra: RestoreGuest{GuestID: "infra-1", InitExecToken: "infra-token"}, Workload: RestoreGuest{GuestID: "workload-1", InitExecToken: "workload-token"}},
		Disks: []RestoreDisk{
			{Role: "infra", Slot: "drive_0", SnapshotKey: "snap-infra", LeaseID: "lease-infra", OwnerID: "infra-1", Device: RestoreDeviceDeclaration{Major: 8, Minor: 1, DMUUID: "dm-infra"}},
			{Role: "workload", Slot: "drive_1", SnapshotKey: "snap-workload", LeaseID: "lease-workload", OwnerID: "workload-1", Device: RestoreDeviceDeclaration{Major: 8, Minor: 2, DMUUID: "dm-workload"}},
		},
		MemoryPath:     filepath.Join(source, "memory"),
		StatePath:      filepath.Join(source, "state"),
		ConfigDumpPath: filepath.Join(source, "config.dump"),
	}
}
