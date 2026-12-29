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
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestArchiveDirectoryProducesVerifiableDeterministicArtifact(t *testing.T) {
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "state"), []byte("counter=7\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "checkpoint.tar.gz")
	artifact, err := ArchiveDirectory(source, destination)
	if err != nil {
		t.Fatalf("ArchiveDirectory returned error: %v", err)
	}
	if err := ValidateArtifact(artifact); err != nil {
		t.Fatalf("archive artifact is invalid: %v", err)
	}
	if artifact.SizeBytes <= 0 || artifact.Digest == "" || artifact.URI == "" {
		t.Fatalf("incomplete artifact: %+v", artifact)
	}
	if err := VerifyArtifact(artifact); err != nil {
		t.Fatalf("VerifyArtifact returned error: %v", err)
	}

	// The archive is deterministic, so a second export has the same digest.
	second, err := ArchiveDirectory(source, filepath.Join(t.TempDir(), "checkpoint.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if second.Digest != artifact.Digest || second.SizeBytes != artifact.SizeBytes {
		t.Fatalf("archive is not deterministic: first=%+v second=%+v", artifact, second)
	}
}

func TestArchiveDirectoryRejectsSymlinkAndMissingSource(t *testing.T) {
	if _, err := ArchiveDirectory(filepath.Join(t.TempDir(), "missing"), filepath.Join(t.TempDir(), "out.tar.gz")); err == nil {
		t.Fatal("missing source was accepted")
	}
	source := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(source, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := ArchiveDirectory(source, filepath.Join(t.TempDir(), "out.tar.gz")); err == nil {
		t.Fatal("symlink was accepted")
	}
}

func TestArchiveDirectoryRejectsUnrestorableEntries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix socket and Unix filename semantics")
	}
	for _, scenario := range []string{"socket", "backslash"} {
		t.Run(scenario, func(t *testing.T) {
			source := t.TempDir()
			if scenario == "socket" {
				listener, err := net.Listen("unix", filepath.Join(source, "socket"))
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
			} else if err := os.WriteFile(filepath.Join(source, `state\memory`), []byte("memory"), 0o600); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "archive.tar.gz")
			if _, err := ArchiveDirectory(source, destination); err == nil {
				t.Fatal("unrestorable source entry was archived")
			}
			if _, err := os.Stat(destination); !os.IsNotExist(err) {
				t.Fatalf("failed archive was published: %v", err)
			}
		})
	}
}

func TestArchiveDigestMatchesBytesOnDisk(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "state"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "archive.tar.gz")
	artifact, err := ArchiveDirectory(source, destination)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(b)
	if artifact.Digest != "sha256:"+hex.EncodeToString(digest[:]) {
		t.Fatalf("digest mismatch: %s", artifact.Digest)
	}
	if int64(len(b)) != artifact.SizeBytes {
		t.Fatalf("size mismatch: %d != %d", len(b), artifact.SizeBytes)
	}

	f, err := os.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	if _, err := io.ReadAll(tr); err != nil {
		t.Fatal(err)
	}
}

// Compare encoder CPU cost on a logical disk with mostly empty blocks without
// changing tar or integrity semantics. This is a benchmark, not a deadline test.
func BenchmarkCheckpointArchiveGzipLevel(b *testing.B) {
	source := b.TempDir()
	f, err := os.Create(filepath.Join(source, "rootfs-diff.drive_0"))
	if err != nil {
		b.Fatal(err)
	}
	const size = 128 << 20
	if err := f.Truncate(size); err != nil {
		b.Fatal(err)
	}
	chunk := make([]byte, 1<<20)
	if _, err := rand.New(rand.NewSource(42)).Read(chunk); err != nil {
		b.Fatal(err)
	}
	if _, err := f.WriteAt(chunk, size/2); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		level int
	}{{"default", gzip.DefaultCompression}, {"best-speed", gzip.BestSpeed}} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(size)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				gz, err := gzip.NewWriterLevel(io.Discard, tc.level)
				if err != nil {
					b.Fatal(err)
				}
				if err := writeCheckpointTar(context.Background(), source, gz); err != nil {
					b.Fatal(err)
				}
				if err := gz.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Opt-in node check: read an existing capture without contacting its runtime
// or changing the source. The round trip exercises the normal archive APIs.
func TestCheckpointArchiveCapturedInventory(t *testing.T) {
	source := os.Getenv("OPENSANDBOX_TEST_CAPTURE_DIR")
	if source == "" {
		t.Skip("requires OPENSANDBOX_TEST_CAPTURE_DIR")
	}
	ctx := context.Background()
	start := time.Now()
	files, err := BuildCheckpointInventory(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("source inventory: files=%d elapsed=%s", len(files), time.Since(start))
	start = time.Now()
	artifact, err := ArchiveDirectory(source, filepath.Join(t.TempDir(), "checkpoint.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("archive bytes=%d digest=%s elapsed=%s", artifact.SizeBytes, artifact.Digest, time.Since(start))
	start = time.Now()
	if err := VerifyArchiveInventory(ctx, artifact, files); err != nil {
		t.Fatal(err)
	}
	t.Logf("archive inventory verified: files=%d elapsed=%s", len(files), time.Since(start))
}
