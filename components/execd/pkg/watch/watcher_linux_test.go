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
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func isStagingName(name string) bool {
	return strings.HasPrefix(name, ".osb-staging-")
}

func testOptions(opts Options) Options {
	opts.QueueSize = 256
	opts.Ignore = isStagingName
	return opts
}

func startWatch(t *testing.T, root string, opts Options) *Watcher {
	t.Helper()
	w, err := New(root, testOptions(opts))
	require.NoError(t, err)
	t.Cleanup(w.Close)
	return w
}

// next returns the next event without its time.
func next(t *testing.T, w *Watcher) (Event, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	e, err := w.Next(ctx)
	e.Time = time.Time{}
	return e, err
}

func expectEvents(t *testing.T, w *Watcher, want ...Event) {
	t.Helper()
	for _, expected := range want {
		e, err := next(t, w)
		require.NoError(t, err)
		require.Equal(t, expected, e)
	}
}

// expectEventually skips events until want arrives, for changes that may also
// be reported by a scan racing with them.
func expectEventually(t *testing.T, w *Watcher, want Event) {
	t.Helper()
	for {
		e, err := next(t, w)
		require.NoError(t, err, "waiting for %+v", want)
		if e == want {
			return
		}
	}
}

func expectQuiet(t *testing.T, w *Watcher) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	e, err := w.Next(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded, "unexpected event %+v", e)
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
}

func budgetUsed(b *Budget) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

func TestWatchReportsChanges(t *testing.T) {
	root := t.TempDir()
	w := startWatch(t, root, Options{})
	file := filepath.Join(root, "f")
	dir := filepath.Join(root, "d")

	writeFile(t, file)
	require.NoError(t, os.Chmod(file, 0o600))
	require.NoError(t, os.Remove(file))
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, os.Remove(dir))

	expectEvents(t, w,
		Event{Op: OpCreate, Path: file},
		Event{Op: OpWrite, Path: file},
		Event{Op: OpChmod, Path: file},
		Event{Op: OpRemove, Path: file},
		Event{Op: OpCreate, Path: dir, IsDir: true},
		Event{Op: OpRemove, Path: dir, IsDir: true},
	)
}

func TestWatchReportsRenames(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "a"))
	writeFile(t, filepath.Join(outside, "in"))
	w := startWatch(t, root, Options{})

	require.NoError(t, os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b")))
	require.NoError(t, os.Rename(filepath.Join(root, "b"), filepath.Join(outside, "b")))
	require.NoError(t, os.Rename(filepath.Join(outside, "in"), filepath.Join(root, "in")))

	expectEvents(t, w,
		Event{Op: OpRename, Path: filepath.Join(root, "a"), NewPath: filepath.Join(root, "b")},
		Event{Op: OpRename, Path: filepath.Join(root, "b")},
		Event{Op: OpCreate, Path: filepath.Join(root, "in")},
	)
}

func TestWatchHidesStagedWrites(t *testing.T) {
	root := t.TempDir()
	w := startWatch(t, root, Options{})
	staged := filepath.Join(root, ".osb-staging-0123456789abcdef")
	target := filepath.Join(root, "target")

	writeFile(t, staged)
	require.NoError(t, os.Rename(staged, target))

	expectEvents(t, w, Event{Op: OpCreate, Path: target})
	expectQuiet(t, w)
}

func TestWatchWithoutRecursionSkipsSubdirectories(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
	w := startWatch(t, root, Options{})

	writeFile(t, filepath.Join(root, "sub", "f"))
	writeFile(t, filepath.Join(root, "g"))

	expectEvents(t, w, Event{Op: OpCreate, Path: filepath.Join(root, "g")})
}

