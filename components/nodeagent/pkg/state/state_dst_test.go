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
)

type shadowModel struct {
	streamKinds     map[string]api.RecordKind
	sourceStreams   map[string]SourceStream
	fileCheckpoints map[string]map[string]FileCheckpoint // streamRef -> path -> checkpoint
	sinkStreams     map[string]map[string]SinkStream     // sinkName -> streamRef -> SinkStream
	finalizeIntents map[string]map[uint64]FinalizeIntent // streamRef -> revision -> FinalizeIntent
}

func newShadowModel() *shadowModel {
	return &shadowModel{
		streamKinds:     make(map[string]api.RecordKind),
		sourceStreams:   make(map[string]SourceStream),
		fileCheckpoints: make(map[string]map[string]FileCheckpoint),
		sinkStreams:     make(map[string]map[string]SinkStream),
		finalizeIntents: make(map[string]map[uint64]FinalizeIntent),
	}
}

func (m *shadowModel) clone() *shadowModel {
	out := newShadowModel()
	maps.Copy(out.streamKinds, m.streamKinds)
	maps.Copy(out.sourceStreams, m.sourceStreams)
	for s, byPath := range m.fileCheckpoints {
		cp := make(map[string]FileCheckpoint, len(byPath))
		maps.Copy(cp, byPath)
		out.fileCheckpoints[s] = cp
	}
	for sink, byStream := range m.sinkStreams {
		cp := make(map[string]SinkStream, len(byStream))
		maps.Copy(cp, byStream)
		out.sinkStreams[sink] = cp
	}
	for s, byRev := range m.finalizeIntents {
		cp := make(map[uint64]FinalizeIntent, len(byRev))
		maps.Copy(cp, byRev)
		out.finalizeIntents[s] = cp
	}
	return out
}

func (m *shadowModel) applyPutCheckpoint(cp FileCheckpoint) error {
	byPath := m.fileCheckpoints[cp.StreamRef]
	if byPath == nil {
		byPath = make(map[string]FileCheckpoint)
		m.fileCheckpoints[cp.StreamRef] = byPath
	}
	var indexed *FileCheckpoint
	var indexedPath string
	for path, existing := range byPath {
		if existing.FileID == cp.FileID {
			copyExisting := existing
			indexed = &copyExisting
			indexedPath = path
			break
		}
	}
	if indexed != nil {
		if indexedPath == cp.Path {
			if checkpointCursorRegresses(cp, *indexed) {
				return ErrFileCheckpointSuperseded
			}
		} else {
			if !preferCheckpoint(cp, *indexed) {
				return ErrFileCheckpointSuperseded
			}
			delete(byPath, indexedPath)
		}
	}
	byPath[cp.Path] = cp
	return nil
}

func (m *shadowModel) applyCommitSource(checkpoints []FileCheckpoint, stream SourceStream) error {
	trial := m.clone()
	normalized := normalizeFileCheckpoints(checkpoints)
	for _, cp := range normalized {
		if err := trial.applyPutCheckpoint(cp); err != nil {
			return err
		}
	}
	trial.sourceStreams[stream.StreamRef] = stream
	*m = *trial
	return nil
}

func (m *shadowModel) applyDeleteStream(streamRef string) {
	delete(m.streamKinds, streamRef)
	delete(m.sourceStreams, streamRef)
	delete(m.fileCheckpoints, streamRef)
	for _, byStream := range m.sinkStreams {
		delete(byStream, streamRef)
	}
	delete(m.finalizeIntents, streamRef)
}

