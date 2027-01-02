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

package watch

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/internal/safego"
	"golang.org/x/sys/unix"
)

const watchMask = unix.IN_CREATE | unix.IN_MODIFY | unix.IN_ATTRIB | unix.IN_DELETE |
	unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF |
	unix.IN_ONLYDIR | unix.IN_DONT_FOLLOW | unix.IN_EXCL_UNLINK

// renameWait is how long an IN_MOVED_FROM waits for its IN_MOVED_TO. Both are
// queued by the same rename(2), so once the kernel queue is empty this long
// after the first half was read, the second half is not coming.
const renameWait = 10 * time.Millisecond

// New starts watching root, which must be an absolute, clean path to a
// directory. Changes made before New returns are not reported.
func New(root string, opts Options) (*Watcher, error) {
	t, err := newTree(root, opts)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	safego.Go(func() {
		defer close(done)
		t.run()
	})
	return &Watcher{
		queue: t.queue,
		stop: func() {
			_ = t.file.Close()
			<-done
		},
	}, nil
}

func newTree(root string, opts Options) (*tree, error) {
	if opts.QueueSize <= 0 {
		return nil, errors.New("watch: queue size must be positive")
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE) {
		return nil, fmt.Errorf("%w: %w", ErrLimit, err)
	}
	if err != nil {
		return nil, fmt.Errorf("watch: inotify_init1: %w", err)
	}
	// A non-blocking descriptor goes to the runtime poller, so reads honor
	// deadlines and Close interrupts a blocked read.
	file := os.NewFile(uintptr(fd), "inotify")
	conn, err := file.SyscallConn()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("watch: %w", err)
	}

	t := &tree{
		file:    file,
		conn:    conn,
		root:    root,
		opts:    opts,
		dirs:    make(map[int]string),
		queue:   newQueue(opts.QueueSize),
		movedTo: make(map[uint32]int),
	}
	if err := t.watchRoot(); err != nil {
		t.close()
		return nil, err
	}
	return t, nil
}

// tree is the state of one watch. Only the goroutine running run touches it
// after New returns.
type tree struct {
	file *os.File
	// conn runs every other system call on the inotify descriptor, so Close
	// waits for them instead of the descriptor being reused under them.
	conn   syscall.RawConn
	root   string
	rootWD int
	opts   Options
	// dirs maps each watch descriptor to its directory's current path.
	dirs  map[int]string
	queue *queue
	// held keeps events read behind an IN_MOVED_FROM whose IN_MOVED_TO has
	// not been read yet, so they are reported in order.
	held []rawEvent
	// movedTo counts the held IN_MOVED_TO events by cookie.
	movedTo map[uint32]int
	ended   bool
}

type rawEvent struct {
	wd     int
	mask   uint32
	cookie uint32
	name   string
	at     time.Time
}

func (t *tree) watchRoot() error {
	wd, _, err := t.addDir(t.root)
	if err != nil {
		return err
	}
	t.rootWD = wd
	return t.syncDir(t.root, make(map[int]bool), nil)
}

func (t *tree) run() {
	defer t.close()
	buf := make([]byte, 64*1024)
	// When a held IN_MOVED_FROM has waited renameWait, its IN_MOVED_TO, if
	// any, is queued already. backlog counts the bytes the kernel had queued
	// then: once they are read, the moves read before cutoff are given up on,
	// however busy the tree stays.
	var backlog int
	var cutoff time.Time
	for !t.ended {
		var deadline time.Time
		if len(t.held) > 0 && backlog == 0 {
			deadline = t.held[0].at.Add(renameWait)
		}
		_ = t.file.SetReadDeadline(deadline)
		n, err := t.file.Read(buf)
		switch {
		case err == nil:
			t.receive(buf[:n])
			backlog -= n
		case errors.Is(err, os.ErrDeadlineExceeded):
			cutoff = time.Now().Add(-renameWait)
			backlog = t.queuedBytes()
		case errors.Is(err, os.ErrClosed):
			t.end(nil, ErrClosed)
		default:
			t.end(nil, fmt.Errorf("watch: read: %w", err))
		}
		if backlog <= 0 {
			backlog = 0
			t.process(cutoff)
			cutoff = time.Time{}
		}
	}
}