func TestWatchFollowsDirectoryMovedWithinTree(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "sub"), 0o755))
	w := startWatch(t, root, Options{Recursive: true})

	require.NoError(t, os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b")))
	file := filepath.Join(root, "b", "sub", "f")
	writeFile(t, file)

	expectEvents(t, w,
		Event{Op: OpRename, Path: filepath.Join(root, "a"), NewPath: filepath.Join(root, "b"), IsDir: true},
		Event{Op: OpCreate, Path: file},
		Event{Op: OpWrite, Path: file},
	)
}

func TestWatchDropsDirectoryMovedOut(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "sub"), 0o755))
	budget := NewBudget(10)
	w := startWatch(t, root, Options{Recursive: true, Budget: budget})
	require.Equal(t, 3, budgetUsed(budget))

	require.NoError(t, os.Rename(filepath.Join(root, "a"), filepath.Join(outside, "a")))
	writeFile(t, filepath.Join(outside, "a", "sub", "f"))

	expectEvents(t, w, Event{Op: OpRename, Path: filepath.Join(root, "a"), IsDir: true})
	expectQuiet(t, w)
	require.Equal(t, 1, budgetUsed(budget))
}

func TestWatchScansNewDirectories(t *testing.T) {
	root := t.TempDir()
	w := startWatch(t, root, Options{Recursive: true})
	deepest := filepath.Join(root, "a", "b", "c")

	// The directories and the file can be created before their parent is
	// watched; the scan of each new directory reports them.
	require.NoError(t, os.MkdirAll(deepest, 0o755))
	writeFile(t, filepath.Join(deepest, "f"))

	want := map[string]bool{
		filepath.Join(root, "a"):      true,
		filepath.Join(root, "a", "b"): true,
		deepest:                       true,
		filepath.Join(deepest, "f"):   true,
	}
	for len(want) > 0 {
		e, err := next(t, w)
		require.NoError(t, err)
		if e.Op == OpCreate {
			delete(want, e.Path)
		}
	}

	// The new directories are watched too.
	file := filepath.Join(deepest, "g")
	writeFile(t, file)
	expectEventually(t, w, Event{Op: OpWrite, Path: file})
}

func TestWatchEndsWithRoot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(root string) error
		op     Op
	}{
		{name: "removed", change: os.Remove, op: OpRemove},
		{name: "renamed", change: func(root string) error { return os.Rename(root, root+"-renamed") }, op: OpRename},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "root")
			require.NoError(t, os.Mkdir(root, 0o755))
			w := startWatch(t, root, Options{})

			require.NoError(t, tc.change(root))

			expectEvents(t, w, Event{Op: tc.op, Path: root, IsDir: true})
			_, err := next(t, w)
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestWatchLimits(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "a"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(root, "b"), 0o755))

	_, err := New(root, testOptions(Options{Recursive: true, MaxDirs: 2}))
	require.ErrorIs(t, err, ErrLimit)

	budget := NewBudget(4)
	w := startWatch(t, root, Options{Recursive: true, Budget: budget})
	_, err = New(root, testOptions(Options{Recursive: true, Budget: budget}))
	require.ErrorIs(t, err, ErrLimit)
	require.Equal(t, 3, budgetUsed(budget), "a failed watch must return what it reserved")

	// Running out later ends the stream.
	require.NoError(t, os.Mkdir(filepath.Join(root, "c"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(root, "d"), 0o755))
	expectEvents(t, w,
		Event{Op: OpCreate, Path: filepath.Join(root, "c"), IsDir: true},
		Event{Op: OpCreate, Path: filepath.Join(root, "d"), IsDir: true},
	)
	_, err = next(t, w)
	require.ErrorIs(t, err, ErrLimit)
}

