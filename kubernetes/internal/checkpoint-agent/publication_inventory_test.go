package checkpointagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