func (t *tree) close() {
	_ = t.file.Close()
	if t.opts.Budget != nil {
		t.opts.Budget.Release(len(t.dirs))
	}
}

// receive appends the events in buf to held.
func (t *tree) receive(buf []byte) {
	now := time.Now()
	for len(buf) >= unix.SizeofInotifyEvent {
		nameLen := int(binary.NativeEndian.Uint32(buf[12:16]))
		end := unix.SizeofInotifyEvent + nameLen
		if end > len(buf) {
			return
		}
		name, _, _ := strings.Cut(string(buf[unix.SizeofInotifyEvent:end]), "\x00")
		t.hold(rawEvent{
			wd:     int(int32(binary.NativeEndian.Uint32(buf[0:4]))),
			mask:   binary.NativeEndian.Uint32(buf[4:8]),
			cookie: binary.NativeEndian.Uint32(buf[8:12]),
			name:   name,
			at:     now,
		})
		buf = buf[end:]
	}
}

// hold appends events to held.
func (t *tree) hold(events ...rawEvent) {
	for _, e := range events {
		if e.mask&unix.IN_MOVED_TO != 0 {
			t.movedTo[e.cookie]++
		}
		t.held = append(t.held, e)
	}
}

// process handles held events in order. An IN_MOVED_FROM waits for its
// IN_MOVED_TO, holding back the events after it, unless it was read before
// cutoff; then it is handled as a move out of the tree.
func (t *tree) process(cutoff time.Time) {
	for len(t.held) > 0 && !t.ended {
		e := t.held[0]
		if e.mask&unix.IN_MOVED_FROM == 0 {
			t.dropHeld(0)
			t.handle(e)
			continue
		}
		to := t.takeMovedTo(e.cookie)
		if to == nil && !e.at.Before(cutoff) {
			return
		}
		t.dropHeld(0)
		t.handleMove(e, to)
	}
}

func (t *tree) takeMovedTo(cookie uint32) *rawEvent {
	if t.movedTo[cookie] == 0 {
		return nil
	}
	for i := 1; i < len(t.held); i++ {
		if e := t.held[i]; e.mask&unix.IN_MOVED_TO != 0 && e.cookie == cookie {
			t.dropHeld(i)
			return &e
		}
	}
	return nil
}

// dropHeld removes the held event at i.
func (t *tree) dropHeld(i int) {
	if e := t.held[i]; e.mask&unix.IN_MOVED_TO != 0 {
		if t.movedTo[e.cookie]--; t.movedTo[e.cookie] == 0 {
			delete(t.movedTo, e.cookie)
		}
	}
	if i == 0 {
		// Cleared, so the name is not kept by the array behind held.
		t.held[0] = rawEvent{}
		t.held = t.held[1:]
	} else {
		t.held = slices.Delete(t.held, i, i+1)
	}
	if len(t.held) == 0 {
		t.held = nil
	}
}

func (t *tree) handle(e rawEvent) {
	if e.mask&unix.IN_Q_OVERFLOW != 0 {
		t.handleOverflow()
		return
	}
	dir, ok := t.dirs[e.wd]
	if !ok {
		// Queued before its watch was removed.
		return
	}
	if e.mask&unix.IN_IGNORED != 0 {
		t.forget(e.wd)
		if e.wd == t.rootWD {
			t.end(nil, ErrRootUnavailable)
		}
		return
	}
	if e.name == "" {
		t.handleSelf(e, dir)
		return
	}
	if t.ignored(e.name) {
		return
	}

	path := filepath.Join(dir, e.name)
	isDir := e.mask&unix.IN_ISDIR != 0
	switch {
	case e.mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0:
		// An IN_MOVED_TO handled on its own is a move into the tree.
		t.report(Event{Op: OpCreate, Path: path, IsDir: isDir, Time: e.at})
	case e.mask&unix.IN_MODIFY != 0:
		t.queue.push(Event{Op: OpWrite, Path: path, IsDir: isDir, Time: e.at})
	case e.mask&unix.IN_ATTRIB != 0:
		// A directory that was unreadable lost its watches; it may be
		// readable now.
		t.report(Event{Op: OpChmod, Path: path, IsDir: isDir, Time: e.at})
	case e.mask&unix.IN_DELETE != 0:
		t.queue.push(Event{Op: OpRemove, Path: path, IsDir: isDir, Time: e.at})
	}
}

