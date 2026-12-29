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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

// This opt-in diagnostic only reads a completed, cleaned operation's sealed
// descriptors and the retained source. It never calls Prepare, Verify, Cleanup,
// an importer, or any runtime write. An expired operation remains expired.
func TestNodeWarmRuntimeReadStageTiming(t *testing.T) {
	path := os.Getenv("OSB_TEST_WARM_RUNTIME_JOURNAL")
	if path == "" {
		t.Skip("set OSB_TEST_WARM_RUNTIME_JOURNAL for read-only runtime diagnosis")
	}
	publicationPath, publicationRaw, publication := nodeWarmPublicationTimingRecord(t)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var record WarmRecord
	require.NoError(t, json.Unmarshal(raw, &record))
	require.NoError(t, validateWarmRecord(record))
	require.True(t, record.CleanupComplete, "diagnosis requires an already cleaned operation")
	require.Equal(t, publication.Owner.Identity.CRUID, record.Owner.Binding.SnapshotUID)
	require.Equal(t, publication.OCI.Digest, record.Owner.Binding.ArtifactDigest)
	require.Equal(t, publication.ManifestDigest, record.Owner.Binding.ManifestDigest)
	journal := WarmJournal{RootDir: filepath.Join(record.Owner.WorkRoot, ".warm-journals")}
	canonical, err := journal.recordPath(record.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, canonical, path)
	loaded, err := journal.Load(context.Background(), record.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, record, loaded)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	transport, err := inspectWarmOCITransport(ctx, *publication.OCI)
	require.NoError(t, err)
	require.Equal(t, record.Content, transport.Content)
	rpc, closeClient, err := (&ContainerdWarmRuntime{}).clients(ctx, record.Owner)
	require.NoError(t, err)
	defer closeClient()
	runtimeContext := metadata.AppendToOutgoingContext(ctx, "containerd-namespace", record.Owner.Runtime.Namespace)
	stages := []struct {
		name string
		run  func() error
	}{
		{"runtime_transport", func() error { return verifyWarmRuntimeTransport(ctx, record, transport.LayoutDir) }},
		{"runtime_content_grpc", func() error {
			missing, err := rpc.verifyContent(runtimeContext, record.Content)
			if err == nil {
				require.False(t, missing, "retained source content must be present")
			}
			return err
		}},
		{"publication_combined", func() error {
			_, _, err := verifyWarmPublicationFiles(ctx, publication)
			return err
		}},
	}
	for _, stage := range stages {
		t.Logf("starting stage=%s atUTC=%s", stage.name, time.Now().UTC().Format(time.RFC3339Nano))
		before := readProcessIO(t)
		start := time.Now()
		err := stage.run()
		elapsed := time.Since(start)
		after := readProcessIO(t)
		result, marshalErr := json.Marshal(map[string]any{
			"stage": stage.name, "wallSeconds": elapsed.Seconds(),
			"logicalReadBytes":  after["rchar"] - before["rchar"],
			"physicalReadBytes": after["read_bytes"] - before["read_bytes"],
			"succeeded":         err == nil,
		})
		require.NoError(t, marshalErr)
		t.Log(string(result))
		require.NoError(t, err, stage.name)
	}
	for journalPath, expected := range map[string][]byte{path: raw, publicationPath: publicationRaw} {
		after, err := os.ReadFile(journalPath)
		require.NoError(t, err)
		require.Equal(t, expected, after, "diagnosis changed a journal")
	}
}
