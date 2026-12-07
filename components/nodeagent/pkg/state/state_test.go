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

package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

func putFileCheckpointForTest(db *DB, checkpoint FileCheckpoint) error {
	if err := validateFileCheckpoint(checkpoint); err != nil {
		return err
	}
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	return db.db.Update(func(tx *bolt.Tx) error {
		return putFileCheckpoint(tx.Bucket(bucketSource), tx.Bucket(bucketSourceFileIndex), tx.Bucket(bucketStreamIndex), checkpoint, raw)
	})
}

func TestCheckpointPersistsAndTargetIsBound(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target-a", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	writerID := db.WriterID()
	want := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 42, Revision: 1}
	if err := putFileCheckpointForTest(db, want); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dir, "target-a", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if db.WriterID() != writerID {
		t.Fatalf("writer ID changed: %q != %q", db.WriterID(), writerID)
	}
	got, found, err := db.GetFileCheckpoint("stream", "/logs/0.log")
	if err != nil || !found || got.Offset != want.Offset {
		t.Fatalf("checkpoint = %+v, found=%v, err=%v", got, found, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(dir, "target-b", 1<<20); err == nil {
		t.Fatal("expected target mismatch")
	}
}

func TestStreamKindBindingPersistsMigratesAndIsRemovedWithStreamState(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	first := api.StreamRef{ID: "source/first", Kind: "first-kind"}
	if err := db.BindStreamKind(first); err != nil {
		t.Fatal(err)
	}
	if err := db.PutSinkStream("file", SinkStream{SinkName: "file", StreamRef: "container-logs/legacy"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dir, "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, streamRef := range []api.StreamRef{
		{ID: first.ID, Kind: "second-kind"},
		{ID: "container-logs/legacy", Kind: "second-kind"},
	} {
		if err := db.BindStreamKind(streamRef); err == nil || !strings.Contains(err.Error(), "changed record kind") {
			t.Fatalf("BindStreamKind(%+v) error = %v", streamRef, err)
		}
	}
	if err := db.DeleteStream(first.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.BindStreamKind(api.StreamRef{ID: first.ID, Kind: "second-kind"}); err != nil {
		t.Fatalf("BindStreamKind() after DeleteStream: %v", err)
	}
}

func TestStreamKindBindingRejectsInvalidReferences(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, streamRef := range []api.StreamRef{
		{ID: string([]byte{0xff}), Kind: "kind"},
		{ID: "source/stream", Kind: api.RecordKind(string([]byte{0xff}))},
		{ID: strings.Repeat("x", bolt.MaxKeySize+1), Kind: "kind"},
	} {
		if err := db.BindStreamKind(streamRef); err == nil {
			t.Fatalf("BindStreamKind(%q, %q) accepted an invalid reference", streamRef.ID, streamRef.Kind)
		}
	}
}

func TestValidateEnabledSourcesRejectsOrphanedStreamState(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := db.ValidateEnabledSources([]string{"new-source"}); err != nil {
		t.Fatalf("ValidateEnabledSources() without state: %v", err)
	}
	streamRef := api.StreamRef{ID: "old-source/stream", Kind: "kind"}
	if err := db.BindStreamKind(streamRef); err != nil {
		t.Fatal(err)
	}
	if err := db.ValidateEnabledSources([]string{"new-source", "old-source"}); err != nil {
		t.Fatalf("ValidateEnabledSources() with owning Source: %v", err)
	}
	if err := db.ValidateEnabledSources([]string{"new-source"}); err == nil || !strings.Contains(err.Error(), "old-source") {
		t.Fatalf("ValidateEnabledSources() with disabled owner error=%v", err)
	}
	if err := db.DeleteStream(streamRef.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.ValidateEnabledSources([]string{"new-source"}); err != nil {
		t.Fatalf("ValidateEnabledSources() after cleanup: %v", err)
	}
}

func TestValidateEnabledSourcesRejectsOrphanedPrivateState(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	oldSource, err := db.SourceState("old-source")
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("global-checkpoint")
	if err := oldSource.Update(func(tx SourceStateWriter) error {
		return tx.Put(key, []byte("checkpoint"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.ValidateEnabledSources([]string{"new-source", "old-source"}); err != nil {
		t.Fatalf("ValidateEnabledSources() with private-state owner: %v", err)
	}
	if err := db.ValidateEnabledSources([]string{"new-source"}); err == nil || !strings.Contains(err.Error(), "old-source") {
		t.Fatalf("ValidateEnabledSources() with disabled private-state owner error=%v", err)
	}
	if err := oldSource.Update(func(tx SourceStateWriter) error { return tx.Delete(key) }); err != nil {
		t.Fatal(err)
	}
	if err := db.ValidateEnabledSources([]string{"new-source"}); err != nil {
		t.Fatalf("ValidateEnabledSources() after private-state cleanup: %v", err)
	}
}

func TestCommitSourcePersistsCursorAndOutcomeTogether(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stream := SourceStream{StreamRef: "stream", Resource: validFrozenResource("uid"), Revision: 1, HadDrops: true, LossReasons: []string{"malformed-cri"}, Drops: []SourceDropRecord{{ID: "drop", FileID: "file", Path: "/logs/0.log", FromOffset: 0, ToOffset: 4, Reason: "malformed-cri"}}}
	checkpoint := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 4, Revision: 1}
	if err := db.CommitSource([]FileCheckpoint{checkpoint}, stream); err != nil {
		t.Fatal(err)
	}
	gotCheckpoint, found, err := db.GetFileCheckpoint("stream", "/logs/0.log")
	if err != nil || !found || gotCheckpoint.Offset != 4 {
		t.Fatalf("checkpoint=%+v found=%v err=%v", gotCheckpoint, found, err)
	}
	gotStream, found, err := db.GetSourceStream("stream")
	if err != nil || !found || !gotStream.HadDrops || len(gotStream.Drops) != 1 {
		t.Fatalf("stream=%+v found=%v err=%v", gotStream, found, err)
	}
	files, err := db.ListFileCheckpoints("stream")
	if err != nil || len(files) != 1 {
		t.Fatalf("files=%+v err=%v", files, err)
	}
	streams, err := db.ListSourceStreams()
	if err != nil || len(streams) != 1 {
		t.Fatalf("streams=%+v err=%v", streams, err)
	}
}

func TestOpenRejectsCorruptCheckpointHashLength(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", HashBytes: maxCheckpointHashBytes + 1, Revision: 1}
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketSource).Put(stateKey(checkpoint.StreamRef, checkpoint.Path), raw)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, "target", 1<<20); err == nil || !strings.Contains(err.Error(), "hash_bytes") {
		t.Fatalf("Open() error=%v, want corrupt hash_bytes error", err)
	}
}

func TestSourceFileIndexTracksRenames(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stream := SourceStream{StreamRef: "stream", Resource: validFrozenResource("uid"), Revision: 1}
	old := FileCheckpoint{StreamRef: stream.StreamRef, FileID: "file", Path: "/logs/0.log", Offset: 10, ObservedSize: 10, Revision: 1}
	if err := db.CommitSource([]FileCheckpoint{old}, stream); err != nil {
		t.Fatal(err)
	}
	latest := old
	latest.Path = "/logs/0.log.20260724"
	latest.Offset = 30
	latest.ObservedSize = 30
	latest.Revision = 2
	stream.Revision = 2
	stream.AcknowledgedRevision = 1
	if err := db.CommitSource([]FileCheckpoint{latest}, stream); err != nil {
		t.Fatal(err)
	}
	if _, found, err := db.GetFileCheckpoint(stream.StreamRef, old.Path); err != nil || found {
		t.Fatalf("stale checkpoint found=%v err=%v", found, err)
	}
	if err := db.db.View(func(tx *bolt.Tx) error {
		index := tx.Bucket(bucketSourceFileIndex)
		got := index.Get(sourceFileIndexKey(stream.StreamRef, latest.FileID))
		if !bytes.Equal(got, stateKey(stream.StreamRef, latest.Path)) {
			t.Fatalf("index value=%q", got)
		}
		count := 0
		if err := index.ForEach(func(_, _ []byte) error {
			count++
			return nil
		}); err != nil {
			return err
		}
		if count != 1 {
			t.Fatalf("index retained %d entries, want 1", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteStream(stream.StreamRef); err != nil {
		t.Fatal(err)
	}
	if err := db.db.View(func(tx *bolt.Tx) error {
		if got := tx.Bucket(bucketSourceFileIndex).Get(sourceFileIndexKey(stream.StreamRef, latest.FileID)); got != nil {
			t.Fatalf("deleted stream retained index value %q", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOpenRejectsNonCanonicalSourceCheckpointKey(t *testing.T) {
	for _, test := range []struct {
		name   string
		fileID string
		want   string
	}{
		{name: "indexed checkpoint", fileID: "file", want: "non-canonical key"},
		{name: "checkpoint without file ID", want: "file_id"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := Open(dir, "target", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			checkpoint := FileCheckpoint{StreamRef: "stream", FileID: test.fileID, Path: "/logs/0.log", Revision: 1}
			raw, err := json.Marshal(checkpoint)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.db.Update(func(tx *bolt.Tx) error {
				return tx.Bucket(bucketSource).Put(stateKey(checkpoint.StreamRef, "/wrong/path"), raw)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir, "target", 1<<20); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Open() error=%v", err)
			}
		})
	}
}

func TestOpenRejectsSourceFileIndexDrift(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*bolt.Tx, FileCheckpoint) error
		want   string
	}{
		{
			name: "misdirected entry",
			mutate: func(tx *bolt.Tx, checkpoint FileCheckpoint) error {
				return tx.Bucket(bucketSourceFileIndex).Put(sourceFileIndexKey(checkpoint.StreamRef, checkpoint.FileID), []byte("missing"))
			},
			want: "does not match checkpoint",
		},
		{
			name: "orphan entry",
			mutate: func(tx *bolt.Tx, _ FileCheckpoint) error {
				return tx.Bucket(bucketSourceFileIndex).Put(stateKey("orphan", "file"), []byte("missing"))
			},
			want: "has no checkpoint",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := Open(dir, "target", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			checkpoint := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Revision: 1}
			stream := SourceStream{StreamRef: checkpoint.StreamRef, Resource: validFrozenResource("uid"), Revision: 1}
			if err := db.CommitSource([]FileCheckpoint{checkpoint}, stream); err != nil {
				t.Fatal(err)
			}
			if err := db.db.Update(func(tx *bolt.Tx) error { return test.mutate(tx, checkpoint) }); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir, "target", 1<<20); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Open() error=%v, want %q", err, test.want)
			}
		})
	}
}

func TestFileCheckpointRejectsMisdirectedSourceFileIndex(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	original := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 10, Revision: 1}
	unrelated := FileCheckpoint{StreamRef: "other-stream", FileID: "other-file", Path: "/logs/other.log", Offset: 20, Revision: 1}
	if err := putFileCheckpointForTest(db, original); err != nil {
		t.Fatal(err)
	}
	if err := putFileCheckpointForTest(db, unrelated); err != nil {
		t.Fatal(err)
	}
	if err := db.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketSourceFileIndex).Put(
			sourceFileIndexKey(original.StreamRef, original.FileID),
			stateKey(unrelated.StreamRef, unrelated.Path),
		)
	}); err != nil {
		t.Fatal(err)
	}

	renamed := original
	renamed.Path = "/logs/0.log.1"
	renamed.Offset = 30
	renamed.Revision = 2
	if err := putFileCheckpointForTest(db, renamed); err == nil || !strings.Contains(err.Error(), "source file index") {
		t.Fatalf("file checkpoint write error=%v, want invalid source file index error", err)
	}
	if got, found, err := db.GetFileCheckpoint(unrelated.StreamRef, unrelated.Path); err != nil || !found || got != unrelated {
		t.Fatalf("unrelated checkpoint=%+v found=%v err=%v, want %+v", got, found, err, unrelated)
	}
	if got, found, err := db.GetFileCheckpoint(original.StreamRef, original.Path); err != nil || !found || got != original {
		t.Fatalf("original checkpoint=%+v found=%v err=%v, want %+v", got, found, err, original)
	}
	if _, found, err := db.GetFileCheckpoint(renamed.StreamRef, renamed.Path); err != nil || found {
		t.Fatalf("renamed checkpoint found=%v err=%v, want transaction rollback", found, err)
	}
}

func TestFileCheckpointRejectsSourceFileIndexToNonCheckpoint(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	original := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 10, Revision: 1}
	unrelated := SourceStream{StreamRef: "unrelated-stream", Resource: validFrozenResource("uid"), Revision: 1}
	if err := putFileCheckpointForTest(db, original); err != nil {
		t.Fatal(err)
	}
	if err := db.PutSourceStream(unrelated); err != nil {
		t.Fatal(err)
	}
	if err := db.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketSourceFileIndex).Put(
			sourceFileIndexKey(original.StreamRef, original.FileID),
			stateKey("stream", unrelated.StreamRef),
		)
	}); err != nil {
		t.Fatal(err)
	}

	renamed := original
	renamed.Path = "/logs/0.log.1"
	renamed.Offset = 30
	renamed.Revision = 2
	if err := putFileCheckpointForTest(db, renamed); err == nil || !strings.Contains(err.Error(), "non-checkpoint") {
		t.Fatalf("file checkpoint write error=%v, want non-checkpoint index target error", err)
	}
	if got, found, err := db.GetSourceStream(unrelated.StreamRef); err != nil || !found || got.StreamRef != unrelated.StreamRef {
		t.Fatalf("unrelated stream=%+v found=%v err=%v, want it preserved", got, found, err)
	}
	if _, found, err := db.GetFileCheckpoint(renamed.StreamRef, renamed.Path); err != nil || found {
		t.Fatalf("renamed checkpoint found=%v err=%v, want transaction rollback", found, err)
	}
}

func TestCommitSourceChoosesSameFileCheckpointRegardlessOfBatchOrder(t *testing.T) {
	older := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 10, ObservedSize: 10, Revision: 1}
	newer := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log.1", Offset: 20, ObservedSize: 20, Revision: 2}
	stream := SourceStream{StreamRef: "stream", Resource: validFrozenResource("uid"), Revision: 2, AcknowledgedRevision: 1}

	commit := func(t *testing.T, checkpoints []FileCheckpoint) FileCheckpoint {
		t.Helper()
		db, err := Open(t.TempDir(), "target", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.CommitSource(checkpoints, stream); err != nil {
			t.Fatal(err)
		}
		got, err := db.ListFileCheckpoints(stream.StreamRef)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("ListFileCheckpoints()=%+v, want one winner", got)
		}
		return got[0]
	}

	forward := commit(t, []FileCheckpoint{older, newer})
	reverse := commit(t, []FileCheckpoint{newer, older})
	if forward != newer || reverse != newer {
		t.Fatalf("forward=%+v reverse=%+v, want %+v", forward, reverse, newer)
	}
}