// handleSelf handles an event about a watched directory itself. Only the
// root's are reported: a subdirectory's changes come from its parent's watch.
func (t *tree) handleSelf(e rawEvent, dir string) {
	isRoot := e.wd == t.rootWD
	switch {
	case e.mask&unix.IN_ATTRIB != 0:
		if isRoot {
			t.queue.push(Event{Op: OpChmod, Path: dir, IsDir: true, Time: e.at})
		}
		t.recheckAccess(e.wd, dir)
	case isRoot && e.mask&unix.IN_DELETE_SELF != 0:
		t.end(&Event{Op: OpRemove, Path: dir, IsDir: true, Time: e.at}, io.EOF)
	case isRoot && e.mask&unix.IN_MOVE_SELF != 0:
		t.end(&Event{Op: OpRename, Path: dir, IsDir: true, Time: e.at}, io.EOF)
	case isRoot && e.mask&unix.IN_UNMOUNT != 0:
		t.end(nil, ErrRootUnavailable)
	}
}

// handleMove handles an IN_MOVED_FROM, paired with its IN_MOVED_TO when to is
// set.
func (t *tree) handleMove(from rawEvent, to *rawEvent) {
	fromDir, ok := t.dirs[from.wd]
	if !ok {
		if to != nil {
			t.handle(*to)
		}
		return
	}
	fromPath := filepath.Join(fromDir, from.name)
	isDir := from.mask&unix.IN_ISDIR != 0
	toPath := ""
	if to != nil && !t.ignored(to.name) {
		if toDir, ok := t.dirs[to.wd]; ok {
			toPath = filepath.Join(toDir, to.name)
		}
	}

	switch {
	case toPath == "":
		if !t.ignored(from.name) {
			t.queue.push(Event{Op: OpRename, Path: fromPath, IsDir: isDir, Time: from.at})
		}
		if isDir {
			t.removeSubtree(fromPath)
		}
	case t.ignored(from.name):
		// A staged write being published.
		t.report(Event{Op: OpCreate, Path: toPath, IsDir: isDir, Time: to.at})
	case isDir && t.watching(toPath):
		// Exchanged with, or moved over, a watched directory. Its watches
		// and the moved ones cannot be told apart by their paths.
		t.queue.push(Event{Op: OpRename, Path: fromPath, NewPath: toPath, IsDir: isDir, Time: from.at})
		t.handleOverflow()
	default:
		if isDir {
			t.renameSubtree(fromPath, toPath)
		}
		t.report(Event{Op: OpRename, Path: fromPath, NewPath: toPath, IsDir: isDir, Time: from.at})
	}
}

// report queues e. When e is about a directory that a recursive watch is not
// watching yet, as when it is new or readable again, the directory is watched
// before e is queued, so a client acting on e misses nothing in it. The
// entries already in it are then reported as created, since they may have
// appeared before its watch did.
func (t *tree) report(e Event) {
	if !e.IsDir || !t.opts.Recursive {
		t.queue.push(e)
		return
	}
	dir := e.Path
	if e.NewPath != "" {
		dir = e.NewPath
	}
	wd, isNew, err := t.addDir(dir)
	t.queue.push(e)
	if err != nil {
		if !skippableDirError(err) {
			t.end(nil, err)
		}
		return
	}
	// The root mounted below itself, or a directory exchanged with one that
	// was not watched, leaves watches whose paths are wrong. Only a move can
	// put another watch at dir, so the directories a scan finds skip that
	// search.
	if wd == t.rootWD || (e.NewPath != "" && t.watchingOther(dir, wd)) {
		t.handleOverflow()
		return
	}
	if !isNew {
		// Watched already. At another path, it moved here before its
		// move was read, or from a directory that was not watched yet.
		if old := t.dirs[wd]; old != dir {
			t.renameSubtree(old, dir)
		}
		return
	}
	entries, err := t.readDir(dir)
	if err != nil {
		t.end(nil, err)
		return
	}
	for _, entry := range entries {
		if t.ended {
			return
		}
		t.report(Event{Op: OpCreate, Path: filepath.Join(dir, entry.Name()), IsDir: entry.IsDir(), Time: time.Now()})
	}
}