// RLIMIT_NOFILE applies to the whole process. Keep the other tests and
// their goroutines out of the failure window.
func TestRecursiveWatchScanFailure(t *testing.T) {
	const child = "EXECD_WATCH_SCAN_FAILURE_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRecursiveWatchScanFailure$", "-test.timeout=15s")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}

	limitFDs := func(t *testing.T, slots int) {
		t.Helper()
		var old unix.Rlimit
		require.NoError(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &old))
		fd, err := unix.Dup(2)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))
		// Dup returned the lowest unused descriptor.
		limit := unix.Rlimit{Cur: uint64(fd + slots), Max: old.Max}
		require.NoError(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &limit))
		t.Cleanup(func() { require.NoError(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &old)) })
	}

	t.Run("initial scan", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
		budget := NewBudget(2)
		limitFDs(t, 1) // Enough for inotify, but not for opening root.
		w, err := New(root, testOptions(Options{Recursive: true, Budget: budget}))
		if w != nil {
			w.Close()
		}
		require.ErrorIs(t, err, unix.EMFILE)
		require.ErrorIs(t, err, ErrLimit)
		require.Zero(t, budgetUsed(budget))
	})

	t.Run("moved in directory", func(t *testing.T) {
		root, outside := t.TempDir(), t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(outside, "a", "sub"), 0o755))
		w := startWatch(t, root, Options{Recursive: true})
		limitFDs(t, 0)
		dir := filepath.Join(root, "a")
		require.NoError(t, os.Rename(filepath.Join(outside, "a"), dir))
		expectEvents(t, w, Event{Op: OpCreate, Path: dir, IsDir: true})
		_, err := next(t, w)
		require.ErrorIs(t, err, unix.EMFILE)
	})

	t.Run("overflow recovery", func(t *testing.T) {
		root := t.TempDir()
		sub := filepath.Join(root, "sub")
		require.NoError(t, os.Mkdir(sub, 0o755))
		tr := newTestTree(t, root, Options{Recursive: true})
		limitFDs(t, 0)
		tr.handle(rawEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})
		require.True(t, tr.watching(sub), "an incomplete scan must not prune existing watches")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := tr.queue.next(ctx)
		require.ErrorIs(t, err, unix.EMFILE)
	})
}

func TestWatchCloseReleasesBudget(t *testing.T) {
	root := t.TempDir()
	budget := NewBudget(1)
	w, err := New(root, testOptions(Options{Budget: budget}))
	require.NoError(t, err)

	w.Close()
	w.Close()

	_, err = next(t, w)
	require.ErrorIs(t, err, ErrClosed)
	require.Equal(t, 0, budgetUsed(budget))
}

func TestTreeClosedBeforeRegisteringSubdirectory(t *testing.T) {
	root := t.TempDir()
	tr := newTestTree(t, root, Options{Recursive: true})
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
	// Close can interrupt the event loop after it reads the create event.
	require.NoError(t, tr.file.Close())
	tr.handle(rawEvent{wd: tr.rootWD, mask: unix.IN_CREATE | unix.IN_ISDIR, name: "sub"})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := tr.queue.next(ctx)
	require.NoError(t, err)
	_, err = tr.queue.next(ctx)
	require.ErrorIs(t, err, ErrClosed)
}

func TestWatchDropsDirectoriesThatBecomeUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	t.Cleanup(func() {
		_ = os.Chmod(root, 0o755)
		_ = os.Chmod(sub, 0o755)
	})
	budget := NewBudget(10)
	w := startWatch(t, root, Options{Recursive: true, Budget: budget})

	require.NoError(t, os.Chmod(sub, 0))
	var got []Event
	for range 2 {
		e, err := next(t, w)
		require.NoError(t, err)
		got = append(got, e)
	}
	require.ElementsMatch(t, []Event{{Op: OpChmod, Path: sub, IsDir: true}, {Op: OpOverflow}}, got)
	require.Equal(t, 1, budgetUsed(budget))

	// Readable again, it is watched again by the time the change is reported.
	require.NoError(t, os.Chmod(sub, 0o755))
	expectEvents(t, w, Event{Op: OpChmod, Path: sub, IsDir: true})
	file := filepath.Join(sub, "f")
	writeFile(t, file)
	expectEventually(t, w, Event{Op: OpWrite, Path: file})
	require.Equal(t, 2, budgetUsed(budget))

	require.NoError(t, os.Chmod(root, 0))
	expectEvents(t, w, Event{Op: OpChmod, Path: root, IsDir: true})
	_, err := next(t, w)
	require.ErrorIs(t, err, fs.ErrPermission)
}