func TestFileCheckpointReportsSupersededCandidate(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	newer := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log.1", Offset: 20, ObservedSize: 20, Revision: 2}
	if err := putFileCheckpointForTest(db, newer); err != nil {
		t.Fatal(err)
	}
	for _, older := range []FileCheckpoint{
		{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 10, ObservedSize: 10, Revision: 1},
		{StreamRef: "stream", FileID: "file", Path: newer.Path, Offset: 10, ObservedSize: 10, Revision: 1},
	} {
		if err := putFileCheckpointForTest(db, older); !errors.Is(err, ErrFileCheckpointSuperseded) {
			t.Fatalf("file checkpoint write(%+v) error=%v, want ErrFileCheckpointSuperseded", older, err)
		}
	}
	got, err := db.ListFileCheckpoints("stream")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != newer {
		t.Fatalf("ListFileCheckpoints()=%+v, want only %+v", got, newer)
	}
}

func TestFileCheckpointAllowsSameCursorMetadataRefresh(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	original := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 10, ObservedSize: 30, ModTimeUnixNano: 30, Revision: 1}
	if err := putFileCheckpointForTest(db, original); err != nil {
		t.Fatal(err)
	}
	refreshed := original
	refreshed.ObservedSize = 20
	refreshed.ModTimeUnixNano = 20
	if err := putFileCheckpointForTest(db, refreshed); err != nil {
		t.Fatal(err)
	}
	got, found, err := db.GetFileCheckpoint(refreshed.StreamRef, refreshed.Path)
	if err != nil || !found || got != refreshed {
		t.Fatalf("checkpoint=%+v found=%v err=%v, want %+v", got, found, err, refreshed)
	}
}

