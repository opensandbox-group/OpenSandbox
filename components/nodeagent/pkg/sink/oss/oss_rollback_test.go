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

package oss

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc64"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	bolt "go.etcd.io/bbolt"
)

// Freeze the main branch's wire format so its decoder cannot learn about
// new fields when state.SinkStream changes.
type legacyOSSSinkStream struct {
	SinkName             string                      `json:"sink_name"`
	StreamRef            string                      `json:"stream_ref"`
	Generation           uint64                      `json:"generation"`
	Position             int64                       `json:"position"`
	Device               uint64                      `json:"device,omitempty"`
	Inode                uint64                      `json:"inode,omitempty"`
	CRC64State           []byte                      `json:"crc64_state,omitempty"`
	ObjectKey            string                      `json:"object_key"`
	AppendIntent         *state.AppendIntent         `json:"append_intent,omitempty"`
	GenerationTransition *state.GenerationTransition `json:"generation_transition,omitempty"`
	MarkerIntent         *state.MarkerIntent         `json:"marker_intent,omitempty"`
	ClosedObjects        []state.ClosedObject        `json:"closed_objects,omitempty"`
	CurrentClosed        bool                        `json:"current_closed,omitempty"`
	FinalizedRevision    uint64                      `json:"finalized_revision,omitempty"`
	CleanupPhase         string                      `json:"cleanup_phase,omitempty"`
	CleanupPath          string                      `json:"cleanup_path,omitempty"`
}

func TestOSSCheckpointRollback(t *testing.T) {
	for _, versions := range [][]string{
		{"main", "main"},
		{"main", "PR"},
		{"PR", "PR"},
		{"PR", "main"},
		{"PR", "main", "PR"},
		{"PR", "main-stale", "PR"},
	} {
		t.Run(strings.Join(versions, "-to-"), func(t *testing.T) {
			dir := t.TempDir()
			backend := newFakeBackend()
			batch, resource := testOSSBatch()
			db := openRollbackDB(t, dir)
			cfg := testOSSConfig(db)
			key := objectKey(cfg.Prefix, resource, 0)
			var seedErr error
			if versions[0] == "main" {
				// Seed only the empty row that main creates before its first append.
				seedErr = db.PutSinkStream(name, state.SinkStream{StreamRef: batch.StreamRef.ID, ObjectKey: key})
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if seedErr != nil {
				t.Fatal(seedErr)
			}

			var want []byte
			var previous *state.OSSChecksumState
			for i, version := range versions {
				batch.Items[0].Record.Body = fmt.Appendf(nil, "%s batch %d", version, i)
				if version == "PR" {
					db := openRollbackDB(t, dir)
					sink := newWithBackend(testOSSConfig(db), db, backend)
					consumeErr := sink.Consume(t.Context(), batch)
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
					if consumeErr != nil {
						t.Fatalf("step %d: %v", i, consumeErr)
					}
				} else {
					appendLegacyOSS(t, dir, cfg, backend, batch, version == "main-stale")
				}
				want = append(want, mustEncodeBatch(t, batch)...)
				if data := backend.objects[key].data; len(backend.objects) != 1 || !bytes.Equal(data, want) {
					t.Fatalf("step %d: got %d objects, data %q, want one object with %q", i, len(backend.objects), data, want)
				}

				db := openRollbackDB(t, dir)
				stream, found, err := db.GetSinkStream(name, batch.StreamRef.ID)
				if closeErr := db.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if err != nil || !found || stream.ObjectKey != key || stream.Position != int64(len(want)) || stream.AppendIntent != nil || len(stream.CRC64State) != 0 {
					t.Fatalf("step %d: invalid checkpoint %+v, found=%t err=%v", i, stream, found, err)
				}
				sum := stream.OSSChecksum
				switch version {
				case "PR":
					crc := crc64.Checksum(want, crc64.MakeTable(crc64.ECMA))
					if sum == nil || sum.Generation != stream.Generation || sum.Position != stream.Position || sum.CRC64 != crc || sum.ExpectedCRC64 != nil {
						t.Fatalf("step %d: checksum %+v, want committed CRC64 %d at %d", i, sum, crc, stream.Position)
					}
				case "main":
					if sum != nil {
						t.Fatalf("main retained unknown checksum %+v", sum)
					}
				case "main-stale":
					if sum == nil || previous == nil || *sum != *previous || sum.Position >= stream.Position {
						t.Fatalf("expected stale checksum %+v, got %+v at position %d", previous, sum, stream.Position)
					}
				}
				previous = sum
			}
		})
	}
}

func openRollbackDB(t *testing.T, dir string) *state.DB {
	t.Helper()
	db, err := state.Open(dir, "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func appendLegacyOSS(t *testing.T, dir string, cfg ossConfig, backend *fakeBackend, batch api.Batch, keepStale bool) {
	t.Helper()
	data := mustEncodeBatch(t, batch)
	db, err := bolt.Open(filepath.Join(dir, "checkpoint.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	resource := batch.Items[0].Record.Resource
	err = db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte("sink"))
		key, raw := bucket.Cursor().First()
		var stream legacyOSSSinkStream
		if err := json.Unmarshal(raw, &stream); err != nil {
			return err
		}
		// main's validateStreamLayout rejects any nonempty file CRC before append.
		if stream.Device != 0 || stream.Inode != 0 || len(stream.CRC64State) != 0 || stream.GenerationTransition != nil || stream.MarkerIntent != nil || stream.CleanupPhase != "" || stream.CleanupPath != "" {
			return fmt.Errorf("OSS checkpoint contains file-sink-only state: %+v", stream)
		}
		if stream.SinkName != name || stream.StreamRef != batch.StreamRef.ID || stream.ObjectKey != objectKey(cfg.Prefix, resource, 0) || stream.Generation != 0 || stream.CurrentClosed || len(stream.ClosedObjects) != 0 || stream.AppendIntent != nil {
			return fmt.Errorf("expected open generation zero: %+v", stream)
		}
		var metadata map[string]string
		if stream.Position == 0 {
			metadata = testOSSMetadata(cfg, batch.StreamRef, resource, 0)
		}
		next, _, err := backend.Append(t.Context(), stream.ObjectKey, data, stream.Position, "application/octet-stream", metadata, 0)
		if err != nil {
			return err
		}
		stream.Position = next
		// main drops unknown fields. Also exercise a writer that preserves
		// the old checksum verbatim while advancing the committed position.
		var row any = stream
		if keepStale {
			var stale struct {
				legacyOSSSinkStream
				Checksum json.RawMessage `json:"oss_checksum"`
			}
			if err := json.Unmarshal(raw, &stale); err != nil {
				return err
			}
			stale.Position = next
			row = stale
		}
		encoded, err := json.Marshal(row)
		if err != nil {
			return err
		}
		return bucket.Put(key, encoded)
	})
	if closeErr := db.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
}
