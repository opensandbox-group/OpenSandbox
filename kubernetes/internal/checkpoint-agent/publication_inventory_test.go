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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOCIInventoryBindsConfigAndRawDisksToCheckpoint(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"", "config.dump", "spec.dump", "rootfs-diff.drive_0", "rootfs-diff.drive_1"} {
		t.Run(name, func(t *testing.T) {
			source, files := flatKataCheckpointFixture(t)
			inventory, err := BuildCheckpointInventory(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			if name != "" {
				body := files[name]
				changed := "X" + body[1:]
				if name == "config.dump" {
					changed = strings.Replace(body, "infra-token", "other-token", 1)
				}
				writeFile(t, filepath.Join(source, name), changed)
			}
			artifact, err := BuildCheckpointOCIIndex(ctx, source, filepath.Join(t.TempDir(), "layout"), "io.containerd.kata.v2", "snapshot-a")
			if err != nil {
				t.Fatal(err)
			}
			err = VerifyOCIInventory(ctx, artifact, inventory)
			if name == "" && err != nil {
				t.Fatal(err)
			}
			if name != "" && err == nil {
				t.Fatalf("OCI accepted changed %s with valid OCI-level digests", name)
			}
		})
	}
}

func TestOCIInventoryRejectsBlobCorruptionAndIncompleteFileSet(t *testing.T) {
	ctx := context.Background()
	source, _ := flatKataCheckpointFixture(t)
	inventory, err := BuildCheckpointInventory(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	layout := filepath.Join(t.TempDir(), "layout")
	artifact, err := BuildCheckpointOCIIndex(ctx, source, layout, "io.containerd.kata.v2", "snapshot-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyOCIInventory(ctx, artifact, inventory[:len(inventory)-1]); err == nil {
		t.Fatal("OCI extra file accepted")
	}
	blobs, err := os.ReadDir(filepath.Join(layout, "blobs", "sha256"))
	if err != nil {
		t.Fatal(err)
	}
	for _, blob := range blobs {
		path := filepath.Join(layout, "blobs", "sha256", blob.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		changed := append([]byte(nil), raw...)
		changed[0] ^= 1
		if err := os.WriteFile(path, changed, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := VerifyOCIInventory(ctx, artifact, inventory); err == nil {
			t.Fatal("corrupt blob accepted")
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVerifiedRestoreStagingRejectsChangedDiskBeforePublication(t *testing.T) {
	ctx := context.Background()
	source, _ := flatKataCheckpointFixture(t)
	input := validRestoreManifestInput(source)
	inventory, err := BuildCheckpointInventory(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	_, _, digest, err := BuildRestoreManifest(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	_, record := publicationFixture(t)
	record.Files, record.ManifestDigest = inventory, digest
	root := t.TempDir()
	writeFile(t, filepath.Join(source, "rootfs-diff.drive_1"), "modified-writable-disk")
	if _, _, err := stageRestoreArtifacts(ctx, root, source, input, &record); err == nil {
		t.Fatal("resolver published disk that differs from the inventory")
	}
	if _, err := os.Stat(filepath.Join(root, "restore-manifests", strings.TrimPrefix(digest, "sha256:"))); !os.IsNotExist(err) {
		t.Fatal("manifest published for mismatched disk")
	}
}

func TestArchiveInventoryRejectsDifferentDiskDespiteValidArchiveDigest(t *testing.T) {
	ctx := context.Background()
	source, _ := flatKataCheckpointFixture(t)
	inventory, err := BuildCheckpointInventory(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	store := NewFileArtifactStore(t.TempDir())
	archive, err := store.Publish(ctx, "before-change", source)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyArchiveInventory(ctx, archive, inventory); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(source, "rootfs-diff.drive_1"), "modified-writable-disk")
	changed, err := store.Publish(ctx, "after-change", source)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyArchiveInventory(ctx, changed, inventory); err == nil {
		t.Fatal("archive differs from sealed checkpoint file set")
	}
}

func TestJournaledRestoreStagingUsesPreparedManifest(t *testing.T) {
	for _, change := range []string{"none", "disk", "metadata", "journal"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			src, _ := flatKataCheckpointFixture(t)
			in := validRestoreManifestInput(src)
			manifest, raw, digest, err := BuildRestoreManifest(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			_, record := publicationFixture(t)
			root := record.Owner.ResolverRoot
			record.Owner.Staging.Resolver = filepath.Join(root, ".staging", "snapshot-a")
			record.ManifestDigest = digest
			record.Files, err = BuildCheckpointInventory(ctx, src)
			if err != nil {
				t.Fatal(err)
			}
			var want uint64
			for _, file := range record.Files {
				want += file.Size
			}
			switch change {
			case "disk":
				writeFile(t, filepath.Join(src, "rootfs-diff.drive_1"), "another drive")
			case "metadata":
				writeFile(t, filepath.Join(src, "spec.dump"), "another spec")
			case "journal":
				record.ManifestDigest = "sha256:" + strings.Repeat("a", 64)
			}
			var reads atomic.Uint64
			ctx = context.WithValue(ctx, warmPublicationCounterKey{}, &reads)
			// A sealed manifest already measured memory/state. Only the complete
			// source inventory reread should run before the verified staged copy.
			got, _, err := stagePreparedRestoreArtifacts(ctx, root, src, in, manifest, raw, digest, &record)
			marker := filepath.Join(root, "restore-manifests", strings.TrimPrefix(digest, "sha256:"))
			if change != "none" {
				if err == nil {
					t.Fatal("different publication accepted")
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("manifest became visible: %v", err)
				}
				return
			}
			if err != nil || got != digest {
				t.Fatalf("stage got digest %q, err %v", got, err)
			}
			if reads.Load() != want {
				t.Fatalf("verification bytes = %d, want one complete pass of %d", reads.Load(), want)
			}
			if got, err := os.ReadFile(marker); err != nil || string(got) != string(raw) {
				t.Fatalf("manifest bytes differ: %v", err)
			}
		})
	}
}

func TestCheckpointPublicationArtifactVerification(t *testing.T) {
	ctx := context.Background()
	source, _ := flatKataCheckpointFixture(t)
	files, err := BuildCheckpointInventory(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	archived, err := ArchiveDirectory(source, filepath.Join(t.TempDir(), "checkpoint.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	oci, err := BuildCheckpointOCIIndex(ctx, source, filepath.Join(t.TempDir(), "layout"), "io.containerd.kata.v2", "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	for _, artifact := range []ArtifactRef{archived, oci} {
		for _, inventory := range [][]RestoreObject{files, nil} {
			if err := verifyCheckpointPublicationArtifact(ctx, artifact, inventory, artifact.MediaType == MediaTypeOCIIndex); err != nil {
				t.Fatal(err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if err := verifyCheckpointPublicationArtifact(cancelled, artifact, inventory, artifact.MediaType == MediaTypeOCIIndex); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled verification returned %v", err)
			}
			changed := artifact
			changed.Digest = "sha256:" + strings.Repeat("a", 64)
			if err := verifyCheckpointPublicationArtifact(ctx, changed, inventory, artifact.MediaType == MediaTypeOCIIndex); err == nil {
				t.Fatal("wrong outer digest accepted")
			}
			changed = artifact
			changed.SizeBytes++
			if err := verifyCheckpointPublicationArtifact(ctx, changed, inventory, artifact.MediaType == MediaTypeOCIIndex); err == nil {
				t.Fatal("wrong outer size accepted")
			}
		}
		mismatch := append([]RestoreObject(nil), files...)
		mismatch[0].Digest = "sha256:" + strings.Repeat("a", 64)
		if err := verifyCheckpointPublicationArtifact(ctx, artifact, mismatch, artifact.MediaType == MediaTypeOCIIndex); err == nil {
			t.Fatal("wrong file inventory accepted")
		}
	}
}
