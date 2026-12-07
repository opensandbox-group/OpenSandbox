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

package file

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc64"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/config"
	"github.com/alibaba/opensandbox/nodeagent/pkg/identity"
	"github.com/alibaba/opensandbox/nodeagent/pkg/marker"
	"github.com/alibaba/opensandbox/nodeagent/pkg/objectlayout"
	"github.com/alibaba/opensandbox/nodeagent/pkg/registry"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"github.com/alibaba/opensandbox/nodeagent/pkg/streamformat"
)

const (
	name              = "file"
	streamLockCount   = 64
	receiptsDirName   = ".receipts"
	receiptHeaderSize = 36
	receiptRecordSize = sha256.Size + 8
	maxReceiptRecords = 256
	maxReceiptSize    = receiptHeaderSize + maxReceiptRecords*receiptRecordSize + sha256.Size
)

var appendReceiptMagic = [8]byte{'N', 'A', 'R', 'C', '0', '0', '0', '2'}

type appendReceipt struct {
	generation uint64
	fromPos    int64
	toPos      int64
	// records lists per-item replay identities in append order so a replay
	// that regroups items into different batches can still be matched.
	records []receiptRecord
}

type receiptRecord struct {
	digest [sha256.Size]byte
	size   int64
}

// receiptRecordsFor returns per-item identities and encoded sizes, falling
// back to one whole-batch record when items cannot be proven to encode
// independently into data.
func receiptRecordsFor(batch api.Batch, data []byte) []receiptRecord {
	recs, total := make([]receiptRecord, 0, len(batch.Items)), 0
	for i := 0; i < min(len(batch.Items), maxReceiptRecords+1); i++ {
		one := batch
		one.Items = batch.Items[i : i+1]
		_, _, enc, err := streamformat.EncodeBatch(one)
		if err != nil || !bytes.HasPrefix(data[total:], enc) {
			break
		}
		recs, total = append(recs, receiptRecord{batchRecordDigest(one), int64(len(enc))}), total+len(enc)
	}
	if total != len(data) || len(recs) != len(batch.Items) {
		return []receiptRecord{{batchRecordDigest(batch), int64(len(data))}}
	}
	return recs
}

// matchReplayedBatch returns how many leading recs equal the committed records
// of rec from index start, and the committed byte range they occupy. A match
// must cover all of recs or all the remaining committed records. Before any
// record is matched (done == 0) a restart may resume at a later start, because
// the earlier records were ACKed before the restart.
func matchReplayedBatch(rec *appendReceipt, done int, recs []receiptRecord) (from, length int64, k, start int) {
	last := done
	if done == 0 {
		last = len(rec.records) - 1
	}
	for start = done; start <= last; start++ {
		from, length, k = rec.fromPos, 0, 0
		for _, r := range rec.records[:start] {
			from += r.size
		}
		for k < len(recs) && start+k < len(rec.records) && rec.records[start+k] == recs[k] {
			length += recs[k].size
			k++
		}
		if k > 0 && (k == len(recs) || start+k == len(rec.records)) {
			return from, length, k, start
		}
	}
	return 0, 0, 0, 0
}

func init() {
	registry.RegisterSink(name, func(cfg config.Config) (string, error) {
		if cfg.FilePath == "" {
			return identity.StdoutTargetID(cfg.ClusterID, cfg.NodeName), nil
		}
		return identity.FileTargetID(cfg.FilePath, cfg.ClusterID, cfg.NodeName)
	}, func(dependencies registry.SinkDependencies) (api.Sink, error) {
		cfg := dependencies.Config
		return newFileSink(fileConfig{Root: cfg.FilePath, ClusterID: cfg.ClusterID, MaxFileBytes: cfg.FileMaxBytes, MaxFiles: cfg.FileMaxFiles, MaxTotalBytes: cfg.FileMaxTotalBytes, Retention: cfg.FileRetention}, dependencies.State)
	})
}

type stateStore interface {
	GetSinkStream(sinkName, streamRef string) (state.SinkStream, bool, error)
	PutSinkStream(sinkName string, stream state.SinkStream) error
	ListSourceStreams() ([]state.SourceStream, error)
	DeleteStream(streamRef string) error
}

type fileConfig struct {
	Root          string
	ClusterID     string
	MaxFileBytes  int64
	MaxFiles      int
	MaxTotalBytes int64
	Retention     time.Duration
}

type fsOps struct {
	openNoFollow            func(path string) (*os.File, error)
	openNoFollowRead        func(path string) (*os.File, error)
	openNoFollowExisting    func(path string) (*os.File, error)
	createNoFollowExclusive func(path string) (*os.File, error)
	mkdirAllNoFollow        func(path string, mode os.FileMode) error
	syncData                func(f *os.File) error
	renameNoReplace         func(oldPath, newPath string) error
	removeFile              func(path string) error
	syncDir                 func(path string) error
	fileIdentity            func(info os.FileInfo) (uint64, uint64, error)
}

func defaultFSOps() fsOps {
	return fsOps{
		openNoFollow:            openNoFollow,
		openNoFollowRead:        openNoFollowRead,
		openNoFollowExisting:    openNoFollowExisting,
		createNoFollowExclusive: createNoFollowExclusive,
		mkdirAllNoFollow:        mkdirAllNoFollow,
		syncData:                syncData,
		renameNoReplace:         renameNoReplace,
		removeFile:              removeFile,
		syncDir:                 syncDir,
		fileIdentity:            fileIdentity,
	}
}

type ambiguousAppend struct {
	generation   uint64
	fromPos      int64
	toPos        int64
	digest       [sha256.Size]byte
	recordDigest [sha256.Size]byte
}

type fileSink struct {
	cfg   fileConfig
	state stateStore
	fs    fsOps

	// Lock hierarchy: streamLocks[0] -> ... -> streamLocks[streamLockCount-1] -> scanMu -> mu.
	// Never acquire scanMu or streamLocks while holding mu, and never acquire
	// streamLocks while holding scanMu.
	streamLocks [streamLockCount]sync.Mutex
	scanMu      sync.RWMutex

	mu               sync.Mutex
	writers          map[string]*writer
	ambiguousAppends map[string]ambiguousAppend
	capacityUsed     int64
	capacityInFlight int64
	unscannedGrowth  uint64
	invalidationGen  uint64
	capacityKnown    bool
}

func (s *fileSink) fsOps() fsOps {
	if s.fs.openNoFollow == nil {
		return defaultFSOps()
	}
	return s.fs
}

func (s *fileSink) streamLock(streamRef string) *sync.Mutex {
	hash := uint32(2166136261)
	for i := 0; i < len(streamRef); i++ {
		hash ^= uint32(streamRef[i])
		hash *= 16777619
	}
	return &s.streamLocks[hash%streamLockCount]
}

func (s *fileSink) lookupWriter(streamID string) *writer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writers == nil {
		return nil
	}
	return s.writers[streamID]
}

func (s *fileSink) storeWriter(streamID string, w *writer) {
	s.mu.Lock()
	if s.writers == nil {
		s.writers = make(map[string]*writer)
	}
	s.writers[streamID] = w
	s.mu.Unlock()
}

func (s *fileSink) deleteWriter(streamID string) {
	s.mu.Lock()
	delete(s.writers, streamID)
	s.mu.Unlock()
}

func (s *fileSink) evictWriter(streamID string, w *writer) {
	if w != nil {
		if w.file != nil {
			_ = w.file.Close()
			w.file = nil
		}
		if w.receiptFile != nil {
			_ = w.receiptFile.Close()
			w.receiptFile = nil
		}
	}
	s.deleteWriter(streamID)
}

func (s *fileSink) getAmbiguousAppend(streamID string) (ambiguousAppend, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ambiguousAppends == nil {
		return ambiguousAppend{}, false
	}
	amb, ok := s.ambiguousAppends[streamID]
	return amb, ok
}

func (s *fileSink) setAmbiguousAppend(streamID string, amb ambiguousAppend) {
	s.mu.Lock()
	if s.ambiguousAppends == nil {
		s.ambiguousAppends = make(map[string]ambiguousAppend)
	}
	s.ambiguousAppends[streamID] = amb
	s.mu.Unlock()
}

func (s *fileSink) clearAmbiguousAppend(streamID string) {
	s.mu.Lock()
	delete(s.ambiguousAppends, streamID)
	s.mu.Unlock()
}

