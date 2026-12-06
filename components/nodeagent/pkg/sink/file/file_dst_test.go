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
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/marker"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"github.com/alibaba/opensandbox/nodeagent/pkg/streamformat"
)

var errInjectedIO = errors.New("injected I/O error")

type simInodeRecord struct {
	info os.FileInfo
	ino  uint64
}

// simFS models a POSIX directory hierarchy with explicit page-cache vs durable
// disk state so crash-consistency, torn writes, and directory-entry durability
// can be tested deterministically on both macOS and Linux.
type simFS struct {
	root string

	mu                 sync.Mutex
	nextIno            uint64
	inodes             []simInodeRecord
	pathInodes         map[string]uint64
	durableDirs        map[string]bool
	unsyncedParentDirs map[string]bool
	durableEntries     map[string]uint64
	durableData        map[uint64][]byte
	openHandles        []*os.File

	hookMu     sync.RWMutex
	faultHook  func(op, path string) error
	onOpenRead func(path string)
}

func canonicalizeSimPath(rawPath string) string {
	clean := filepath.Clean(rawPath)
	abs, err := filepath.Abs(clean)
	if err != nil {
		return clean
	}
	if resolved, resolveErr := filepath.EvalSymlinks(abs); resolveErr == nil {
		return resolved
	}
	// Resolve deepest existing ancestor (e.g. /var -> /private/var on macOS) without
	// resolving a leaf symlink itself.
	if info, lerr := os.Lstat(abs); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		if resolvedParent, perr := filepath.EvalSymlinks(filepath.Dir(abs)); perr == nil {
			return filepath.Join(resolvedParent, filepath.Base(abs))
		}
		return abs
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		if resolvedParent, perr := filepath.EvalSymlinks(parent); perr == nil {
			out := resolvedParent
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return out
		}
		cur = parent
	}
}

func newSimFS(rawRoot string) *simFS {
	rawRoot = canonicalizeSimPath(rawRoot)
	parent := filepath.Dir(rawRoot)
	return &simFS{
		root:               rawRoot,
		nextIno:            1,
		pathInodes:         make(map[string]uint64),
		durableDirs:        map[string]bool{parent: true},
		unsyncedParentDirs: make(map[string]bool),
		durableEntries:     make(map[string]uint64),
		durableData:        make(map[uint64][]byte),
	}
}

func (fs *simFS) setFaultHook(fn func(op, path string) error) {
	fs.hookMu.Lock()
	fs.faultHook = fn
	fs.hookMu.Unlock()
}

func (fs *simFS) setOpenReadHook(fn func(path string)) {
	fs.hookMu.Lock()
	fs.onOpenRead = fn
	fs.hookMu.Unlock()
}

func (fs *simFS) checkFault(op, path string) error {
	fs.hookMu.RLock()
	fn := fs.faultHook
	fs.hookMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(op, path)
}

func (fs *simFS) ops() fsOps {
	return fsOps{
		openNoFollow: func(path string) (*os.File, error) {
			return fs.openWithFlags(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o640)
		},
		openNoFollowRead: func(path string) (*os.File, error) {
			fs.hookMu.RLock()
			readHook := fs.onOpenRead
			fs.hookMu.RUnlock()
			if readHook != nil {
				readHook(filepath.Clean(path))
			}
			return fs.openWithFlags(path, os.O_RDONLY, 0)
		},
		openNoFollowExisting: func(path string) (*os.File, error) {
			return fs.openWithFlags(path, os.O_RDWR, 0)
		},
		createNoFollowExclusive: func(path string) (*os.File, error) {
			return fs.openWithFlags(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
		},
		mkdirAllNoFollow: fs.mkdirAllNoFollow,
		syncData:         fs.syncData,
		renameNoReplace:  fs.renameNoReplace,
		removeFile:       fs.removeFile,
		syncDir:          fs.syncDir,
		fileIdentity:     fs.fileIdentity,
	}
}

func (fs *simFS) verifyNoSymlinkChain(clean string, includeLeaf bool) error {
	if !filepath.IsAbs(clean) {
		return api.Permanent(fmt.Errorf("durable path %q must be absolute", clean))
	}
	rel, err := filepath.Rel(fs.root, clean)
	if err != nil || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		// Outside root (e.g. root itself during initialization): check leaf Lstat if present.
		if info, lerr := os.Lstat(clean); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return api.Permanent(fmt.Errorf("symlink not allowed at %q", clean))
		}
		return nil
	}
	cur := fs.root
	if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		return api.Permanent(fmt.Errorf("symlink not allowed at %q", cur))
	}
	if rel == "." {
		return nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	limit := len(parts)
	if !includeLeaf {
		limit--
	}
	for i := 0; i < limit; i++ {
		cur = filepath.Join(cur, parts[i])
		info, lerr := os.Lstat(cur)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				return lerr
			}
			return lerr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return api.Permanent(fmt.Errorf("symlink not allowed at %q", cur))
		}
		if i < len(parts)-1 && !info.IsDir() {
			return api.Permanent(fmt.Errorf("non-directory component %q", cur))
		}
	}
	if !includeLeaf {
		if info, lerr := os.Lstat(clean); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return api.Permanent(fmt.Errorf("symlink not allowed at %q", clean))
		}
	}
	return nil
}

func (fs *simFS) openWithFlags(path string, flags int, mode os.FileMode) (*os.File, error) {
	if !filepath.IsAbs(filepath.Clean(path)) {
		return nil, api.Permanent(fmt.Errorf("durable path %q must be absolute", path))
	}
	clean := canonicalizeSimPath(path)
	if err := fs.checkFault("open", clean); err != nil {
		return nil, err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()

	if err := fs.verifyNoSymlinkChain(clean, false); err != nil {
		return nil, err
	}
	if info, lerr := os.Lstat(clean); lerr == nil {
		if flags&os.O_EXCL != 0 {
			return nil, api.Permanent(fmt.Errorf("open durable file %q: %w", clean, os.ErrExist))
		}
		if !info.Mode().IsRegular() {
			return nil, api.Permanent(fmt.Errorf("durable file target %q is not a regular file", clean))
		}
	}
	f, err := os.OpenFile(clean, flags, mode)
	if err != nil {
		if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrPermission) {
			return nil, api.Permanent(err)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, api.Permanent(fmt.Errorf("durable file target %q is not a regular file", clean))
	}
	ino := fs.bindInodeLocked(clean, info)
	if _, ok := fs.durableData[ino]; !ok {
		// Newly created file starts with empty durable data until syncData.
		fs.durableData[ino] = nil
	}
	fs.openHandles = append(fs.openHandles, f)
	return f, nil
}

func (fs *simFS) bindInodeLocked(clean string, info os.FileInfo) uint64 {
	if existing, ok := fs.pathInodes[clean]; ok {
		for i := range fs.inodes {
			if fs.inodes[i].ino == existing {
				fs.inodes[i].info = info
				return existing
			}
		}
	}
	for _, rec := range fs.inodes {
		if os.SameFile(rec.info, info) {
			fs.pathInodes[clean] = rec.ino
			return rec.ino
		}
	}
	ino := fs.nextIno
	fs.nextIno++
	fs.inodes = append(fs.inodes, simInodeRecord{info: info, ino: ino})
	fs.pathInodes[clean] = ino
	return ino
}

func (fs *simFS) fileIdentity(info os.FileInfo) (uint64, uint64, error) {
	if err := fs.checkFault("identity", ""); err != nil {
		return 0, 0, err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, rec := range fs.inodes {
		if os.SameFile(rec.info, info) {
			return 1, rec.ino, nil
		}
	}
	ino := fs.nextIno
	fs.nextIno++
	fs.inodes = append(fs.inodes, simInodeRecord{info: info, ino: ino})
	return 1, ino, nil
}

func (fs *simFS) mkdirAllNoFollow(path string, mode os.FileMode) error {
	if !filepath.IsAbs(filepath.Clean(path)) {
		return api.Permanent(fmt.Errorf("durable directory path %q must be absolute", path))
	}
	clean := canonicalizeSimPath(path)
	if err := fs.checkFault("mkdir", clean); err != nil {
		return err
	}

	// Build ancestor chain starting at root (or parent of root when creating root itself).
	var chain []string
	if clean == fs.root {
		chain = []string{fs.root}
	} else {
		rel, err := filepath.Rel(fs.root, clean)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return api.Permanent(fmt.Errorf("directory %q escapes root %q", clean, fs.root))
		}
		cur := fs.root
		chain = append(chain, cur)
		if rel != "." {
			for _, part := range strings.Split(rel, string(filepath.Separator)) {
				cur = filepath.Join(cur, part)
				chain = append(chain, cur)
			}
		}
	}

	for _, target := range chain {
		parent := filepath.Dir(target)
		fs.mu.Lock()
		if info, lerr := os.Lstat(target); lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				fs.mu.Unlock()
				return api.Permanent(fmt.Errorf("non-directory at %q", target))
			}
			needsSync := fs.unsyncedParentDirs[parent]
			fs.mu.Unlock()
			if needsSync {
				if err := fs.syncDir(parent); err != nil {
					return err
				}
			}
			continue
		}
		if err := os.Mkdir(target, mode); err != nil && !errors.Is(err, os.ErrExist) {
			fs.mu.Unlock()
			return err
		}
		fs.unsyncedParentDirs[parent] = true
		fs.mu.Unlock()

		if err := fs.syncDir(parent); err != nil {
			return err
		}
	}
	return nil
}

