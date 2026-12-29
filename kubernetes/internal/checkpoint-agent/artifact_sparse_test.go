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
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// GNU tar -C checkpoint --sparse . includes a harmless root directory entry.
// Rejecting that entry prevents an otherwise valid backup from being restored.
func TestExtractArtifactAcceptsGNUBackupRootDirectory(t *testing.T) {
	for _, name := range []string{".", "./"} {
		t.Run(name, func(t *testing.T) {
			var raw bytes.Buffer
			tw := tar.NewWriter(&raw)
			if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o750, Format: tar.FormatGNU}); err != nil {
				t.Fatal(err)
			}
			if err := tw.WriteHeader(&tar.Header{Name: "./state", Typeflag: tar.TypeReg, Mode: 0o600, Size: 10, Format: tar.FormatGNU}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte("counter=42")); err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "restored")
			if err := extractTarFixture(t, raw.Bytes(), destination); err != nil {
				t.Fatalf("extract GNU backup with root directory: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(destination, "state"))
			if err != nil || string(got) != "counter=42" {
				t.Fatalf("restored state = %q, err=%v", got, err)
			}
		})
	}
}

// This catches rejection of legacy GNU sparse type S, and failure to expand
// sparse data at its logical offset rather than copying stored bytes directly.
func TestExtractArtifactAcceptsGNUSparseCheckpoint(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "restored")
	if err := extractTarFixture(t, gnuSparseTarFixture(t, "./rootfs-diff.drive_0", 4096), destination); err != nil {
		t.Fatalf("extract GNU sparse checkpoint: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "rootfs-diff.drive_0"))
	if err != nil {
		t.Fatal(err)
	}
	want := make([]byte, 8192)
	want[4096] = 'X'
	if !bytes.Equal(got, want) {
		t.Fatalf("sparse disk content differs: size=%d, want 8192 bytes with X at offset 4096", len(got))
	}
}

func TestExtractArtifactRejectsInvalidGNUSparseCheckpoint(t *testing.T) {
	for _, test := range []struct {
		name   string
		path   string
		offset int64
	}{
		{name: "outside-logical-size", path: "disk", offset: 8192},
		{name: "path-traversal", path: "../escape", offset: 4096},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			destination := filepath.Join(root, "restored")
			if err := extractTarFixture(t, gnuSparseTarFixture(t, test.path, test.offset), destination); err == nil {
				t.Fatal("invalid sparse backup was published")
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatalf("failed extraction left files: %v, err=%v", entries, err)
			}
		})
	}
}

func TestExtractArtifactRejectsNonDirectoryRootEntries(t *testing.T) {
	for _, kind := range []byte{tar.TypeReg, tar.TypeSymlink} {
		var raw bytes.Buffer
		tw := tar.NewWriter(&raw)
		if err := tw.WriteHeader(&tar.Header{Name: ".", Typeflag: kind, Mode: 0o600, Linkname: "elsewhere"}); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		if err := extractTarFixture(t, raw.Bytes(), filepath.Join(root, "restored")); err == nil {
			t.Fatalf("root entry type %c was accepted", kind)
		}
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 0 {
			t.Fatalf("failed extraction left files: %v, err=%v", entries, err)
		}
	}
}

func extractTarFixture(t *testing.T, raw []byte, destination string) error {
	t.Helper()
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	data := compressed.Bytes()
	digest := sha256.Sum256(data)
	artifact := ArtifactRef{URI: "file:///fixture.tar.gz", Digest: "sha256:" + hex.EncodeToString(digest[:]), SizeBytes: int64(len(data))}
	return ExtractArtifact(context.Background(), streamArtifactStore{data: data}, artifact, destination)
}

// archive/tar reads legacy GNU sparse files but does not write them. Start with
// a one-byte GNU regular member, then encode the documented legacy fields:
// sparse map at byte 386, logical size at 483, and type S at 156. Only one data
// extent is stored, so the fixture remains small and needs no external tar CLI.
func gnuSparseTarFixture(t *testing.T, name string, offset int64) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: 1, Format: tar.FormatGNU}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("X")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	data := raw.Bytes()
	data[156] = tar.TypeGNUSparse
	copy(data[386:398], fmt.Sprintf("%011o\x00", offset))
	copy(data[398:410], "00000000001\x00")
	copy(data[483:495], "00000020000\x00") // 8192 logical bytes, in octal.
	copy(data[148:156], "        ")
	var checksum int
	for _, value := range data[:512] {
		checksum += int(value)
	}
	copy(data[148:156], fmt.Sprintf("%06o\x00 ", checksum))
	return data
}