type writer struct {
	stream          state.SinkStream
	kind            api.RecordKind
	resource        api.Resource
	metadata        api.StreamMetadata
	family          objectlayout.Family
	file            *os.File
	receiptFile     *os.File
	restoredReceipt *appendReceipt
	receiptDone     int // restoredReceipt records already matched by replay
	crc             hash.Hash64
}

type capacityExhaustedError struct {
	limit int64
}

func (e capacityExhaustedError) Error() string {
	return fmt.Sprintf("durable file total-byte limit %d would be exceeded", e.limit)
}
func (capacityExhaustedError) Retryable() bool { return true }

type capacityTicket struct {
	bytes   int64
	invGen  uint64
	pending bool
}

func (t *capacityTicket) commit(s *fileSink) {
	if !t.pending {
		return
	}
	t.pending = false
	s.mu.Lock()
	s.capacityInFlight -= t.bytes
	s.unscannedGrowth += uint64(t.bytes)
	if s.capacityKnown && t.invGen == s.invalidationGen {
		s.adjustCapacityLocked(t.bytes)
	}
	s.mu.Unlock()
}

func (t *capacityTicket) releaseIfPending(s *fileSink) {
	if !t.pending {
		return
	}
	t.pending = false
	s.mu.Lock()
	s.capacityInFlight -= t.bytes
	s.mu.Unlock()
}

func (t *capacityTicket) invalidate(s *fileSink) {
	s.mu.Lock()
	if t.pending {
		t.pending = false
		s.capacityInFlight -= t.bytes
		s.unscannedGrowth += uint64(t.bytes)
	}
	s.invalidateCapacityLocked()
	s.mu.Unlock()
}

func newFileSink(cfg fileConfig, store stateStore) (*fileSink, error) {
	return newFileSinkWithFS(cfg, store, defaultFSOps())
}

func newFileSinkWithFS(cfg fileConfig, store stateStore, fs fsOps) (*fileSink, error) {
	if cfg.MaxFileBytes <= 0 || cfg.MaxFiles <= 0 || (cfg.Root != "" && cfg.MaxTotalBytes <= 0) {
		return nil, errors.New("file limits must be positive")
	}
	if cfg.Root != "" {
		canonical, err := resolveCanonicalRoot(cfg.Root)
		if err != nil {
			return nil, err
		}
		cfg.Root = canonical
		if err := fs.mkdirAllNoFollow(cfg.Root, 0o750); err != nil {
			return nil, err
		}
	}
	return &fileSink{cfg: cfg, state: store, fs: fs, writers: make(map[string]*writer)}, nil
}

func resolveCanonicalRoot(root string) (string, error) {
	canonical, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return "", err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(canonical); resolveErr == nil {
		return resolved, nil
	} else if !errors.Is(resolveErr, os.ErrNotExist) {
		return "", resolveErr
	}
	var suffix []string
	cur := canonical
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return canonical, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		resolvedParent, resolveErr := filepath.EvalSymlinks(parent)
		if resolveErr == nil {
			out := resolvedParent
			for i := len(suffix) - 1; i >= 0; i-- {
				out = filepath.Join(out, suffix[i])
			}
			return out, nil
		}
		if !errors.Is(resolveErr, os.ErrNotExist) {
			return "", resolveErr
		}
		cur = parent
	}
}

func (s *fileSink) Capabilities() api.Capabilities {
	return api.Capabilities{RecordKinds: streamformat.Kinds()}
}
func (s *fileSink) Guarantee() api.DeliveryGuarantee {
	if s.cfg.Root == "" {
		return api.GuaranteeBestEffort
	}
	return api.GuaranteeDurable
}

func (s *fileSink) Consume(_ context.Context, batch api.Batch) error {
	if len(batch.Items) == 0 {
		return nil
	}
	format, resource, data, err := streamformat.EncodeBatch(batch)
	if err != nil {
		return api.Permanent(fmt.Errorf("encode file batch: %w", err))
	}
	if s.cfg.Root == "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, err := os.Stdout.Write(data)
		return err
	}
	if resource.ClusterName != s.cfg.ClusterID {
		return api.Permanent(fmt.Errorf("resource cluster %q does not match configured cluster %q", resource.ClusterName, s.cfg.ClusterID))
	}
	if int64(len(data)) > s.cfg.MaxFileBytes {
		return api.Permanent(fmt.Errorf("encoded batch size %d exceeds per-generation limit %d", len(data), s.cfg.MaxFileBytes))
	}
	streamLock := s.streamLock(batch.StreamRef.ID)
	streamLock.Lock()
	defer streamLock.Unlock()

	digest := sha256.Sum256(data)
	recordDigest := batchRecordDigest(batch)
	amb, hasAmb := s.getAmbiguousAppend(batch.StreamRef.ID)
	w, err := s.getWriter(batch.StreamRef, resource, batch.Metadata, format)
	if err != nil {
		return err
	}
	if hasAmb {
		s.clearAmbiguousAppend(batch.StreamRef.ID)
		if !w.stream.CurrentClosed && w.stream.AppendIntent == nil &&
			w.stream.Generation == amb.generation && w.stream.Position == amb.toPos &&
			int64(len(data)) == amb.toPos-amb.fromPos &&
			digest == amb.digest && recordDigest == amb.recordDigest {
			w.restoredReceipt, w.receiptDone = nil, 0
			return nil
		}
	}
	receiptFrom := w.stream.Position
	var recs []receiptRecord
	if rec := w.restoredReceipt; rec != nil {
		recs = receiptRecordsFor(batch, data)
		fromPos, length, k, start := matchReplayedBatch(rec, w.receiptDone, recs)
		keepReceipt := false
		// A pending intent is allowed: a failed merged-tail append leaves its own
		// intent behind while the committed prefix is still replayed.
		if k > 0 && !w.stream.CurrentClosed &&
			w.stream.Generation == rec.generation && w.stream.Position == rec.toPos {
			matchedDisk, verifyErr := verifyCommittedTail(w.file, fromPos, length, sha256.Sum256(data[:length]))
			if verifyErr != nil {
				s.evictWriter(batch.StreamRef.ID, w)
				return verifyErr
			}
			if matchedDisk {
				if k == len(recs) {
					if w.receiptDone = start + k; w.receiptDone >= len(rec.records) {
						w.restoredReceipt, w.receiptDone = nil, 0
					}
					return nil
				}
				// Append only the new suffix, but cover the whole replay in the
				// next receipt in case the Source loses this batch's ACK too.
				receiptFrom = fromPos
				batch.Items, data, keepReceipt = batch.Items[k:], data[length:], true
				digest, recordDigest = sha256.Sum256(data), batchRecordDigest(batch)
			}
		}
		if !keepReceipt {
			w.restoredReceipt, w.receiptDone = nil, 0
		}
	}
	if w.stream.AppendIntent != nil {
		// A retry: verify this append matches the persisted intent before
		// rolling the file back to the persisted position.
		intent := fileAppendIntent(w.stream, int64(len(data)), digest)
		if *w.stream.AppendIntent != intent {
			return api.Permanent(errors.New("file append retry does not match persisted intent"))
		}
		if err := s.recoverAppend(w); err != nil {
			s.evictWriter(batch.StreamRef.ID, w)
			s.invalidateCapacity()
			return err
		}
	}
	requiresNextGeneration := w.stream.CurrentClosed ||
		(w.stream.Position > 0 && w.stream.Position > s.cfg.MaxFileBytes-int64(len(data)))
	// Reject before reserveCapacity so a doomed append never charges the
	// capacity budget.
	if requiresNextGeneration && s.generationLimitReached(w) {
		return api.Permanent(errors.New("durable file generation limit reached"))
	}
	ticket, err := s.reserveCapacity(int64(len(data)))
	if err != nil {
		return err
	}
	defer ticket.releaseIfPending(s)

	if w.stream.CurrentClosed {
		if err := s.startNextGeneration(w); err != nil {
			return err
		}
	} else if requiresNextGeneration {
		if err := s.rollover(w); err != nil {
			return err
		}
	}
	intent := fileAppendIntent(w.stream, int64(len(data)), digest)
	// The intent survived recovery above, so re-verify it still matches after
	// any generation transition; a mismatch means the retry is not the append
	// the checkpoint recorded.
	if w.stream.AppendIntent == nil {
		w.stream.AppendIntent = &intent
		if err := s.state.PutSinkStream(name, w.stream); err != nil {
			w.stream.AppendIntent = nil
			return err
		}
	} else {
		if *w.stream.AppendIntent != intent {
			return api.Permanent(errors.New("file append retry does not match persisted intent"))
		}
	}
	if err := writeFull(w.file, data); err != nil {
		return s.recoverFailedAppend(w, &ticket, err)
	}
	if err := s.fsOps().syncData(w.file); err != nil {
		return s.recoverFailedAppend(w, &ticket, err)
	}
	fromPos := w.stream.Position
	_, _ = w.crc.Write(data)
	next := w.stream
	next.Position += int64(len(data))
	next.CRC64State, err = w.crc.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return s.recoverFailedAppend(w, &ticket, err)
	}
	// A receipt can only describe bytes in a single generation.
	if recs == nil || requiresNextGeneration {
		receiptFrom, recs = fromPos, receiptRecordsFor(batch, data)
	}
	if err := s.writeAppendReceipt(w, next.Generation, receiptFrom, next.Position, recs); err != nil {
		return s.recoverFailedAppend(w, &ticket, err)
	}
	next.AppendIntent = nil
	if putErr := s.state.PutSinkStream(name, next); putErr != nil {
		var syncErr error
		persisted, found, readErr := s.state.GetSinkStream(name, w.stream.StreamRef)
		if readErr == nil && found && persisted.AppendIntent == nil &&
			persisted.Generation == next.Generation && persisted.Position == next.Position {
			// bbolt writes its meta page before fdatasync, so a readable new
			// checkpoint after a PutSinkStream error may not yet be durable on
			// disk. Re-persist to force a clean fdatasync before acknowledging.
			syncErr = s.state.PutSinkStream(name, persisted)
			if syncErr == nil {
				w.stream = persisted
				ticket.commit(s)
				return nil
			}
		} else if readErr == nil && found && persisted.Generation == w.stream.Generation &&
			persisted.Position == w.stream.Position && persisted.AppendIntent != nil &&
			*persisted.AppendIntent == *w.stream.AppendIntent {
			return s.recoverFailedAppend(w, &ticket, putErr)
		}
		// DB state is unreadable, unsynced, or ambiguous: do not truncate synced
		// bytes and do not acknowledge until a checkpoint sync succeeds.
		s.setAmbiguousAppend(batch.StreamRef.ID, ambiguousAppend{
			generation:   next.Generation,
			fromPos:      fromPos,
			toPos:        next.Position,
			digest:       digest,
			recordDigest: recordDigest,
		})
		s.evictWriter(batch.StreamRef.ID, w)
		ticket.invalidate(s)
		return errors.Join(putErr, readErr, syncErr)
	}
	w.stream = next
	ticket.commit(s)
	return nil
}