func (fs *simFS) syncData(f *os.File) error {
	clean := canonicalizeSimPath(f.Name())
	if err := fs.checkFault("syncData", clean); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(clean)
	if err != nil {
		return err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	ino := fs.bindInodeLocked(clean, info)
	fs.durableData[ino] = slices.Clone(raw)
	return nil
}

func (fs *simFS) renameNoReplace(oldPath, newPath string) error {
	cleanOld := canonicalizeSimPath(oldPath)
	cleanNew := canonicalizeSimPath(newPath)
	if err := fs.checkFault("rename", cleanNew); err != nil {
		return err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()

	if err := fs.verifyNoSymlinkChain(cleanOld, false); err != nil {
		return err
	}
	if err := fs.verifyNoSymlinkChain(cleanNew, false); err != nil {
		return err
	}
	if _, err := os.Lstat(cleanNew); err == nil {
		return api.Permanent(fmt.Errorf("publish finalization marker %q: %w", cleanNew, os.ErrExist))
	}
	if err := os.Link(cleanOld, cleanNew); err != nil {
		if errors.Is(err, os.ErrExist) {
			return api.Permanent(err)
		}
		return err
	}
	if err := os.Remove(cleanOld); err != nil {
		return err
	}
	if ino, ok := fs.pathInodes[cleanOld]; ok {
		delete(fs.pathInodes, cleanOld)
		fs.pathInodes[cleanNew] = ino
	}
	return nil
}

func (fs *simFS) removeFile(path string) error {
	clean := canonicalizeSimPath(path)
	if err := fs.checkFault("remove", clean); err != nil {
		return err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()

	if err := fs.verifyNoSymlinkChain(clean, false); err != nil {
		return err
	}
	info, err := os.Lstat(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.ErrNotExist
		}
		return err
	}
	if info.IsDir() {
		return api.Permanent(fmt.Errorf("remove durable file %q: is a directory", clean))
	}
	if err := os.Remove(clean); err != nil {
		return err
	}
	delete(fs.pathInodes, clean)
	return nil
}

func (fs *simFS) syncDir(path string) error {
	clean := canonicalizeSimPath(path)
	if err := fs.checkFault("syncDir", clean); err != nil {
		return err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()

	if clean != filepath.Dir(fs.root) {
		if err := fs.verifyNoSymlinkChain(clean, true); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(clean)
	if err != nil {
		return err
	}
	prefix := clean + string(filepath.Separator)
	// Remove stale direct children in durableEntries and durableDirs that were unlinked in clean.
	liveChildren := make(map[string]os.DirEntry, len(entries))
	for _, entry := range entries {
		liveChildren[filepath.Join(clean, entry.Name())] = entry
	}
	for p := range fs.durableEntries {
		if filepath.Dir(p) == clean {
			if _, ok := liveChildren[p]; !ok {
				delete(fs.durableEntries, p)
			}
		}
	}
	for d := range fs.durableDirs {
		if d != clean && strings.HasPrefix(d, prefix) {
			rel, _ := filepath.Rel(clean, d)
			top := filepath.Join(clean, strings.Split(rel, string(filepath.Separator))[0])
			if entry, ok := liveChildren[top]; !ok || !entry.IsDir() {
				delete(fs.durableDirs, d)
			}
		}
	}
	fs.durableDirs[clean] = true
	for childPath, entry := range liveChildren {
		if entry.IsDir() {
			fs.durableDirs[childPath] = true
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() {
			continue
		}
		ino := fs.bindInodeLocked(childPath, info)
		fs.durableEntries[childPath] = ino
	}
	delete(fs.unsyncedParentDirs, clean)
	return nil
}

// Crash simulates sudden power loss: closes volatile OS file descriptors of the
// crashed process, reverts unsynced directory entries to the last syncDir, and
// applies either strict fdatasync rollback (rng == nil) or FoundationDB-style
// Buggify partial/torn page-cache flushes on unsynced file writes.
func (fs *simFS) Crash(rng *rand.Rand) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	for _, h := range fs.openHandles {
		_ = h.Close()
	}
	fs.openHandles = nil
	clear(fs.unsyncedParentDirs)

	liveBytes := make(map[uint64][]byte)
	for path, ino := range fs.pathInodes {
		if raw, err := os.ReadFile(path); err == nil {
			liveBytes[ino] = raw
		}
	}

	postCrash := make(map[uint64][]byte, len(fs.durableEntries))
	for _, ino := range fs.durableEntries {
		synced := fs.durableData[ino]
		live, hasLive := liveBytes[ino]
		if !hasLive || bytes.Equal(live, synced) || rng == nil {
			postCrash[ino] = slices.Clone(synced)
			continue
		}
		if len(live) > len(synced) && bytes.Equal(live[:len(synced)], synced) {
			extra := len(live) - len(synced)
			switch rng.IntN(4) {
			case 0:
				postCrash[ino] = slices.Clone(synced)
			case 1:
				k := 1 + rng.IntN(extra)
				postCrash[ino] = slices.Clone(live[:len(synced)+k])
			case 2:
				k := 1 + rng.IntN(extra)
				torn := slices.Clone(live[:len(synced)+k])
				for i := len(synced); i < len(torn); i++ {
					torn[i] ^= 0xa5
				}
				postCrash[ino] = torn
			default:
				torn := slices.Clone(live)
				torn[len(torn)-1] ^= 0xff
				postCrash[ino] = torn
			}
		} else {
			if rng.IntN(2) == 0 {
				postCrash[ino] = slices.Clone(synced)
			} else {
				postCrash[ino] = slices.Clone(live)
			}
		}
	}

	if !fs.durableDirs[fs.root] {
		_ = os.RemoveAll(fs.root)
		clear(fs.pathInodes)
		fs.inodes = nil
		return nil
	}

	// Remove non-durable files and collect directories bottom-up.
	var existingDirs []string
	_ = filepath.WalkDir(fs.root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		clean := filepath.Clean(p)
		if d.IsDir() {
			existingDirs = append(existingDirs, clean)
			return nil
		}
		if _, keep := fs.durableEntries[clean]; !keep {
			_ = os.Remove(clean)
		}
		return nil
	})
	sort.Slice(existingDirs, func(i, j int) bool { return len(existingDirs[i]) > len(existingDirs[j]) })
	for _, d := range existingDirs {
		if !fs.durableDirs[d] {
			_ = os.RemoveAll(d)
		}
	}

	// Ensure all durable directories exist.
	durableDirList := make([]string, 0, len(fs.durableDirs))
	for d := range fs.durableDirs {
		if d == fs.root || strings.HasPrefix(d, fs.root+string(filepath.Separator)) {
			durableDirList = append(durableDirList, d)
		}
	}
	sort.Strings(durableDirList)
	for _, d := range durableDirList {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}

	// Rewrite durable entries in-place and rebind their preserved inode numbers.
	clear(fs.pathInodes)
	fs.inodes = nil
	for path, ino := range fs.durableEntries {
		data := postCrash[ino]
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o640)
		if err != nil {
			return err
		}
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			_ = f.Close()
			return err
		}
		if err := writeFull(f, data); err != nil {
			_ = f.Close()
			return err
		}
		info, err := f.Stat()
		_ = f.Close()
		if err != nil {
			return err
		}
		fs.inodes = append(fs.inodes, simInodeRecord{info: info, ino: ino})
		fs.pathInodes[path] = ino
		fs.durableData[ino] = slices.Clone(data)
	}
	return nil
}

type simStateStore struct {
	*state.DB
	mu       sync.Mutex
	onPut    func(sinkName string, stream state.SinkStream, commit func() error) error
	onGet    func(sinkName, streamRef string) error
	durable  map[string]state.SinkStream
	unsynced map[string]string
}

func cloneTestSinkStream(st state.SinkStream) state.SinkStream {
	st.CRC64State = slices.Clone(st.CRC64State)
	st.ClosedObjects = slices.Clone(st.ClosedObjects)
	if st.AppendIntent != nil {
		cp := *st.AppendIntent
		st.AppendIntent = &cp
	}
	if st.GenerationTransition != nil {
		cp := *st.GenerationTransition
		st.GenerationTransition = &cp
	}
	if st.MarkerIntent != nil {
		cp := *st.MarkerIntent
		st.MarkerIntent = &cp
	}
	return st
}

func (s *simStateStore) setPutHook(fn func(sinkName string, stream state.SinkStream, commit func() error) error) {
	s.mu.Lock()
	s.onPut = fn
	s.mu.Unlock()
}

func (s *simStateStore) setGetHook(fn func(sinkName, streamRef string) error) {
	s.mu.Lock()
	s.onGet = fn
	s.mu.Unlock()
}

func (s *simStateStore) GetSinkStream(sinkName, streamRef string) (state.SinkStream, bool, error) {
	s.mu.Lock()
	fn := s.onGet
	s.mu.Unlock()
	if fn != nil {
		if err := fn(sinkName, streamRef); err != nil {
			return state.SinkStream{}, false, err
		}
	}
	return s.DB.GetSinkStream(sinkName, streamRef)
}

func (s *simStateStore) PutSinkStream(sinkName string, stream state.SinkStream) error {
	s.mu.Lock()
	fn := s.onPut
	s.mu.Unlock()
	committed := false
	commit := func() error {
		if err := s.DB.PutSinkStream(sinkName, stream); err != nil {
			return err
		}
		committed = true
		return nil
	}
	var err error
	if fn != nil {
		err = fn(sinkName, stream, commit)
	} else {
		err = commit()
	}
	key := sinkName + "\x00" + stream.StreamRef
	s.mu.Lock()
	if s.durable == nil {
		s.durable = make(map[string]state.SinkStream)
		s.unsynced = make(map[string]string)
	}
	if err == nil && committed {
		cp := cloneTestSinkStream(stream)
		cp.SinkName = sinkName
		s.durable[key] = cp
		delete(s.unsynced, key)
	} else if err != nil && committed {
		// Simulates bbolt writing the meta page before fdatasync failed.
		s.unsynced[key] = sinkName
	}
	s.mu.Unlock()
	return err
}

// Crash reverts any meta page whose PutSinkStream wrote to memory/page-cache
// but failed fdatasync before a subsequent PutSinkStream succeeded.
func (s *simStateStore) Crash() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, sinkName := range s.unsynced {
		if prev, ok := s.durable[key]; ok {
			if err := s.DB.PutSinkStream(sinkName, prev); err != nil {
				return err
			}
		} else {
			streamRef := strings.TrimPrefix(key, sinkName+"\x00")
			if err := s.DeleteStream(streamRef); err != nil {
				return err
			}
		}
	}
	clear(s.unsynced)
	return nil
}

func dstResource(uid string) api.Resource {
	return api.Resource{
		SandboxID:   "sb-" + uid,
		ClusterName: "prod-a",
		Namespace:   "team-a",
		PodName:     "pod-" + uid,
		PodUID:      uid,
		NodeName:    "node-1",
		Container:   "sandbox",
	}
}

func dstStreamRef(uid string) api.StreamRef {
	return api.StreamRef{ID: streamformat.ContainerLogStreamID(uid, "sandbox"), Kind: api.RecordKindContainerLog}
}

func dstMetadata() api.StreamMetadata {
	return api.StreamMetadata{streamformat.ContainerLogDirectoryMetadata: "/var/log/pods/team-a_pod_uid/sandbox"}
}

