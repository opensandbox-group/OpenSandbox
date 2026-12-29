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
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// This matches the root-level layout emitted by Kata's Checkpoint RPC, rather
// than manufacturing a nested checkpoint directory that the runtime did not emit.
func flatKataCheckpointFixture(t *testing.T) (string, map[string]string) {
	t.Helper()
	files := map[string]string{
		"spec.dump":           `{"ociVersion":"1.0.2","process":{"args":["/bin/sh"]}}`,
		"config.dump":         `{"id":"workload-1","name":"workload-1","source":{"sandbox_id":"sandbox-1","infra":{"guest_id":"infra-1","init_exec_token":"infra-token"},"workload":{"guest_id":"workload-1","init_exec_token":"workload-token"}},"block_drives":[{"guest_id":"infra-1","block_drive_id":"drive_0","slot":"drive_0","file":"rootfs-diff.drive_0","format":"raw"},{"guest_id":"workload-1","block_drive_id":"drive_1","slot":"drive_1","file":"rootfs-diff.drive_1","format":"raw"}]}`,
		"status.dump":         `{"id":"workload-1","metadata":{"name":"main"},"state":1}`,
		"memory":              "memory-with-nonce",
		"state":               "firecracker-device-state",
		"rootfs-diff.drive_0": "infra-writable-disk",
		"rootfs-diff.drive_1": "workload-writable-disk",
	}
	source := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(source, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return source, files
}

func TestBuildCheckpointOCIIndexFromFlatKataBackup(t *testing.T) {
	ctx := context.Background()
	source, files := flatKataCheckpointFixture(t)
	store := NewFileArtifactStore(t.TempDir())
	backup, err := store.Publish(ctx, "snapshot-uid", source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "backup-only")
	if err := ExtractArtifact(ctx, store, backup, restored); err != nil {
		t.Fatal(err)
	}
	layout := filepath.Join(t.TempDir(), "oci")
	if _, err := BuildCheckpointOCIIndex(ctx, restored, layout, "io.containerd.kata.v2", "snapshot-uid"); err != nil {
		t.Fatalf("build OCI solely from extracted Kata backup: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(layout, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index v1.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	payload, err := os.Open(filepath.Join(layout, "blobs", "sha256", index.Manifests[0].Digest.Encoded()))
	if err != nil {
		t.Fatal(err)
	}
	defer payload.Close()
	reader := tar.NewReader(payload)
	count := 0
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if want, ok := files[header.Name]; !ok || string(body) != want {
			t.Fatalf("OCI payload changed or introduced backup member %q", header.Name)
		}
		count++
	}
	if count != len(files) {
		t.Fatalf("OCI payload has %d members, want all %d backup files", count, len(files))
	}
}

func TestBuildCheckpointOCIIndexRejectsIncompleteFlatKataBackup(t *testing.T) {
	for _, missing := range []string{"memory", "state", "config.dump", "status.dump", "rootfs-diff.drive_0", "rootfs-diff.drive_1"} {
		t.Run(missing, func(t *testing.T) {
			source, _ := flatKataCheckpointFixture(t)
			if err := os.Remove(filepath.Join(source, missing)); err != nil {
				t.Fatal(err)
			}
			layout := filepath.Join(t.TempDir(), "oci")
			if _, err := BuildCheckpointOCIIndex(context.Background(), source, layout, "io.containerd.kata.v2", "snapshot-uid"); err == nil {
				t.Fatal("incomplete backup was accepted")
			}
			if _, err := os.Stat(layout); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("incomplete backup published layout: %v", err)
			}
		})
	}
}

func TestBuildCheckpointOCIIndexRejectsInvalidFlatKataDrives(t *testing.T) {
	for name, change := range map[string][2]string{
		"escaping path":           {`"file":"rootfs-diff.drive_1"`, `"file":"../rootfs-diff.drive_1"`},
		"duplicate owner":         {`"guest_id":"workload-1","block_drive_id"`, `"guest_id":"infra-1","block_drive_id"`},
		"missing source identity": {`"sandbox_id":"sandbox-1"`, `"sandbox_id":""`},
		"unsupported disk format": {`"format":"raw"`, `"format":"qcow2"`},
	} {
		t.Run(name, func(t *testing.T) {
			source, files := flatKataCheckpointFixture(t)
			if err := os.WriteFile(filepath.Join(source, "config.dump"), []byte(strings.ReplaceAll(files["config.dump"], change[0], change[1])), 0o600); err != nil {
				t.Fatal(err)
			}
			layout := filepath.Join(t.TempDir(), "oci")
			if _, err := BuildCheckpointOCIIndex(context.Background(), source, layout, "io.containerd.kata.v2", "snapshot-uid"); err == nil {
				t.Fatal("invalid flat backup was accepted")
			}
			if _, err := os.Stat(layout); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid flat backup published layout: %v", err)
			}
		})
	}
}

