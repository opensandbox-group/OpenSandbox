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
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileArtifactStorePublishesAndReadsContentAddressedArchive(t *testing.T) {
	store := NewFileArtifactStore(t.TempDir())
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "state"), []byte("counter=7\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	artifact, err := store.Publish(context.Background(), "snapshot-uid", source)
	if err != nil {
		t.Fatalf("Publish() error = %v", err)
	}
	if err := VerifyArtifact(artifact); err != nil {
		t.Fatalf("published artifact is not verifiable: %v", err)
	}

	reader, err := store.Open(context.Background(), artifact)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	data, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatalf("reading artifact: %v", err)
	}
	if int64(len(data)) != artifact.SizeBytes {
		t.Fatalf("read size = %d, want %d", len(data), artifact.SizeBytes)
	}

	second, err := store.Publish(context.Background(), "snapshot-uid", source)
	if err != nil {
		t.Fatalf("idempotent Publish() error = %v", err)
	}
	if second != artifact {
		t.Fatalf("idempotent publish changed artifact: first=%+v second=%+v", artifact, second)
	}
}

func TestArtifactStoreHonorsCanceledContextAcrossArchiveAndVerification(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "state"), []byte("counter=7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := archiveDirectory(ctx, source, filepath.Join(t.TempDir(), "canceled.tar.gz")); !errors.Is(err, context.Canceled) {
		t.Fatalf("archiveDirectory() error = %v, want context.Canceled", err)
	}

	store := NewFileArtifactStore(t.TempDir())
	artifact, err := store.Publish(context.Background(), "snapshot-uid", source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(ctx, artifact); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open() error = %v, want context.Canceled", err)
	}
}

// Cancel during repeated I/O context checks, avoiding timer-based tests that
// depend on disk speed. All actual reads, hashing and archiving remain real.
type cancelDuringIOContext struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *cancelDuringIOContext) Done() <-chan struct{} {
	c.checks++
	if c.checks == 8 {
		c.cancel()
	}
	return c.Context.Done()
}

func TestArtifactStoreCancellationDuringIO(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "memory"), bytes.Repeat([]byte("checkpoint"), 1<<18), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "source.tar.gz")
	artifact, err := ArchiveDirectory(source, archive)
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"publish", "open", "extract"} {
		t.Run(operation, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := &cancelDuringIOContext{Context: ctx, cancel: cancel}
			root := t.TempDir()
			switch operation {
			case "publish":
				_, err = NewFileArtifactStore(root).Publish(c, "canceled", source)
			case "open":
				// Use an uncompressed large file to force several hash reads.
				largeArtifact, lookupErr := artifactForFile(filepath.Join(source, "memory"))
				if lookupErr != nil {
					t.Fatal(lookupErr)
				}
				reader, openErr := NewFileArtifactStore(source).Open(c, largeArtifact)
				err = openErr
				if reader != nil {
					_ = reader.Close()
				}
			case "extract":
				err = ExtractArtifact(c, NewFileArtifactStore(filepath.Dir(archive)), artifact, filepath.Join(root, "restored"))
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s during I/O error = %v, want context.Canceled", operation, err)
			}
			entries, readErr := os.ReadDir(root)
			if readErr != nil || len(entries) != 0 {
				t.Fatalf("canceled %s left published/staging files: %v, err=%v", operation, entries, readErr)
			}
		})
	}
}

// Model the transport boundary only: the extractor must verify the bytes
// returned by an adapter, regardless of whether the adapter verifies metadata.
type streamArtifactStore struct {
	ArtifactStore
	data []byte
}

func (s streamArtifactStore) Open(context.Context, ArtifactRef) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