// A directory made unlistable right before it or its parent is moved is
// checked at its old path, which is gone by then, so the move has it checked
// again.
func TestWatchDropsDirectoryMadeUnreadableBeforeAMove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	for name, moved := range map[string]string{"itself": "a/sub", "its parent": "a"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			sub := filepath.Join(root, "a", "sub")
			require.NoError(t, os.MkdirAll(sub, 0o755))
			from := filepath.Join(root, moved)
			to := from + "2"
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(to, strings.TrimPrefix(sub, from)), 0o755) })
			budget := NewBudget(10)
			w := startWatch(t, root, Options{Recursive: true, Budget: budget})

			require.NoError(t, os.Chmod(sub, 0))
			require.NoError(t, os.Rename(from, to))
			expectEventually(t, w, Event{Op: OpOverflow})
			require.Equal(t, 2, budgetUsed(budget))
		})
	}
}

func newTestTree(t *testing.T, root string, opts Options) *tree {
	t.Helper()
	tr, err := newTree(root, testOptions(opts))
	require.NoError(t, err)
	t.Cleanup(tr.close)
	return tr
}

func TestTreePairsRenameAcrossOtherEvents(t *testing.T) {
	root := t.TempDir()
	tr := newTestTree(t, root, Options{})
	wd := tr.rootWD

	tr.hold(
		rawEvent{wd: wd, mask: unix.IN_MOVED_FROM, cookie: 7, name: "a"},
		rawEvent{wd: wd, mask: unix.IN_CREATE, name: "x"},
		rawEvent{wd: wd, mask: unix.IN_MOVED_TO, cookie: 7, name: "b"},
	)
	tr.process(time.Time{})
	require.Equal(t, []Event{
		{Op: OpRename, Path: filepath.Join(root, "a"), NewPath: filepath.Join(root, "b")},
		{Op: OpCreate, Path: filepath.Join(root, "x")},
	}, drain(t, tr.queue))

	// An unpaired half holds back what follows until it is given up on.
	tr.hold(
		rawEvent{wd: wd, mask: unix.IN_MOVED_FROM, cookie: 9, name: "c"},
		rawEvent{wd: wd, mask: unix.IN_CREATE, name: "y"},
		rawEvent{wd: wd, mask: unix.IN_MOVED_TO, cookie: 4, name: "z"},
	)
	tr.process(time.Time{})
	require.Empty(t, drain(t, tr.queue))
	tr.process(time.Now())
	require.Equal(t, []Event{
		{Op: OpRename, Path: filepath.Join(root, "c")},
		{Op: OpCreate, Path: filepath.Join(root, "y")},
		{Op: OpCreate, Path: filepath.Join(root, "z")},
	}, drain(t, tr.queue))
	require.Nil(t, tr.held)
	require.Empty(t, tr.movedTo)
}

func TestTreeResyncsAfterKernelOverflow(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "sub"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(root, "gone"), 0o755))
	tr := newTestTree(t, root, Options{Recursive: true})

	// Changes whose events the kernel dropped.
	require.NoError(t, os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b")))
	require.NoError(t, os.Rename(filepath.Join(root, "gone"), filepath.Join(outside, "gone")))
	require.NoError(t, os.Mkdir(filepath.Join(root, "new"), 0o755))
	tr.handle(rawEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})

	require.Equal(t, []string{
		root,
		filepath.Join(root, "b"),
		filepath.Join(root, "b", "sub"),
		filepath.Join(root, "new"),
	}, slices.Sorted(maps.Values(tr.dirs)))
	require.Equal(t, []Event{{Op: OpOverflow}}, drain(t, tr.queue))
}