func dstBatch(uid, recordID, body string, ts time.Time) api.Batch {
	res := dstResource(uid)
	return api.Batch{
		StreamRef: dstStreamRef(uid),
		Metadata:  dstMetadata(),
		Items: []api.BatchItem{{
			RecordID: recordID,
			Record: api.Record{
				Kind:       api.RecordKindContainerLog,
				Timestamp:  ts.UTC(),
				Body:       []byte(body),
				Resource:   res,
				Attributes: map[string]string{"stream": "stdout"},
			},
		}},
	}
}

func dstEncodedBytes(batch api.Batch) []byte {
	_, _, raw, err := streamformat.EncodeBatch(batch)
	if err != nil {
		panic(err)
	}
	return raw
}

func dstFinalizeRequest(uid string, revision uint64, baseTime time.Time) api.FinalizeRequest {
	return api.FinalizeRequest{
		FinalizeID:        fmt.Sprintf("fin-%s-%d", uid, revision),
		TargetID:          "target",
		StreamRef:         dstStreamRef(uid),
		Revision:          revision,
		CoverageStartedAt: baseTime.UTC().Truncate(time.Second),
		Resource:          dstResource(uid),
		Metadata:          dstMetadata(),
		FinalizedAt:       baseTime.Add(5 * time.Minute).UTC().Truncate(time.Second),
	}
}

func TestPlatformDefaultFSOpsContract(t *testing.T) {
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// Stdout sink (Root == "") is supported on every platform.
	stdoutSink, err := newFileSink(fileConfig{ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 2}, db)
	if err != nil {
		t.Fatal(err)
	}
	if stdoutSink.Guarantee() != api.GuaranteeBestEffort {
		t.Fatalf("stdout guarantee=%v, want best-effort", stdoutSink.Guarantee())
	}

	sink, err := newFileSink(fileConfig{Root: t.TempDir(), ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 2, MaxTotalBytes: 1 << 24}, db)
	if runtime.GOOS != "linux" {
		if err == nil || api.IsRetryableError(err) {
			t.Fatalf("non-Linux newFileSink error=%v retryable=%v, want permanent unsupported platform error", err, api.IsRetryableError(err))
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = sink.Close(context.Background())
}

// DST 1: Empty generation 0 crash & rollover generation g > 0 crash -> Finalize
// succeeds with valid marker.Decode and leaves no 0-byte generation files.
func TestDSTEmptyGenerationZeroAndRolloverGenerationCrashFinalize(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)

	t.Run("empty-gen0-created-then-crash", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "durable")
		fs := newSimFS(root)
		db, err := state.Open(t.TempDir(), "target", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		store := &simStateStore{DB: db}

		cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 4, MaxTotalBytes: 1 << 24}
		sink, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}
		// Fail right when persisting AppendIntent so getWriter has already created
		// 0-byte sandbox.log and persisted Generation=0, Position=0 in bbolt.
		store.setPutHook(func(_ string, stream state.SinkStream, commit func() error) error {
			if stream.AppendIntent != nil {
				return errInjectedIO
			}
			return commit()
		})
		b1 := dstBatch("u-gen0-empty", "r1", "first", baseTime)
		if err := sink.Consume(context.Background(), b1); !errors.Is(err, errInjectedIO) {
			t.Fatalf("Consume error=%v, want errInjectedIO", err)
		}
		store.setPutHook(nil)

		// Crash process before any retry; sandbox terminates while Node Agent is down.
		if err := fs.Crash(nil); err != nil {
			t.Fatal(err)
		}
		recovered, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = recovered.Close(context.Background()) }()

		req := dstFinalizeRequest("u-gen0-empty", 1, baseTime)
		if err := recovered.Finalize(context.Background(), req); err != nil {
			t.Fatalf("Finalize after empty gen 0 crash failed: %v", err)
		}

		dir := filepath.Join(fs.root, "prod-a", "team-a", "sb-u-gen0-empty", "u-gen0-empty")
		if _, err := os.Stat(filepath.Join(dir, "sandbox.log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("0-byte generation-0 file remained on disk: %v", err)
		}
		markerRaw, err := os.ReadFile(filepath.Join(dir, "sandbox.finalized.1.json"))
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := marker.Decode(markerRaw)
		if err != nil {
			t.Fatalf("marker.Decode failed: %v", err)
		}
		if len(decoded.Objects) != 0 {
			t.Fatalf("expected empty objects in marker, got %+v", decoded.Objects)
		}

		// Verify late data arriving after empty rev-1 finalization cleanly starts at generation 0.
		late := dstBatch("u-gen0-empty", "r2", "late-after-empty", baseTime.Add(time.Second))
		if err := recovered.Consume(context.Background(), late); err != nil {
			t.Fatalf("late Consume after empty Finalize failed: %v", err)
		}
		if err := recovered.Finalize(context.Background(), dstFinalizeRequest("u-gen0-empty", 2, baseTime)); err != nil {
			t.Fatalf("rev-2 Finalize failed: %v", err)
		}
		marker2Raw, err := os.ReadFile(filepath.Join(dir, "sandbox.finalized.2.json"))
		if err != nil {
			t.Fatal(err)
		}
		decoded2, err := marker.Decode(marker2Raw)
		if err != nil || len(decoded2.Objects) != 1 || decoded2.Objects[0].Generation != 0 {
			t.Fatalf("rev-2 marker=%+v err=%v", decoded2, err)
		}
	})

	t.Run("partial-first-append-gen0-crash", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "durable")
		fs := newSimFS(root)
		db, err := state.Open(t.TempDir(), "target", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		store := &simStateStore{DB: db}

		cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 4, MaxTotalBytes: 1 << 24}
		sink, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}
		// Fail syncData during first append so AppendIntent(pos=0) is persisted and
		// partial bytes exist in volatile page cache before power loss.
		fs.setFaultHook(func(op, path string) error {
			if op == "syncData" && strings.HasSuffix(path, "sandbox.log") {
				return errInjectedIO
			}
			return nil
		})
		b1 := dstBatch("u-gen0-partial", "r1", "interrupted-first-append", baseTime)
		if err := sink.Consume(context.Background(), b1); !errors.Is(err, errInjectedIO) {
			t.Fatalf("Consume error=%v, want errInjectedIO", err)
		}
		fs.setFaultHook(nil)
		rng := rand.New(rand.NewPCG(7, 11))
		if err := fs.Crash(rng); err != nil {
			t.Fatal(err)
		}

		recovered, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = recovered.Close(context.Background()) }()

		if err := recovered.Finalize(context.Background(), dstFinalizeRequest("u-gen0-partial", 1, baseTime)); err != nil {
			t.Fatalf("Finalize after partial first append crash failed: %v", err)
		}
		dir := filepath.Join(fs.root, "prod-a", "team-a", "sb-u-gen0-partial", "u-gen0-partial")
		markerRaw, err := os.ReadFile(filepath.Join(dir, "sandbox.finalized.1.json"))
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := marker.Decode(markerRaw)
		if err != nil || len(decoded.Objects) != 0 {
			t.Fatalf("decoded=%+v err=%v", decoded, err)
		}
	})

	t.Run("rollover-empty-gen1-then-crash", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "durable")
		fs := newSimFS(root)
		db, err := state.Open(t.TempDir(), "target", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		store := &simStateStore{DB: db}

		b1 := dstBatch("u-gen1-empty", "r1", strings.Repeat("a", 40), baseTime)
		b2 := dstBatch("u-gen1-empty", "r2", strings.Repeat("b", 40), baseTime.Add(time.Second))
		enc1 := dstEncodedBytes(b1)

		// MaxFileBytes allows one batch per generation so b2 triggers rollover to generation 1.
		cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: int64(len(enc1)) + 8, MaxFiles: 4, MaxTotalBytes: 1 << 24}
		sink, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}
		if err := sink.Consume(context.Background(), b1); err != nil {
			t.Fatal(err)
		}

		// Fail AppendIntent on generation 1 AFTER rollover closed gen 0 and opened 0-byte gen 1.
		store.setPutHook(func(_ string, stream state.SinkStream, commit func() error) error {
			if stream.Generation == 1 && stream.AppendIntent != nil {
				return errInjectedIO
			}
			return commit()
		})
		if err := sink.Consume(context.Background(), b2); !errors.Is(err, errInjectedIO) {
			t.Fatalf("rollover Consume error=%v, want errInjectedIO", err)
		}
		store.setPutHook(nil)

		if err := fs.Crash(nil); err != nil {
			t.Fatal(err)
		}
		recovered, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = recovered.Close(context.Background()) }()

		if err := recovered.Finalize(context.Background(), dstFinalizeRequest("u-gen1-empty", 1, baseTime)); err != nil {
			t.Fatalf("Finalize after rollover to empty gen 1 failed: %v", err)
		}
		dir := filepath.Join(fs.root, "prod-a", "team-a", "sb-u-gen1-empty", "u-gen1-empty")
		if _, err := os.Stat(filepath.Join(dir, "sandbox.1.log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("0-byte generation-1 file remained on disk: %v", err)
		}
		markerRaw, err := os.ReadFile(filepath.Join(dir, "sandbox.finalized.1.json"))
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := marker.Decode(markerRaw)
		if err != nil {
			t.Fatalf("marker.Decode failed: %v", err)
		}
		if len(decoded.Objects) != 1 || decoded.Objects[0].Generation != 0 || decoded.Objects[0].Size != int64(len(enc1)) {
			t.Fatalf("unexpected marker objects: %+v", decoded.Objects)
		}
	})
}