func TestStateRejectsEmptyStreamIdentity(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.PutSourceStream(SourceStream{}); err == nil {
		t.Fatal("PutSourceStream() accepted an empty stream_ref")
	}
	if err := db.CommitSource(nil, SourceStream{}); err == nil {
		t.Fatal("CommitSource() accepted an empty stream_ref")
	}
	if err := db.PutSinkStream("file", SinkStream{}); err == nil {
		t.Fatal("PutSinkStream() accepted an empty stream_ref")
	}
}

func TestSinkStreamRejectsInvalidAppendIntent(t *testing.T) {
	validDigest := strings.Repeat("0", sha256.Size*2)
	for _, test := range []struct {
		name   string
		stream SinkStream
	}{
		{name: "position mismatch", stream: SinkStream{StreamRef: "stream", Position: 4, AppendIntent: &AppendIntent{Position: 3, Length: 1, SHA256: validDigest}}},
		{name: "zero length", stream: SinkStream{StreamRef: "stream", AppendIntent: &AppendIntent{Length: 0, SHA256: validDigest}}},
		{name: "negative length", stream: SinkStream{StreamRef: "stream", AppendIntent: &AppendIntent{Length: -1, SHA256: validDigest}}},
		{name: "range overflow", stream: SinkStream{StreamRef: "stream", Position: 1<<63 - 1, AppendIntent: &AppendIntent{Position: 1<<63 - 1, Length: 1, SHA256: validDigest}}},
		{name: "bad digest", stream: SinkStream{StreamRef: "stream", AppendIntent: &AppendIntent{Length: 1, SHA256: "not-a-digest"}}},
		{name: "uppercase digest", stream: SinkStream{StreamRef: "stream", AppendIntent: &AppendIntent{Length: 1, SHA256: strings.Repeat("A", sha256.Size*2)}}},
		{name: "closed generation", stream: SinkStream{StreamRef: "stream", CurrentClosed: true, AppendIntent: &AppendIntent{Length: 1, SHA256: validDigest}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := Open(t.TempDir(), "target", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.PutSinkStream("oss", test.stream); err == nil {
				t.Fatalf("PutSinkStream() accepted invalid stream %+v", test.stream)
			}
		})
	}
}

func TestGetAndOpenRejectCorruptAppendIntent(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	stream := SinkStream{SinkName: "oss", StreamRef: "stream", Position: 4, AppendIntent: &AppendIntent{Position: 3, Length: 1, SHA256: strings.Repeat("0", sha256.Size*2)}}
	raw, err := json.Marshal(stream)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketSink).Put(stateKey("oss", stream.StreamRef), raw)
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := db.GetSinkStream("oss", stream.StreamRef); err == nil || !found {
		t.Fatalf("GetSinkStream() found=%v error=%v", found, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, "target", 1<<20); err == nil || !strings.Contains(err.Error(), "append intent") {
		t.Fatalf("Open() error=%v", err)
	}
}

func TestSourceStreamRejectsOutcomeThatCouldReportFalseComplete(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stream := SourceStream{
		StreamRef: "stream",
		Resource:  validFrozenResource("uid"),
		Revision:  1,
		Gaps:      []GapRecord{{ID: "gap", Path: "/logs/0.log", Reason: "file-reclaimed"}},
	}
	if err := db.PutSourceStream(stream); err == nil || !strings.Contains(err.Error(), "had_source_gaps") {
		t.Fatalf("PutSourceStream() error=%v", err)
	}
}

func TestSourceStreamRejectsImpossibleRecoveryState(t *testing.T) {
	end := int64(10)
	for _, test := range []struct {
		name   string
		stream SourceStream
		want   string
	}{
		{name: "skipped revision", stream: SourceStream{StreamRef: "stream", Resource: validFrozenResource("uid"), Revision: 2}, want: "not contiguous"},
		{name: "missing resource", stream: SourceStream{StreamRef: "stream", Revision: 1}, want: "resource identity"},
		{name: "resolved coverage gap", stream: SourceStream{StreamRef: "stream", Resource: validFrozenResource("uid"), Revision: 1, Gaps: []GapRecord{{ID: "gap", Path: "/logs", Reason: "watch-discontinuity", Coverage: true, Resolved: true}}, LossReasons: []string{}}, want: "coverage gap"},
		{name: "resolved gap without fingerprint", stream: SourceStream{StreamRef: "stream", Resource: validFrozenResource("uid"), Revision: 1, Gaps: []GapRecord{{ID: "gap", FileID: "file", Path: "/logs/0.log", Reason: "file-reclaimed", ToOffset: &end, RepairOffset: &end, Resolved: true}}, LossReasons: []string{}}, want: "repair evidence"},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := Open(t.TempDir(), "target", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.PutSourceStream(test.stream); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("PutSourceStream() error=%v want substring %q", err, test.want)
			}
		})
	}
}