func (s *fileSink) Finalize(ctx context.Context, request api.FinalizeRequest) error {
	format, err := streamformat.Lookup(request.StreamRef.Kind)
	if err != nil {
		return api.Permanent(fmt.Errorf("finalize file stream: %w", err))
	}
	if s.cfg.Root == "" {
		return nil
	}
	if err := request.Metadata.Validate(); err != nil {
		return api.Permanent(fmt.Errorf("finalize file stream: %w", err))
	}
	family, err := streamformat.ResolveFamily(format, "", request.StreamRef, request.Resource, request.Metadata)
	if err != nil {
		return api.Permanent(fmt.Errorf("resolve file object family: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if request.Resource.ClusterName != s.cfg.ClusterID {
		return api.Permanent(fmt.Errorf("resource cluster %q does not match configured cluster %q", request.Resource.ClusterName, s.cfg.ClusterID))
	}
	streamLock := s.streamLock(request.StreamRef.ID)
	streamLock.Lock()
	defer streamLock.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	w := s.lookupWriter(request.StreamRef.ID)
	hasCheckpoint := w != nil
	var stream state.SinkStream
	if w == nil {
		var found bool
		stream, found, err = s.state.GetSinkStream(name, request.StreamRef.ID)
		if err != nil {
			return err
		}
		hasCheckpoint = found
		s.clearAmbiguousAppend(request.StreamRef.ID)
		if !found {
			stream = state.SinkStream{SinkName: name, StreamRef: request.StreamRef.ID}
		} else if !stream.CurrentClosed && (stream.ObjectKey != "" || stream.AppendIntent != nil || stream.Generation != 0 || stream.Position != 0) {
			w, err = s.getWriter(request.StreamRef, request.Resource, request.Metadata, format)
			if err != nil {
				return err
			}
			hasCheckpoint = true
		}
	}
	if w != nil {
		if w.kind != request.StreamRef.Kind {
			return api.Permanent(errors.New("file finalization record kind changed"))
		}
		if w.resource != request.Resource || !w.metadata.Equal(request.Metadata) {
			return api.Permanent(errors.New("file finalization resource identity changed"))
		}
		if w.stream.AppendIntent != nil {
			return api.Permanent(errors.New("cannot close durable-file generation with an unresolved append intent"))
		}
		if !w.stream.CurrentClosed && w.stream.Position == 0 {
			stream, err = s.discardEmptyOpenGeneration(w)
			if err != nil {
				return err
			}
			w = nil
		} else {
			if err := s.closeGeneration(w); err != nil {
				return err
			}
			stream = w.stream
		}
	}
	if stream.CurrentClosed && stream.GenerationTransition != nil {
		if err := s.abortPendingGenerationTransition(&stream, w, family); err != nil {
			return err
		}
	}
	if request.Revision < stream.FinalizedRevision || request.Revision > stream.FinalizedRevision+1 {
		return api.Permanent(fmt.Errorf("file marker revision %d is not continuous after %d", request.Revision, stream.FinalizedRevision))
	}
	if err := s.verifyClosedFiles(ctx, request.Resource, request.Metadata, stream, format); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := marker.Encode(marker.New(request, stream.ClosedObjects))
	if err != nil {
		return api.Permanent(err)
	}
	fs := s.fsOps()
	dir, err := familyPath(s.cfg.Root, family)
	if err != nil {
		return err
	}
	if err := fs.mkdirAllNoFollow(dir, 0o750); err != nil {
		return err
	}
	if err := s.removeEmptyUnclosedGenerationFile(family, uint64(len(stream.ClosedObjects)), stream, hasCheckpoint); err != nil {
		return err
	}
	markerPath, err := safeObjectPath(s.cfg.Root, family.MarkerKey(request.Revision))
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	markerStem := strings.TrimSuffix(family.MarkerName(request.Revision), ".json")
	tmpName := filepath.Join(dir, fmt.Sprintf(".%s.%s.tmp", markerStem, hex.EncodeToString(digest[:8])))
	if existing, readErr := readNoFollowWithFS(fs, markerPath); readErr == nil {
		if !bytes.Equal(existing, raw) {
			return api.Permanent(errors.New("conflicting finalization marker already exists"))
		}
		if err := fs.syncDir(dir); err != nil {
			return err
		}
		s.scanMu.RLock()
		_, _ = removeTemporaryMarkerWithFS(fs, tmpName)
		s.invalidateCapacity()
		s.scanMu.RUnlock()
		stream.FinalizedRevision = request.Revision
		stream.MarkerIntent = nil
		if err := s.state.PutSinkStream(name, stream); err != nil {
			return err
		}
		s.evictWriter(request.StreamRef.ID, w)
		return nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	intent := state.MarkerIntent{Revision: request.Revision, Path: markerPath, TempPath: tmpName, SHA256: hex.EncodeToString(digest[:])}
	if stream.MarkerIntent != nil && *stream.MarkerIntent != intent {
		return api.Permanent(errors.New("file marker intent conflicts with finalization request"))
	}
	temporaryExists := false
	if existingFile, openErr := fs.openNoFollowExisting(tmpName); openErr == nil {
		existing, readErr := io.ReadAll(existingFile)
		if readErr != nil {
			_ = existingFile.Close()
			return readErr
		}
		if !bytes.Equal(existing, raw) {
			if stream.MarkerIntent == nil {
				_ = existingFile.Close()
				return api.Permanent(errors.New("temporary marker bytes conflict with marker intent"))
			}
			if err := s.rewriteTemporaryMarker(existingFile, tmpName, existing, raw); err != nil {
				return err
			}
			temporaryExists = true
		} else {
			if err := fs.syncData(existingFile); err != nil {
				_ = existingFile.Close()
				return classifyPathError("sync temporary finalization marker", tmpName, err)
			}
			if err := existingFile.Close(); err != nil {
				return err
			}
			temporaryExists = true
		}
	} else if !errors.Is(openErr, os.ErrNotExist) {
		return openErr
	}
	var markerTicket capacityTicket
	if !temporaryExists {
		markerTicket, err = s.reserveCapacity(int64(len(raw)))
		if err != nil {
			return err
		}
		defer markerTicket.releaseIfPending(s)
	}
	if stream.MarkerIntent == nil || !temporaryExists {
		prevIntent := stream.MarkerIntent
		stream.MarkerIntent = &intent
		if err := s.state.PutSinkStream(name, stream); err != nil {
			stream.MarkerIntent = prevIntent
			return err
		}
		if w != nil {
			w.stream = stream
		}
	}
	if !temporaryExists {
		tmp, err := fs.createNoFollowExclusive(tmpName)
		if err != nil {
			return classifyPathError("create temporary finalization marker", tmpName, err)
		}
		if err := writeFull(tmp, raw); err != nil {
			_ = tmp.Close()
			markerTicket.invalidate(s)
			return err
		}
		if err := fs.syncData(tmp); err != nil {
			_ = tmp.Close()
			markerTicket.invalidate(s)
			return classifyPathError("sync temporary finalization marker", tmpName, err)
		}
		if err := tmp.Close(); err != nil {
			markerTicket.invalidate(s)
			return err
		}
		markerTicket.commit(s)
	}
	if err := fs.syncDir(dir); err != nil {
		return err
	}
	s.scanMu.RLock()
	capacityUncertain, err := publishMarkerWithFS(fs, tmpName, markerPath, raw)
	if capacityUncertain || err != nil {
		s.invalidateCapacity()
	}
	s.scanMu.RUnlock()
	if err != nil {
		return err
	}
	stream.FinalizedRevision = request.Revision
	stream.MarkerIntent = nil
	if err := s.state.PutSinkStream(name, stream); err != nil {
		s.evictWriter(request.StreamRef.ID, w)
		return err
	}
	s.evictWriter(request.StreamRef.ID, w)
	return nil
}

func (s *fileSink) rewriteTemporaryMarker(existingFile *os.File, tmpName string, existing, raw []byte) error {
	fs := s.fsOps()
	delta := int64(len(raw)) - int64(len(existing))
	var ticket capacityTicket
	if delta > 0 {
		var err error
		ticket, err = s.reserveCapacity(delta)
		if err != nil {
			_ = existingFile.Close()
			return err
		}
		defer ticket.releaseIfPending(s)
	}
	s.scanMu.RLock()
	defer s.scanMu.RUnlock()
	invGen := s.currentInvalidationGen()
	failRewrite := func(err error) error {
		_ = existingFile.Close()
		if delta > 0 {
			ticket.invalidate(s)
		} else {
			s.invalidateCapacity()
		}
		return err
	}
	if err := existingFile.Truncate(0); err != nil {
		return failRewrite(classifyPathError("truncate temporary finalization marker", tmpName, err))
	}
	if _, err := existingFile.Seek(0, io.SeekStart); err != nil {
		return failRewrite(err)
	}
	if err := writeFull(existingFile, raw); err != nil {
		return failRewrite(err)
	}
	if err := fs.syncData(existingFile); err != nil {
		return failRewrite(classifyPathError("sync temporary finalization marker", tmpName, err))
	}
	if err := existingFile.Close(); err != nil {
		if delta > 0 {
			ticket.invalidate(s)
		} else {
			s.invalidateCapacity()
		}
		return err
	}
	if delta > 0 {
		ticket.commit(s)
	} else if delta < 0 {
		s.adjustCapacityIfGen(invGen, delta)
	}
	return nil
}

func (s *fileSink) discardEmptyOpenGeneration(w *writer) (state.SinkStream, error) {
	fs := s.fsOps()
	emptyGen := w.stream.Generation
	dir, err := familyPath(s.cfg.Root, w.family)
	if err != nil {
		return state.SinkStream{}, err
	}
	emptyPath, err := safeObjectPath(s.cfg.Root, w.family.DataKey(emptyGen))
	if err != nil {
		return state.SinkStream{}, err
	}
	next := w.stream
	if emptyGen == 0 {
		if len(next.ClosedObjects) != 0 {
			return state.SinkStream{}, api.Permanent(errors.New("durable file generation 0 unexpectedly has closed objects"))
		}
		next.ObjectKey = ""
		next.Device = 0
		next.Inode = 0
		next.CRC64State = nil
		next.GenerationTransition = nil
		next.CurrentClosed = false
	} else {
		if uint64(len(next.ClosedObjects)) != emptyGen {
			return state.SinkStream{}, api.Permanent(fmt.Errorf("durable file checkpoint has %d closed objects for empty generation %d", len(next.ClosedObjects), emptyGen))
		}
		prev := next.ClosedObjects[len(next.ClosedObjects)-1]
		next.Generation = prev.Generation
		next.Position = prev.Size
		next.ObjectKey = prev.Key
		next.Device = 0
		next.Inode = 0
		next.CRC64State = nil
		next.GenerationTransition = nil
		next.CurrentClosed = true
	}
	if w.receiptFile != nil {
		_ = w.receiptFile.Close()
		w.receiptFile = nil
	}
	if w.file != nil {
		closeErr := w.file.Close()
		w.file = nil
		if closeErr != nil {
			s.deleteWriter(w.stream.StreamRef)
			return state.SinkStream{}, closeErr
		}
	}
	s.deleteWriter(w.stream.StreamRef)
	// Persist the stepped-back/cleared checkpoint BEFORE unlinking the 0-byte
	// file so a crash or DB error before commit never leaves bbolt referencing
	// an unlinked inode.
	if err := s.state.PutSinkStream(name, next); err != nil {
		return state.SinkStream{}, err
	}
	if err := fs.removeFile(emptyPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return state.SinkStream{}, err
	}
	if err := fs.syncDir(dir); err != nil {
		return state.SinkStream{}, err
	}
	return next, nil
}

func (s *fileSink) abortPendingGenerationTransition(stream *state.SinkStream, w *writer, family objectlayout.Family) error {
	fs := s.fsOps()
	dir, err := familyPath(s.cfg.Root, family)
	if err != nil {
		return err
	}
	transPath, err := safeObjectPath(s.cfg.Root, stream.GenerationTransition.ObjectKey)
	if err != nil {
		return err
	}
	if f, openErr := fs.openNoFollowRead(transPath); openErr == nil {
		info, statErr := f.Stat()
		_ = f.Close()
		if statErr != nil {
			return statErr
		}
		if info.Size() != 0 {
			return api.Permanent(errors.New("refusing to discard non-empty generation transition target"))
		}
	} else if !errors.Is(openErr, os.ErrNotExist) {
		return openErr
	}
	next := *stream
	next.GenerationTransition = nil
	if err := s.state.PutSinkStream(name, next); err != nil {
		return err
	}
	*stream = next
	if w != nil {
		w.stream = next
	}
	if err := fs.removeFile(transPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fs.syncDir(dir)
}

func (s *fileSink) removeEmptyUnclosedGenerationFile(family objectlayout.Family, generation uint64, stream state.SinkStream, hasCheckpoint bool) error {
	fs := s.fsOps()
	path, err := safeObjectPath(s.cfg.Root, family.DataKey(generation))
	if err != nil {
		return err
	}
	f, err := fs.openNoFollowRead(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	info, statErr := f.Stat()
	_ = f.Close()
	if statErr != nil {
		return statErr
	}
	if info.Size() != 0 {
		return nil
	}
	// Ensure the cleared checkpoint is durably synced in bbolt before unlinking
	// a 0-byte generation file, so power loss cannot restore an older meta page
	// still referencing this inode.
	if hasCheckpoint {
		if err := s.state.PutSinkStream(name, stream); err != nil {
			return err
		}
	}
	if err := fs.removeFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fs.syncDir(filepath.Dir(path))
}

func publishMarker(temporaryPath, markerPath string, raw []byte) (bool, error) {
	return publishMarkerWithFS(defaultFSOps(), temporaryPath, markerPath, raw)
}

func publishMarkerWithFS(fs fsOps, temporaryPath, markerPath string, raw []byte) (bool, error) {
	dir := filepath.Dir(markerPath)
	if err := fs.renameNoReplace(temporaryPath, markerPath); err != nil {
		existing, readErr := readNoFollowWithFS(fs, markerPath)
		if readErr != nil {
			return false, errors.Join(err, readErr)
		}
		if !bytes.Equal(existing, raw) {
			return false, api.Permanent(errors.Join(errors.New("conflicting finalization marker already exists"), err))
		}
		if syncErr := fs.syncDir(dir); syncErr != nil {
			return true, errors.Join(err, syncErr)
		}
		_, _ = removeTemporaryMarkerWithFS(fs, temporaryPath)
		return true, nil
	}
	return false, fs.syncDir(dir)
}

func removeTemporaryMarkerWithFS(fs fsOps, temporaryPath string) (bool, error) {
	dir := filepath.Dir(temporaryPath)
	if err := fs.removeFile(temporaryPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, classifyPathError("remove temporary finalization marker", temporaryPath, err)
	} else if errors.Is(err, os.ErrNotExist) {
		return false, fs.syncDir(dir)
	}
	return true, fs.syncDir(dir)
}

func (s *fileSink) Close(_ context.Context) error {
	for i := range s.streamLocks {
		s.streamLocks[i].Lock()
	}
	defer func() {
		for i := len(s.streamLocks) - 1; i >= 0; i-- {
			s.streamLocks[i].Unlock()
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for id, writer := range s.writers {
		if writer.file != nil {
			errs = append(errs, writer.file.Close())
			writer.file = nil
		}
		if writer.receiptFile != nil {
			errs = append(errs, writer.receiptFile.Close())
			writer.receiptFile = nil
		}
		delete(s.writers, id)
	}
	clear(s.ambiguousAppends)
	return errors.Join(errs...)
}

// CollectExpired removes only whole durable-file object families. The
// persisted cleanup phase is the tombstone: a crash resumes from either the
// canonical family path or the GC staging path and never deletes one
// generation in isolation.
func (s *fileSink) CollectExpired(ctx context.Context, now time.Time) error {
	if s.cfg.Root == "" {
		return nil
	}
	sources, err := s.state.ListSourceStreams()
	if err != nil {
		return err
	}
	var errs []error
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return errors.Join(err, errors.Join(errs...))
		}
		if err := s.collectExpiredStream(ctx, now, source); err != nil {
			errs = append(errs, fmt.Errorf("collect expired stream %q: %w", source.StreamRef, err))
		}
	}
	return errors.Join(errs...)
}

func (s *fileSink) collectExpiredStream(ctx context.Context, now time.Time, source state.SourceStream) error {
	if !source.Ended || source.RepairDeadline == nil || now.Before(source.RepairDeadline.Add(s.cfg.Retention)) {
		return nil
	}
	if _, err := os.Stat(source.Resource.LogDirectory); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	streamLock := s.streamLock(source.StreamRef)
	streamLock.Lock()
	defer streamLock.Unlock()

	stream, found, err := s.state.GetSinkStream(name, source.StreamRef)
	if err != nil {
		return err
	}
	if !found || stream.FinalizedRevision < source.AcknowledgedRevision {
		return nil
	}
	if writer := s.lookupWriter(source.StreamRef); writer != nil && writer.file != nil {
		return nil
	}
	resource := api.Resource{SandboxID: source.Resource.SandboxID, ClusterName: source.Resource.ClusterName, Namespace: source.Resource.Namespace, PodName: source.Resource.PodName, PodUID: source.Resource.PodUID, NodeName: source.Resource.NodeName, Container: source.Resource.Container}
	format, err := streamformat.Lookup(api.RecordKindContainerLog)
	if err != nil {
		return err
	}
	metadata := api.StreamMetadata{streamformat.ContainerLogDirectoryMetadata: source.Resource.LogDirectory}
	streamRef := api.StreamRef{ID: source.StreamRef, Kind: api.RecordKindContainerLog}
	family, err := streamformat.ResolveFamily(format, "", streamRef, resource, metadata)
	if err != nil {
		return err
	}
	directory, err := familyPath(s.cfg.Root, family)
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(source.StreamRef))
	gcDir := filepath.Join(s.cfg.Root, ".gc")
	staging := filepath.Join(gcDir, hex.EncodeToString(digest[:]))
	if stream.CleanupPhase == "" {
		stream.CleanupPhase = "planned"
		stream.CleanupPath = staging
		if err := s.state.PutSinkStream(name, stream); err != nil {
			return err
		}
	}
	if stream.CleanupPath != staging {
		return api.Permanent(errors.New("durable-file cleanup staging path conflicts with checkpoint"))
	}
	fs := s.fsOps()
	if stream.CleanupPhase == "planned" {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fs.mkdirAllNoFollow(gcDir, 0o700); err != nil {
			return err
		}
		s.scanMu.RLock()
		var stageErr error
		if _, err := os.Stat(staging); errors.Is(err, os.ErrNotExist) {
			if err := os.Rename(directory, staging); err != nil && !errors.Is(err, os.ErrNotExist) {
				stageErr = err
			}
		} else if err != nil {
			stageErr = err
		}
		s.scanMu.RUnlock()
		if stageErr != nil {
			return stageErr
		}
		if err := fs.syncDir(filepath.Dir(directory)); err != nil {
			return err
		}
		if err := fs.syncDir(gcDir); err != nil {
			return err
		}
		stream.CleanupPhase = "staged"
		if err := s.state.PutSinkStream(name, stream); err != nil {
			return err
		}
	}
	if stream.CleanupPhase == "staged" {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.scanMu.RLock()
		removeErr := os.RemoveAll(staging)
		s.invalidateCapacity()
		s.scanMu.RUnlock()
		if removeErr != nil {
			return removeErr
		}
		if err := fs.syncDir(gcDir); err != nil {
			return err
		}
		stream.CleanupPhase = "deleted"
		if err := s.state.PutSinkStream(name, stream); err != nil {
			return err
		}
	}
	if stream.CleanupPhase != "deleted" {
		return api.Permanent(fmt.Errorf("unknown durable-file cleanup phase %q", stream.CleanupPhase))
	}
	if err := s.removeStreamReceipt(source.StreamRef); err != nil {
		return err
	}
	s.deleteWriter(source.StreamRef)
	s.clearAmbiguousAppend(source.StreamRef)
	return s.state.DeleteStream(source.StreamRef)
}

func (s *fileSink) getWriter(streamRef api.StreamRef, resource api.Resource, metadata api.StreamMetadata, format streamformat.Format) (*writer, error) {
	family, err := streamformat.ResolveFamily(format, "", streamRef, resource, metadata)
	if err != nil {
		return nil, api.Permanent(fmt.Errorf("resolve file object family: %w", err))
	}
	if existing := s.lookupWriter(streamRef.ID); existing != nil {
		if existing.kind != streamRef.Kind {
			return nil, api.Permanent(errors.New("file stream record kind changed"))
		}
		if existing.resource != resource || !existing.metadata.Equal(metadata) || existing.family != family {
			return nil, api.Permanent(errors.New("file stream resource identity changed"))
		}
		return existing, nil
	}
	stream, found, err := s.state.GetSinkStream(name, streamRef.ID)
	if err != nil {
		return nil, err
	}
	if !found {
		stream = state.SinkStream{SinkName: name, StreamRef: streamRef.ID}
	} else if stream.StreamRef != streamRef.ID {
		return nil, api.Permanent(errors.New("durable file checkpoint stream reference mismatch"))
	}
	dir, err := familyPath(s.cfg.Root, family)
	if err != nil {
		return nil, err
	}
	path, err := safeObjectPath(s.cfg.Root, family.DataKey(stream.Generation))
	if err != nil {
		return nil, err
	}
	expectedObjectKey := family.DataKey(stream.Generation)
	if found && stream.ObjectKey != "" && stream.ObjectKey != expectedObjectKey {
		return nil, api.Permanent(errors.New("durable file object key does not match checkpoint generation"))
	}
	if found && stream.ObjectKey == "" && (stream.Position != 0 || stream.CurrentClosed || len(stream.ClosedObjects) != 0) {
		return nil, api.Permanent(errors.New("durable file checkpoint is missing its object key"))
	}
	stream.ObjectKey = expectedObjectKey
	if found {
		if err := s.validateClosedFileLayout(resource, metadata, stream, format); err != nil {
			return nil, err
		}
	}
	if stream.CurrentClosed {
		if stream.AppendIntent != nil {
			return nil, api.Permanent(errors.New("closed durable-file generation has an unresolved append intent"))
		}
		w := &writer{stream: stream, kind: streamRef.Kind, resource: resource, metadata: metadata.Clone(), family: family, crc: crc64.New(crc64.MakeTable(crc64.ECMA))}
		s.storeWriter(streamRef.ID, w)
		return w, nil
	}
	fs := s.fsOps()
	if err := fs.mkdirAllNoFollow(dir, 0o750); err != nil {
		return nil, err
	}
	f, err := fs.openNoFollow(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !found && info.Size() != 0 {
		_ = f.Close()
		s.scanMu.RLock()
		quarantineErr := quarantineOrphanWithFS(fs, s.cfg.Root, path)
		s.scanMu.RUnlock()
		if quarantineErr != nil {
			return nil, fmt.Errorf("quarantine non-empty file %s: %w", path, quarantineErr)
		}
		f, err = fs.openNoFollow(path)
		if err != nil {
			return nil, err
		}
		info, err = f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	device, inode, err := fs.fileIdentity(info)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if found && stream.Device != 0 && (stream.Device != device || stream.Inode != inode) {
		_ = f.Close()
		return nil, api.Permanent(errors.New("durable file identity does not match checkpoint"))
	}
	stream.Device = device
	stream.Inode = inode
	actualSize := info.Size()
	hadAppendIntent := found && stream.AppendIntent != nil
	if hadAppendIntent {
		intent := stream.AppendIntent
		if intent.Device != 0 && (intent.Device != device || intent.Inode != inode) {
			_ = f.Close()
			return nil, api.Permanent(errors.New("file append intent identity mismatch"))
		}
		if actualSize < intent.Position || actualSize > intent.Position+intent.Length {
			_ = f.Close()
			return nil, api.Permanent(errors.New("file append intent size conflict"))
		}
		s.scanMu.RLock()
		invGen := s.currentInvalidationGen()
		if err := f.Truncate(intent.Position); err != nil {
			s.invalidateCapacity()
			s.scanMu.RUnlock()
			_ = f.Close()
			return nil, err
		}
		if err := fs.syncData(f); err != nil {
			s.invalidateCapacity()
			s.scanMu.RUnlock()
			_ = f.Close()
			return nil, err
		}
		s.adjustCapacityIfGen(invGen, intent.Position-actualSize)
		s.scanMu.RUnlock()
		stream.Position = intent.Position
		stream.AppendIntent = nil
		actualSize = intent.Position
	}
	if actualSize != stream.Position {
		_ = f.Close()
		return nil, api.Permanent(fmt.Errorf("file position mismatch: actual=%d state=%d", actualSize, stream.Position))
	}
	if _, err := f.Seek(stream.Position, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	crc := crc64.New(crc64.MakeTable(crc64.ECMA))
	if len(stream.CRC64State) > 0 {
		if err := crc.(encoding.BinaryUnmarshaler).UnmarshalBinary(stream.CRC64State); err != nil {
			_ = f.Close()
			return nil, api.Permanent(fmt.Errorf("decode durable file CRC64 checkpoint: %w", err))
		}
	} else if stream.Position > 0 {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, err
		}
		if _, err := io.Copy(crc, io.LimitReader(f, stream.Position)); err != nil {
			_ = f.Close()
			return nil, err
		}
		if _, err := f.Seek(stream.Position, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	var restoredReceipt *appendReceipt
	if found && !stream.CurrentClosed && stream.Position > 0 {
		rec, hasRec, recErr := s.readAppendReceipt(streamRef.ID)
		if recErr != nil {
			_ = f.Close()
			return nil, recErr
		}
		if hasRec {
			restoredReceipt = &rec
		}
	}
	w := &writer{stream: stream, kind: streamRef.Kind, resource: resource, metadata: metadata.Clone(), family: family, file: f, restoredReceipt: restoredReceipt, crc: crc}
	s.storeWriter(streamRef.ID, w)
	if err := fs.syncDir(dir); err != nil {
		_ = f.Close()
		w.file = nil
		s.deleteWriter(streamRef.ID)
		return nil, err
	}
	if err := s.state.PutSinkStream(name, stream); err != nil {
		_ = f.Close()
		w.file = nil
		s.deleteWriter(streamRef.ID)
		return nil, err
	}
	return w, nil
}

func (s *fileSink) rollover(w *writer) error {
	if err := s.closeGeneration(w); err != nil {
		return err
	}
	return s.startNextGeneration(w)
}

// generationLimitReached reports whether opening another generation would
// exceed the configured generation (file-count) limit.
func (s *fileSink) generationLimitReached(w *writer) bool {
	return s.cfg.MaxFiles <= 0 || w.stream.Generation >= uint64(s.cfg.MaxFiles-1)
}

func (s *fileSink) startNextGeneration(w *writer) error {
	if s.generationLimitReached(w) {
		return api.Permanent(errors.New("durable file generation limit reached"))
	}
	nextGeneration := w.stream.Generation + 1
	dir, err := familyPath(s.cfg.Root, w.family)
	if err != nil {
		return err
	}
	path, err := safeObjectPath(s.cfg.Root, w.family.DataKey(nextGeneration))
	if err != nil {
		return err
	}
	objectKey := w.family.DataKey(nextGeneration)
	if w.stream.GenerationTransition == nil {
		w.stream.GenerationTransition = &state.GenerationTransition{FromGeneration: w.stream.Generation, ToGeneration: nextGeneration, ObjectKey: objectKey}
		if err := s.state.PutSinkStream(name, w.stream); err != nil {
			w.stream.GenerationTransition = nil
			return err
		}
	} else if w.stream.GenerationTransition.FromGeneration != w.stream.Generation || w.stream.GenerationTransition.ToGeneration != nextGeneration || w.stream.GenerationTransition.ObjectKey != objectKey {
		return api.Permanent(errors.New("generation transition conflicts with checkpoint"))
	}
	fs := s.fsOps()
	f, err := fs.openNoFollow(path)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	if info.Size() != 0 {
		_ = f.Close()
		return api.Permanent(errors.New("refusing to adopt next generation"))
	}
	device, inode, err := fs.fileIdentity(info)
	if err != nil {
		_ = f.Close()
		return err
	}
	if err := fs.syncDir(dir); err != nil {
		_ = f.Close()
		return err
	}
	next := w.stream
	next.Generation = nextGeneration
	next.Position = 0
	next.Device = device
	next.Inode = inode
	next.CRC64State = nil
	next.CurrentClosed = false
	next.ObjectKey = objectKey
	next.GenerationTransition = nil
	if err := s.state.PutSinkStream(name, next); err != nil {
		_ = f.Close()
		s.deleteWriter(w.stream.StreamRef)
		return err
	}
	w.stream = next
	w.file = f
	w.crc = crc64.New(crc64.MakeTable(crc64.ECMA))
	return nil
}

func (s *fileSink) closeGeneration(w *writer) error {
	if w.receiptFile != nil {
		_ = w.receiptFile.Close()
		w.receiptFile = nil
	}
	w.restoredReceipt, w.receiptDone = nil, 0
	if w.file == nil {
		return nil
	}
	if w.stream.AppendIntent != nil {
		return api.Permanent(errors.New("cannot close durable-file generation with an unresolved append intent"))
	}
	if err := s.fsOps().syncData(w.file); err != nil {
		return err
	}
	if err := w.file.Close(); err != nil {
		w.file = nil
		s.deleteWriter(w.stream.StreamRef)
		return err
	}
	w.file = nil
	next := w.stream
	next.CurrentClosed = true
	crc := strconv.FormatUint(w.crc.Sum64(), 10)
	object := state.ClosedObject{Key: filepath.ToSlash(next.ObjectKey), Generation: next.Generation, Size: next.Position, CRC64: crc}
	if len(next.ClosedObjects) == 0 || next.ClosedObjects[len(next.ClosedObjects)-1].Generation != object.Generation {
		next.ClosedObjects = append(append([]state.ClosedObject(nil), next.ClosedObjects...), object)
	}
	if err := s.state.PutSinkStream(name, next); err != nil {
		s.deleteWriter(w.stream.StreamRef)
		return err
	}
	w.stream = next
	return nil
}

func familyPath(root string, family objectlayout.Family) (string, error) {
	if family.Directory() == "" {
		return "", api.Permanent(errors.New("file object family has an empty directory"))
	}
	return safeObjectPath(root, family.Directory())
}

func writeFull(file *os.File, data []byte) error {
	for len(data) > 0 {
		written, err := file.Write(data)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}

func fileAppendIntent(stream state.SinkStream, length int64, digest [sha256.Size]byte) state.AppendIntent {
	return state.AppendIntent{
		Position: stream.Position,
		Length:   length,
		SHA256:   hex.EncodeToString(digest[:]),
		Device:   stream.Device,
		Inode:    stream.Inode,
	}
}

func (s *fileSink) recoverAppend(w *writer) error {
	if w.receiptFile != nil {
		_ = w.receiptFile.Close()
		w.receiptFile = nil
	}
	intent := w.stream.AppendIntent
	if intent == nil {
		return nil
	}
	if w.file == nil {
		return errors.New("cannot recover append without an open file")
	}
	s.scanMu.RLock()
	if err := w.file.Truncate(intent.Position); err != nil {
		s.scanMu.RUnlock()
		return err
	}
	if err := s.fsOps().syncData(w.file); err != nil {
		s.scanMu.RUnlock()
		return err
	}
	s.scanMu.RUnlock()
	if _, err := w.file.Seek(intent.Position, io.SeekStart); err != nil {
		return err
	}
	crc := crc64.New(crc64.MakeTable(crc64.ECMA))
	if len(w.stream.CRC64State) > 0 {
		if err := crc.(encoding.BinaryUnmarshaler).UnmarshalBinary(w.stream.CRC64State); err != nil {
			return err
		}
	}
	w.crc = crc
	return nil
}

func (s *fileSink) recoverFailedAppend(w *writer, ticket *capacityTicket, cause error) error {
	recoveryErr := s.recoverAppend(w)
	if recoveryErr != nil {
		s.evictWriter(w.stream.StreamRef, w)
		ticket.invalidate(s)
	} else {
		ticket.releaseIfPending(s)
	}
	return errors.Join(cause, recoveryErr)
}

func (s *fileSink) currentInvalidationGen() uint64 {
	s.mu.Lock()
	gen := s.invalidationGen
	s.mu.Unlock()
	return gen
}

func (s *fileSink) adjustCapacityIfGen(invGen uint64, delta int64) {
	if delta == 0 {
		return
	}
	s.mu.Lock()
	if s.capacityKnown && invGen == s.invalidationGen {
		s.adjustCapacityLocked(delta)
	} else {
		s.invalidateCapacityLocked()
	}
	s.mu.Unlock()
}

func (s *fileSink) reserveCapacity(additional int64) (capacityTicket, error) {
	if additional < 0 {
		return capacityTicket{}, api.Permanent(errors.New("durable file capacity reservation cannot be negative"))
	}
	if s.cfg.Root == "" || s.cfg.MaxTotalBytes <= 0 {
		return capacityTicket{}, nil
	}
	if additional > s.cfg.MaxTotalBytes {
		return capacityTicket{}, api.Permanent(fmt.Errorf("durable file reservation %d exceeds total-byte limit %d", additional, s.cfg.MaxTotalBytes))
	}
	s.mu.Lock()
	if !s.capacityKnown {
		s.mu.Unlock()

		// Hold scanMu exclusively across WalkDir so no file truncation, deletion,
		// or cross-directory rename (quarantine / GC / marker publish) can move or
		// shrink files mid-scan. Concurrent appends/marker creations proceed and
		// are bounded conservatively by unscannedGrowth + capacityInFlight.
		s.scanMu.Lock()
		s.mu.Lock()
		if !s.capacityKnown {
			startGrowth := s.unscannedGrowth
			startInFlight := s.capacityInFlight
			startInvGen := s.invalidationGen
			s.mu.Unlock()

			used, err := measureCapacity(s.cfg.Root)
			if err != nil {
				s.scanMu.Unlock()
				return capacityTicket{}, err
			}

			s.mu.Lock()
			s.scanMu.Unlock()
			if !s.capacityKnown {
				if startInvGen == s.invalidationGen && startGrowth == s.unscannedGrowth && startInFlight == 0 && s.capacityInFlight == 0 {
					s.capacityUsed = used
					s.capacityKnown = true
				} else {
					growth := s.unscannedGrowth - startGrowth
					headroom := s.cfg.MaxTotalBytes - used
					if used > s.cfg.MaxTotalBytes || growth > uint64(headroom) ||
						s.capacityInFlight > headroom-int64(growth) ||
						additional > headroom-int64(growth)-s.capacityInFlight {
						s.mu.Unlock()
						return capacityTicket{}, capacityExhaustedError{limit: s.cfg.MaxTotalBytes}
					}
					s.capacityInFlight += additional
					ticket := capacityTicket{bytes: additional, invGen: s.invalidationGen, pending: true}
					s.mu.Unlock()
					return ticket, nil
				}
			}
		} else {
			s.scanMu.Unlock()
		}
	}
	if s.capacityUsed > s.cfg.MaxTotalBytes || s.capacityInFlight > s.cfg.MaxTotalBytes-s.capacityUsed || additional > s.cfg.MaxTotalBytes-s.capacityUsed-s.capacityInFlight {
		s.mu.Unlock()
		return capacityTicket{}, capacityExhaustedError{limit: s.cfg.MaxTotalBytes}
	}
	s.capacityInFlight += additional
	ticket := capacityTicket{bytes: additional, invGen: s.invalidationGen, pending: true}
	s.mu.Unlock()
	return ticket, nil
}

func measureCapacity(root string) (int64, error) {
	var used int64
	receiptsDir := filepath.Join(root, receiptsDirName)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path == receiptsDir {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Size() > math.MaxInt64-used {
			return api.Permanent(errors.New("durable file capacity exceeds int64"))
		}
		used += info.Size()
		return nil
	})
	return used, err
}

func (s *fileSink) adjustCapacityLocked(delta int64) {
	if !s.capacityKnown {
		return
	}
	if (delta > 0 && s.capacityUsed > math.MaxInt64-delta) || delta == math.MinInt64 || (delta < 0 && s.capacityUsed < -delta) {
		s.invalidateCapacityLocked()
		return
	}
	s.capacityUsed += delta
}

func (s *fileSink) invalidateCapacity() {
	s.mu.Lock()
	s.invalidateCapacityLocked()
	s.mu.Unlock()
}

func (s *fileSink) invalidateCapacityLocked() {
	s.capacityUsed = 0
	s.capacityKnown = false
	s.invalidationGen++
}

func (s *fileSink) validateClosedFileLayout(resource api.Resource, metadata api.StreamMetadata, stream state.SinkStream, format streamformat.Format) error {
	family, err := streamformat.ResolveFamily(format, "", api.StreamRef{ID: stream.StreamRef, Kind: format.Kind()}, resource, metadata)
	if err != nil {
		return api.Permanent(fmt.Errorf("resolve file object family: %w", err))
	}
	if _, err := familyPath(s.cfg.Root, family); err != nil {
		return err
	}
	expectedClosed := stream.Generation
	if stream.CurrentClosed {
		if expectedClosed == ^uint64(0) {
			return api.Permanent(errors.New("durable file checkpoint generation overflows closed-object count"))
		}
		expectedClosed++
	}
	if uint64(len(stream.ClosedObjects)) != expectedClosed {
		return api.Permanent(fmt.Errorf("durable file checkpoint has %d closed objects for generation %d (closed=%t)", len(stream.ClosedObjects), stream.Generation, stream.CurrentClosed))
	}
	for index, object := range stream.ClosedObjects {
		if object.Generation != uint64(index) {
			return api.Permanent(fmt.Errorf("closed file generation %d is not continuous at index %d", object.Generation, index))
		}
		expectedKey := family.DataKey(object.Generation)
		if object.Key != expectedKey {
			return api.Permanent(fmt.Errorf("closed file generation %d has unexpected object key %q", object.Generation, object.Key))
		}
	}
	if stream.CurrentClosed {
		current := stream.ClosedObjects[len(stream.ClosedObjects)-1]
		if current.Key != stream.ObjectKey || current.Size != stream.Position {
			return api.Permanent(errors.New("closed file checkpoint does not match the current generation"))
		}
	}
	return nil
}

func (s *fileSink) verifyClosedFiles(ctx context.Context, resource api.Resource, metadata api.StreamMetadata, stream state.SinkStream, format streamformat.Format) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.validateClosedFileLayout(resource, metadata, stream, format); err != nil {
		return err
	}
	fs := s.fsOps()
	for _, object := range stream.ClosedObjects {
		if err := ctx.Err(); err != nil {
			return err
		}
		path, err := safeObjectPath(s.cfg.Root, object.Key)
		if err != nil {
			return err
		}
		file, err := fs.openNoFollowRead(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return api.Permanent(fmt.Errorf("closed file %s is missing: %w", object.Key, err))
			}
			return err
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != object.Size {
			_ = file.Close()
			return api.Permanent(fmt.Errorf("closed file %s changed size or type", object.Key))
		}
		checksum := crc64.New(crc64.MakeTable(crc64.ECMA))
		if _, err := io.Copy(checksum, contextReader{ctx: ctx, reader: file}); err != nil {
			_ = file.Close()
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
		if strconv.FormatUint(checksum.Sum64(), 10) != object.CRC64 {
			return api.Permanent(fmt.Errorf("closed file %s changed checksum", object.Key))
		}
	}
	return nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}

func readNoFollowWithFS(fs fsOps, path string) ([]byte, error) {
	file, err := fs.openNoFollowRead(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(file)
}

func safeObjectPath(root, key string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(key))
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", api.Permanent(errors.New("unsafe durable file object key"))
	}
	path := filepath.Join(root, clean)
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", api.Permanent(errors.New("durable file object escapes root"))
	}
	return path, nil
}

func quarantineOrphanWithFS(fs fsOps, root, path string) error {
	dir := filepath.Join(root, ".quarantine")
	if err := fs.mkdirAllNoFollow(dir, 0o700); err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(path))
	destination := filepath.Join(dir, fmt.Sprintf("%d-%s-%s", time.Now().UTC().UnixNano(), hex.EncodeToString(digest[:6]), filepath.Base(path)))
	if err := os.Rename(path, destination); err != nil {
		return err
	}
	if err := fs.syncDir(filepath.Dir(path)); err != nil {
		return err
	}
	return fs.syncDir(dir)
}

func batchRecordDigest(batch api.Batch) [sha256.Size]byte {
	h := sha256.New()
	var num [8]byte
	writeBytes := func(b []byte) {
		binary.LittleEndian.PutUint64(num[:], uint64(len(b)))
		_, _ = h.Write(num[:])
		_, _ = h.Write(b)
	}
	writeStr := func(s string) { writeBytes([]byte(s)) }
	writeStr(batch.StreamRef.ID)
	writeStr(string(batch.StreamRef.Kind))
	binary.LittleEndian.PutUint64(num[:], uint64(len(batch.Items)))
	_, _ = h.Write(num[:])
	for _, item := range batch.Items {
		writeStr(item.RecordID)
		writeStr(string(item.Record.Kind))
		keys := slices.Sorted(maps.Keys(item.Record.Attributes))
		binary.LittleEndian.PutUint64(num[:], uint64(len(keys)))
		_, _ = h.Write(num[:])
		for _, k := range keys {
			writeStr(k)
			writeStr(item.Record.Attributes[k])
		}
		writeBytes(item.Record.Body)
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

func encodeAppendReceipt(rec appendReceipt) []byte {
	raw := make([]byte, receiptHeaderSize, receiptHeaderSize+len(rec.records)*receiptRecordSize+sha256.Size)
	copy(raw[0:8], appendReceiptMagic[:])
	binary.LittleEndian.PutUint64(raw[8:16], rec.generation)
	binary.LittleEndian.PutUint64(raw[16:24], uint64(rec.fromPos))
	binary.LittleEndian.PutUint64(raw[24:32], uint64(rec.toPos))
	binary.LittleEndian.PutUint32(raw[32:36], uint32(len(rec.records)))
	for _, r := range rec.records {
		raw = binary.LittleEndian.AppendUint64(append(raw, r.digest[:]...), uint64(r.size))
	}
	checksum := sha256.Sum256(raw)
	return append(raw, checksum[:]...)
}

func decodeAppendReceipt(raw []byte) (appendReceipt, bool) {
	if len(raw) < receiptHeaderSize+sha256.Size || len(raw) > maxReceiptSize || !bytes.Equal(raw[:8], appendReceiptMagic[:]) {
		return appendReceipt{}, false
	}
	body, n := raw[:len(raw)-sha256.Size], int(binary.LittleEndian.Uint32(raw[32:36]))
	checksum := sha256.Sum256(body)
	rec := appendReceipt{generation: binary.LittleEndian.Uint64(raw[8:16]), fromPos: int64(binary.LittleEndian.Uint64(raw[16:24])), toPos: int64(binary.LittleEndian.Uint64(raw[24:32]))}
	if !bytes.Equal(checksum[:], raw[len(body):]) || len(body) != receiptHeaderSize+n*receiptRecordSize || n == 0 || rec.fromPos < 0 || rec.toPos < rec.fromPos {
		return appendReceipt{}, false
	}
	var sum int64
	for i := range n {
		off := receiptHeaderSize + i*receiptRecordSize
		r := receiptRecord{size: int64(binary.LittleEndian.Uint64(raw[off+sha256.Size : off+receiptRecordSize]))}
		copy(r.digest[:], raw[off:off+sha256.Size])
		if sum += r.size; r.size < 0 || sum < 0 {
			return appendReceipt{}, false
		}
		rec.records = append(rec.records, r)
	}
	return rec, sum == rec.toPos-rec.fromPos
}

func (s *fileSink) streamReceiptPath(streamRef string) string {
	sum := sha256.Sum256([]byte(streamRef))
	return filepath.Join(s.cfg.Root, receiptsDirName, hex.EncodeToString(sum[:])+".bin")
}

func (s *fileSink) ensureReceiptFile(w *writer) (*os.File, error) {
	if w.receiptFile != nil {
		return w.receiptFile, nil
	}
	fs := s.fsOps()
	receiptPath := s.streamReceiptPath(w.stream.StreamRef)
	receiptDir := filepath.Dir(receiptPath)
	rf, err := fs.openNoFollowExisting(receiptPath)
	if errors.Is(err, os.ErrNotExist) {
		if err := fs.mkdirAllNoFollow(receiptDir, 0o700); err != nil {
			return nil, err
		}
		cf, createErr := fs.createNoFollowExclusive(receiptPath)
		if createErr == nil {
			if closeErr := cf.Close(); closeErr != nil {
				return nil, closeErr
			}
		} else if !errors.Is(createErr, os.ErrExist) {
			return nil, createErr
		}
		rf, err = fs.openNoFollowExisting(receiptPath)
	}
	if err != nil {
		return nil, err
	}
	if err := fs.syncDir(receiptDir); err != nil {
		_ = rf.Close()
		return nil, err
	}
	w.receiptFile = rf
	return rf, nil
}

func (s *fileSink) writeAppendReceipt(w *writer, generation uint64, fromPos, toPos int64, records []receiptRecord) error {
	rf, err := s.ensureReceiptFile(w)
	if err != nil {
		return err
	}
	raw := encodeAppendReceipt(appendReceipt{
		generation: generation,
		fromPos:    fromPos,
		toPos:      toPos,
		records:    records,
	})
	if _, err := rf.Seek(0, io.SeekStart); err != nil {
		_ = rf.Close()
		w.receiptFile = nil
		return err
	}
	if err := writeFull(rf, raw); err != nil {
		_ = rf.Close()
		w.receiptFile = nil
		return err
	}
	if err := rf.Truncate(int64(len(raw))); err != nil {
		_ = rf.Close()
		w.receiptFile = nil
		return err
	}
	if err := s.fsOps().syncData(rf); err != nil {
		_ = rf.Close()
		w.receiptFile = nil
		return err
	}
	return nil
}

func (s *fileSink) readAppendReceipt(streamRef string) (appendReceipt, bool, error) {
	if s.cfg.Root == "" {
		return appendReceipt{}, false, nil
	}
	fs := s.fsOps()
	f, err := fs.openNoFollowRead(s.streamReceiptPath(streamRef))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return appendReceipt{}, false, nil
		}
		return appendReceipt{}, false, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxReceiptSize+1))
	closeErr := f.Close()
	if readErr != nil {
		return appendReceipt{}, false, readErr
	}
	if closeErr != nil {
		return appendReceipt{}, false, closeErr
	}
	rec, ok := decodeAppendReceipt(raw)
	return rec, ok, nil
}

func (s *fileSink) removeStreamReceipt(streamRef string) error {
	if s.cfg.Root == "" {
		return nil
	}
	fs := s.fsOps()
	receiptPath := s.streamReceiptPath(streamRef)
	if err := fs.removeFile(receiptPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := fs.syncDir(filepath.Dir(receiptPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func verifyCommittedTail(f *os.File, fromPos, length int64, want [sha256.Size]byte) (bool, error) {
	if f == nil || fromPos < 0 || length < 0 {
		return false, nil
	}
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(f, fromPos, length))
	if err != nil {
		return false, err
	}
	if n != length {
		return false, nil
	}
	var got [sha256.Size]byte
	h.Sum(got[:0])
	return got == want, nil
}
