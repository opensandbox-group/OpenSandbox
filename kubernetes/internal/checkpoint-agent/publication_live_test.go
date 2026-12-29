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
	"os"
	"testing"
	"time"
)

// Explicitly opted-in read-only verification of existing node-local bytes.
// This does not create a journal, import content, or accept Guest restoration.
func TestSnapshotPublicationLiveInventory(t *testing.T) {
	source := os.Getenv("OSB_TEST_LIVE_CHECKPOINT_DIR")
	if source == "" {
		t.Skip("live inventory verification requires explicit source and artifact paths")
	}
	archivePath := os.Getenv("OSB_TEST_LIVE_CHECKPOINT_ARCHIVE")
	indexPath := os.Getenv("OSB_TEST_LIVE_OCI_INDEX")
	indexDigest := os.Getenv("OSB_TEST_LIVE_OCI_DIGEST")
	if archivePath == "" || indexPath == "" || !restoreDigestRE.MatchString(indexDigest) {
		t.Fatal("explicit archive, OCI index, and expected index digest are required")
	}
	deadline := time.Now().Add(10 * time.Minute)
	if testDeadline, ok := t.Deadline(); ok && testDeadline.Before(deadline) {
		deadline = testDeadline.Add(-5 * time.Second)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	started := time.Now()
	files, err := BuildCheckpointInventory(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("measured %d source files after %s", len(files), time.Since(started))
	archive, err := artifactForFileContext(ctx, archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyArchiveInventory(ctx, archive, files); err != nil {
		t.Fatal(err)
	}
	t.Logf("verified archive inventory after %s", time.Since(started))
	index, err := artifactForFileContext(ctx, indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if index.Digest != indexDigest {
		t.Fatal("live OCI index digest differs from expected evidence")
	}
	index.MediaType = MediaTypeOCIIndex
	if err := VerifyOCIInventory(ctx, index, files); err != nil {
		t.Fatal(err)
	}
	t.Logf("verified OCI inventory after %s", time.Since(started))
	if err := VerifyCheckpointInventory(ctx, source, files); err != nil {
		t.Fatal(err)
	}
	t.Logf("verified %d checkpoint files against archive %s and OCI %s", len(files), archive.Digest, index.Digest)
}