func TestFinalizeIntentRequiresCanonicalCoverageAndTarget(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	boundary := time.Date(2026, 7, 23, 9, 58, 0, 0, time.UTC)
	valid := FinalizeIntent{FinalizeID: "finalize", TargetID: "target", StreamRef: "stream", Revision: 1, CoverageStartedAt: boundary, FinalizedAt: boundary.Add(time.Minute)}
	if err := db.PutFinalizeIntent(valid); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*FinalizeIntent){
		func(intent *FinalizeIntent) { intent.CoverageStartedAt = time.Time{} },
		func(intent *FinalizeIntent) { intent.CoverageStartedAt = intent.CoverageStartedAt.Add(time.Nanosecond) },
		func(intent *FinalizeIntent) { intent.FinalizedAt = intent.FinalizedAt.Add(time.Nanosecond) },
		func(intent *FinalizeIntent) { intent.TargetID = "other" },
	} {
		candidate := valid
		candidate.Revision++
		mutate(&candidate)
		if err := db.PutFinalizeIntent(candidate); err == nil {
			t.Fatalf("PutFinalizeIntent() accepted invalid intent %+v", candidate)
		}
	}
}

func TestOpenRejectsSinkStreamUnderNonCanonicalKey(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	stream := SinkStream{SinkName: "oss", StreamRef: "stream"}
	raw, err := json.Marshal(stream)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketSink).Put(stateKey("file", stream.StreamRef), raw)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, "target", 1<<20); err == nil || !strings.Contains(err.Error(), "non-canonical key") {
		t.Fatalf("Open() error=%v", err)
	}
}

func TestCommitSourceRollsBackWhenCheckpointIsSuperseded(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	newer := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log.1", Offset: 20, ObservedSize: 20, Revision: 2}
	if err := putFileCheckpointForTest(db, newer); err != nil {
		t.Fatal(err)
	}
	older := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 10, ObservedSize: 10, Revision: 1}
	stream := SourceStream{StreamRef: "stream", Resource: validFrozenResource("uid"), Revision: 1, HadDrops: true, LossReasons: []string{"test-drop"}, Drops: []SourceDropRecord{{ID: "drop", FileID: "file", Path: older.Path, FromOffset: 0, ToOffset: 1, Reason: "test-drop"}}}
	if err := db.CommitSource([]FileCheckpoint{older}, stream); !errors.Is(err, ErrFileCheckpointSuperseded) {
		t.Fatalf("CommitSource() error=%v, want ErrFileCheckpointSuperseded", err)
	}
	if _, found, err := db.GetSourceStream(stream.StreamRef); err != nil || found {
		t.Fatalf("GetSourceStream() found=%v err=%v, want transaction rollback", found, err)
	}
	got, err := db.ListFileCheckpoints(stream.StreamRef)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != newer {
		t.Fatalf("ListFileCheckpoints()=%+v, want only %+v", got, newer)
	}
}