func TestExtractArtifactVerifiesDownloadedBytesBeforePublication(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "state"), []byte("counter=19\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(t.TempDir(), "snapshot.tar.gz")
	if _, err := ArchiveDirectory(source, archivePath); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"valid", "wrong-digest", "wrong-size", "oversized", "trailing-bytes", "concatenated-member", "truncated-trailer", "corrupt-checksum"} {
		t.Run(scenario, func(t *testing.T) {
			content := bytes.Clone(data)
			switch scenario {
			case "trailing-bytes":
				content = append(content, []byte("trailing")...)
			case "concatenated-member":
				content = append(content, data...)
			case "truncated-trailer":
				content = content[:len(content)-8]
			case "corrupt-checksum":
				content[len(content)-8] ^= 0xff
			}
			digest := sha256.Sum256(content)
			artifact := ArtifactRef{URI: "test://snapshots/snapshot-uid/archive.tar.gz", Digest: "sha256:" + hex.EncodeToString(digest[:]), SizeBytes: int64(len(content))}
			switch scenario {
			case "wrong-digest":
				artifact.Digest = "sha256:" + strings.Repeat("0", 64)
			case "wrong-size":
				artifact.SizeBytes++
			case "oversized":
				artifact.SizeBytes--
			}
			root := t.TempDir()
			destination := filepath.Join(root, "restore")
			err := ExtractArtifact(context.Background(), streamArtifactStore{data: content}, artifact, destination)
			if scenario == "valid" {
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(destination, "state"))
				if err != nil || string(got) != "counter=19\n" {
					t.Fatalf("restored state = %q, err = %v", got, err)
				}
				return
			}
			if err == nil {
				t.Fatal("unverified artifact was published")
			}
			entries, readErr := os.ReadDir(root)
			if readErr != nil || len(entries) != 0 {
				t.Fatalf("failed extraction left published/staged files: %v, err=%v", entries, readErr)
			}
		})
	}
}

func TestFileArtifactStoreRejectsTamperingAndDeletesIdempotently(t *testing.T) {
	root := t.TempDir()
	store := NewFileArtifactStore(root)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "state"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	artifact, err := store.Publish(context.Background(), "snapshot-uid", source)
	if err != nil {
		t.Fatal(err)
	}
	path, err := FileArtifactPath(artifact)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(context.Background(), artifact); err == nil {
		t.Fatal("tampered artifact was accepted")
	}
	if err := store.Delete(context.Background(), artifact); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := store.Delete(context.Background(), artifact); err != nil {
		t.Fatalf("second Delete() error = %v", err)
	}
}

func TestFileArtifactStoreRejectsUnsafeKeys(t *testing.T) {
	store := NewFileArtifactStore(t.TempDir())
	if _, err := store.Publish(context.Background(), "../escape", t.TempDir()); err == nil {
		t.Fatal("path traversal key was accepted")
	}
}

func TestExtractArtifactPublishesCheckpointDirectoryAtomically(t *testing.T) {
	store := NewFileArtifactStore(t.TempDir())
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "state"), []byte("counter=8\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	artifact, err := store.Publish(context.Background(), "snapshot-uid", source)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "restore")
	if err := ExtractArtifact(context.Background(), store, artifact, destination); err != nil {
		t.Fatalf("ExtractArtifact() error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "nested", "state"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "counter=8\n" {
		t.Fatalf("restored content = %q", got)
	}
	if err := ExtractArtifact(context.Background(), store, artifact, destination); err == nil {
		t.Fatal("existing restore destination was overwritten")
	}
}

func TestExtractArtifactRejectsTraversalAndSymlinkEntries(t *testing.T) {
	for _, entry := range []tar.Header{
		{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
	} {
		t.Run(entry.Name, func(t *testing.T) {
			root := t.TempDir()
			archivePath := filepath.Join(root, "bad.tar.gz")
			file, err := os.Create(archivePath)
			if err != nil {
				t.Fatal(err)
			}
			gz := gzip.NewWriter(file)
			tarWriter := tar.NewWriter(gz)
			if err := tarWriter.WriteHeader(&entry); err != nil {
				t.Fatal(err)
			}
			if entry.Typeflag == tar.TypeReg {
				_, _ = tarWriter.Write([]byte("x"))
			}
			if err := tarWriter.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			artifact, err := artifactForFile(archivePath)
			if err != nil {
				t.Fatal(err)
			}
			store := NewFileArtifactStore(root)
			if err := ExtractArtifact(context.Background(), store, artifact, filepath.Join(root, "restore")); err == nil {
				t.Fatal("unsafe archive entry was accepted")
			}
		})
	}
}