func TestBuildCheckpointOCIIndexRejectsFileAsCheckpointDirectory(t *testing.T) {
	source, _ := flatKataCheckpointFixture(t)
	if err := os.WriteFile(filepath.Join(source, "checkpoint"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildCheckpointOCIIndex(context.Background(), source, filepath.Join(t.TempDir(), "oci"), "io.containerd.kata.v2", "snapshot-uid"); err == nil {
		t.Fatal("a regular file was accepted as the nested checkpoint directory")
	}
}

func TestBuildCheckpointOCIIndexProducesImportableContainerdLayout(t *testing.T) {
	source := t.TempDir()
	if err := os.MkdirAll(filepath.Join(source, "checkpoint"), 0o750); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"spec.dump":           `{"version":"1.0.2","process":{"args":["/bin/sh"]}}`,
		"config.dump":         `{"id":"source"}`,
		"status.dump":         `{"id":"source","status":"running"}`,
		"checkpoint/memory":   "memory-state",
		"checkpoint/state":    "device-state",
		"rootfs-diff.drive_0": "rootfs-diff",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(source, filepath.FromSlash(name)), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	layout := filepath.Join(t.TempDir(), "snapshot-oci")
	artifact, err := BuildCheckpointOCIIndex(context.Background(), source, layout, "io.containerd.kata.v2", "snapshot-uid")
	if err != nil {
		t.Fatalf("BuildCheckpointOCIIndex() error = %v", err)
	}
	if err := VerifyArtifact(artifact); err != nil {
		t.Fatalf("index artifact is not verifiable: %v", err)
	}
	if artifact.MediaType != MediaTypeOCIIndex {
		t.Fatalf("artifact media type = %q, want %q", artifact.MediaType, MediaTypeOCIIndex)
	}

	raw, err := os.ReadFile(filepath.Join(layout, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index v1.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if index.SchemaVersion != 2 || len(index.Manifests) != 2 {
		t.Fatalf("index = %#v, want schema 2 with checkpoint and config descriptors", index)
	}
	if got := index.Annotations[AnnotationCheckpointRuntime]; got != "io.containerd.kata.v2" {
		t.Fatalf("runtime annotation = %q", got)
	}
	if index.Manifests[0].MediaType != MediaTypeContainerdCheckpoint {
		t.Fatalf("checkpoint media type = %q", index.Manifests[0].MediaType)
	}
	if index.Manifests[1].MediaType != MediaTypeContainerdCheckpointConfig {
		t.Fatalf("config media type = %q", index.Manifests[1].MediaType)
	}

	configBytes, err := os.ReadFile(filepath.Join(layout, "blobs", "sha256", index.Manifests[1].Digest.Encoded()))
	if err != nil {
		t.Fatal(err)
	}
	var config anypb.Any
	if err := proto.Unmarshal(configBytes, &config); err != nil {
		t.Fatalf("config blob is not protobuf Any: %v", err)
	}
	if string(config.Value) != files["spec.dump"] {
		t.Fatalf("config value = %q, want spec.dump", config.Value)
	}

	checkpointBytes, err := os.ReadFile(filepath.Join(layout, "blobs", "sha256", index.Manifests[0].Digest.Encoded()))
	if err != nil {
		t.Fatal(err)
	}
	if len(checkpointBytes) == 0 {
		t.Fatal("checkpoint payload blob is empty")
	}
}

// A restore Pod references the checkpoint image by its canonical reference.
// containerd's CRI checkpoint importer resolves the layout's
// org.opencontainers.image.ref.name annotation before falling back to the
// checkpointed container status, so publishing the bare snapshot UID leaves the
// importer with a reference that was never imported.
func TestPublishOCIBindsCanonicalRestoreReferenceToIndex(t *testing.T) {
	ctx := context.Background()
	source, _ := flatKataCheckpointFixture(t)
	root := t.TempDir()
	store := NewOCIFileArtifactStore(root)
	imageRef := "docker.io/osb-vm-snap/7d6180a6-022a-42d2-8d14-988c6ef240df:latest"
	artifact, err := store.PublishOCI(ctx, "7d6180a6-022a-42d2-8d14-988c6ef240df", imageRef, source, "io.containerd.kata.v2")
	if err != nil {
		t.Fatal(err)
	}
	path, err := FileArtifactPath(artifact)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var index v1.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if got := index.Annotations[AnnotationCheckpointReference]; got != imageRef {
		t.Fatalf("checkpoint reference annotation = %q, want canonical restore reference %q", got, imageRef)
	}
}

func TestBuildCheckpointOCIIndexRejectsIncompleteSourceAndLeavesNoLayout(t *testing.T) {
	source := t.TempDir()
	layout := filepath.Join(t.TempDir(), "snapshot-oci")
	if _, err := BuildCheckpointOCIIndex(context.Background(), source, layout, "io.containerd.kata.v2", "snapshot-uid"); err == nil {
		t.Fatal("incomplete checkpoint source was accepted")
	}
	if _, err := os.Stat(layout); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed build left layout %q, stat error = %v", layout, err)
	}
}

func TestBuildCheckpointOCIIndexIsAtomicOnCancellation(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "spec.dump"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	layout := filepath.Join(t.TempDir(), "snapshot-oci")
	if _, err := BuildCheckpointOCIIndex(ctx, source, layout, "io.containerd.kata.v2", "snapshot-uid"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled build error = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(layout); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled build left layout, stat error = %v", err)
	}
}
