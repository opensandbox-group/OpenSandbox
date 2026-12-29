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

//go:build linux

package checkpointagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Read-only, opt-in diagnosis of a completed node-local publication. Every
// measured stage calls the real verifier; no runtime client or importer runs.
// The normal test suite skips this because a real publication can exceed 20 GiB.
func TestNodeWarmPublicationValidationStageTiming(t *testing.T) {
	path, raw, record := nodeWarmPublicationTimingRecord(t)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	stages := []struct {
		name string
		run  func() error
	}{
		{"publication_preflight", func() error { _, err := planPublicationPaths(ctx, record); return err }},
		{"archive_inventory", func() error { return VerifyArchiveInventory(ctx, *record.Archive, record.Files) }},
		{"oci_inventory", func() error { _, err := verifyWarmOCIContent(ctx, *record.OCI, record.Files); return err }},
		{"resolver_inventory", func() error { _, err := verifyCompleteResolverPublication(ctx, record); return err }},
	}
	var inventoryBytes uint64
	for _, file := range record.Files {
		inventoryBytes += file.Size
	}
	t.Logf("publication inventory bytes=%d archive bytes=%d; filesystem-only verification, no runtime writes", inventoryBytes, record.Archive.SizeBytes)
	for _, stage := range stages {
		before := readProcessIO(t)
		start := time.Now()
		err := stage.run()
		elapsed := time.Since(start)
		after := readProcessIO(t)
		result := map[string]any{
			"stage": stage.name, "wallSeconds": elapsed.Seconds(),
			"logicalReadBytes":  after["rchar"] - before["rchar"],
			"physicalReadBytes": after["read_bytes"] - before["read_bytes"],
			"succeeded":         err == nil,
		}
		encoded, marshalErr := json.Marshal(result)
		require.NoError(t, marshalErr)
		t.Log(string(encoded))
		require.NoError(t, err, stage.name)
	}
	afterRaw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, afterRaw, "publication journal changed during read-only diagnosis")
}

func nodeWarmPublicationTimingRecord(t *testing.T) (string, []byte, PublicationRecord) {
	t.Helper()
	path := os.Getenv("OSB_TEST_WARM_PUBLICATION_JOURNAL")
	if path == "" {
		t.Skip("set OSB_TEST_WARM_PUBLICATION_JOURNAL and OSB_TEST_SNAPSHOT_UID for read-only node diagnosis")
	}
	uid := os.Getenv("OSB_TEST_SNAPSHOT_UID")
	require.NotEmpty(t, uid)
	require.True(t, filepath.IsAbs(path))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var record PublicationRecord
	require.NoError(t, json.Unmarshal(raw, &record))
	require.NoError(t, validatePublicationRecord(record))
	require.Equal(t, uid, record.Owner.Identity.CRUID)
	require.True(t, record.PublisherFinished)
	require.False(t, record.CleanupStarted)
	require.False(t, record.CleanupComplete)
	require.NotNil(t, record.Archive)
	require.NotNil(t, record.OCI)
	journal := PublicationJournal{RootDir: filepath.Join(record.Owner.ScratchRoot, ".publications")}
	canonical, err := journal.recordPath(record.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, canonical, filepath.Clean(path))
	verifiedRecord, err := journal.Load(context.Background(), record.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, record, verifiedRecord)
	return path, raw, record
}

func TestNodeWarmPublicationCombinedTiming(t *testing.T) {
	path, raw, record := nodeWarmPublicationTimingRecord(t)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	_, err := planPublicationPaths(ctx, record)
	require.NoError(t, err)
	before := readProcessIO(t)
	start := time.Now()
	publication, manifest, err := verifyWarmPublicationFiles(ctx, record)
	elapsed := time.Since(start)
	after := readProcessIO(t)
	result := map[string]any{
		"stage": "publication_combined", "wallSeconds": elapsed.Seconds(),
		"logicalReadBytes":  after["rchar"] - before["rchar"],
		"physicalReadBytes": after["read_bytes"] - before["read_bytes"],
		"succeeded":         err == nil,
	}
	encoded, marshalErr := json.Marshal(result)
	require.NoError(t, marshalErr)
	t.Log(string(encoded))
	require.NoError(t, err)
	require.NotEmpty(t, publication.Content)
	require.NotEmpty(t, manifest.Disks)
	require.NoError(t, ctx.Err())
	afterRaw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, afterRaw, "publication journal changed during read-only diagnosis")
}

func readProcessIO(t *testing.T) map[string]uint64 {
	t.Helper()
	raw, err := os.ReadFile("/proc/self/io")
	require.NoError(t, err)
	values := make(map[string]uint64)
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		require.NoError(t, err)
		values[strings.TrimSuffix(fields[0], ":")] = value
	}
	_, hasLogical := values["rchar"]
	_, hasPhysical := values["read_bytes"]
	require.True(t, hasLogical && hasPhysical)
	return values
}

// Reading the complete resolver twice can prevent a large warm request from
// reaching Ready within its fixed budget. Reintroducing that duplicate scan
// must exceed this byte budget even on a fast machine with a warm page cache.
func TestWarmPublicationReadsResolverPayloadOnce(t *testing.T) {
	const payloadSize = int64(64 << 20)
	w, owner, _, _, record, _ := warmPublicationFixtureWithSource(t,
		PublicationRuntime{Namespace: "cleanup-test", Snapshotter: "devmapper"},
		func(source string) {
			file, err := os.OpenFile(filepath.Join(source, "rootfs-diff.drive_1"), os.O_WRONLY, 0)
			require.NoError(t, err)
			require.NoError(t, file.Truncate(payloadSize))
			require.NoError(t, file.Close())
		})
	before := readProcessIO(t)
	publication, err := w.verifyPublication(context.Background(), owner)
	after := readProcessIO(t)
	require.NoError(t, err)
	require.Greater(t, publication.SizeBytes, payloadSize)
	// Physical file reads consist of one OCI payload, one resolver payload,
	// the compressed archive and small manifests/configuration/API exchanges.
	// The 8-MiB allowance keeps scheduling and RPC bookkeeping immaterial.
	const allowance = uint64(8 << 20)
	budget := uint64(2*payloadSize+record.Archive.SizeBytes) + allowance
	readBytes := after["rchar"] - before["rchar"]
	t.Logf("logical read bytes=%d, budget=%d, checkpoint payload=%d", readBytes, budget, payloadSize)
	require.LessOrEqual(t, readBytes, budget, "warm publication reread the complete resolver payload")
}