// DST 2: Ambiguous bbolt completion commit (PutSinkStream commits to bbolt then
// returns EIO) -> zero truncation wedge, exact bytes, clean recovery.
func TestDSTAmbiguousBboltCompletionCommitRecovery(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)

	t.Run("post-commit-error-detected-immediately", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "durable")
		fs := newSimFS(root)
		db, err := state.Open(t.TempDir(), "target", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		store := &simStateStore{DB: db}

		cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 4, MaxTotalBytes: 1 << 24}
		sink, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}

		injected := false
		store.setPutHook(func(_ string, stream state.SinkStream, commit func() error) error {
			if !injected && stream.Position > 0 && stream.AppendIntent == nil {
				injected = true
				if err := commit(); err != nil {
					return err
				}
				return errInjectedIO
			}
			return commit()
		})

		b1 := dstBatch("u-amb-1", "r1", "committed-before-eio", baseTime)
		// Because bbolt actually committed and GetSinkStream verifies it, Consume must adopt and return nil!
		if err := sink.Consume(context.Background(), b1); err != nil {
			t.Fatalf("Consume returned error despite committed bbolt state: %v", err)
		}
		if !injected {
			t.Fatal("post-commit fault hook did not fire")
		}

		// Crash and recover to prove disk size and bbolt position match with zero wedge.
		if err := fs.Crash(nil); err != nil {
			t.Fatal(err)
		}
		recovered, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = recovered.Close(context.Background()) }()

		b2 := dstBatch("u-amb-1", "r2", "after-restart", baseTime.Add(time.Second))
		if err := recovered.Consume(context.Background(), b2); err != nil {
			t.Fatalf("Consume after restart wedged: %v", err)
		}
		if err := recovered.Finalize(context.Background(), dstFinalizeRequest("u-amb-1", 1, baseTime)); err != nil {
			t.Fatalf("Finalize failed: %v", err)
		}
		logPath := filepath.Join(fs.root, "prod-a", "team-a", "sb-u-amb-1", "u-amb-1", "sandbox.log")
		got, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		want := append(dstEncodedBytes(b1), dstEncodedBytes(b2)...)
		if !bytes.Equal(got, want) {
			t.Fatalf("log bytes=%q, want %q", got, want)
		}
	})

	t.Run("post-commit-error-plus-transient-read-error", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "durable")
		fs := newSimFS(root)
		db, err := state.Open(t.TempDir(), "target", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		store := &simStateStore{DB: db}

		cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 4, MaxTotalBytes: 1 << 24}
		sink, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}

		failReadOnce := false
		store.setPutHook(func(_ string, stream state.SinkStream, commit func() error) error {
			if stream.Position > 0 && stream.AppendIntent == nil {
				if err := commit(); err != nil {
					return err
				}
				failReadOnce = true
				return errInjectedIO
			}
			return commit()
		})
		store.setGetHook(func(_, _ string) error {
			if failReadOnce {
				failReadOnce = false
				return errInjectedIO
			}
			return nil
		})

		b1 := dstBatch("u-amb-2", "r1", "double-fault-batch", baseTime)
		// PutSinkStream committed AND returned EIO, and GetSinkStream ALSO failed:
		// Consume must NOT truncate synced bytes; it evicts the writer and returns error.
		if err := sink.Consume(context.Background(), b1); !errors.Is(err, errInjectedIO) {
			t.Fatalf("Consume error=%v, want errInjectedIO", err)
		}
		store.setPutHook(nil)
		store.setGetHook(nil)

		// In-process retry of b1 must reconcile without wedging AND without duplicating b1!
		if err := sink.Consume(context.Background(), b1); err != nil {
			t.Fatalf("Consume retry after ambiguous double-fault failed: %v", err)
		}
		if err := sink.Finalize(context.Background(), dstFinalizeRequest("u-amb-2", 1, baseTime)); err != nil {
			t.Fatalf("Finalize failed: %v", err)
		}
		logPath := filepath.Join(fs.root, "prod-a", "team-a", "sb-u-amb-2", "u-amb-2", "sandbox.log")
		got, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if want := dstEncodedBytes(b1); !bytes.Equal(got, want) {
			t.Fatalf("log bytes=%q, want exact once %q", got, want)
		}
	})

	t.Run("unsynced-meta-page-never-acknowledged-before-fdatasync", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "durable")
		fs := newSimFS(root)
		db, err := state.Open(t.TempDir(), "target", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		store := &simStateStore{DB: db}

		cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 4, MaxTotalBytes: 1 << 24}
		sink, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}

		// Both the completion PutSinkStream AND the immediate re-sync PutSinkStream fail fdatasync!
		failCount := 0
		store.setPutHook(func(_ string, stream state.SinkStream, commit func() error) error {
			if stream.Position > 0 && stream.AppendIntent == nil && failCount < 2 {
				failCount++
				if err := commit(); err != nil {
					return err
				}
				return errInjectedIO
			}
			return commit()
		})

		b1 := dstBatch("u-amb-3", "r1", "must-not-ack-unsynced", baseTime)
		if err := sink.Consume(context.Background(), b1); !errors.Is(err, errInjectedIO) {
			t.Fatalf("Consume must NOT acknowledge unsynced checkpoint, got err=%v", err)
		}
		store.setPutHook(nil)

		// Power loss reverts the unsynced bbolt meta page back to AppendIntent != nil!
		if err := store.Crash(); err != nil {
			t.Fatal(err)
		}
		if err := fs.Crash(nil); err != nil {
			t.Fatal(err)
		}

		// Because Consume did NOT acknowledge b1, Pipeline/Source replays b1 after restart.
		recovered, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = recovered.Close(context.Background()) }()

		if err := recovered.Consume(context.Background(), b1); err != nil {
			t.Fatalf("post-crash replay failed: %v", err)
		}
		if err := recovered.Finalize(context.Background(), dstFinalizeRequest("u-amb-3", 1, baseTime)); err != nil {
			t.Fatalf("Finalize failed: %v", err)
		}
		logPath := filepath.Join(fs.root, "prod-a", "team-a", "sb-u-amb-3", "u-amb-3", "sandbox.log")
		got, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if want := dstEncodedBytes(b1); !bytes.Equal(got, want) {
			t.Fatalf("log bytes=%q, want %q", got, want)
		}
	})
}

// DST 3: Partial prefix AND full-length torn temporary marker on live in-process
// retry & restart -> Finalize repairs and succeeds, and evicts completed writers.
func TestDSTTornTemporaryMarkerLiveRetryAndRestart(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)

	for _, mode := range []string{"live-partial-prefix", "live-full-length-torn", "restart-full-length-torn"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "durable")
			fs := newSimFS(root)
			db, err := state.Open(t.TempDir(), "target", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			store := &simStateStore{DB: db}

			cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 4, MaxTotalBytes: 1 << 24}
			sink, err := newFileSinkWithFS(cfg, store, fs.ops())
			if err != nil {
				t.Fatal(err)
			}

			uid := "u-" + mode
			b1 := dstBatch(uid, "r1", "payload-for-marker-test", baseTime)
			if err := sink.Consume(context.Background(), b1); err != nil {
				t.Fatal(err)
			}
			req := dstFinalizeRequest(uid, 1, baseTime)

			// Inject failure on syncData of the temporary marker after MarkerIntent was persisted,
			// and corrupt the temporary marker file on disk as either partial prefix or full-length torn bytes.
			var capturedTmp string
			fs.setFaultHook(func(op, path string) error {
				if op == "syncData" && strings.HasSuffix(path, ".tmp") {
					capturedTmp = path
					orig, readErr := os.ReadFile(path)
					if readErr == nil && len(orig) > 4 {
						if mode == "live-partial-prefix" {
							_ = os.WriteFile(path, orig[:len(orig)/2], 0o640)
						} else {
							torn := slices.Clone(orig)
							for i := len(torn) / 2; i < len(torn); i++ {
								torn[i] = 0
							}
							_ = os.WriteFile(path, torn, 0o640)
						}
					}
					return errInjectedIO
				}
				return nil
			})

			if err := sink.Finalize(context.Background(), req); !errors.Is(err, errInjectedIO) {
				t.Fatalf("first Finalize error=%v, want errInjectedIO", err)
			}
			if capturedTmp == "" {
				t.Fatal("did not intercept temporary marker sync")
			}
			fs.setFaultHook(nil)

			targetSink := sink
			if mode == "restart-full-length-torn" {
				_ = sink.Close(context.Background())
				// Tighten MaxTotalBytes to exact committed log + marker bytes to verify
				// full-length torn marker repair does not double-charge capacity!
				st, found, err := store.GetSinkStream(name, dstStreamRef(uid).ID)
				if err != nil || !found {
					t.Fatalf("GetSinkStream found=%v err=%v", found, err)
				}
				rawMarker, err := marker.Encode(marker.New(req, st.ClosedObjects))
				if err != nil {
					t.Fatal(err)
				}
				cfg.MaxTotalBytes = int64(len(dstEncodedBytes(b1)) + len(rawMarker))
				targetSink, err = newFileSinkWithFS(cfg, store, fs.ops())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = targetSink.Close(context.Background()) }()
			}

			if err := targetSink.Finalize(context.Background(), req); err != nil {
				t.Fatalf("retry Finalize(%s) failed: %v", mode, err)
			}
			if targetSink.lookupWriter(dstStreamRef(uid).ID) != nil {
				t.Fatal("completed writer remained in sink.writers after Finalize succeeded")
			}

			dir := filepath.Join(fs.root, "prod-a", "team-a", "sb-"+uid, uid)
			markerRaw, err := os.ReadFile(filepath.Join(dir, "sandbox.finalized.1.json"))
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := marker.Decode(markerRaw)
			if err != nil {
				t.Fatalf("marker.Decode failed: %v", err)
			}
			if len(decoded.Objects) != 1 || decoded.Objects[0].Size != int64(len(dstEncodedBytes(b1))) {
				t.Fatalf("decoded=%+v", decoded)
			}
			if _, err := os.Stat(capturedTmp); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("temporary marker %q still exists: %v", capturedTmp, err)
			}
		})
	}
}