func assertShadowEquivalence(t *testing.T, step int, db *DB, shadow *shadowModel, checkStreams []string, sinks []string) {
	t.Helper()
	if err := db.db.View(func(tx *bolt.Tx) error {
		if err := validateSourceFileIndex(tx); err != nil {
			return fmt.Errorf("validateSourceFileIndex: %w", err)
		}
		if err := validateStreamIndex(tx); err != nil {
			return fmt.Errorf("validateStreamIndex: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("step %d: index invariant failure: %v", step, err)
	}

	gotSourceStreams, err := db.ListSourceStreams()
	if err != nil {
		t.Fatalf("step %d: ListSourceStreams: %v", step, err)
	}
	if len(gotSourceStreams) != len(shadow.sourceStreams) {
		t.Fatalf("step %d: ListSourceStreams len=%d, want %d", step, len(gotSourceStreams), len(shadow.sourceStreams))
	}

	for _, streamRef := range checkStreams {
		gotStream, found, err := db.GetSourceStream(streamRef)
		if err != nil {
			t.Fatalf("step %d: GetSourceStream(%q): %v", step, streamRef, err)
		}
		wantStream, wantFound := shadow.sourceStreams[streamRef]
		if found != wantFound {
			t.Fatalf("step %d: GetSourceStream(%q) found=%v, want %v", step, streamRef, found, wantFound)
		}
		if found && (gotStream.StreamRef != wantStream.StreamRef || gotStream.Revision != wantStream.Revision || gotStream.AcknowledgedRevision != wantStream.AcknowledgedRevision || gotStream.Ended != wantStream.Ended) {
			t.Fatalf("step %d: GetSourceStream(%q)=%+v, want %+v", step, streamRef, gotStream, wantStream)
		}

		gotCPs, err := db.ListFileCheckpoints(streamRef)
		if err != nil {
			t.Fatalf("step %d: ListFileCheckpoints(%q): %v", step, streamRef, err)
		}
		wantByPath := shadow.fileCheckpoints[streamRef]
		if len(gotCPs) != len(wantByPath) {
			t.Fatalf("step %d: ListFileCheckpoints(%q) len=%d (%+v), want %d (%+v)", step, streamRef, len(gotCPs), gotCPs, len(wantByPath), wantByPath)
		}
		for _, cp := range gotCPs {
			wantCP, ok := wantByPath[cp.Path]
			if !ok || cp != wantCP {
				t.Fatalf("step %d: checkpoint for %q path %q = %+v, want %+v (ok=%v)", step, streamRef, cp.Path, cp, wantCP, ok)
			}
			single, cpFound, err := db.GetFileCheckpoint(streamRef, cp.Path)
			if err != nil || !cpFound || single != wantCP {
				t.Fatalf("step %d: GetFileCheckpoint(%q, %q) = %+v, found=%v, err=%v", step, streamRef, cp.Path, single, cpFound, err)
			}
		}

		for _, sink := range sinks {
			gotSink, sinkFound, err := db.GetSinkStream(sink, streamRef)
			if err != nil {
				t.Fatalf("step %d: GetSinkStream(%q, %q): %v", step, sink, streamRef, err)
			}
			wantSink, wantSinkFound := shadow.sinkStreams[sink][streamRef]
			if sinkFound != wantSinkFound {
				t.Fatalf("step %d: GetSinkStream(%q, %q) found=%v, want %v", step, sink, streamRef, sinkFound, wantSinkFound)
			}
			if sinkFound && (gotSink.Position != wantSink.Position || gotSink.Generation != wantSink.Generation || gotSink.ObjectKey != wantSink.ObjectKey) {
				t.Fatalf("step %d: GetSinkStream(%q, %q)=%+v, want %+v", step, sink, streamRef, gotSink, wantSink)
			}
		}

		for rev := uint64(1); rev <= 4; rev++ {
			gotIntent, intentFound, err := db.GetFinalizeIntent(streamRef, rev)
			if err != nil {
				t.Fatalf("step %d: GetFinalizeIntent(%q, %d): %v", step, streamRef, rev, err)
			}
			wantIntent, wantIntentFound := shadow.finalizeIntents[streamRef][rev]
			if intentFound != wantIntentFound {
				t.Fatalf("step %d: GetFinalizeIntent(%q, %d) found=%v, want %v", step, streamRef, rev, intentFound, wantIntentFound)
			}
			if intentFound && (gotIntent.FinalizeID != wantIntent.FinalizeID || gotIntent.SinkDone != wantIntent.SinkDone || gotIntent.SourceDone != wantIntent.SourceDone) {
				t.Fatalf("step %d: GetFinalizeIntent(%q, %d)=%+v, want %+v", step, streamRef, rev, gotIntent, wantIntent)
			}
		}
	}
}

func TestStateRandomizedBijectionStateMachine(t *testing.T) {
	const (
		totalSteps = 1000
		targetID   = "dst-target"
	)
	dir := t.TempDir()
	db, err := Open(dir, targetID, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	db.db.NoSync = true
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()

	type streamSpec struct {
		id   string
		kind api.RecordKind
	}
	specs := []streamSpec{
		{id: "container-logs/pod-0", kind: api.RecordKindContainerLog},
		{id: "container-logs/pod-00", kind: api.RecordKindContainerLog},
		{id: "container-logs/pod-0:colon", kind: api.RecordKindContainerLog},
		{id: "container-logs/pod-\x00-nul", kind: api.RecordKindContainerLog},
		{id: "container-logs/pod-\x00-nul\x00", kind: api.RecordKindContainerLog},
		{id: "14:container-logs/prefix-trap", kind: api.RecordKindContainerLog},
		{id: "23:container-logs/pod-0:c:/trap", kind: api.RecordKindContainerLog},
		{id: "syscalls/pod-1/box", kind: api.RecordKindSyscall},
		{id: "vm-console/uid-2", kind: api.RecordKindVMConsole},
		{id: "container-logs/pod-3", kind: api.RecordKindContainerLog},
	}
	streams := make([]string, len(specs))
	for i, sp := range specs {
		streams[i] = sp.id
	}
	sinks := []string{"file", "oss"}
	fileIDs := []string{"fid-a", "fid-b", "fid-c", "fid-d"}
	paths := []string{"/logs/0.log", "/logs/0.log.1", "/logs/0.log.2", "/logs/1.log"}
	allKinds := []api.RecordKind{api.RecordKindContainerLog, api.RecordKindSyscall, api.RecordKindVMConsole}
	boundary := time.Date(2026, 7, 23, 12, 0, 0, 0, time.UTC)

	shadow := newShadowModel()
	rng := rand.New(rand.NewPCG(0x5eed1234, 0x9abcdef0))

	supersededCount := 0
	rotationCount := 0
	backfillCount := 0

	for step := 1; step <= totalSteps; step++ {
		spec := specs[rng.IntN(len(specs))]
		streamRef := spec.id
		op := rng.IntN(100)

		// Non-container-log streams store private source state rather than legacy
		// container-log SourceStream/FileCheckpoint records.
		if spec.kind != api.RecordKindContainerLog && op >= 12 && op < 60 {
			op = 65
		}

		switch {
		case op < 12:
			candidateKind := spec.kind
			if _, bound := shadow.streamKinds[streamRef]; bound && rng.IntN(3) == 0 {
				// Deliberately test conflicting kind rejection on bound streams.
				candidateKind = allKinds[(slices.Index(allKinds, spec.kind)+1)%len(allKinds)]
			}
			err := db.BindStreamKind(api.StreamRef{ID: streamRef, Kind: candidateKind})
			if existingKind, ok := shadow.streamKinds[streamRef]; ok {
				if existingKind == candidateKind {
					if err != nil {
						t.Fatalf("step %d: BindStreamKind idempotent error: %v", step, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "changed record kind") {
					t.Fatalf("step %d: BindStreamKind mismatch error=%v, want changed record kind", step, err)
				}
			} else {
				if err != nil {
					t.Fatalf("step %d: BindStreamKind initial error: %v", step, err)
				}
				shadow.streamKinds[streamRef] = candidateKind
			}

		case op < 25:
			rev := uint64(1 + rng.IntN(3))
			ackRev := rev - 1
			ended := rng.IntN(4) == 0
			if ended {
				ackRev = rev
			}
			ss := SourceStream{
				StreamRef:            streamRef,
				Resource:             validFrozenResource(fmt.Sprintf("uid-%d", step)),
				CoverageStartedAt:    boundary,
				InitialScanComplete:  true,
				MonitoringEpoch:      "dst-epoch",
				Revision:             rev,
				AcknowledgedRevision: ackRev,
				Ended:                ended,
				LossReasons:          []string{},
			}
			if err := db.PutSourceStream(ss); err != nil {
				t.Fatalf("step %d: PutSourceStream: %v", step, err)
			}
			shadow.sourceStreams[streamRef] = ss

		case op < 60:
			rev := uint64(1 + rng.IntN(4))
			ackRev := rev - 1
			ss := SourceStream{
				StreamRef:            streamRef,
				Resource:             validFrozenResource(fmt.Sprintf("uid-%d", step)),
				CoverageStartedAt:    boundary,
				InitialScanComplete:  true,
				MonitoringEpoch:      "dst-epoch",
				Revision:             rev,
				AcknowledgedRevision: ackRev,
				LossReasons:          []string{},
			}
			batchLen := 1 + rng.IntN(3)
			cps := make([]FileCheckpoint, 0, batchLen)
			for j := 0; j < batchLen; j++ {
				fid := fileIDs[rng.IntN(len(fileIDs))]
				p := paths[rng.IntN(len(paths))]
				cpRev := uint64(1 + rng.IntN(4))
				offset := int64(rng.IntN(500))
				cps = append(cps, FileCheckpoint{
					StreamRef:       streamRef,
					FileID:          fid,
					Path:            p,
					Offset:          offset,
					ObservedSize:    offset + int64(rng.IntN(50)),
					ModTimeUnixNano: int64(step*10 + j),
					Revision:        cpRev,
				})
			}

			var beforePaths map[string]string
			if existing := shadow.fileCheckpoints[streamRef]; len(existing) > 0 {
				beforePaths = make(map[string]string, len(existing))
				for p, cp := range existing {
					beforePaths[cp.FileID] = p
				}
			}
			wantErr := shadow.applyCommitSource(cps, ss)
			gotErr := db.CommitSource(cps, ss)
			if (wantErr != nil) != (gotErr != nil) {
				t.Fatalf("step %d: CommitSource err=%v, shadow err=%v (cps=%+v)", step, gotErr, wantErr, cps)
			}
			if wantErr != nil {
				if !errors.Is(gotErr, ErrFileCheckpointSuperseded) {
					t.Fatalf("step %d: CommitSource err=%v, want ErrFileCheckpointSuperseded", step, gotErr)
				}
				supersededCount++
			} else {
				for p, cp := range shadow.fileCheckpoints[streamRef] {
					if oldP, had := beforePaths[cp.FileID]; had && oldP != p {
						rotationCount++
					}
				}
			}

		case op < 75:
			if spec.kind != api.RecordKindContainerLog {
				// Ensure non-container-log stream binds its actual kind before reopen migration.
				if _, bound := shadow.streamKinds[streamRef]; !bound {
					if err := db.BindStreamKind(api.StreamRef{ID: streamRef, Kind: spec.kind}); err != nil {
						t.Fatalf("step %d: BindStreamKind before PutSinkStream: %v", step, err)
					}
					shadow.streamKinds[streamRef] = spec.kind
				}
			}
			sink := sinks[rng.IntN(len(sinks))]
			ss := SinkStream{
				SinkName:   sink,
				StreamRef:  streamRef,
				Generation: uint64(rng.IntN(5)),
				Position:   int64(rng.IntN(10000)),
				ObjectKey:  fmt.Sprintf("obj/%d", step),
			}
			if err := db.PutSinkStream(sink, ss); err != nil {
				t.Fatalf("step %d: PutSinkStream: %v", step, err)
			}
			if shadow.sinkStreams[sink] == nil {
				shadow.sinkStreams[sink] = make(map[string]SinkStream)
			}
			shadow.sinkStreams[sink][streamRef] = ss

		case op < 88:
			rev := uint64(1 + rng.IntN(4))
			var kind api.RecordKind
			if spec.kind != api.RecordKindContainerLog || rng.IntN(2) == 0 {
				kind = spec.kind
			}
			sinkDone := rng.IntN(2) == 0
			sourceDone := sinkDone && rng.IntN(2) == 0
			var resource *api.Resource
			var outcome *api.SourceOutcome
			var endToken *api.EndToken
			if kind != "" {
				res := api.Resource{
					SandboxID:   "sb",
					ClusterName: "cl",
					Namespace:   "ns",
					PodName:     "pod",
					PodUID:      "uid",
					NodeName:    "node",
					Container:   "box",
				}
				resource = &res
				out := api.SourceOutcome{}
				outcome = &out
				tok := api.EndToken{
					ID:        fmt.Sprintf("end-%d", step),
					Source:    "src",
					StreamRef: api.StreamRef{ID: streamRef, Kind: kind},
				}
				endToken = &tok
			}
			intent := FinalizeIntent{
				FinalizeID:        fmt.Sprintf("fin-%d", step),
				TargetID:          targetID,
				StreamRef:         streamRef,
				StreamKind:        kind,
				Revision:          rev,
				CoverageStartedAt: boundary,
				FinalizedAt:       boundary.Add(time.Minute),
				Resource:          resource,
				Outcome:           outcome,
				EndToken:          endToken,
				SinkDone:          sinkDone,
				SourceDone:        sourceDone,
			}
			if err := db.PutFinalizeIntent(intent); err != nil {
				t.Fatalf("step %d: PutFinalizeIntent: %v", step, err)
			}
			if kind != "" {
				shadow.streamKinds[streamRef] = kind
			}
			if shadow.finalizeIntents[streamRef] == nil {
				shadow.finalizeIntents[streamRef] = make(map[uint64]FinalizeIntent)
			}
			shadow.finalizeIntents[streamRef][rev] = intent

		default:
			if err := db.DeleteStream(streamRef); err != nil {
				t.Fatalf("step %d: DeleteStream(%q): %v", step, streamRef, err)
			}
			shadow.applyDeleteStream(streamRef)
		}

		// Periodically delete bucketStreamIndex on disk and reopen to verify
		// automatic v1 schema backfill and full index reconstruction.
		if step%125 == 0 {
			dbPath := db.db.Path()
			if err := db.Close(); err != nil {
				t.Fatalf("step %d: Close before backfill test: %v", step, err)
			}
			db = nil

			rawBolt, err := bolt.Open(dbPath, 0o600, &bolt.Options{Timeout: time.Second})
			if err != nil {
				t.Fatalf("step %d: raw bolt.Open: %v", step, err)
			}
			if err := rawBolt.Update(func(tx *bolt.Tx) error {
				return tx.DeleteBucket(bucketStreamIndex)
			}); err != nil {
				_ = rawBolt.Close()
				t.Fatalf("step %d: DeleteBucket(stream_index): %v", step, err)
			}
			if err := rawBolt.Close(); err != nil {
				t.Fatalf("step %d: rawBolt.Close: %v", step, err)
			}

			for s := range shadow.sourceStreams {
				shadow.streamKinds[s] = api.RecordKindContainerLog
			}
			for _, byStream := range shadow.sinkStreams {
				for s := range byStream {
					if _, ok := shadow.streamKinds[s]; !ok {
						shadow.streamKinds[s] = api.RecordKindContainerLog
					}
				}
			}
			for s, byRev := range shadow.finalizeIntents {
				for _, intent := range byRev {
					if _, ok := shadow.streamKinds[s]; !ok {
						k := intent.StreamKind
						if k == "" {
							k = api.RecordKindContainerLog
						}
						shadow.streamKinds[s] = k
					}
				}
			}

			reopened, reopenErr := Open(dir, targetID, 64<<20)
			if reopenErr != nil {
				t.Fatalf("step %d: Open after stripping stream_index failed: %v", step, reopenErr)
			}
			db = reopened
			db.db.NoSync = true
			backfillCount++
		}

		if step%25 == 0 || step == totalSteps {
			assertShadowEquivalence(t, step, db, shadow, streams, sinks)
		} else {
			assertShadowEquivalence(t, step, db, shadow, []string{streamRef}, sinks)
		}
	}

	if supersededCount == 0 || rotationCount == 0 || backfillCount != 8 {
		t.Fatalf("insufficient DST transition coverage: superseded=%d rotations=%d backfills=%d", supersededCount, rotationCount, backfillCount)
	}
}

func TestOpenSyncsCreatedDirectoriesAndCheckpointCreation(t *testing.T) {
	t.Run("syncs nested created directories and initial db entry then skips on reopen", func(t *testing.T) {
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
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		// Expect: root (parent of parent-a), parent-a (parent of state-dir),
		// state-dir (newly created dir), and state-dir (after checkpoint.db creation).
		wantSynced := []string{
			root,
			filepath.Join(root, "parent-a"),
			nestedDir,
			nestedDir,
		}
		if !slices.Equal(synced, wantSynced) {
			t.Fatalf("synced dirs = %v, want %v", synced, wantSynced)
		}

		// Reopening an already-initialized database performs zero directory syncs.
		synced = nil
		db, err = openWithSync(nestedDir, "target", 1<<20, recordSync)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if len(synced) != 0 {
			t.Fatalf("reopen synced dirs = %v, want empty", synced)
		}
	})

	t.Run("ignores EINVAL and ENOTSUP and retries EINTR", func(t *testing.T) {
		for _, ignoredErr := range []error{syscall.EINVAL, syscall.ENOTSUP} {
			dir := filepath.Join(t.TempDir(), "state")
			calls := 0
			db, err := openWithSync(dir, "target", 1<<20, func(string) error {
				calls++
				if calls == 1 {
					return syscall.EINTR
				}
				return ignoredErr
			})
			if err != nil {
				t.Fatalf("openWithSync(err=%v) unexpected error: %v", ignoredErr, err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if calls < 2 {
				t.Fatalf("calls = %d, expected EINTR retry", calls)
			}
		}
	})

	t.Run("propagates EIO during directory creation and after initial db creation", func(t *testing.T) {
		// Fail during directory creation.
		dirCreateFail := filepath.Join(t.TempDir(), "missing")
		if _, err := openWithSync(dirCreateFail, "target", 1<<20, func(string) error {
			return syscall.EIO
		}); !errors.Is(err, syscall.EIO) {
			t.Fatalf("openWithSync(mkdir EIO) error = %v, want EIO", err)
		}

		// Existing directory, fail after bolt.Open creates checkpoint.db, then
		// verify retry still syncs the directory before succeeding!
		existingDir := t.TempDir()
		failPostCreate := true
		postCreateSyncs := 0
		if _, err := openWithSync(existingDir, "target", 1<<20, func(string) error {
			postCreateSyncs++
			if failPostCreate {
				return syscall.EIO
			}
			return nil
		}); !errors.Is(err, syscall.EIO) {
			t.Fatalf("openWithSync(post-create EIO) error = %v, want EIO", err)
		}
		if postCreateSyncs != 1 {
			t.Fatalf("postCreateSyncs = %d, want 1", postCreateSyncs)
		}

		// Retry after transient EIO must still sync existingDir because schema initialization did not commit.
		failPostCreate = false
		db, err := openWithSync(existingDir, "target", 1<<20, func(string) error {
			postCreateSyncs++
			return nil
		})
		if err != nil {
			t.Fatalf("retry openWithSync after EIO failed: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if postCreateSyncs != 2 {
			t.Fatalf("postCreateSyncs after retry = %d, want 2", postCreateSyncs)
		}

		// Reject regular file where state directory is expected, and empty dir path.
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
	})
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

	// Repeat calls for an already-bound stream must use a read-only View tx (0 writes).
	for i := 0; i < 10; i++ {
		if err := db.BindStreamKind(ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.BindStreamKind(api.StreamRef{ID: ref.ID, Kind: api.RecordKindSyscall}); err == nil || !strings.Contains(err.Error(), "changed record kind") {
		t.Fatalf("BindStreamKind(conflict) error = %v", err)
	}
	afterRepeats := db.db.Stats()
	if afterRepeats.TxStats.Write != afterFirst.TxStats.Write {
		t.Fatalf("fast-path BindStreamKind performed %d unexpected page writes", afterRepeats.TxStats.Write-afterFirst.TxStats.Write)
	}
}

func TestOpenReconcilesStreamIndexAfterV1RollbackMutations(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target", 4<<20)
	if err != nil {
		t.Fatal(err)
	}

	deletedStream := "container-logs/pod-del/box"
	rotatedStream := "container-logs/pod-rot/box"
	addedByOldV1 := "container-logs/pod-new/box"

	if err := db.CommitSource(
		[]FileCheckpoint{{StreamRef: deletedStream, FileID: "f-del", Path: "/logs/0.log", Offset: 10, Revision: 1}},
		SourceStream{StreamRef: deletedStream, Resource: validFrozenResource("pod-del"), Revision: 1},
	); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitSource(
		[]FileCheckpoint{{StreamRef: rotatedStream, FileID: "f-rot", Path: "/logs/0.log", Offset: 20, Revision: 1}},
		SourceStream{StreamRef: rotatedStream, Resource: validFrozenResource("pod-rot"), Revision: 1},
	); err != nil {
		t.Fatal(err)
	}

	// Simulate rolling back to an older schemaVersion=1 binary that mutates
	// primary buckets and source_file_index without touching stream_index:
	// 1. Deletes deletedStream from source & source_file_index & stream_kind.
	// 2. Rotates rotatedStream from /logs/0.log to /logs/0.log.1.
	// 3. Inserts addedByOldV1 into source, source_file_index, and sink.
	if err := db.db.Update(func(tx *bolt.Tx) error {
		src := tx.Bucket(bucketSource)
		fidx := tx.Bucket(bucketSourceFileIndex)
		sink := tx.Bucket(bucketSink)
		kinds := tx.Bucket(bucketStreamKind)

		// 1. Delete deletedStream without touching stream_index.
		if err := src.Delete(stateKey(deletedStream, "/logs/0.log")); err != nil {
			return err
		}
		if err := src.Delete(stateKey("stream", deletedStream)); err != nil {
			return err
		}
		if err := fidx.Delete(sourceFileIndexKey(deletedStream, "f-del")); err != nil {
			return err
		}
		if err := kinds.Delete([]byte(deletedStream)); err != nil {
			return err
		}

		// 2. Rotate rotatedStream without touching stream_index.
		if err := src.Delete(stateKey(rotatedStream, "/logs/0.log")); err != nil {
			return err
		}
		newCP := FileCheckpoint{StreamRef: rotatedStream, FileID: "f-rot", Path: "/logs/0.log.1", Offset: 64, Revision: 2}
		rawRotCP, err := json.Marshal(newCP)
		if err != nil {
			return err
		}
		newCPKey := stateKey(rotatedStream, newCP.Path)
		if err := src.Put(newCPKey, rawRotCP); err != nil {
			return err
		}
		if err := fidx.Put(sourceFileIndexKey(rotatedStream, "f-rot"), newCPKey); err != nil {
			return err
		}

		// 3. Add addedByOldV1 without touching stream_index.
		addedCP := FileCheckpoint{StreamRef: addedByOldV1, FileID: "f-add", Path: "/logs/0.log", Offset: 128, Revision: 1}
		rawAddCP, err := json.Marshal(addedCP)
		if err != nil {
			return err
		}
		addCPKey := stateKey(addedByOldV1, addedCP.Path)
		if err := src.Put(addCPKey, rawAddCP); err != nil {
			return err
		}
		if err := fidx.Put(sourceFileIndexKey(addedByOldV1, "f-add"), addCPKey); err != nil {
			return err
		}
		rawAddSS, err := json.Marshal(SourceStream{StreamRef: addedByOldV1, Resource: validFrozenResource("pod-new"), Revision: 1})
		if err != nil {
			return err
		}
		if err := src.Put(stateKey("stream", addedByOldV1), rawAddSS); err != nil {
			return err
		}
		rawAddSink, err := json.Marshal(SinkStream{SinkName: "oss", StreamRef: addedByOldV1, Position: 128, ObjectKey: "logs/new"})
		if err != nil {
			return err
		}
		return sink.Put(stateKey("oss", addedByOldV1), rawAddSink)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-upgrading must reconcile stream_index cleanly!
	reopened, err := Open(dir, "target", 4<<20)
	if err != nil {
		t.Fatalf("Open() after v1 rollback mutations failed: %v", err)
	}
	defer func() { _ = reopened.Close() }()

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
		t.Fatalf("DeleteStream(addedByOldV1): %v", err)
	}
	if _, found, err := reopened.GetSinkStream("oss", addedByOldV1); err != nil || found {
		t.Fatalf("sink stream after DeleteStream found=%v err=%v", found, err)
	}
}

func TestOpenRejectsCorruptStreamIndexEntries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*bolt.Tx, FileCheckpoint) error
		want   string
	}{
		{
			name: "malformed index key",
			mutate: func(tx *bolt.Tx, _ FileCheckpoint) error {
				return tx.Bucket(bucketStreamIndex).Put([]byte("bad-key"), []byte{})
			},
			want: "stream index key",
		},
		{
			name: "non-empty index value",
			mutate: func(tx *bolt.Tx, cp FileCheckpoint) error {
				return tx.Bucket(bucketStreamIndex).Put(streamIndexKey(cp.StreamRef, streamIndexTagCheckpoint, stateKey(cp.StreamRef, cp.Path)), []byte("x"))
			},
			want: "unexpected value length",
		},
		{
			name: "nested bucket in stream index",
			mutate: func(tx *bolt.Tx, _ FileCheckpoint) error {
				_, err := tx.Bucket(bucketStreamIndex).CreateBucket([]byte("nested"))
				return err
			},
			want: "nested bucket",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := Open(dir, "target", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			cp := FileCheckpoint{StreamRef: "container-logs/pod/box", FileID: "file", Path: "/logs/0.log", Offset: 8, Revision: 1}
			stream := SourceStream{StreamRef: cp.StreamRef, Resource: validFrozenResource("pod"), Revision: 1}
			if err := db.CommitSource([]FileCheckpoint{cp}, stream); err != nil {
				t.Fatal(err)
			}
			if err := db.db.Update(func(tx *bolt.Tx) error { return tc.mutate(tx, cp) }); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir, "target", 1<<20); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Open() error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestStreamPrefixCollisionFreedom(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	trickyStreams := []string{
		"container-logs",
		"container-logs:",
		"container-logs:c:",
		"14:container-logs",
		"14:container-logs:",
		"a\x00b",
		"a\x00b\x00",
		":",
		"::",
	}
	for i, s := range trickyStreams {
		cp := FileCheckpoint{
			StreamRef: s,
			FileID:    fmt.Sprintf("fid-%d", i),
			Path:      fmt.Sprintf("/logs/%d.log", i),
			Offset:    int64(100 + i),
			Revision:  1,
		}
		stream := SourceStream{StreamRef: s, Resource: validFrozenResource(fmt.Sprintf("uid-%d", i)), Revision: 1}
		if err := db.CommitSource([]FileCheckpoint{cp}, stream); err != nil {
			t.Fatalf("CommitSource(%q): %v", s, err)
		}
	}

	for i, s := range trickyStreams {
		got, err := db.ListFileCheckpoints(s)
		if err != nil {
			t.Fatalf("ListFileCheckpoints(%q): %v", s, err)
		}
		if len(got) != 1 || got[0].Offset != int64(100+i) || got[0].StreamRef != s {
			t.Fatalf("ListFileCheckpoints(%q) = %+v", s, got)
		}
	}

	// Delete half of the tricky streams and verify the rest are completely intact.
	for i := 0; i < len(trickyStreams); i += 2 {
		if err := db.DeleteStream(trickyStreams[i]); err != nil {
			t.Fatalf("DeleteStream(%q): %v", trickyStreams[i], err)
		}
	}
	for i, s := range trickyStreams {
		got, err := db.ListFileCheckpoints(s)
		if err != nil {
			t.Fatalf("ListFileCheckpoints(%q) after delete: %v", s, err)
		}
		if i%2 == 0 {
			if len(got) != 0 {
				t.Fatalf("deleted stream %q retained checkpoints %+v", s, got)
			}
		} else {
			if len(got) != 1 || got[0].Offset != int64(100+i) {
				t.Fatalf("surviving stream %q checkpoints = %+v", s, got)
			}
		}
	}
}

func TestPutSourceStreamRejectsCheckpointKeyCollision(t *testing.T) {
	db, err := Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// Checkpoint for stream="stream" at path="/logs/0.log" uses stateKey("stream", "/logs/0.log").
	cp := FileCheckpoint{StreamRef: "stream", FileID: "file", Path: "/logs/0.log", Offset: 12, Revision: 1}
	if err := putFileCheckpointForTest(db, cp); err != nil {
		t.Fatal(err)
	}
	// SourceStream for stream="/logs/0.log" ALSO uses stateKey("stream", "/logs/0.log").
	// Verify PutSourceStream refuses to clobber the checkpoint and DeleteStream("/logs/0.log") leaves it untouched!
	err = db.PutSourceStream(SourceStream{
		StreamRef: "/logs/0.log",
		Resource:  validFrozenResource("uid"),
		Revision:  1,
	})
	if err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("PutSourceStream(collision) error = %v, want collision error", err)
	}
	if err := db.DeleteStream("/logs/0.log"); err != nil {
		t.Fatalf("DeleteStream(/logs/0.log): %v", err)
	}
	got, found, err := db.GetFileCheckpoint("stream", "/logs/0.log")
	if err != nil || !found || got != cp {
		t.Fatalf("checkpoint after DeleteStream(/logs/0.log) = %+v, found=%v, err=%v", got, found, err)
	}

	// Also verify corrupt stream_index detection in ListFileCheckpoints & DeleteStream.
	var badRaw []byte
	badRaw, _ = json.Marshal(cp)
	_ = badRaw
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

func TestMaxKeySizeStreamRefPersistsBackfillsAndDeletes(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, "target", 8<<20)
	if err != nil {
		t.Fatal(err)
	}

	inlineMaxStream := "container-logs/" + strings.Repeat("a", maxInlineStreamRefBytes-len("container-logs/"))
	boltMaxStream := "container-logs/" + strings.Repeat("b", bolt.MaxKeySize-len("container-logs/"))
	for i, s := range []string{inlineMaxStream, boltMaxStream} {
		if err := db.BindStreamKind(api.StreamRef{ID: s, Kind: api.RecordKindContainerLog}); err != nil {
			t.Fatalf("BindStreamKind(len=%d): %v", len(s), err)
		}
		cp := FileCheckpoint{StreamRef: s, FileID: fmt.Sprintf("f-%d", i), Path: "/logs/0.log", Offset: int64(42 + i), Revision: 1}
		ss := SourceStream{StreamRef: s, Resource: validFrozenResource(fmt.Sprintf("uid-%d", i)), Revision: 1}
		if err := db.CommitSource([]FileCheckpoint{cp}, ss); err != nil {
			t.Fatalf("CommitSource(len=%d): %v", len(s), err)
		}
		if err := db.PutSinkStream("oss", SinkStream{SinkName: "oss", StreamRef: s, Position: 42}); err != nil {
			t.Fatalf("PutSinkStream(len=%d): %v", len(s), err)
		}
	}

	dbPath := db.db.Path()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate pre-existing schema-v1 database without stream_index containing a 32,768-byte streamRef.
	rawBolt, err := bolt.Open(dbPath, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := rawBolt.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket(bucketStreamIndex) }); err != nil {
		_ = rawBolt.Close()
		t.Fatal(err)
	}
	if err := rawBolt.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(dir, "target", 8<<20)
	if err != nil {
		t.Fatalf("Open() with 32,768-byte streamRef failed: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	for i, s := range []string{inlineMaxStream, boltMaxStream} {
		got, err := reopened.ListFileCheckpoints(s)
		if err != nil || len(got) != 1 || got[0].Offset != int64(42+i) {
			t.Fatalf("ListFileCheckpoints(len=%d) = %+v, err = %v", len(s), got, err)
		}
		if err := reopened.DeleteStream(s); err != nil {
			t.Fatalf("DeleteStream(len=%d): %v", len(s), err)
		}
		got, err = reopened.ListFileCheckpoints(s)
		if err != nil || len(got) != 0 {
			t.Fatalf("ListFileCheckpoints(len=%d) after delete = %+v, err = %v", len(s), got, err)
		}
	}
}