func TestTreeOverflowEndsWhenRootWasReplaced(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	require.NoError(t, os.Mkdir(root, 0o755))
	// The old root fills the budget so a premature quota check would report ErrLimit.
	tr := newTestTree(t, root, Options{MaxDirs: 1})

	require.NoError(t, os.Remove(root))
	require.NoError(t, os.Mkdir(root, 0o755))
	tr.handle(rawEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})

	_, err := tr.queue.next(context.Background())
	require.ErrorIs(t, err, ErrRootUnavailable)
}

// Watches left behind by the dropped events are pruned before new directories
// are charged, so a tree that still fits its limits keeps being watched.
func TestTreeOverflowPrunesBeforeWatchingNewDirectories(t *testing.T) {
	for name, opts := range map[string]Options{
		"max dirs": {Recursive: true, MaxDirs: 2},
		"budget":   {Recursive: true, Budget: NewBudget(2)},
	} {
		t.Run(name, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "a"), 0o755))
			tr := newTestTree(t, root, opts)

			require.NoError(t, os.Rename(filepath.Join(root, "a"), filepath.Join(outside, "a")))
			require.NoError(t, os.Mkdir(filepath.Join(root, "b"), 0o755))
			tr.handle(rawEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})

			require.Equal(t, []string{root, filepath.Join(root, "b")}, slices.Sorted(maps.Values(tr.dirs)))
			require.Equal(t, []Event{{Op: OpOverflow}}, drain(t, tr.queue))
		})
	}
}

func TestTreeDoesNotListThroughSymlink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(outside, "secret"), 0o755))
	link := filepath.Join(dir, "sub")
	require.NoError(t, os.Symlink(outside, link))

	entries, err := (&tree{}).readDir(link)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestIsWithin(t *testing.T) {
	require.True(t, isWithin("/a/b", "/a/b"))
	require.True(t, isWithin("/a/b/c", "/a/b"))
	require.False(t, isWithin("/a/bc", "/a/b"))
	require.False(t, isWithin("/a", "/a/b"))
	require.True(t, isWithin("/a/b", "/"))
	require.True(t, isWithin("/", "/"))
}

func TestWatchReportsMoveOutDuringSustainedActivity(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "d")
	require.NoError(t, os.Mkdir(dir, 0o755))
	w := startWatch(t, root, Options{Recursive: true})

	// Two files in turn, so the kernel cannot merge the writes and its queue
	// is rarely empty.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ctx.Err() == nil; i++ {
			_ = os.WriteFile(filepath.Join(root, fmt.Sprintf("f%d", i%2)), []byte("x"), 0o644)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	require.NoError(t, os.Rename(dir, filepath.Join(t.TempDir(), "d")))
	expectEventually(t, w, Event{Op: OpRename, Path: dir, IsDir: true})
}

func TestWatchSkipsDirectoriesItCannotSearch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can search any directory")
	}
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	writeFile(t, filepath.Join(sub, "f"))
	t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
	budget := NewBudget(10)
	w := startWatch(t, root, Options{Recursive: true, Budget: budget})

	require.NoError(t, os.Chmod(sub, 0o600))
	var got []Event
	for range 2 {
		e, err := next(t, w)
		require.NoError(t, err)
		got = append(got, e)
	}
	require.ElementsMatch(t, []Event{{Op: OpChmod, Path: sub, IsDir: true}, {Op: OpOverflow}}, got)

	// Readable but still not searchable: a listing could not show its
	// entries, so it is not watched again.
	require.NoError(t, os.Chmod(sub, 0o640))
	expectEvents(t, w, Event{Op: OpChmod, Path: sub, IsDir: true})
	expectQuiet(t, w)
	require.Equal(t, 1, budgetUsed(budget))
}

func TestWatchFollowsExchangedDirectories(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	require.NoError(t, os.MkdirAll(filepath.Join(a, "suba"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(b, "subb"), 0o755))
	w := startWatch(t, root, Options{Recursive: true})

	err := unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		t.Skip("the file system cannot exchange directories")
	}
	require.NoError(t, err)

	later := filepath.Join(b, "suba", "later")
	writeFile(t, later)
	expectEventually(t, w, Event{Op: OpCreate, Path: later})
}