// DST 4: Concurrent Stream A blocked inside verifyClosedFiles barrier while
// Stream B (on a distinct lock shard) runs Consume + Finalize without blocking.
func TestDSTPerStreamConcurrencyNoHeadOfLineBlocking(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "durable")
	fs := newSimFS(root)
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := &simStateStore{DB: db}

	cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 8, MaxTotalBytes: 1 << 26}
	sink, err := newFileSinkWithFS(cfg, store, fs.ops())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close(context.Background()) }()

	uidA := "u-stream-a"
	uidB := "u-stream-b"
	for i := 0; sink.streamLock(dstStreamRef(uidA).ID) == sink.streamLock(dstStreamRef(uidB).ID); i++ {
		uidB = fmt.Sprintf("u-stream-b-%d", i)
	}

	if err := sink.Consume(context.Background(), dstBatch(uidA, "a1", "stream-a-data", baseTime)); err != nil {
		t.Fatal(err)
	}

	enteredVerifyA := make(chan struct{})
	releaseVerifyA := make(chan struct{})
	var once sync.Once
	fs.setOpenReadHook(func(path string) {
		if strings.Contains(path, uidA) && strings.HasSuffix(path, "sandbox.log") {
			once.Do(func() {
				close(enteredVerifyA)
				<-releaseVerifyA
			})
		}
	})

	errChA := make(chan error, 1)
	go func() {
		errChA <- sink.Finalize(context.Background(), dstFinalizeRequest(uidA, 1, baseTime))
	}()

	select {
	case <-enteredVerifyA:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Stream A to enter verifyClosedFiles")
	}

	// Stream A is currently parked inside verifyClosedFiles. Stream B must complete
	// multiple Consume calls AND Finalize without waiting on Stream A!
	doneB := make(chan error, 1)
	go func() {
		for i := 0; i < 5; i++ {
			if err := sink.Consume(context.Background(), dstBatch(uidB, fmt.Sprintf("b-%d", i), "stream-b-fast", baseTime.Add(time.Duration(i)*time.Second))); err != nil {
				doneB <- err
				return
			}
		}
		doneB <- sink.Finalize(context.Background(), dstFinalizeRequest(uidB, 1, baseTime))
	}()

	select {
	case err := <-doneB:
		if err != nil {
			close(releaseVerifyA)
			t.Fatalf("Stream B failed while Stream A was blocked: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(releaseVerifyA)
		t.Fatal("Stream B blocked on Stream A's verifyClosedFiles (head-of-line blocking!)")
	}

	close(releaseVerifyA)
	if err := <-errChA; err != nil {
		t.Fatalf("Stream A Finalize failed: %v", err)
	}
}

// TestDSTConcurrentCapacityNeverOvershoots verifies that concurrent streams
// racing against MaxTotalBytes never exceed the configured byte budget on disk.
func TestDSTConcurrentCapacityNeverOvershoots(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	sample := dstEncodedBytes(dstBatch("u-00", "r-00", strings.Repeat("p", 200), baseTime))
	// Allow at most 10 batches total across 16 concurrent streams.
	maxTotal := int64(len(sample) * 10)

	root := filepath.Join(t.TempDir(), "durable")
	fs := newSimFS(root)
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	sink, err := newFileSinkWithFS(fileConfig{
		Root:          root,
		ClusterID:     "prod-a",
		MaxFileBytes:  1 << 20,
		MaxFiles:      4,
		MaxTotalBytes: maxTotal,
	}, db, fs.ops())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close(context.Background()) }()

	var wg sync.WaitGroup
	var succeeded atomic.Int64
	for i := 0; i < 16; i++ {
		uid := fmt.Sprintf("u-%02d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				b := dstBatch(uid, fmt.Sprintf("r-%02d", j), strings.Repeat("p", 200), baseTime)
				err := sink.Consume(context.Background(), b)
				if err == nil {
					succeeded.Add(1)
				} else if !api.IsRetryableError(err) {
					t.Errorf("unexpected non-retryable error: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	used, err := measureCapacity(fs.root)
	if err != nil {
		t.Fatal(err)
	}
	if used > maxTotal {
		t.Fatalf("concurrent Consume overshot MaxTotalBytes: used=%d limit=%d succeeded=%d", used, maxTotal, succeeded.Load())
	}
	if succeeded.Load() == 0 {
		t.Fatal("expected batches up to budget to succeed")
	}
}

// DST 5: 50-seed FoundationDB Buggify crash / torn-write / EIO / ambiguous-bbolt
// simulation asserting byte-exact ClosedObjects, valid CRC64, and valid marker.Decode!
func TestDST50SeedBuggifyCrashAndFaultSimulation(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	crcTable := crc64.MakeTable(crc64.ECMA)

	for seed := uint64(1); seed <= 50; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		root := filepath.Join(t.TempDir(), "durable")
		fs := newSimFS(root)
		db, err := state.Open(t.TempDir(), "target", 4<<20)
		if err != nil {
			t.Fatalf("seed=%d state.Open: %v", seed, err)
		}
		store := &simStateStore{DB: db}

		// Force frequent multi-generation rollovers (~2 batches per generation).
		cfg := fileConfig{
			Root:          root,
			ClusterID:     "prod-a",
			MaxFileBytes:  180,
			MaxFiles:      32,
			MaxTotalBytes: 1 << 24,
			Retention:     time.Hour,
		}
		sink, err := newFileSinkWithFS(cfg, store, fs.ops())
		if err != nil {
			_ = db.Close()
			t.Fatalf("seed=%d newFileSinkWithFS: %v", seed, err)
		}

		const streamCount = 3
		type streamModel struct {
			uid           string
			expectedBytes []byte
			finalized     bool
			batchesSent   int
		}
		models := make([]*streamModel, streamCount)
		for i := 0; i < streamCount; i++ {
			models[i] = &streamModel{uid: fmt.Sprintf("s%02d-u%d", seed, i)}
		}

		installBuggify := func(enabled bool) {
			if !enabled {
				fs.setFaultHook(nil)
				store.setPutHook(nil)
				store.setGetHook(nil)
				return
			}
			var faultMu sync.Mutex
			fs.setFaultHook(func(op, path string) error {
				if op == "identity" || op == "open" && strings.HasSuffix(path, ".json") {
					return nil
				}
				faultMu.Lock()
				hit := rng.IntN(10) == 0
				corruptTmp := op == "syncData" && strings.HasSuffix(path, ".tmp") && rng.IntN(4) == 0
				mode := rng.IntN(2)
				faultMu.Unlock()
				if corruptTmp {
					if orig, rerr := os.ReadFile(path); rerr == nil && len(orig) > 4 {
						if mode == 0 {
							_ = os.WriteFile(path, orig[:len(orig)/2], 0o640)
						} else {
							torn := slices.Clone(orig)
							torn[len(torn)-1] ^= 0xff
							_ = os.WriteFile(path, torn, 0o640)
						}
					}
					return errInjectedIO
				}
				if hit {
					return errInjectedIO
				}
				return nil
			})
			store.setPutHook(func(_ string, _ state.SinkStream, commit func() error) error {
				faultMu.Lock()
				roll := rng.IntN(12)
				faultMu.Unlock()
				switch roll {
				case 0:
					// Pre-commit DB failure.
					return errInjectedIO
				case 1:
					// Ambiguous post-commit DB failure: commit succeeds, returns EIO!
					if err := commit(); err != nil {
						return err
					}
					return errInjectedIO
				default:
					return commit()
				}
			})
		}

		const totalOps = 18
		for step := 0; step < totalOps; step++ {
			m := models[rng.IntN(streamCount)]
			if m.finalized {
				continue
			}
			// Occasionally finalize early (including at 0 batches to exercise empty-stream & empty-gen0 paths!).
			if rng.IntN(6) == 0 {
				req := dstFinalizeRequest(m.uid, 1, baseTime)
				installBuggify(true)
				for attempt := 0; attempt < 6; attempt++ {
					if attempt >= 3 {
						installBuggify(false)
					}
					err := sink.Finalize(context.Background(), req)
					if err == nil {
						m.finalized = true
						break
					}
					if !api.IsRetryableError(err) {
						_ = sink.Close(context.Background())
						_ = db.Close()
						t.Fatalf("seed=%d step=%d uid=%s permanent Finalize error: %v", seed, step, m.uid, err)
					}
					if rng.IntN(2) == 0 {
						installBuggify(false)
						if cerr := store.Crash(); cerr != nil {
							t.Fatalf("seed=%d store.Crash: %v", seed, cerr)
						}
						if cerr := fs.Crash(rng); cerr != nil {
							t.Fatalf("seed=%d Crash: %v", seed, cerr)
						}
						sink, err = newFileSinkWithFS(cfg, store, fs.ops())
						if err != nil {
							t.Fatalf("seed=%d reopen sink: %v", seed, err)
						}
						if attempt < 3 {
							installBuggify(true)
						}
					}
				}
				if !m.finalized {
					installBuggify(false)
					if err := sink.Finalize(context.Background(), req); err != nil {
						_ = sink.Close(context.Background())
						_ = db.Close()
						t.Fatalf("seed=%d uid=%s clean Finalize failed: %v", seed, m.uid, err)
					}
					m.finalized = true
				}
				continue
			}

			bodyLen := 10 + rng.IntN(50)
			body := fmt.Sprintf("s%d-step%d-%s", seed, step, strings.Repeat("x", bodyLen))
			batch := dstBatch(m.uid, fmt.Sprintf("rec-%d", m.batchesSent), body, baseTime.Add(time.Duration(step)*time.Second))
			encoded := dstEncodedBytes(batch)
			m.batchesSent++

			// Drive this batch to completion across retries and simulated power-loss crashes!
			// Note: if a simulated power-loss Crash happens right after Sink committed to bbolt
			// before returning (not possible in synchronous single-goroutine call unless PutHook
			// committed + returned error AND GetSinkStream also failed before crash; here GetHook
			// is nil during PutHook roll==1 so Consume returns nil synchronously when bbolt commits!).
			installBuggify(true)
			delivered := false
			for attempt := 0; attempt < 8; attempt++ {
				if attempt >= 4 {
					installBuggify(false)
				}
				err := sink.Consume(context.Background(), batch)
				if err == nil {
					m.expectedBytes = append(m.expectedBytes, encoded...)
					delivered = true
					break
				}
				if !api.IsRetryableError(err) {
					_ = sink.Close(context.Background())
					_ = db.Close()
					t.Fatalf("seed=%d step=%d uid=%s attempt=%d permanent Consume error: %v", seed, step, m.uid, attempt, err)
				}
				if rng.IntN(2) == 0 {
					installBuggify(false)
					if cerr := store.Crash(); cerr != nil {
						t.Fatalf("seed=%d store.Crash: %v", seed, cerr)
					}
					if cerr := fs.Crash(rng); cerr != nil {
						t.Fatalf("seed=%d Crash: %v", seed, cerr)
					}
					sink, err = newFileSinkWithFS(cfg, store, fs.ops())
					if err != nil {
						t.Fatalf("seed=%d reopen sink: %v", seed, err)
					}
					if attempt < 4 {
						installBuggify(true)
					}
				}
			}
			if !delivered {
				installBuggify(false)
				if err := sink.Consume(context.Background(), batch); err != nil {
					_ = sink.Close(context.Background())
					_ = db.Close()
					t.Fatalf("seed=%d step=%d uid=%s final clean Consume failed: %v", seed, step, m.uid, err)
				}
				m.expectedBytes = append(m.expectedBytes, encoded...)
			}
		}

		// Finalize all remaining streams cleanly (with one more power-loss crash beforehand on odd seeds).
		installBuggify(false)
		if seed%2 == 1 {
			if cerr := store.Crash(); cerr != nil {
				t.Fatalf("seed=%d pre-finalize store.Crash: %v", seed, cerr)
			}
			if cerr := fs.Crash(rng); cerr != nil {
				t.Fatalf("seed=%d pre-finalize Crash: %v", seed, cerr)
			}
			var rerr error
			sink, rerr = newFileSinkWithFS(cfg, store, fs.ops())
			if rerr != nil {
				t.Fatalf("seed=%d pre-finalize reopen: %v", seed, rerr)
			}
		}
		for _, m := range models {
			if !m.finalized {
				if err := sink.Finalize(context.Background(), dstFinalizeRequest(m.uid, 1, baseTime)); err != nil {
					_ = sink.Close(context.Background())
					_ = db.Close()
					t.Fatalf("seed=%d uid=%s final Finalize failed: %v", seed, m.uid, err)
				}
				m.finalized = true
			}

			dir := filepath.Join(fs.root, "prod-a", "team-a", "sb-"+m.uid, m.uid)
			markerRaw, err := os.ReadFile(filepath.Join(dir, "sandbox.finalized.1.json"))
			if err != nil {
				t.Fatalf("seed=%d uid=%s read marker: %v", seed, m.uid, err)
			}
			decoded, err := marker.Decode(markerRaw)
			if err != nil {
				t.Fatalf("seed=%d uid=%s marker.Decode: %v", seed, m.uid, err)
			}

			var concatenated []byte
			for idx, obj := range decoded.Objects {
				if obj.Generation != uint64(idx) || obj.Size <= 0 {
					t.Fatalf("seed=%d uid=%s invalid object[%d]=%+v", seed, m.uid, idx, obj)
				}
				objPath := filepath.Join(fs.root, filepath.FromSlash(obj.Key))
				objBytes, err := os.ReadFile(objPath)
				if err != nil {
					t.Fatalf("seed=%d uid=%s read %s: %v", seed, m.uid, obj.Key, err)
				}
				if int64(len(objBytes)) != obj.Size {
					t.Fatalf("seed=%d uid=%s object %s size=%d want=%d", seed, m.uid, obj.Key, len(objBytes), obj.Size)
				}
				h := crc64.New(crcTable)
				_, _ = h.Write(objBytes)
				if gotCRC := strconv.FormatUint(h.Sum64(), 10); gotCRC != obj.CRC64 {
					t.Fatalf("seed=%d uid=%s object %s crc=%s want=%s", seed, m.uid, obj.Key, gotCRC, obj.CRC64)
				}
				concatenated = append(concatenated, objBytes...)
			}
			if !bytes.Equal(concatenated, m.expectedBytes) {
				t.Fatalf("seed=%d uid=%s concatenated len=%d want len=%d", seed, m.uid, len(concatenated), len(m.expectedBytes))
			}
		}

		if err := sink.Close(context.Background()); err != nil {
			t.Fatalf("seed=%d sink.Close: %v", seed, err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("seed=%d db.Close: %v", seed, err)
		}
	}
}

func TestDSTOrphanQuarantineExpiredCleanupAndTransitionAbort(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "durable")
	fs := newSimFS(root)
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 4, MaxTotalBytes: 1 << 24, Retention: time.Minute}
	sink, err := newFileSinkWithFS(cfg, db, fs.ops())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close(context.Background()) }()

	// 1. Pre-populate an unknown non-empty orphan file before first Consume.
	uid := "u-lifecycle"
	dir := filepath.Join(fs.root, "prod-a", "team-a", "sb-"+uid, uid)
	if err := fs.mkdirAllNoFollow(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	orphanPath := filepath.Join(dir, "sandbox.log")
	if err := os.WriteFile(orphanPath, []byte("orphan-bytes"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := fs.syncDir(dir); err != nil {
		t.Fatal(err)
	}

	b1 := dstBatch(uid, "r1", "clean-stream-bytes", baseTime)
	if err := sink.Consume(context.Background(), b1); err != nil {
		t.Fatal(err)
	}
	qEntries, err := os.ReadDir(filepath.Join(fs.root, ".quarantine"))
	if err != nil || len(qEntries) != 1 {
		t.Fatalf("quarantine entries=%v err=%v", qEntries, err)
	}

	// 2. Simulate crashed pending GenerationTransition on a closed generation before Finalize.
	if err := sink.Finalize(context.Background(), dstFinalizeRequest(uid, 1, baseTime)); err != nil {
		t.Fatal(err)
	}
	st, found, err := db.GetSinkStream(name, dstStreamRef(uid).ID)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	gen1Rel := "prod-a/team-a/sb-" + uid + "/" + uid + "/sandbox.1.log"
	gen1Path := filepath.Join(fs.root, filepath.FromSlash(gen1Rel))
	if err := os.WriteFile(gen1Path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	st.GenerationTransition = &state.GenerationTransition{FromGeneration: 0, ToGeneration: 1, ObjectKey: gen1Rel}
	if err := db.PutSinkStream(name, st); err != nil {
		t.Fatal(err)
	}
	if err := sink.Finalize(context.Background(), dstFinalizeRequest(uid, 2, baseTime)); err != nil {
		t.Fatalf("Finalize with pending GenerationTransition failed: %v", err)
	}
	if _, err := os.Stat(gen1Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending transition 0-byte file remained: %v", err)
	}

	// 3. CollectExpired removes the whole family once pod log directory is gone and retention elapsed.
	goneLogDir := filepath.Join(t.TempDir(), "missing-pod-logs")
	res := dstResource(uid)
	// Re-finalize with matching LogDirectory metadata for CollectExpired.
	uidGC := "u-gc"
	resGC := dstResource(uidGC)
	metaGC := api.StreamMetadata{streamformat.ContainerLogDirectoryMetadata: goneLogDir}
	refGC := dstStreamRef(uidGC)
	batchGC := api.Batch{
		StreamRef: refGC,
		Metadata:  metaGC,
		Items: []api.BatchItem{{
			RecordID: "gc-1",
			Record: api.Record{
				Kind:       api.RecordKindContainerLog,
				Timestamp:  baseTime,
				Body:       []byte("gc-payload"),
				Resource:   resGC,
				Attributes: map[string]string{"stream": "stdout"},
			},
		}},
	}
	if err := sink.Consume(context.Background(), batchGC); err != nil {
		t.Fatal(err)
	}
	reqGC := dstFinalizeRequest(uidGC, 1, baseTime)
	reqGC.Metadata = metaGC
	if err := sink.Finalize(context.Background(), reqGC); err != nil {
		t.Fatal(err)
	}
	_ = res
	past := baseTime.Add(-time.Hour)
	if err := db.PutSourceStream(state.SourceStream{
		StreamRef:            refGC.ID,
		Resource:             state.FrozenResource{SandboxID: resGC.SandboxID, ClusterName: resGC.ClusterName, Namespace: resGC.Namespace, PodName: resGC.PodName, PodUID: resGC.PodUID, NodeName: resGC.NodeName, Container: resGC.Container, LogDirectory: goneLogDir, Terminated: true},
		Revision:             1,
		AcknowledgedRevision: 1,
		Ended:                true,
		RepairDeadline:       &past,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sink.CollectExpired(context.Background(), baseTime); err != nil {
		t.Fatalf("CollectExpired: %v", err)
	}
	familyGC := filepath.Join(fs.root, "prod-a", "team-a", "sb-"+uidGC, uidGC)
	if _, err := os.Stat(familyGC); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired family still exists: %v", err)
	}
}

func TestDSTEdgeCasesAndInvariants(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)

	if runtime.GOOS != "linux" {
		ops := defaultFSOps()
		if _, err := ops.openNoFollow("/tmp/x"); err == nil || api.IsRetryableError(err) {
			t.Fatalf("openNoFollow err=%v", err)
		}
		if _, err := ops.openNoFollowRead("/tmp/x"); err == nil || api.IsRetryableError(err) {
			t.Fatalf("openNoFollowRead err=%v", err)
		}
		if _, err := ops.openNoFollowExisting("/tmp/x"); err == nil || api.IsRetryableError(err) {
			t.Fatalf("openNoFollowExisting err=%v", err)
		}
		if _, err := ops.createNoFollowExclusive("/tmp/x"); err == nil || api.IsRetryableError(err) {
			t.Fatalf("createNoFollowExclusive err=%v", err)
		}
		if err := ops.syncData(nil); err == nil || api.IsRetryableError(err) {
			t.Fatalf("syncData err=%v", err)
		}
		if err := ops.renameNoReplace("/tmp/a", "/tmp/b"); err == nil || api.IsRetryableError(err) {
			t.Fatalf("renameNoReplace err=%v", err)
		}
		if err := ops.removeFile("/tmp/a"); err == nil || api.IsRetryableError(err) {
			t.Fatalf("removeFile err=%v", err)
		}
		if err := ops.syncDir("/tmp"); err == nil || api.IsRetryableError(err) {
			t.Fatalf("syncDir err=%v", err)
		}
		if _, _, err := ops.fileIdentity(nil); err == nil || api.IsRetryableError(err) {
			t.Fatalf("fileIdentity err=%v", err)
		}
		if err := classifyPathError("op", "/tmp/a", os.ErrPermission); api.IsRetryableError(err) {
			t.Fatalf("classifyPathError permission should be permanent: %v", err)
		}
	}

	root := filepath.Join(t.TempDir(), "durable")
	fs := newSimFS(root)
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := &simStateStore{DB: db}

	sink, err := newFileSinkWithFS(fileConfig{
		Root:          root,
		ClusterID:     "prod-a",
		MaxFileBytes:  1 << 20,
		MaxFiles:      4,
		MaxTotalBytes: 1 << 24,
	}, store, fs.ops())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close(context.Background()) }()

	if len(sink.Capabilities().RecordKinds) == 0 {
		t.Fatal("expected capabilities")
	}
	if sink.Guarantee() != api.GuaranteeDurable {
		t.Fatalf("guarantee=%v, want durable", sink.Guarantee())
	}
	capErr := capacityExhaustedError{limit: 42}
	if !strings.Contains(capErr.Error(), "42") || !capErr.Retryable() {
		t.Fatalf("capErr=%v", capErr)
	}

	// Empty batch is a no-op.
	if err := sink.Consume(context.Background(), api.Batch{}); err != nil {
		t.Fatal(err)
	}

	// Unresolved AppendIntent in-process blocks Finalize until Consume retries.
	uid := "u-edge"
	b1 := dstBatch(uid, "r1", "edge-payload", baseTime)
	store.setPutHook(func(_ string, stream state.SinkStream, commit func() error) error {
		if stream.Position > 0 && stream.AppendIntent == nil {
			return errInjectedIO
		}
		return commit()
	})
	if err := sink.Consume(context.Background(), b1); !errors.Is(err, errInjectedIO) {
		t.Fatalf("Consume err=%v", err)
	}
	store.setPutHook(nil)
	req := dstFinalizeRequest(uid, 1, baseTime)
	if err := sink.Finalize(context.Background(), req); err == nil || api.IsRetryableError(err) || !strings.Contains(err.Error(), "unresolved append intent") {
		t.Fatalf("Finalize with unresolved append intent err=%v", err)
	}
	if err := sink.Consume(context.Background(), b1); err != nil {
		t.Fatal(err)
	}

	// Over-length torn temporary marker (len(existing) > len(raw)) is repaired cleanly.
	var tmpCaptured string
	fs.setFaultHook(func(op, path string) error {
		if op == "syncData" && strings.HasSuffix(path, ".tmp") {
			tmpCaptured = path
			orig, _ := os.ReadFile(path)
			over := append(slices.Clone(orig), bytes.Repeat([]byte("Z"), 64)...)
			_ = os.WriteFile(path, over, 0o640)
			return errInjectedIO
		}
		return nil
	})
	if err := sink.Finalize(context.Background(), req); !errors.Is(err, errInjectedIO) {
		t.Fatalf("Finalize err=%v", err)
	}
	fs.setFaultHook(nil)
	if tmpCaptured == "" {
		t.Fatal("expected captured tmp marker")
	}

	// Also drop a leftover 0-byte sandbox.1.log to exercise removeEmptyUnclosedGenerationFile.
	dir := filepath.Join(fs.root, "prod-a", "team-a", "sb-"+uid, uid)
	leftoverGen1 := filepath.Join(dir, "sandbox.1.log")
	if err := os.WriteFile(leftoverGen1, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := sink.Finalize(context.Background(), req); err != nil {
		t.Fatalf("Finalize repair over-length tmp failed: %v", err)
	}
	if _, err := os.Stat(leftoverGen1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("0-byte leftover gen1 still exists: %v", err)
	}

	// Idempotent Finalize when marker already exists on disk.
	if err := sink.Finalize(context.Background(), req); err != nil {
		t.Fatalf("idempotent Finalize failed: %v", err)
	}

	// publishMarkerWithFS matching vs conflicting existing marker.
	pubDir := filepath.Join(fs.root, "pub-test")
	if err := fs.mkdirAllNoFollow(pubDir, 0o750); err != nil {
		t.Fatal(err)
	}
	tmpP := filepath.Join(pubDir, ".m.tmp")
	dstP := filepath.Join(pubDir, "m.json")
	if err := os.WriteFile(tmpP, []byte("same"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstP, []byte("same"), 0o640); err != nil {
		t.Fatal(err)
	}
	uncertain, err := publishMarkerWithFS(fs.ops(), tmpP, dstP, []byte("same"))
	if err != nil || !uncertain {
		t.Fatalf("publishMarkerWithFS matching uncertain=%v err=%v", uncertain, err)
	}
	if err := os.WriteFile(tmpP, []byte("same"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := publishMarkerWithFS(fs.ops(), tmpP, dstP, []byte("different")); err == nil || api.IsRetryableError(err) {
		t.Fatalf("publishMarkerWithFS conflict err=%v", err)
	}

	// Corrupted closed file checksum is rejected permanently on next revision Finalize.
	logPath := filepath.Join(dir, "sandbox.log")
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := slices.Clone(rawLog)
	corrupted[0] ^= 0xff
	if err := os.WriteFile(logPath, corrupted, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := sink.Finalize(context.Background(), dstFinalizeRequest(uid, 2, baseTime)); err == nil || api.IsRetryableError(err) || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("corrupted closed file err=%v", err)
	}
}

func TestDSTCapacityScanConcurrentCommitAndQuarantine(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "durable")
	fs := newSimFS(root)
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	batchA := dstBatch("u-cap-a", "r1", strings.Repeat("a", 80), baseTime)
	batchSize := int64(len(dstEncodedBytes(batchA)))
	// Limit allows filler (900B) + exactly ONE batch (batchSize), NOT two!
	sink, err := newFileSinkWithFS(fileConfig{
		Root:          root,
		ClusterID:     "prod-a",
		MaxFileBytes:  1 << 20,
		MaxFiles:      4,
		MaxTotalBytes: 900 + batchSize,
	}, db, fs.ops())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close(context.Background()) }()

	if err := os.WriteFile(filepath.Join(fs.root, "filler.bin"), make([]byte, 900), 0o640); err != nil {
		t.Fatal(err)
	}

	// Simulate Stream A holding a reservation across invalidation:
	// 1. Stream A reserves batchSize (establishes capacityUsed=900, capacityInFlight=batchSize).
	ticketA, err := sink.reserveCapacity(batchSize)
	if err != nil {
		t.Fatal(err)
	}
	// 2. Concurrent finalization invalidates capacity while Stream A's reservation is in flight.
	sink.invalidateCapacity()
	// 3. Stream A writes its batchSize bytes and commits ticketA.
	if err := os.WriteFile(filepath.Join(fs.root, "stream-a.bin"), make([]byte, batchSize), 0o640); err != nil {
		t.Fatal(err)
	}
	ticketA.commit(sink)
	// 4. Even if capacityKnown is still false, a fresh reservation of batchSize must fail!
	if ticketB, err := sink.reserveCapacity(batchSize); err == nil {
		ticketB.releaseIfPending(sink)
		t.Fatal("expected capacityExhaustedError when disk is already at MaxTotalBytes")
	} else if !api.IsRetryableError(err) {
		t.Fatalf("expected retryable capacity error, got %v", err)
	}

	// Also stress concurrent orphan quarantine + capacity scans under tight budget.
	_ = os.Remove(filepath.Join(fs.root, "stream-a.bin"))
	sink.invalidateCapacity()
	orphanDir := filepath.Join(fs.root, "prod-a", "team-a", "sb-u-orphan-race", "u-orphan-race")
	if err := fs.mkdirAllNoFollow(orphanDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanDir, "sandbox.log"), make([]byte, batchSize), 0o640); err != nil {
		t.Fatal(err)
	}
	// Disk ALREADY has 900 + batchSize == MaxTotalBytes (filler + orphan)!
	// Concurrent quarantine of u-orphan-race + Consume of u-other must never admit bytes past MaxTotalBytes.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = sink.Consume(context.Background(), dstBatch("u-orphan-race", "r1", strings.Repeat("a", 80), baseTime))
	}()
	go func() {
		defer wg.Done()
		_ = sink.Consume(context.Background(), dstBatch("u-other-race", "r1", strings.Repeat("b", 80), baseTime))
	}()
	wg.Wait()
	used, err := measureCapacity(fs.root)
	if err != nil {
		t.Fatal(err)
	}
	if used > 900+batchSize {
		t.Fatalf("concurrent quarantine + scan overshot MaxTotalBytes: used=%d limit=%d", used, 900+batchSize)
	}
}

type benchFS struct {
	mu      sync.Mutex
	nextIno uint64
	inodes  []simInodeRecord
}

func newBenchFSOps() fsOps {
	bfs := &benchFS{nextIno: 1}
	return fsOps{
		openNoFollow: func(path string) (*os.File, error) {
			return os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o640)
		},
		openNoFollowRead: os.Open,
		openNoFollowExisting: func(path string) (*os.File, error) {
			return os.OpenFile(path, os.O_RDWR, 0)
		},
		createNoFollowExclusive: func(path string) (*os.File, error) {
			return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
		},
		mkdirAllNoFollow: os.MkdirAll,
		syncData:         func(*os.File) error { return nil },
		renameNoReplace: func(oldPath, newPath string) error {
			if _, err := os.Lstat(newPath); err == nil {
				return api.Permanent(os.ErrExist)
			}
			if err := os.Link(oldPath, newPath); err != nil {
				return err
			}
			return os.Remove(oldPath)
		},
		removeFile: os.Remove,
		syncDir:    func(string) error { return nil },
		fileIdentity: func(info os.FileInfo) (uint64, uint64, error) {
			bfs.mu.Lock()
			defer bfs.mu.Unlock()
			for _, rec := range bfs.inodes {
				if os.SameFile(rec.info, info) {
					return 1, rec.ino, nil
				}
			}
			ino := bfs.nextIno
			bfs.nextIno++
			bfs.inodes = append(bfs.inodes, simInodeRecord{info: info, ino: ino})
			return 1, ino, nil
		},
	}
}

type benchMemStore struct {
	mu      sync.Mutex
	streams map[string]state.SinkStream
}

func newBenchMemStore() *benchMemStore {
	return &benchMemStore{streams: make(map[string]state.SinkStream)}
}

func (m *benchMemStore) GetSinkStream(sinkName, streamRef string) (state.SinkStream, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.streams[sinkName+"/"+streamRef]
	if !ok {
		return state.SinkStream{}, false, nil
	}
	st.CRC64State = slices.Clone(st.CRC64State)
	st.ClosedObjects = slices.Clone(st.ClosedObjects)
	if st.AppendIntent != nil {
		cp := *st.AppendIntent
		st.AppendIntent = &cp
	}
	if st.GenerationTransition != nil {
		cp := *st.GenerationTransition
		st.GenerationTransition = &cp
	}
	if st.MarkerIntent != nil {
		cp := *st.MarkerIntent
		st.MarkerIntent = &cp
	}
	return st, true, nil
}

func (m *benchMemStore) PutSinkStream(sinkName string, stream state.SinkStream) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	stream.SinkName = sinkName
	stream.CRC64State = slices.Clone(stream.CRC64State)
	stream.ClosedObjects = slices.Clone(stream.ClosedObjects)
	if stream.AppendIntent != nil {
		cp := *stream.AppendIntent
		stream.AppendIntent = &cp
	}
	if stream.GenerationTransition != nil {
		cp := *stream.GenerationTransition
		st := &cp
		stream.GenerationTransition = st
	}
	if stream.MarkerIntent != nil {
		cp := *stream.MarkerIntent
		stream.MarkerIntent = &cp
	}
	m.streams[sinkName+"/"+stream.StreamRef] = stream
	return nil
}

func (m *benchMemStore) ListSourceStreams() ([]state.SourceStream, error) { return nil, nil }
func (m *benchMemStore) DeleteStream(string) error                        { return nil }

func BenchmarkConcurrentConsumeDuringMultiGenFinalize(b *testing.B) {
	const (
		healthyStreams = 16
		genBytes       = 4 << 20 // 4 MiB per generation
		genCount       = 8       // 8 * 4 MiB = 32 MiB finalized family
	)
	root := b.TempDir()
	store := newBenchMemStore()
	sink, err := newFileSinkWithFS(fileConfig{
		Root:          root,
		ClusterID:     "bench-cluster",
		MaxFileBytes:  genBytes,
		MaxFiles:      4096,
		MaxTotalBytes: 1 << 40,
	}, store, newBenchFSOps())
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = sink.Close(context.Background()) }()

	metadata := dstMetadata()
	finRes := api.Resource{
		SandboxID:   "sb-finalize",
		ClusterName: "bench-cluster",
		Namespace:   "ns",
		PodName:     "pod-fin",
		PodUID:      "uid-fin",
		NodeName:    "node-1",
		Container:   "sandbox",
	}
	finRef := api.StreamRef{ID: "container-logs/uid-fin/sandbox", Kind: api.RecordKindContainerLog}
	chunkPayload := make([]byte, 256<<10)
	for i := range chunkPayload {
		chunkPayload[i] = 'a' + byte(i%26)
	}
	ts := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	for total := 0; total < genBytes*genCount; {
		batch := api.Batch{
			StreamRef: finRef,
			Metadata:  metadata,
			Items: []api.BatchItem{{
				RecordID: "init",
				Record: api.Record{
					Kind:       api.RecordKindContainerLog,
					Timestamp:  ts,
					Body:       chunkPayload,
					Resource:   finRes,
					Attributes: map[string]string{"stream": "stdout"},
				},
			}},
		}
		if err := sink.Consume(context.Background(), batch); err != nil {
			b.Fatal(err)
		}
		total += len(chunkPayload) + 32
	}
	finReq := api.FinalizeRequest{
		FinalizeID:        "fin-bench",
		TargetID:          "target",
		StreamRef:         finRef,
		Revision:          1,
		CoverageStartedAt: ts.Add(-time.Minute),
		Resource:          finRes,
		Metadata:          metadata,
		FinalizedAt:       ts.Add(time.Minute),
	}
	if err := sink.Finalize(context.Background(), finReq); err != nil {
		b.Fatal(err)
	}
	markerPath := filepath.Join(sink.cfg.Root, "bench-cluster", "ns", "sb-finalize", "uid-fin", "sandbox.finalized.1.json")

	// Choose 16 healthy stream IDs that do not collide with finRef's lock shard.
	finLock := sink.streamLock(finRef.ID)
	batches := make([]api.Batch, 0, healthyStreams)
	body := make([]byte, 1024)
	for i := range body {
		body[i] = 'x'
	}
	usedLocks := map[*sync.Mutex]bool{finLock: true}
	for seq := 0; len(batches) < healthyStreams; seq++ {
		uid := fmt.Sprintf("uid-healthy-%03d", seq)
		ref := api.StreamRef{ID: fmt.Sprintf("container-logs/%s/sandbox", uid), Kind: api.RecordKindContainerLog}
		lk := sink.streamLock(ref.ID)
		if usedLocks[lk] {
			continue
		}
		usedLocks[lk] = true
		res := api.Resource{
			SandboxID:   fmt.Sprintf("sb-%03d", seq),
			ClusterName: "bench-cluster",
			Namespace:   "ns",
			PodName:     fmt.Sprintf("pod-%03d", seq),
			PodUID:      uid,
			NodeName:    "node-1",
			Container:   "sandbox",
		}
		batch := api.Batch{
			StreamRef: ref,
			Metadata:  metadata,
			Items: []api.BatchItem{{
				RecordID: "r",
				Record: api.Record{
					Kind:       api.RecordKindContainerLog,
					Timestamp:  ts,
					Body:       body,
					Resource:   res,
					Attributes: map[string]string{"stream": "stdout"},
				},
			}},
		}
		if err := sink.Consume(context.Background(), batch); err != nil {
			b.Fatal(err)
		}
		batches = append(batches, batch)
	}

	var stopFin atomic.Bool
	var finRuns atomic.Int64
	var finWG sync.WaitGroup
	finWG.Add(1)
	go func() {
		defer finWG.Done()
		for !stopFin.Load() {
			if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				b.Errorf("remove marker: %v", err)
				return
			}
			st, ok, _ := store.GetSinkStream(name, finRef.ID)
			if ok {
				st.FinalizedRevision = 0
				st.MarkerIntent = nil
				_ = store.PutSinkStream(name, st)
			}
			if err := sink.Finalize(context.Background(), finReq); err != nil {
				b.Errorf("background Finalize: %v", err)
				return
			}
			finRuns.Add(1)
		}
	}()

	var latMu sync.Mutex
	var latencies []time.Duration
	var remaining atomic.Int64
	remaining.Store(int64(b.N))

	b.ResetTimer()
	var workersWG sync.WaitGroup
	workersWG.Add(healthyStreams)
	for i := 0; i < healthyStreams; i++ {
		batch := batches[i]
		go func() {
			defer workersWG.Done()
			local := make([]time.Duration, 0, 256)
			for remaining.Add(-1) >= 0 {
				start := time.Now()
				if err := sink.Consume(context.Background(), batch); err != nil {
					b.Errorf("Consume: %v", err)
					return
				}
				local = append(local, time.Since(start))
			}
			latMu.Lock()
			latencies = append(latencies, local...)
			latMu.Unlock()
		}()
	}
	workersWG.Wait()
	b.StopTimer()
	stopFin.Store(true)
	finWG.Wait()

	if len(latencies) > 0 {
		slices.Sort(latencies)
		p50 := latencies[len(latencies)*50/100]
		p99 := latencies[len(latencies)*99/100]
		maxLat := latencies[len(latencies)-1]
		b.ReportMetric(float64(p50.Microseconds()), "p50_us")
		b.ReportMetric(float64(p99.Microseconds()), "p99_us")
		b.ReportMetric(float64(maxLat.Microseconds()), "max_us")
		b.ReportMetric(float64(finRuns.Load()), "fin_runs")
	}
}

