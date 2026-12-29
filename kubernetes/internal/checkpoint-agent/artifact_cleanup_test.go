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
	"testing"
)

type snapshotArtifactDeleter interface {
	DeleteSnapshot(context.Context, string) error
}

func TestSnapshotArtifactCleanupRemovesOnlyUIDOwnedPublications(t *testing.T) {
	for _, oci := range []bool{false, true} {
		t.Run(map[bool]string{false: "archive", true: "OCI"}[oci], func(t *testing.T) {
			root := t.TempDir()
			var store ArtifactStore = NewFileArtifactStore(root)
			if oci {
				store = NewOCIFileArtifactStore(root)
			}
			cleanup, ok := store.(snapshotArtifactDeleter)
			if !ok {
				t.Fatal("artifact store lacks UID-scoped cleanup")
			}
			owned := []string{"snapshot-a.tar.gz", "snapshot-a.tar.gz.staging"}
			if oci {
				owned = append(owned, "oci/snapshot-a/index.json", "oci/snapshot-a/blobs/sha256/blob")
			}
			preserved := []string{"snapshot-b.tar.gz", "snapshot-a/checkpoint/state", "oci/snapshot-b/index.json"}
			for _, path := range append(append([]string{}, owned...), preserved...) {
				writeCleanupFile(t, filepath.Join(root, filepath.FromSlash(path)))
			}
			for attempt := 0; attempt < 2; attempt++ {
				if err := cleanup.DeleteSnapshot(context.Background(), "snapshot-a"); err != nil {
					t.Fatalf("cleanup attempt %d: %v", attempt, err)
				}
			}
			for _, path := range owned {
				if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(path))); !os.IsNotExist(err) {
					t.Errorf("owned artifact %s remains: %v", path, err)
				}
			}
			for _, path := range preserved {
				if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(path))); err != nil {
					t.Errorf("unrelated/source file %s was removed: %v", path, err)
				}
			}
		})
	}
}

func TestSnapshotArtifactCleanupRejectsUnsafeInputBeforeMutation(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "snapshot-a.tar.gz")
	writeCleanupFile(t, archive)
	cleanup, ok := interface{}(NewOCIFileArtifactStore(root)).(snapshotArtifactDeleter)
	if !ok {
		t.Fatal("artifact store lacks UID-scoped cleanup")
	}
	for _, key := range []string{"", ".", "..", "../snapshot-a", "oci/snapshot-a", `..\snapshot-a`, " snapshot-a"} {
		if err := cleanup.DeleteSnapshot(context.Background(), key); err == nil {
			t.Errorf("accepted unsafe key %q", key)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := cleanup.DeleteSnapshot(ctx, "snapshot-a"); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled cleanup = %v", err)
	}
	emptyRoot, ok := interface{}(NewFileArtifactStore("")).(snapshotArtifactDeleter)
	if !ok || emptyRoot.DeleteSnapshot(context.Background(), "snapshot-a") == nil {
		t.Error("accepted an empty root")
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatalf("unsafe/canceled cleanup mutated archive: %v", err)
	}
}

func TestSnapshotArtifactCleanupRejectsSymlinkBeforeAnyDeletion(t *testing.T) {
	for _, intermediate := range []bool{false, true} {
		t.Run(map[bool]string{false: "layout", true: "OCI parent"}[intermediate], func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			writeCleanupFile(t, filepath.Join(outside, "snapshot-a", "index.json"))
			archive := filepath.Join(root, "snapshot-a.tar.gz")
			writeCleanupFile(t, archive)
			link, target := filepath.Join(root, "oci"), outside
			if !intermediate {
				if err := os.MkdirAll(link, 0o750); err != nil {
					t.Fatal(err)
				}
				link, target = filepath.Join(link, "snapshot-a"), filepath.Join(outside, "snapshot-a")
			}
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			cleanup, ok := interface{}(NewOCIFileArtifactStore(root)).(snapshotArtifactDeleter)
			if !ok {
				t.Fatal("artifact store lacks UID-scoped cleanup")
			}
			if err := cleanup.DeleteSnapshot(context.Background(), "snapshot-a"); err == nil {
				t.Fatal("accepted symlink in owned path")
			}
			for _, path := range []string{archive, filepath.Join(outside, "snapshot-a", "index.json")} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("cleanup changed %s despite unsafe path: %v", path, err)
				}
			}
		})
	}
}

func writeCleanupFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("retain-until-owned-cleanup"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotArtifactCleanupRejectsSymlinkAboveRoot(t *testing.T) {
	parent, outside := t.TempDir(), t.TempDir()
	root := filepath.Join(outside, "artifacts")
	archive := filepath.Join(root, "snapshot-a.tar.gz")
	layout := filepath.Join(root, "oci", "snapshot-a", "index.json")
	writeCleanupFile(t, archive)
	writeCleanupFile(t, layout)
	link := filepath.Join(parent, "storage")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	store := NewOCIFileArtifactStore(filepath.Join(link, "artifacts"))
	if err := store.DeleteSnapshot(context.Background(), "snapshot-a"); err == nil {
		t.Fatal("accepted a symlink above the configured root")
	}
	for _, path := range []string{archive, layout} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("unsafe root cleanup removed %s: %v", path, err)
		}
	}
}
