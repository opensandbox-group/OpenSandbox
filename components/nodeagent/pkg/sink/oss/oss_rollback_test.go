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
	"context"
	"crypto/sha256"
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
					appendLegacyOSS(t, dir, cfg, backend, batch, version)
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

func TestOSSCheckpointRollbackPendingIntent(t *testing.T) {
	for _, tc := range []struct{ pr, main string }{
		{"before", "before"}, {"before", "after"}, {"after", "before"}, {"after", "after"},
	} {
		t.Run("PR-"+tc.pr+"-main-"+tc.main, func(t *testing.T) {
			dir := t.TempDir()
			db := openRollbackDB(t, dir)
			backend := newFakeBackend()
			cfg := testOSSConfig(db)
			batch, resource := testOSSBatch()
			key := objectKey(cfg.Prefix, resource, 0)
			sink := newWithBackend(cfg, db, backend)
			if err := sink.Consume(t.Context(), batch); err != nil {
				t.Fatal(err)
			}
			want := mustEncodeBatch(t, batch)

			batch.Items[0].Record.Body = []byte("interrupted PR append")
			data := mustEncodeBatch(t, batch)
			backend.appendResult = tc.pr
			backend.headError = context.DeadlineExceeded
			if err := sink.Consume(t.Context(), batch); err == nil || !api.IsRetryableError(err) {
				t.Fatalf("expected ambiguous append failure, got %v", err)
			}
			backend.headError = nil
			stream, found, err := db.GetSinkStream(name, batch.StreamRef.ID)
			if closeErr := db.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			intent := rollbackIntent(int64(len(want)), data)
			if err != nil || !found || stream.AppendIntent == nil || *stream.AppendIntent != intent || stream.OSSChecksum == nil || stream.OSSChecksum.ExpectedCRC64 == nil {
				t.Fatalf("invalid pending PR checkpoint %+v, err=%v", stream, err)
			}

			// Each restart replays only a batch that did not land.
			if tc.pr == "after" {
				want = append(want, data...)
				batch.Items[0].Record.Body = []byte("interrupted main append")
				data = mustEncodeBatch(t, batch)
			}
			appendLegacyOSS(t, dir, cfg, backend, batch, "main-pending")
			db = openRollbackDB(t, dir)
			defer db.Close()
			stream, found, err = db.GetSinkStream(name, batch.StreamRef.ID)
			intent = rollbackIntent(int64(len(want)), data)
			if err != nil || !found || stream.Position != intent.Position || stream.AppendIntent == nil || *stream.AppendIntent != intent || stream.OSSChecksum != nil {
				t.Fatalf("invalid pending main checkpoint %+v, err=%v", stream, err)
			}
			if tc.main == "after" {
				if _, _, err := backend.Append(t.Context(), key, data, stream.Position, "application/octet-stream", nil, 0); err != nil {
					t.Fatal(err)
				}
				want = append(want, data...)
				batch.Items[0].Record.Body = []byte("resumed PR append")
			}
			if err := newWithBackend(testOSSConfig(db), db, backend).Consume(t.Context(), batch); err != nil {
				t.Fatal(err)
			}
			want = append(want, mustEncodeBatch(t, batch)...)
			if got := backend.objects[key].data; len(backend.objects) != 1 || !bytes.Equal(got, want) {
				t.Fatalf("recovered data %q, want %q", got, want)
			}
			stream, found, err = db.GetSinkStream(name, batch.StreamRef.ID)
			sum := state.OSSChecksumState{Position: int64(len(want)), CRC64: crc64.Checksum(want, crc64.MakeTable(crc64.ECMA))}
			if err != nil || !found || stream.Position != sum.Position || stream.AppendIntent != nil || stream.OSSChecksum == nil || *stream.OSSChecksum != sum {
				t.Fatalf("invalid recovered checkpoint %+v, want checksum %+v, err=%v", stream, sum, err)
			}
		})
	}
}

func rollbackIntent(position int64, data []byte) state.AppendIntent {
	return state.AppendIntent{Position: position, Length: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
}

func openRollbackDB(t *testing.T, dir string) *state.DB {
	t.Helper()
	db, err := state.Open(dir, "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func appendLegacyOSS(t *testing.T, dir string, cfg ossConfig, backend *fakeBackend, batch api.Batch, version string) {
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
		if stream.SinkName != name || stream.StreamRef != batch.StreamRef.ID || stream.ObjectKey != objectKey(cfg.Prefix, resource, 0) || stream.Generation != 0 || stream.CurrentClosed || len(stream.ClosedObjects) != 0 {
			return fmt.Errorf("expected open generation zero: %+v", stream)
		}
		// main's getStream resolves the old intent by size before Consume
		// persists its own intent without the unknown checksum field.
		if intent := stream.AppendIntent; intent != nil {
			head, err := backend.Head(t.Context(), stream.ObjectKey)
			if err != nil {
				return err
			}
			switch head.Size {
			case intent.Position:
			case intent.Position + intent.Length:
				stream.Position = head.Size
			default:
				return fmt.Errorf("OSS append intent position conflict: %d", head.Size)
			}
			stream.AppendIntent = nil
		}
		if version == "main-pending" {
			intent := rollbackIntent(stream.Position, data)
			stream.AppendIntent = &intent
			encoded, err := json.Marshal(stream)
			if err != nil {
				return err
			}
			return bucket.Put(key, encoded)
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
		if version == "main-stale" {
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