func TestSimFSAmbiguousCommittedAppendDeduplicatesAcrossRestart(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "durable")
	fs := newSimFS(root)
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := &simStateStore{DB: db}
	cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 4, MaxTotalBytes: 1 << 24}

	first, err := newFileSinkWithFS(cfg, store, fs.ops())
	if err != nil {
		t.Fatal(err)
	}
	b0 := dstBatch("u-amb-restart", "rec-0", "prefix", baseTime)
	if err := first.Consume(context.Background(), b0); err != nil {
		t.Fatal(err)
	}

	// Inject post-commit PutSinkStream failure + GetSinkStream failure so Consume returns an error
	// even though Position = P + L, AppendIntent = nil was committed in bbolt!
	b1 := dstBatch("u-amb-restart", "rec-1", "ambiguous-batch", baseTime.Add(time.Second))
	store.setPutHook(func(_ string, st state.SinkStream, commit func() error) error {
		if err := commit(); err != nil {
			return err
		}
		if st.AppendIntent == nil && st.Position > int64(len(dstEncodedBytes(b0))) {
			return errInjectedIO
		}
		return nil
	})
	store.setGetHook(func(string, string) error {
		return errInjectedIO
	})
	if err := first.Consume(context.Background(), b1); !errors.Is(err, errInjectedIO) {
		t.Fatalf("Consume error=%v, want errInjectedIO", err)
	}

	// Simulate sudden process crash (do NOT call store.Crash because bbolt DID commit Position=P+L to disk!).
	_ = first.Close(context.Background())
	if err := fs.Crash(nil); err != nil {
		t.Fatal(err)
	}
	store.setPutHook(nil)
	store.setGetHook(nil)

	recovered, err := newFileSinkWithFS(cfg, store, fs.ops())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = recovered.Close(context.Background()) }()

	// Replay the exact same batch after restart: must succeed idempotently without duplicating bytes!
	if err := recovered.Consume(context.Background(), b1); err != nil {
		t.Fatalf("replay Consume after restart failed: %v", err)
	}

	path := filepath.Join(fs.root, "prod-a", "team-a", "sb-u-amb-restart", "u-amb-restart", "sandbox.log")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := append(dstEncodedBytes(b0), dstEncodedBytes(b1)...)
	if !bytes.Equal(raw, want) {
		t.Fatalf("replayed batch duplicated across restart: got %d bytes (%q), want %d bytes (%q)", len(raw), raw, len(want), want)
	}
	if err := recovered.Finalize(context.Background(), dstFinalizeRequest("u-amb-restart", 1, baseTime)); err != nil {
		t.Fatalf("Finalize after deduplicated replay failed: %v", err)
	}
}