// handleOverflow resynchronizes the watches with the tree after the kernel
// dropped events, then reports the loss.
func (t *tree) handleOverflow() {
	// The watches the dropped events left behind still count against the
	// limits, so the directories that do not fit yet are watched once those
	// are pruned.
	found := make(map[int]bool)
	var overLimit []string
	if err := t.syncDir(t.root, found, &overLimit); err != nil {
		t.end(nil, err)
		return
	}
	// Only a complete scan can distinguish stale watches from directories
	// that could not be scanned.
	for wd := range t.dirs {
		if !found[wd] {
			t.unwatch(wd)
		}
	}
	for _, dir := range overLimit {
		if err := t.syncDir(dir, found, nil); err != nil {
			t.end(nil, err)
			return
		}
	}
	t.queue.markLost()
}

// syncDir watches dir and, in a recursive watch, the directories below it,
// recording the current path of each, whether it was watched already or not.
// found collects their watch descriptors. Given overLimit, a directory over
// the limits is added to it, unwatched, instead of failing the sync.
func (t *tree) syncDir(dir string, found map[int]bool, overLimit *[]string) error {
	wd, _, err := t.addDir(dir)
	if dir == t.root {
		if skippableDirError(err) {
			return ErrRootUnavailable
		}
	} else if errors.Is(err, ErrLimit) && overLimit != nil {
		*overLimit = append(*overLimit, dir)
		return nil
	} else if skippableDirError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if found[wd] {
		return nil
	}
	found[wd] = true
	t.dirs[wd] = dir
	if !t.opts.Recursive {
		return nil
	}
	entries, err := t.readDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if err := t.syncDir(filepath.Join(dir, entry.Name()), found, overLimit); err != nil {
				return err
			}
		}
	}
	return nil
}

// recheckAccess drops the watches on dir and below it once the watcher can no
// longer list dir, as its later changes would be hidden from a listing too.
func (t *tree) recheckAccess(wd int, dir string) {
	if err := checkListable(dir); !errors.Is(err, unix.EACCES) {
		return
	}
	if wd == t.rootWD {
		t.end(nil, &fs.PathError{Op: "watch", Path: dir, Err: fs.ErrPermission})
		return
	}
	t.removeSubtree(dir)
	t.queue.markLost()
}

// addDir watches dir. It returns the watch descriptor and whether dir was not
// watched already.
func (t *tree) addDir(dir string) (int, bool, error) {
	if err := checkListable(dir); err != nil {
		return 0, false, &fs.PathError{Op: "watch", Path: dir, Err: err}
	}
	var wd int
	err := t.control(func(fd int) (err error) {
		wd, err = unix.InotifyAddWatch(fd, dir, watchMask)
		return err
	})
	if errors.Is(err, unix.ENOSPC) {
		return 0, false, fmt.Errorf("%w: %w", ErrLimit, err)
	}
	if err != nil {
		return 0, false, &fs.PathError{Op: "inotify_add_watch", Path: dir, Err: err}
	}
	// A replacement root must end the watch even if the old root still
	// occupies the last slot in the directory budget.
	if dir == t.root && t.rootWD != 0 && wd != t.rootWD {
		return 0, false, ErrRootUnavailable
	}
	if _, ok := t.dirs[wd]; ok {
		return wd, false, nil
	}
	if (t.opts.MaxDirs > 0 && len(t.dirs) >= t.opts.MaxDirs) ||
		(t.opts.Budget != nil && !t.opts.Budget.Reserve(1)) {
		t.rmWatch(wd)
		return 0, false, ErrLimit
	}
	t.dirs[wd] = dir
	return wd, true, nil
}