func TestTreeResyncsAfterExchangeWithUnwatchedDirectory(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	require.NoError(t, os.Mkdir(a, 0o755))
	tr := newTestTree(t, root, Options{Recursive: true})
	// b is not watched: its creation has not been read yet.
	require.NoError(t, os.Mkdir(b, 0o755))
	err := unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		t.Skip("the file system cannot exchange directories")
	}
	require.NoError(t, err)

	tr.hold(
		rawEvent{wd: tr.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 1, name: "a"},
		rawEvent{wd: tr.rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 1, name: "b"},
		rawEvent{wd: tr.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 2, name: "b"},
		rawEvent{wd: tr.rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 2, name: "a"},
	)
	tr.process(time.Time{})
	require.Equal(t, []string{root, a, b}, slices.Sorted(maps.Values(tr.dirs)))
	require.Contains(t, drain(t, tr.queue), Event{Op: OpOverflow})
}

func TestTreeResyncsWhenRootShowsUpBelowItself(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	tr := newTestTree(t, root, Options{Recursive: true})
	if err := unix.Mount(root, sub, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("cannot bind mount: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(sub, unix.MNT_DETACH) })

	tr.report(Event{Op: OpCreate, Path: sub, IsDir: true})
	require.Equal(t, []string{root}, slices.Collect(maps.Values(tr.dirs)))
	require.Contains(t, drain(t, tr.queue), Event{Op: OpOverflow})
}

func TestTreeWatchesDirectoryRenamedBeforeItsCreateWasRead(t *testing.T) {
	root := t.TempDir()
	tr := newTestTree(t, root, Options{Recursive: true})
	// mkdir a, then mv a b, before either event is read.
	b := filepath.Join(root, "b")
	require.NoError(t, os.Mkdir(b, 0o755))
	writeFile(t, filepath.Join(b, "x"))

	tr.hold(
		rawEvent{wd: tr.rootWD, mask: unix.IN_CREATE | unix.IN_ISDIR, name: "a"},
		rawEvent{wd: tr.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 3, name: "a"},
		rawEvent{wd: tr.rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 3, name: "b"},
	)
	tr.process(time.Time{})
	require.Equal(t, []Event{
		{Op: OpCreate, Path: filepath.Join(root, "a"), IsDir: true},
		{Op: OpRename, Path: filepath.Join(root, "a"), NewPath: b, IsDir: true},
		{Op: OpCreate, Path: filepath.Join(b, "x")},
	}, drain(t, tr.queue))
	require.Contains(t, slices.Collect(maps.Values(tr.dirs)), b)
}

func TestTreeKeepsDirectoryFoundAtItsNewPath(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "a")
	require.NoError(t, os.Mkdir(a, 0o755))
	tr := newTestTree(t, root, Options{Recursive: true})
	// mkdir b, then mv a b/a, before either event is read. b was not watched
	// yet, so the move has no IN_MOVED_TO.
	b := filepath.Join(root, "b")
	require.NoError(t, os.Mkdir(b, 0o755))
	require.NoError(t, os.Rename(a, filepath.Join(b, "a")))

	tr.hold(
		rawEvent{wd: tr.rootWD, mask: unix.IN_CREATE | unix.IN_ISDIR, name: "b"},
		rawEvent{wd: tr.rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 5, name: "a"},
	)
	tr.process(time.Now())
	require.Equal(t, []Event{
		{Op: OpCreate, Path: b, IsDir: true},
		{Op: OpCreate, Path: filepath.Join(b, "a"), IsDir: true},
		{Op: OpRename, Path: a, IsDir: true},
	}, drain(t, tr.queue))
	require.ElementsMatch(t, []string{root, b, filepath.Join(b, "a")}, slices.Collect(maps.Values(tr.dirs)))
}