func TestSimFSIdenticalPayloadDistinctRecordIDAppendsAcrossRestart(t *testing.T) {
	baseTime := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "durable")
	fs := newSimFS(root)
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	cfg := fileConfig{Root: root, ClusterID: "prod-a", MaxFileBytes: 1 << 20, MaxFiles: 4, MaxTotalBytes: 1 << 24}

	first, err := newFileSinkWithFS(cfg, db, fs.ops())
	if err != nil {
		t.Fatal(err)
	}
	b1 := dstBatch("u-ident-restart", "rec-1", "identical", baseTime)
	if err := first.Consume(context.Background(), b1); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	second, err := newFileSinkWithFS(cfg, db, fs.ops())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close(context.Background()) }()
	b2 := dstBatch("u-ident-restart", "rec-2", "identical", baseTime)
	if err := second.Consume(context.Background(), b2); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(fs.root, "prod-a", "team-a", "sb-u-ident-restart", "u-ident-restart", "sandbox.log")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := append(dstEncodedBytes(b1), dstEncodedBytes(b2)...)
	if !bytes.Equal(raw, want) {
		t.Fatalf("identical payload with distinct RecordID was falsely deduplicated: got %d bytes (%q), want %d bytes (%q)", len(raw), raw, len(want), want)
	}
}
