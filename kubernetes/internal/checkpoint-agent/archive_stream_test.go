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
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A checkpoint may exceed guest RAM in size. Hashing/exporting must not
// allocate another buffer proportional to the entire archive.
func TestArtifactOperationsUseBoundedMemory(t *testing.T) {
	source := t.TempDir()
	data := make([]byte, 16<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(source, "memory")
	if err := os.WriteFile(filePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	wantDigest := "sha256:" + hex.EncodeToString(digest[:])
	data = nil

	t.Run("lookup", func(t *testing.T) {
		assertBoundedArtifactAllocation(t, func() error {
			artifact, err := artifactForFile(filePath)
			if err == nil && (artifact.Digest != wantDigest || artifact.SizeBytes != 16<<20) {
				t.Fatalf("incorrect file identity: %+v", artifact)
			}
			return err
		})
	})
	t.Run("verify", func(t *testing.T) {
		artifact, err := artifactForFile(filePath)
		if err != nil {
			t.Fatal(err)
		}
		assertBoundedArtifactAllocation(t, func() error { return VerifyArtifact(artifact) })
	})
	t.Run("export", func(t *testing.T) {
		destination := filepath.Join(t.TempDir(), "archive.tar.gz")
		assertBoundedArtifactAllocation(t, func() error {
			_, err := ArchiveDirectory(source, destination)
			return err
		})
	})
	t.Run("extract", func(t *testing.T) {
		store := NewFileArtifactStore(t.TempDir())
		artifact, err := store.Publish(context.Background(), "snapshot-memory", source)
		if err != nil {
			t.Fatal(err)
		}
		destination := filepath.Join(t.TempDir(), "restored")
		assertBoundedArtifactAllocation(t, func() error {
			return ExtractArtifact(context.Background(), store, artifact, destination)
		})
	})
}

func assertBoundedArtifactAllocation(t *testing.T, operation func() error) {
	t.Helper()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := operation()
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	// Includes gzip/tar buffers and Go bookkeeping, but cannot hold a 16 MiB
	// fixture. These tests run serially; parallel tests remain suspended.
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
		t.Fatalf("artifact operation allocated %d bytes; budget is 4 MiB for a 16 MiB fixture", allocated)
	}
}