// unwatch stops watching the directory of wd.
func (t *tree) unwatch(wd int) {
	t.rmWatch(wd)
	t.forget(wd)
}

func (t *tree) rmWatch(wd int) {
	_ = t.control(func(fd int) error {
		_, err := unix.InotifyRmWatch(fd, uint32(wd))
		return err
	})
}

// forget drops the bookkeeping for wd once the kernel no longer watches it.
func (t *tree) forget(wd int) {
	delete(t.dirs, wd)
	if t.opts.Budget != nil {
		t.opts.Budget.Release(1)
	}
}

func (t *tree) removeSubtree(dir string) {
	for wd, path := range t.dirs {
		if isWithin(path, dir) {
			t.unwatch(wd)
		}
	}
}

// watching reports whether a directory is watched at path.
func (t *tree) watching(path string) bool {
	for _, p := range t.dirs {
		if p == path {
			return true
		}
	}
	return false
}

// watchingOther reports whether a directory other than the one of wd is
// watched at path.
func (t *tree) watchingOther(path string, wd int) bool {
	for other, p := range t.dirs {
		if p == path && other != wd {
			return true
		}
	}
	return false
}

// renameSubtree moves the paths of the watches on from and below it to to.
// The moved directories are checked again: one made unlistable right before
// the move was checked at its old path, which was gone by then.
func (t *tree) renameSubtree(from, to string) {
	var moved []int
	for wd, path := range t.dirs {
		if isWithin(path, from) {
			t.dirs[wd] = to + strings.TrimPrefix(path, from)
			moved = append(moved, wd)
		}
	}
	for _, wd := range moved {
		// Dropped already if a directory above it was.
		if path, ok := t.dirs[wd]; ok {
			t.recheckAccess(wd, path)
		}
	}
}

// queuedBytes returns the size of the events the kernel has queued.
func (t *tree) queuedBytes() int {
	var n int
	err := t.control(func(fd int) (err error) {
		// TIOCINQ is FIONREAD.
		n, err = unix.IoctlGetInt(fd, unix.TIOCINQ)
		return err
	})
	if err != nil {
		return 0
	}
	return n
}

// skippableDirError applies only when opening a subdirectory. Root open
// failures and ReadDir errors are fatal because the listing may be incomplete.
func (t *tree) readDir(dir string) ([]fs.DirEntry, error) {
	// A directory may have been replaced by a symlink since addDir.
	f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		if dir != t.root && skippableDirError(err) {
			return nil, nil
		}
		if errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE) {
			return nil, fmt.Errorf("%w: %w", ErrLimit, err)
		}
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(entries, func(entry fs.DirEntry) bool {
		return t.ignored(entry.Name())
	}), nil
}

func (t *tree) ignored(name string) bool {
	return t.opts.Ignore != nil && t.opts.Ignore(name)
}

func (t *tree) end(last *Event, err error) {
	t.queue.end(last, err)
	t.ended = true
}

func (t *tree) control(f func(fd int) error) error {
	var err error
	if cerr := t.conn.Control(func(fd uintptr) { err = f(int(fd)) }); cerr != nil {
		// Close won the race to the inotify file before the callback ran.
		return fmt.Errorf("%w: %w", ErrClosed, cerr)
	}
	return err
}

// checkListable fails unless the watcher can read dir and look its entries
// up, as listing it does. inotify itself needs only read permission.
func checkListable(dir string) error {
	return unix.Faccessat(unix.AT_FDCWD, dir, unix.R_OK|unix.X_OK, unix.AT_EACCESS)
}

// A subdirectory can disappear, become inaccessible or be replaced between
// listing its parent and installing its watch. Keep EPERM fatal because
// watch registration can be denied even for a listable directory.
func skippableDirError(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) ||
		errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EACCES)
}

// isWithin reports whether path is dir or below it.
func isWithin(path, dir string) bool {
	if dir == "/" {
		return strings.HasPrefix(path, "/")
	}
	rest, ok := strings.CutPrefix(path, dir)
	return ok && (rest == "" || rest[0] == '/')
}