func TestStateMaxSizeUsesBoltAllocator(t *testing.T) {
	dir := t.TempDir()
	const maxBytes = 1 << 20
	db, err := Open(dir, "target", maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	largeReason := strings.Repeat("x", 2*maxBytes)
	err = db.PutSourceStream(SourceStream{
		StreamRef:     "stream",
		Resource:      validFrozenResource("pod"),
		Revision:      1,
		HadSourceGaps: true,
		LossReasons:   []string{largeReason},
		Gaps:          []GapRecord{{ID: "gap", Path: "/logs", Reason: largeReason, Coverage: true}},
	})
	if !errors.Is(err, berrors.ErrMaxSizeReached) {
		t.Fatalf("PutSourceStream() error=%v, want ErrMaxSizeReached", err)
	}
	info, err := os.Stat(db.db.Path())
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > maxBytes {
		t.Fatalf("database size=%d exceeds limit=%d", info.Size(), maxBytes)
	}
}

func TestStateMaxSizeAllowsReuseFromOversizedExistingFile(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target", 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 32; i++ {
		streamRef := fmt.Sprintf("stream-%d", i)
		largeReason := strings.Repeat("x", 32<<10)
		if err := db.PutSourceStream(SourceStream{
			StreamRef:     streamRef,
			Resource:      validFrozenResource(fmt.Sprintf("pod-%d", i)),
			Revision:      1,
			HadSourceGaps: true,
			LossReasons:   []string{largeReason},
			Gaps:          []GapRecord{{ID: "gap", Path: "/logs", Reason: largeReason, Coverage: true}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 32; i++ {
		if err := db.DeleteStream(fmt.Sprintf("stream-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	path := db.db.Path()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	limit := info.Size() - int64(os.Getpagesize())
	if limit <= 0 {
		t.Fatalf("unexpected database size %d", info.Size())
	}
	db, err = Open(dir, "target", limit)
	if err != nil {
		t.Fatalf("Open() rejected an existing file with reusable pages: %v", err)
	}
	defer db.Close()
	if err := db.PutSourceStream(SourceStream{StreamRef: "reused", Resource: validFrozenResource("pod"), Revision: 1}); err != nil {
		t.Fatalf("small write did not reuse free pages: %v", err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	largeReason := strings.Repeat("x", int(2*info.Size()))
	err = db.PutSourceStream(SourceStream{
		StreamRef:     "too-large",
		Resource:      validFrozenResource("pod"),
		Revision:      1,
		HadSourceGaps: true,
		LossReasons:   []string{largeReason},
		Gaps:          []GapRecord{{ID: "gap", Path: "/logs", Reason: largeReason, Coverage: true}},
	})
	if !errors.Is(err, berrors.ErrMaxSizeReached) {
		t.Fatalf("large write error=%v, want ErrMaxSizeReached", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("database grew from %d to %d after ErrMaxSizeReached", before.Size(), after.Size())
	}
}

func validFrozenResource(podUID string) FrozenResource {
	return FrozenResource{
		SandboxID:    "sandbox-" + podUID,
		ClusterName:  "cluster",
		Namespace:    "namespace",
		PodName:      "pod-" + podUID,
		PodUID:       podUID,
		NodeName:     "node",
		Container:    "sandbox",
		LogDirectory: "/var/log/pods/" + podUID + "/sandbox",
	}
}

type shadowModel struct {
	streamKinds     map[string]api.RecordKind
	sourceStreams   map[string]SourceStream
	fileCheckpoints map[string]map[string]FileCheckpoint
	sinkStreams     map[string]map[string]SinkStream
	finalizeIntents map[string]map[uint64]FinalizeIntent
}

func (m *shadowModel) applyCommitSource(checkpoints []FileCheckpoint, stream SourceStream) error {
	trial := make(map[string]map[string]FileCheckpoint, len(m.fileCheckpoints))
	for s, byPath := range m.fileCheckpoints {
		cp := make(map[string]FileCheckpoint, len(byPath))
		maps.Copy(cp, byPath)
		trial[s] = cp
	}
	for _, cp := range normalizeFileCheckpoints(checkpoints) {
		if trial[cp.StreamRef] == nil {
			trial[cp.StreamRef] = make(map[string]FileCheckpoint)
		}
		byPath := trial[cp.StreamRef]
		for path, existing := range byPath {
			if existing.FileID != cp.FileID {
				continue
			}
			if (path == cp.Path && checkpointCursorRegresses(cp, existing)) || (path != cp.Path && !preferCheckpoint(cp, existing)) {
				return ErrFileCheckpointSuperseded
			}
			if path != cp.Path {
				delete(byPath, path)
			}
			break
		}
		byPath[cp.Path] = cp
	}
	m.fileCheckpoints = trial
	m.sourceStreams[stream.StreamRef] = stream
	return nil
}

func assertShadowEquivalence(t *testing.T, step int, db *DB, shadow *shadowModel, streams, sinks []string) {
	t.Helper()
	if err := db.db.View(func(tx *bolt.Tx) error {
		if err := validateSourceFileIndex(tx); err != nil {
			return err
		}
		return validateStreamIndex(tx)
	}); err != nil {
		t.Fatalf("step %d: index validation: %v", step, err)
	}
	if got, err := db.ListSourceStreams(); err != nil || len(got) != len(shadow.sourceStreams) {
		t.Fatalf("step %d: ListSourceStreams len=%d err=%v, want %d", step, len(got), err, len(shadow.sourceStreams))
	}
	for _, s := range streams {
		gotSS, found, err := db.GetSourceStream(s)
		wantSS, wantFound := shadow.sourceStreams[s]
		if err != nil || found != wantFound || (found && gotSS.Revision != wantSS.Revision) {
			t.Fatalf("step %d: GetSourceStream(%q)=(%+v,%v,%v), want (%+v,%v)", step, s, gotSS, found, err, wantSS, wantFound)
		}
		gotCPs, err := db.ListFileCheckpoints(s)
		if err != nil || len(gotCPs) != len(shadow.fileCheckpoints[s]) {
			t.Fatalf("step %d: ListFileCheckpoints(%q)=(%+v,%v), want %+v", step, s, gotCPs, err, shadow.fileCheckpoints[s])
		}
		for _, cp := range gotCPs {
			if wantCP, ok := shadow.fileCheckpoints[s][cp.Path]; !ok || cp != wantCP {
				t.Fatalf("step %d: checkpoint %q/%q=%+v, want %+v", step, s, cp.Path, cp, wantCP)
			}
		}
		for _, sink := range sinks {
			gotSink, sFound, err := db.GetSinkStream(sink, s)
			wantSink, wFound := shadow.sinkStreams[sink][s]
			if err != nil || sFound != wFound || (sFound && gotSink.Position != wantSink.Position) {
				t.Fatalf("step %d: GetSinkStream(%q,%q)=(%+v,%v,%v), want (%+v,%v)", step, sink, s, gotSink, sFound, err, wantSink, wFound)
			}
		}
		for rev := uint64(1); rev <= 3; rev++ {
			gotFI, fFound, err := db.GetFinalizeIntent(s, rev)
			wantFI, wFound := shadow.finalizeIntents[s][rev]
			if err != nil || fFound != wFound || (fFound && gotFI.FinalizeID != wantFI.FinalizeID) {
				t.Fatalf("step %d: GetFinalizeIntent(%q,%d)=(%+v,%v,%v), want (%+v,%v)", step, s, rev, gotFI, fFound, err, wantFI, wFound)
			}
		}
	}
}

func TestStreamIndexStateMachineEquivalence(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "dst-target", 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	db.db.NoSync = true
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()

	specs := []struct {
		id   string
		kind api.RecordKind
	}{
		{"container-logs/pod-0", api.RecordKindContainerLog},
		{"container-logs/pod-00", api.RecordKindContainerLog},
		{"container-logs/pod-0:colon", api.RecordKindContainerLog},
		{"container-logs/pod-\x00-nul", api.RecordKindContainerLog},
		{"14:container-logs/prefix-trap", api.RecordKindContainerLog},
		{"syscalls/pod-1/box", api.RecordKindSyscall},
		{"vm-console/uid-2", api.RecordKindVMConsole},
	}
	streams := make([]string, len(specs))
	for i, sp := range specs {
		streams[i] = sp.id
	}
	sinks := []string{"file", "oss"}
	fileIDs, paths := []string{"fid-a", "fid-b", "fid-c"}, []string{"/logs/0.log", "/logs/0.log.1", "/logs/1.log"}
	allKinds := []api.RecordKind{api.RecordKindContainerLog, api.RecordKindSyscall, api.RecordKindVMConsole}
	boundary := time.Date(2026, 7, 23, 12, 0, 0, 0, time.UTC)

	shadow := &shadowModel{
		streamKinds:     make(map[string]api.RecordKind),
		sourceStreams:   make(map[string]SourceStream),
		fileCheckpoints: make(map[string]map[string]FileCheckpoint),
		sinkStreams:     map[string]map[string]SinkStream{"file": {}, "oss": {}},
		finalizeIntents: make(map[string]map[uint64]FinalizeIntent),
	}
	rng := rand.New(rand.NewPCG(0x5eed1234, 0x9abcdef0))
	superseded, backfills := 0, 0

	for step := 1; step <= 300; step++ {
		sp := specs[rng.IntN(len(specs))]
		s, op := sp.id, rng.IntN(100)
		if sp.kind != api.RecordKindContainerLog && op >= 12 && op < 60 {
			op = 65
		}
		switch {
		case op < 12:
			cand := sp.kind
			if _, bound := shadow.streamKinds[s]; bound && rng.IntN(3) == 0 {
				cand = allKinds[(slices.Index(allKinds, sp.kind)+1)%len(allKinds)]
			}
			err := db.BindStreamKind(api.StreamRef{ID: s, Kind: cand})
			if existing, ok := shadow.streamKinds[s]; ok && (existing == cand) != (err == nil) {
				t.Fatalf("step %d: BindStreamKind(%q, %q) existing=%q err=%v", step, s, cand, existing, err)
			} else if !ok {
				if err != nil {
					t.Fatal(err)
				}
				shadow.streamKinds[s] = cand
			}
		case op < 25:
			rev := uint64(1 + rng.IntN(3))
			ss := SourceStream{StreamRef: s, Resource: validFrozenResource("u"), CoverageStartedAt: boundary, InitialScanComplete: true, MonitoringEpoch: "dst-epoch", Revision: rev, AcknowledgedRevision: rev - 1}
			if err := db.PutSourceStream(ss); err != nil {
				t.Fatal(err)
			}
			shadow.sourceStreams[s] = ss
		case op < 60:
			rev := uint64(1 + rng.IntN(3))
			ss := SourceStream{StreamRef: s, Resource: validFrozenResource("u"), CoverageStartedAt: boundary, InitialScanComplete: true, MonitoringEpoch: "dst-epoch", Revision: rev, AcknowledgedRevision: rev - 1}
			cps := make([]FileCheckpoint, 1+rng.IntN(3))
			for j := range cps {
				off := int64(rng.IntN(500))
				cps[j] = FileCheckpoint{StreamRef: s, FileID: fileIDs[rng.IntN(len(fileIDs))], Path: paths[rng.IntN(len(paths))], Offset: off, ObservedSize: off + 10, ModTimeUnixNano: int64(step*10 + j), Revision: uint64(1 + rng.IntN(3))}
			}
			wantErr, gotErr := shadow.applyCommitSource(cps, ss), db.CommitSource(cps, ss)
			if (wantErr != nil) != (gotErr != nil) || (wantErr != nil && !errors.Is(gotErr, ErrFileCheckpointSuperseded)) {
				t.Fatalf("step %d: CommitSource err=%v, want=%v", step, gotErr, wantErr)
			}
			if wantErr != nil {
				superseded++
			}
		case op < 75:
			if sp.kind != api.RecordKindContainerLog {
				if err := db.BindStreamKind(api.StreamRef{ID: s, Kind: sp.kind}); err != nil {
					t.Fatal(err)
				}
				shadow.streamKinds[s] = sp.kind
			}
			sink := sinks[rng.IntN(len(sinks))]
			ss := SinkStream{SinkName: sink, StreamRef: s, Generation: uint64(rng.IntN(4)), Position: int64(step * 16), ObjectKey: "obj"}
			if err := db.PutSinkStream(sink, ss); err != nil {
				t.Fatal(err)
			}
			shadow.sinkStreams[sink][s] = ss
		case op < 88:
			rev := uint64(1 + rng.IntN(3))
			res := api.Resource{SandboxID: "sb", ClusterName: "c", Namespace: "n", PodName: "p", PodUID: "u", NodeName: "nd", Container: "b"}
			out, tok := api.SourceOutcome{}, api.EndToken{ID: fmt.Sprintf("e-%d", step), Source: "src", StreamRef: api.StreamRef{ID: s, Kind: sp.kind}}
			intent := FinalizeIntent{FinalizeID: fmt.Sprintf("fin-%d", step), TargetID: "dst-target", StreamRef: s, StreamKind: sp.kind, Revision: rev, CoverageStartedAt: boundary, FinalizedAt: boundary.Add(time.Minute), Resource: &res, Outcome: &out, EndToken: &tok, SinkDone: true}
			if err := db.PutFinalizeIntent(intent); err != nil {
				t.Fatal(err)
			}
			shadow.streamKinds[s] = sp.kind
			if shadow.finalizeIntents[s] == nil {
				shadow.finalizeIntents[s] = make(map[uint64]FinalizeIntent)
			}
			shadow.finalizeIntents[s][rev] = intent
		default:
			if err := db.DeleteStream(s); err != nil {
				t.Fatal(err)
			}
			delete(shadow.streamKinds, s)
			delete(shadow.sourceStreams, s)
			delete(shadow.fileCheckpoints, s)
			delete(shadow.finalizeIntents, s)
			for _, byStream := range shadow.sinkStreams {
				delete(byStream, s)
			}
		}

		if step%100 == 0 {
			dbPath := db.db.Path()
			_ = db.Close()
			db = nil
			rawBolt, err := bolt.Open(dbPath, 0o600, &bolt.Options{Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			if err := rawBolt.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket(bucketStreamIndex) }); err != nil {
				_ = rawBolt.Close()
				t.Fatal(err)
			}
			_ = rawBolt.Close()
			for st := range shadow.sourceStreams {
				shadow.streamKinds[st] = api.RecordKindContainerLog
			}
			for _, byStream := range shadow.sinkStreams {
				for st := range byStream {
					if _, ok := shadow.streamKinds[st]; !ok {
						shadow.streamKinds[st] = api.RecordKindContainerLog
					}
				}
			}
			if db, err = Open(dir, "dst-target", 32<<20); err != nil {
				t.Fatalf("step %d: Open backfill failed: %v", step, err)
			}
			db.db.NoSync = true
			backfills++
		}
		assertShadowEquivalence(t, step, db, shadow, streams, sinks)
	}
	if superseded == 0 || backfills != 3 {
		t.Fatalf("insufficient transition coverage: superseded=%d backfills=%d", superseded, backfills)
	}
}

func wantCheckpointSyncs(dir string) []string {
	var paths []string
	for {
		paths = append(paths, dir)
		parent := filepath.Dir(dir)
		if parent == dir {
			return paths
		}
		dir = parent
	}
}

func TestOpenSyncsAncestorsAfterCrashBeforeMarker(t *testing.T) {
	// The previous process created the directories but crashed before writing the marker.
	dir := filepath.Join(t.TempDir(), "parent", "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var synced []string
	db, err := openWithSync(dir, "target", 1<<20, func(path string) error {
		synced = append(synced, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if want := wantCheckpointSyncs(dir); !slices.Equal(synced, want) {
		t.Fatalf("synced dirs = %v, want %v", synced, want)
	}
}

func TestOpenSyncsCreatedDirectoriesAndCheckpointCreation(t *testing.T) {
	root := t.TempDir()
	nestedDir := filepath.Join(root, "parent-a", "state-dir")
	var synced []string
	recordSync := func(path string) error {
		synced = append(synced, path)
		return nil
	}
	db, err := openWithSync(nestedDir, "target", 1<<20, recordSync)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	want := slices.Concat([]string{root, filepath.Join(root, "parent-a"), nestedDir}, wantCheckpointSyncs(nestedDir))
	if !slices.Equal(synced, want) {
		t.Fatalf("synced dirs = %v, want %v", synced, want)
	}

	synced = nil
	db, err = openWithSync(nestedDir, "target", 1<<20, recordSync)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if len(synced) != 0 {
		t.Fatalf("reopen synced dirs = %v, want empty", synced)
	}

	for _, ignoredErr := range []error{syscall.EINVAL, syscall.ENOTSUP} {
		calls := 0
		db, err := openWithSync(filepath.Join(t.TempDir(), "state"), "target", 1<<20, func(string) error {
			calls++
			if calls == 1 {
				return syscall.EINTR
			}
			return ignoredErr
		})
		if err != nil || calls < 2 {
			t.Fatalf("openWithSync(%v) err=%v calls=%d", ignoredErr, err, calls)
		}
		_ = db.Close()
	}

	if _, err := openWithSync(filepath.Join(t.TempDir(), "missing"), "target", 1<<20, func(string) error {
		return syscall.EIO
	}); !errors.Is(err, syscall.EIO) {
		t.Fatalf("openWithSync(mkdir EIO) error = %v, want EIO", err)
	}

	// Transient mid-chain parent sync failure cleans up created dirs and re-syncs all ancestors on retry.
	retryRoot := t.TempDir()
	retryParent := filepath.Join(retryRoot, "parent-retry")
	retryNested := filepath.Join(retryParent, "state-dir")
	failParentOnce := true
	var retrySynced []string
	retrySyncFn := func(p string) error {
		if failParentOnce && p == retryParent {
			failParentOnce = false
			return syscall.EIO
		}
		retrySynced = append(retrySynced, p)
		return nil
	}
	if _, err := openWithSync(retryNested, "target", 1<<20, retrySyncFn); !errors.Is(err, syscall.EIO) {
		t.Fatalf("openWithSync(transient parent EIO) err = %v, want EIO", err)
	}
	retrySynced = nil
	db, err = openWithSync(retryNested, "target", 1<<20, retrySyncFn)
	if err != nil {
		t.Fatalf("retry after transient parent EIO failed: %v", err)
	}
	_ = db.Close()
	want = slices.Concat([]string{retryRoot, retryParent, retryNested}, wantCheckpointSyncs(retryNested))
	if !slices.Equal(retrySynced, want) {
		t.Fatalf("retry synced dirs = %v, want %v", retrySynced, want)
	}

	// Crash-leftover directories with pendingDirSyncMarker also re-sync ancestors on retry.
	crashRoot := t.TempDir()
	crashParent := filepath.Join(crashRoot, "parent-crash")
	crashNested := filepath.Join(crashParent, "state-dir")
	if err := os.MkdirAll(crashNested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crashNested, pendingDirSyncMarker), []byte(crashRoot+"\n"+crashParent+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var crashSynced []string
	db, err = openWithSync(crashNested, "target", 1<<20, func(p string) error {
		crashSynced = append(crashSynced, p)
		return nil
	})
	if err != nil {
		t.Fatalf("openWithSync(crash marker recovery) failed: %v", err)
	}
	_ = db.Close()
	want = slices.Concat([]string{crashRoot, crashParent, crashNested}, wantCheckpointSyncs(crashNested))
	if !slices.Equal(crashSynced, want) {
		t.Fatalf("crash recovery synced dirs = %v, want %v", crashSynced, want)
	}

	existingDir := t.TempDir()
	failPostCreate, postCreateSyncs := true, 0
	syncFn := func(path string) error {
		if path != existingDir {
			return nil
		}
		postCreateSyncs++
		if failPostCreate {
			return syscall.EIO
		}
		return nil
	}
	if _, err := openWithSync(existingDir, "target", 1<<20, syncFn); !errors.Is(err, syscall.EIO) || postCreateSyncs != 1 {
		t.Fatalf("post-create EIO err=%v syncs=%d", err, postCreateSyncs)
	}
	failPostCreate = false
	db, err = openWithSync(existingDir, "target", 1<<20, syncFn)
	if err != nil || postCreateSyncs != 2 {
		t.Fatalf("retry openWithSync err=%v syncs=%d", err, postCreateSyncs)
	}
	_ = db.Close()

	fileAsDir := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(fileAsDir, "target", 1<<20); err == nil {
		t.Fatal("Open(fileAsDir) unexpectedly succeeded")
	}
	if _, err := Open("", "target", 1<<20); err == nil {
		t.Fatal("Open(empty dir) unexpectedly succeeded")
	}
}

func TestBindStreamKindFastPathSkipsWriteTransaction(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	ref := api.StreamRef{ID: "container-logs/pod-fast/box", Kind: api.RecordKindContainerLog}
	beforeFirst := db.db.Stats()
	if err := db.BindStreamKind(ref); err != nil {
		t.Fatal(err)
	}
	afterFirst := db.db.Stats()
	if afterFirst.TxStats.Write == beforeFirst.TxStats.Write {
		t.Fatal("initial BindStreamKind did not write")
	}
	for i := 0; i < 10; i++ {
		if err := db.BindStreamKind(ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.BindStreamKind(api.StreamRef{ID: ref.ID, Kind: api.RecordKindSyscall}); err == nil || !strings.Contains(err.Error(), "changed record kind") {
		t.Fatalf("BindStreamKind(conflict) error = %v", err)
	}
	if got := db.db.Stats().TxStats.Write; got != afterFirst.TxStats.Write {
		t.Fatalf("fast-path BindStreamKind performed %d unexpected page writes", got-afterFirst.TxStats.Write)
	}
}

func TestOpenReconcilesStreamIndexAfterV1RollbackAndRejectsCorruption(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target", 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	deletedStream, rotatedStream, addedByOldV1 := "container-logs/pod-del/box", "container-logs/pod-rot/box", "container-logs/pod-new/box"
	for _, tc := range []struct {
		s, fid, uid string
		off         int64
	}{
		{deletedStream, "f-del", "pod-del", 10},
		{rotatedStream, "f-rot", "pod-rot", 20},
	} {
		if err := db.CommitSource([]FileCheckpoint{{StreamRef: tc.s, FileID: tc.fid, Path: "/logs/0.log", Offset: tc.off, Revision: 1}}, SourceStream{StreamRef: tc.s, Resource: validFrozenResource(tc.uid), Revision: 1}); err != nil {
			t.Fatal(err)
		}
	}

	if err := db.db.Update(func(tx *bolt.Tx) error {
		src, fidx, sink, kinds := tx.Bucket(bucketSource), tx.Bucket(bucketSourceFileIndex), tx.Bucket(bucketSink), tx.Bucket(bucketStreamKind)
		_ = src.Delete(stateKey(deletedStream, "/logs/0.log"))
		_ = src.Delete(stateKey("stream", deletedStream))
		_ = fidx.Delete(sourceFileIndexKey(deletedStream, "f-del"))
		_ = kinds.Delete([]byte(deletedStream))

		_ = src.Delete(stateKey(rotatedStream, "/logs/0.log"))
		newCP := FileCheckpoint{StreamRef: rotatedStream, FileID: "f-rot", Path: "/logs/0.log.1", Offset: 64, Revision: 2}
		rawRotCP, _ := json.Marshal(newCP)
		newCPKey := stateKey(rotatedStream, newCP.Path)
		if err := src.Put(newCPKey, rawRotCP); err != nil {
			return err
		}
		if err := fidx.Put(sourceFileIndexKey(rotatedStream, "f-rot"), newCPKey); err != nil {
			return err
		}

		addedCP := FileCheckpoint{StreamRef: addedByOldV1, FileID: "f-add", Path: "/logs/0.log", Offset: 128, Revision: 1}
		rawAddCP, _ := json.Marshal(addedCP)
		addCPKey := stateKey(addedByOldV1, addedCP.Path)
		if err := src.Put(addCPKey, rawAddCP); err != nil {
			return err
		}
		if err := fidx.Put(sourceFileIndexKey(addedByOldV1, "f-add"), addCPKey); err != nil {
			return err
		}
		rawAddSS, _ := json.Marshal(SourceStream{StreamRef: addedByOldV1, Resource: validFrozenResource("pod-new"), Revision: 1})
		if err := src.Put(stateKey("stream", addedByOldV1), rawAddSS); err != nil {
			return err
		}
		rawAddSink, _ := json.Marshal(SinkStream{SinkName: "oss", StreamRef: addedByOldV1, Position: 128, ObjectKey: "logs/new"})
		return sink.Put(stateKey("oss", addedByOldV1), rawAddSink)
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	reopened, err := Open(dir, "target", 4<<20)
	if err != nil {
		t.Fatalf("Open() after v1 rollback mutations failed: %v", err)
	}
	if cps, err := reopened.ListFileCheckpoints(deletedStream); err != nil || len(cps) != 0 {
		t.Fatalf("deleted stream checkpoints = %+v, err = %v", cps, err)
	}
	if cps, err := reopened.ListFileCheckpoints(rotatedStream); err != nil || len(cps) != 1 || cps[0].Path != "/logs/0.log.1" || cps[0].Offset != 64 {
		t.Fatalf("rotated stream checkpoints = %+v, err = %v", cps, err)
	}
	if cps, err := reopened.ListFileCheckpoints(addedByOldV1); err != nil || len(cps) != 1 || cps[0].Offset != 128 {
		t.Fatalf("added stream checkpoints = %+v, err = %v", cps, err)
	}
	if err := reopened.DeleteStream(addedByOldV1); err != nil {
		t.Fatal(err)
	}
	if _, found, err := reopened.GetSinkStream("oss", addedByOldV1); err != nil || found {
		t.Fatalf("sink stream after DeleteStream found=%v err=%v", found, err)
	}
	_ = reopened.Close()

	for _, tc := range []struct {
		name   string
		mutate func(*bolt.Tx, FileCheckpoint) error
		want   string
	}{
		{"malformed key", func(tx *bolt.Tx, _ FileCheckpoint) error {
			return tx.Bucket(bucketStreamIndex).Put([]byte("bad-key"), []byte{})
		}, "stream index key"},
		{"non-empty val", func(tx *bolt.Tx, cp FileCheckpoint) error {
			return tx.Bucket(bucketStreamIndex).Put(streamIndexKey(cp.StreamRef, streamIndexTagCheckpoint, stateKey(cp.StreamRef, cp.Path)), []byte("x"))
		}, "unexpected value length"},
		{"nested bucket", func(tx *bolt.Tx, _ FileCheckpoint) error {
			_, err := tx.Bucket(bucketStreamIndex).CreateBucket([]byte("nested"))
			return err
		}, "nested bucket"},
	} {
		cDir := t.TempDir()
		cDB, err := Open(cDir, "target", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		cp := FileCheckpoint{StreamRef: "container-logs/pod/box", FileID: "file", Path: "/logs/0.log", Offset: 8, Revision: 1}
		if err := cDB.CommitSource([]FileCheckpoint{cp}, SourceStream{StreamRef: cp.StreamRef, Resource: validFrozenResource("pod"), Revision: 1}); err != nil {
			t.Fatal(err)
		}
		if err := cDB.db.Update(func(tx *bolt.Tx) error { return tc.mutate(tx, cp) }); err != nil {
			t.Fatal(err)
		}
		_ = cDB.Close()
		if _, err := Open(cDir, "target", 1<<20); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: Open() error = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestStreamPrefixCollisionCheckpointIsolationAndMaxKeySize(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	tricky := []string{
		"container-logs", "container-logs:", "container-logs:c:",
		"14:container-logs", "14:container-logs:", "a\x00b", "a\x00b\x00", ":", "::",
		"container-logs/" + strings.Repeat("a", maxInlineStreamRefBytes-len("container-logs/")),
		"container-logs/" + strings.Repeat("b", bolt.MaxKeySize-len("container-logs/")),
	}
	for i, s := range tricky {
		if err := db.BindStreamKind(api.StreamRef{ID: s, Kind: api.RecordKindContainerLog}); err != nil {
			t.Fatal(err)
		}
		cp := FileCheckpoint{StreamRef: s, FileID: fmt.Sprintf("fid-%d", i), Path: fmt.Sprintf("/logs/%d.log", i), Offset: int64(100 + i), Revision: 1}
		if err := db.CommitSource([]FileCheckpoint{cp}, SourceStream{StreamRef: s, Resource: validFrozenResource("u"), Revision: 1}); err != nil {
			t.Fatalf("CommitSource(idx=%d): %v", i, err)
		}
		if err := db.PutSinkStream("oss", SinkStream{SinkName: "oss", StreamRef: s, Position: 42}); err != nil {
			t.Fatal(err)
		}
	}

	// Strip stream_index and verify backfill handles both prefix-trap and 32 KiB stream IDs.
	dbPath := db.db.Path()
	_ = db.Close()
	rawBolt, err := bolt.Open(dbPath, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := rawBolt.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket(bucketStreamIndex) }); err != nil {
		_ = rawBolt.Close()
		t.Fatal(err)
	}
	_ = rawBolt.Close()

	db, err = Open(dir, "target", 8<<20)
	if err != nil {
		t.Fatalf("Open() after backfill failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	for i := 0; i < len(tricky); i += 2 {
		if err := db.DeleteStream(tricky[i]); err != nil {
			t.Fatal(err)
		}
	}
	for i, s := range tricky {
		got, err := db.ListFileCheckpoints(s)
		if err != nil {
			t.Fatal(err)
		}
		if (i%2 == 0 && len(got) != 0) || (i%2 == 1 && (len(got) != 1 || got[0].Offset != int64(100+i))) {
			t.Fatalf("idx=%d checkpoints=%+v", i, got)
		}
	}

	// Checkpoint for stream="stream" at path="/logs/0.log" collides on stateKey("stream", "/logs/0.log")
	// with SourceStream for stream="/logs/0.log".
	cp := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 12, Revision: 1}
	if err := putFileCheckpointForTest(db, cp); err != nil {
		t.Fatal(err)
	}
	if err := db.PutSourceStream(SourceStream{StreamRef: "/logs/0.log", Resource: validFrozenResource("uid"), Revision: 1}); err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("PutSourceStream(collision) error = %v", err)
	}
	if err := db.DeleteStream("/logs/0.log"); err != nil {
		t.Fatal(err)
	}
	if got, found, err := db.GetFileCheckpoint("stream", "/logs/0.log"); err != nil || !found || got != cp {
		t.Fatalf("checkpoint after DeleteStream(/logs/0.log) = %+v, found=%v, err=%v", got, found, err)
	}

	if err := db.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketStreamIndex).Put(streamIndexKey("ghost", streamIndexTagCheckpoint, stateKey("ghost", "/missing")), []byte{})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ListFileCheckpoints("ghost"); err == nil || !strings.Contains(err.Error(), "missing source checkpoint") {
		t.Fatalf("ListFileCheckpoints(ghost) error = %v", err)
	}
	if err := db.DeleteStream("ghost"); err == nil || !strings.Contains(err.Error(), "missing source checkpoint") {
		t.Fatalf("DeleteStream(ghost) error = %v", err)
	}
}
