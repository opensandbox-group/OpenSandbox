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

//go:build !windows

package runtime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
)

func readTarNames(t *testing.T, data []byte) []string {
	t.Helper()
	gzr, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	return names
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func newRealDirTestRunner(t *testing.T, diffMaxBytes int64) *IsolatedRunner {
	t.Helper()
	ctrl := NewController("", "")
	mgr, err := isolation.NewUpperManager(realTempDir(t), 8<<30)
	require.NoError(t, err)
	return &IsolatedRunner{
		ctrl:         ctrl,
		isolator:     newStubIsolator(),
		upperMgr:     mgr,
		diffMaxBytes: diffMaxBytes,
	}
}

func TestIsolatedSessionDiffAndCommit_MultiOverlayAndReset(t *testing.T) {
	runner := newRealDirTestRunner(t, 4096)
	t.Cleanup(runner.StopGC)

	wsRoot := realTempDir(t)
	wsSub := filepath.Join(wsRoot, "nested")
	require.NoError(t, os.MkdirAll(wsSub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wsRoot, "stale.txt"), []byte("stale"), 0o644))

	// Register nested first and ancestor second to verify shallow-to-deep commit ordering.
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		Profile: "balanced",
		Overlays: []IsolatedOverlayOptions{
			{Path: wsSub, Mode: "overlay"},
			{Path: wsRoot, Mode: "overlay"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(id) })

	mv, err := runner.GetMergedView(id)
	require.NoError(t, err)
	require.NoError(t, mv.Remove(filepath.Join(wsRoot, "stale.txt")))
	require.NoError(t, mv.WriteFile(filepath.Join(wsRoot, "root.txt"), []byte("from-root"), 0o644))
	require.NoError(t, mv.WriteFile(filepath.Join(wsSub, "child.txt"), []byte("from-nested"), 0o644))

	// Omitting path when >1 persisted overlays exist must return ErrInvalidDiffTarget.
	var diffBuf bytes.Buffer
	err = runner.DiffUpper(id, &diffBuf)
	require.ErrorIs(t, err, ErrInvalidDiffTarget)
	assert.Contains(t, err.Error(), wsRoot)
	assert.Contains(t, err.Error(), wsSub)

	// Explicit path diff works.
	streamFn, release, err := runner.PrepareIsolatedSessionDiff(id, wsSub)
	require.NoError(t, err)
	diffBuf.Reset()
	require.NoError(t, streamFn(context.Background(), &diffBuf))
	release()
	assert.Equal(t, []string{"child.txt"}, readTarNames(t, diffBuf.Bytes()))

	// Duplicate or unknown commit paths fail before mutating lower.
	_, err = runner.CommitIsolatedSession(id, IsolatedCommitOptions{
		Paths: []string{wsRoot, wsRoot},
	})
	require.ErrorIs(t, err, ErrInvalidCommitPaths)
	_, err = os.Lstat(filepath.Join(wsRoot, "root.txt"))
	assert.True(t, os.IsNotExist(err))

	// Commit all overlays with reset_upper_after=true: shallow wsRoot commits before deep wsSub,
	// upper directories are cleared, and the session restarts cleanly and remains usable!
	res, err := runner.CommitIsolatedSession(id, IsolatedCommitOptions{
		ResetUpperAfter: true,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{wsRoot, wsSub}, res.CommittedPaths)
	assert.True(t, res.UpperReset)
	assert.Equal(t, 2, res.FilesWritten)
	assert.Equal(t, 1, res.EntriesDeleted)

	rootData, err := os.ReadFile(filepath.Join(wsRoot, "root.txt"))
	require.NoError(t, err)
	assert.Equal(t, "from-root", string(rootData))
	subData, err := os.ReadFile(filepath.Join(wsSub, "child.txt"))
	require.NoError(t, err)
	assert.Equal(t, "from-nested", string(subData))
	_, err = os.Lstat(filepath.Join(wsRoot, "stale.txt"))
	assert.True(t, os.IsNotExist(err))

	// Give any previous generation's exit watcher time to wake up and confirm it was suppressed.
	time.Sleep(80 * time.Millisecond)
	state, err := runner.GetIsolatedSession(id)
	require.NoError(t, err)
	assert.Equal(t, SessionStatusActive, state.Status)

	// Upper should now be empty on diff, and foreground Run works on the restarted session!
	streamFn2, release2, err := runner.PrepareIsolatedSessionDiff(id, wsRoot)
	require.NoError(t, err)
	diffBuf.Reset()
	require.NoError(t, streamFn2(context.Background(), &diffBuf))
	release2()
	assert.Empty(t, readTarNames(t, diffBuf.Bytes()))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var stdoutLines []string
	require.NoError(t, runner.RunInIsolatedSession(ctx, id, "echo restarted_ok", nil, func(line string) {
		stdoutLines = append(stdoutLines, line)
	}))
	assert.Contains(t, stdoutLines, "restarted_ok")
}

func TestIsolatedSessionDiffAndCommit_RejectsBusyNonPersistedAndOversized(t *testing.T) {
	runner := newRealDirTestRunner(t, 16)
	t.Cleanup(runner.StopGC)

	// 0 persisted overlays (rw mode) -> ErrInvalidDiffTarget / ErrInvalidCommitPaths.
	rwID, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		Profile:       "balanced",
		WorkspacePath: realTempDir(t),
		WorkspaceMode: "rw",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(rwID) })

	_, _, err = runner.PrepareIsolatedSessionDiff(rwID, "")
	require.ErrorIs(t, err, ErrInvalidDiffTarget)
	_, err = runner.CommitIsolatedSession(rwID, IsolatedCommitOptions{})
	require.ErrorIs(t, err, ErrInvalidCommitPaths)

	// Persisted overlay session: test 409 busy and 413 oversized diff.
	ovDir := realTempDir(t)
	ovID, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		Profile:       "balanced",
		WorkspacePath: ovDir,
		WorkspaceMode: "overlay",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(ovID) })

	s := runner.lookup(ovID)
	require.NotNil(t, s)
	s.activeBackgroundRuns.Store(1)
	_, _, err = runner.PrepareIsolatedSessionDiff(ovID, "")
	require.ErrorIs(t, err, ErrSessionBusy)
	_, err = runner.CommitIsolatedSession(ovID, IsolatedCommitOptions{})
	require.ErrorIs(t, err, ErrSessionBusy)
	s.activeBackgroundRuns.Store(0)

	mv, err := runner.GetMergedView(ovID)
	require.NoError(t, err)
	require.NoError(t, mv.WriteFile(filepath.Join(ovDir, "too_large.txt"), bytes.Repeat([]byte("x"), 32), 0o644))
	_, _, err = runner.PrepareIsolatedSessionDiff(ovID, "")
	require.ErrorIs(t, err, isolation.ErrDiffLimitExceeded)
}

func TestIsolatedSessionCommit_NestedSymlinkEscapeAndProtectedUpperRoot(t *testing.T) {
	// 1. Nested multi-overlay commit must reject an ancestor upper replacing an
	// intermediate submount directory with a symlink before mutating any lower path.
	runner := newRealDirTestRunner(t, 4096)
	t.Cleanup(runner.StopGC)

	outside := realTempDir(t)
	outsideDeep := filepath.Join(outside, "deep")
	require.NoError(t, os.MkdirAll(outsideDeep, 0o755))

	wsRoot := realTempDir(t)
	wsDeep := filepath.Join(wsRoot, "a", "deep")
	require.NoError(t, os.MkdirAll(wsDeep, 0o755))

	nestedID, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		Profile: "balanced",
		Overlays: []IsolatedOverlayOptions{
			{Path: wsRoot, Mode: "overlay"},
			{Path: wsDeep, Mode: "overlay"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(nestedID) })

	sess := runner.lookup(nestedID)
	require.NotNil(t, sess)
	var rootUpper, deepUpper string
	for _, ov := range sess.overlays {
		switch ov.path {
		case wsRoot:
			rootUpper = ov.upperDir
		case wsDeep:
			deepUpper = ov.upperDir
		}
	}
	require.NotEmpty(t, rootUpper)
	require.NotEmpty(t, deepUpper)

	// Simulate an in-session workload replacing a/ in wsRoot's upper with a symlink to outside
	// while staging pwned.txt in wsDeep's upper.
	require.NoError(t, os.Symlink(outside, filepath.Join(rootUpper, "a")))
	require.NoError(t, os.WriteFile(filepath.Join(deepUpper, "pwned.txt"), []byte("escaped"), 0o644))

	_, err = runner.CommitIsolatedSession(nestedID, IsolatedCommitOptions{})
	require.Error(t, err)
	_, statErr := os.Lstat(filepath.Join(outsideDeep, "pwned.txt"))
	assert.True(t, os.IsNotExist(statErr), "nested commit must never write through ancestor symlink into outside")

	// 2. Non-'/' ancestor overlay containing UpperRoot must protect UpperRoot from deletion.
	parentDir := realTempDir(t)
	upperRoot := filepath.Join(parentDir, "var", "lib", "execd-isolation")
	mgr, err := isolation.NewUpperManager(upperRoot, 8<<30)
	require.NoError(t, err)
	protRunner := &IsolatedRunner{
		ctrl:         NewController("", ""),
		isolator:     newStubIsolator(),
		upperMgr:     mgr,
		diffMaxBytes: 4096,
	}
	t.Cleanup(protRunner.StopGC)

	protID, err := protRunner.CreateIsolatedSession(&IsolatedSessionOptions{
		Profile: "balanced",
		Overlays: []IsolatedOverlayOptions{
			{Path: filepath.Join(parentDir, "var"), Mode: "overlay"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = protRunner.DeleteIsolatedSession(protID) })

	protSess := protRunner.lookup(protID)
	require.NotNil(t, protSess)
	varUpper := protSess.overlays[0].upperDir
	require.NoError(t, os.MkdirAll(filepath.Join(varUpper, "lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(varUpper, "lib", ".wh.execd-isolation"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(varUpper, "committed.txt"), []byte("safe"), 0o644))

	res, err := protRunner.CommitIsolatedSession(protID, IsolatedCommitOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.FilesWritten)
	assert.Equal(t, 0, res.EntriesDeleted)
	_, err = os.Stat(upperRoot)
	require.NoError(t, err, "UpperRoot under non-'/' overlay ancestor must remain protected")

	// 3. Concurrent Diff release + DeleteIsolatedSession must not stall on isolatedSessionStopTimeout (5s).
	streamFn, release, err := protRunner.PrepareIsolatedSessionDiff(protID, "")
	require.NoError(t, err)
	deleteDone := make(chan error, 1)
	start := time.Now()
	go func() {
		deleteDone <- protRunner.DeleteIsolatedSession(protID)
	}()
	time.Sleep(40 * time.Millisecond)
	var out bytes.Buffer
	require.NoError(t, streamFn(context.Background(), &out))
	release()

	require.NoError(t, <-deleteDone)
	assert.Less(t, time.Since(start), time.Second, "DeleteIsolatedSession must finish promptly once Diff releases")

	// 4. Symlinked UpperRoot (/.../link -> /.../data/isolation) must still protect
	// /.../data/isolation when an overlay is mounted at /.../data.
	realDataDir := filepath.Join(realTempDir(t), "data")
	realIsolationDir := filepath.Join(realDataDir, "isolation")
	require.NoError(t, os.MkdirAll(realIsolationDir, 0o755))
	symlinkUpperRoot := filepath.Join(realTempDir(t), "upper-link")
	require.NoError(t, os.Symlink(realIsolationDir, symlinkUpperRoot))

	symMgr, err := isolation.NewUpperManager(symlinkUpperRoot, 8<<30)
	require.NoError(t, err)
	symRunner := &IsolatedRunner{
		ctrl:         NewController("", ""),
		isolator:     newStubIsolator(),
		upperMgr:     symMgr,
		diffMaxBytes: 4096,
	}
	t.Cleanup(symRunner.StopGC)

	symID, err := symRunner.CreateIsolatedSession(&IsolatedSessionOptions{
		Profile: "balanced",
		Overlays: []IsolatedOverlayOptions{
			{Path: realDataDir, Mode: "overlay"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = symRunner.DeleteIsolatedSession(symID) })

	symSess := symRunner.lookup(symID)
	require.NotNil(t, symSess)
	dataUpper := symSess.overlays[0].upperDir
	require.NoError(t, os.WriteFile(filepath.Join(dataUpper, ".wh.isolation"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dataUpper, "keep.txt"), []byte("ok"), 0o644))

	symRes, err := symRunner.CommitIsolatedSession(symID, IsolatedCommitOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, symRes.FilesWritten)
	assert.Equal(t, 0, symRes.EntriesDeleted)
	_, err = os.Stat(realIsolationDir)
	require.NoError(t, err, "real backing directory of symlinked UpperRoot must remain intact")
}

type blockingStreamWriter struct {
	buf       bytes.Buffer
	entered   chan struct{}
	unblock   <-chan struct{}
	enterOnce atomic.Bool
}

func (w *blockingStreamWriter) Write(p []byte) (int, error) {
	if w.enterOnce.CompareAndSwap(false, true) {
		close(w.entered)
		<-w.unblock
	}
	return w.buf.Write(p)
}

func TestIsolatedSessionDiff_SerializesUpperWritersWhileStreaming(t *testing.T) {
	runner := newRealDirTestRunner(t, 64<<10)
	t.Cleanup(runner.StopGC)

	wsRW := realTempDir(t)
	wsDir := realTempDir(t)
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		Profile: "balanced",
		Overlays: []IsolatedOverlayOptions{
			{Path: wsRW, Mode: "rw"},
			{Path: wsDir, Mode: "overlay"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(id) })

	mv, err := runner.GetMergedView(id)
	require.NoError(t, err)
	require.NoError(t, mv.WriteFile(filepath.Join(wsDir, "snapshot.txt"), []byte("initial"), 0o644))

	streamFn, release, err := runner.PrepareIsolatedSessionDiff(id, wsDir)
	require.NoError(t, err)

	unblock := make(chan struct{})
	bw := &blockingStreamWriter{
		entered: make(chan struct{}),
		unblock: unblock,
	}
	diffErrCh := make(chan error, 1)
	go func() {
		defer release()
		diffErrCh <- streamFn(context.Background(), bw)
	}()
	<-bw.entered

	// Launch concurrent foreground run, background run, VFS write, and lease acquisition.
	var writerCompleted atomic.Int32
	fgErrCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := runner.RunInIsolatedSession(ctx, id, "echo after_diff", nil, nil)
		writerCompleted.Add(1)
		fgErrCh <- err
	}()

	bgErrCh := make(chan error, 1)
	go func() {
		_, _, err := runner.RunInIsolatedSessionBackground(id, "true", nil)
		writerCompleted.Add(1)
		bgErrCh <- err
	}()

	fsErrCh := make(chan error, 1)
	go func() {
		err := mv.WriteFile(filepath.Join(wsDir, "snapshot.txt"), []byte("mutated-after"), 0o644)
		writerCompleted.Add(1)
		fsErrCh <- err
	}()

	leaseErrCh := make(chan error, 1)
	go func() {
		leaseMV, leaseRel, err := runner.GetMergedViewWithLease(id)
		if err == nil {
			err = leaseMV.WriteFile(filepath.Join(wsDir, "from_lease.txt"), []byte("lease"), 0o644)
			leaseRel()
		}
		writerCompleted.Add(1)
		leaseErrCh <- err
	}()

	// None of the upper writers may proceed or increment activeBackgroundRuns while Diff streams.
	time.Sleep(60 * time.Millisecond)
	assert.Zero(t, writerCompleted.Load(), "upper writers must block until Diff release() completes")
	s := runner.lookup(id)
	require.NotNil(t, s)
	assert.Zero(t, s.activeBackgroundRuns.Load(), "background run must not bypass Diff writer guard")

	close(unblock)
	require.NoError(t, <-diffErrCh)
	assert.Equal(t, []string{"snapshot.txt"}, readTarNames(t, bw.buf.Bytes()))

	require.NoError(t, <-fgErrCh)
	require.NoError(t, <-bgErrCh)
	require.NoError(t, <-fsErrCh)
	require.NoError(t, <-leaseErrCh)
}

func TestIsolatedSessionCommit_MidMergeFailurePreservesUpperAndRetriesWithReset(t *testing.T) {
	runner := newRealDirTestRunner(t, 64<<10)
	t.Cleanup(runner.StopGC)

	wsRoot := realTempDir(t)
	wsSub := filepath.Join(wsRoot, "sub")
	require.NoError(t, os.MkdirAll(wsSub, 0o755))

	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		Profile: "balanced",
		Overlays: []IsolatedOverlayOptions{
			{Path: wsRoot, Mode: "overlay"},
			{Path: wsSub, Mode: "overlay"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(id) })

	mv, err := runner.GetMergedView(id)
	require.NoError(t, err)
	require.NoError(t, mv.WriteFile(filepath.Join(wsRoot, "root_ok.txt"), []byte("r1"), 0o644))
	require.NoError(t, mv.WriteFile(filepath.Join(wsSub, "sub_fail_once.txt"), []byte("s1"), 0o644))

	isolation.CommitFaultHookForTesting = func(entryName string) error {
		if entryName == "sub_fail_once.txt" {
			return syscall.ENOSPC
		}
		return nil
	}
	t.Cleanup(func() { isolation.CommitFaultHookForTesting = nil })

	_, err = runner.CommitIsolatedSession(id, IsolatedCommitOptions{ResetUpperAfter: true})
	require.ErrorIs(t, err, syscall.ENOSPC)

	// Shallow overlay applied, deep overlay untouched, BOTH uppers preserved (not reset),
	// and session remains active so caller can retry commit after freeing space.
	rootBytes, err := os.ReadFile(filepath.Join(wsRoot, "root_ok.txt"))
	require.NoError(t, err)
	assert.Equal(t, "r1", string(rootBytes))
	_, err = os.Lstat(filepath.Join(wsSub, "sub_fail_once.txt"))
	assert.True(t, os.IsNotExist(err))

	state, err := runner.GetIsolatedSession(id)
	require.NoError(t, err)
	assert.Equal(t, SessionStatusActive, state.Status)

	isolation.CommitFaultHookForTesting = nil
	res, err := runner.CommitIsolatedSession(id, IsolatedCommitOptions{ResetUpperAfter: true})
	require.NoError(t, err)
	assert.Equal(t, []string{wsRoot, wsSub}, res.CommittedPaths)
	assert.True(t, res.UpperReset)

	subBytes, err := os.ReadFile(filepath.Join(wsSub, "sub_fail_once.txt"))
	require.NoError(t, err)
	assert.Equal(t, "s1", string(subBytes))
}

func TestIsolatedSessionDiffAndCommit_BlocksSurvivingDescendants(t *testing.T) {
	runner := newRealDirTestRunner(t, 64<<10)
	t.Cleanup(runner.StopGC)

	wsRW := realTempDir(t)
	wsOverlay := realTempDir(t)
	ctrlDir := realTempDir(t)

	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		Profile: "balanced",
		Overlays: []IsolatedOverlayOptions{
			{Path: wsRW, Mode: "rw"},
			{Path: wsOverlay, Mode: "overlay"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(id) })

	sess := runner.lookup(id)
	require.NotNil(t, sess)
	var upperDir string
	for _, ov := range sess.overlays {
		if ov.path == wsOverlay {
			upperDir = ov.upperDir
		}
	}
	require.NotEmpty(t, upperDir)

	// 1. Foreground run spawns a backgrounded child that outlives the foreground run's end marker.
	fgReady := filepath.Join(ctrlDir, "fg.ready")
	fgRelease := filepath.Join(ctrlDir, "fg.release")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	fgScript := `( : > "$FG_READY"; while [ ! -f "$FG_RELEASE" ]; do sleep 0.02; done; printf 'fg-child-done' > "$UPPER_DIR/fg_out.txt" ) </dev/null >/dev/null 2>&1 &`
	require.NoError(t, runner.RunInIsolatedSession(ctx, id, fgScript, map[string]string{
		"FG_READY":   fgReady,
		"FG_RELEASE": fgRelease,
		"UPPER_DIR":  upperDir,
	}, nil))

	require.Eventually(t, func() bool {
		_, statErr := os.Stat(fgReady)
		return statErr == nil
	}, 5*time.Second, 10*time.Millisecond)
	assert.Zero(t, sess.activeBackgroundRuns.Load())

	_, _, err = runner.PrepareIsolatedSessionDiff(id, wsOverlay)
	require.ErrorIs(t, err, ErrSessionBusy)
	_, err = runner.CommitIsolatedSession(id, IsolatedCommitOptions{Paths: []string{wsOverlay}})
	require.ErrorIs(t, err, ErrSessionBusy)

	// Release the backgrounded child and confirm Diff/Commit succeed once it exits.
	require.NoError(t, os.WriteFile(fgRelease, []byte("ok"), 0o644))
	var streamFn func(context.Context, io.Writer) error
	var releaseDiff func()
	require.Eventually(t, func() bool {
		var prepErr error
		streamFn, releaseDiff, prepErr = runner.PrepareIsolatedSessionDiff(id, wsOverlay)
		return prepErr == nil
	}, 5*time.Second, 20*time.Millisecond)

	var diffBuf bytes.Buffer
	require.NoError(t, streamFn(ctx, &diffBuf))
	releaseDiff()
	assert.Equal(t, []string{"fg_out.txt"}, readTarNames(t, diffBuf.Bytes()))

	// 2. Tracked background run wrapper exits (activeBackgroundRuns returns to 0)
	// while a detached grandchild survives and continues mutating upper.
	gcReady := filepath.Join(ctrlDir, "gc.ready")
	gcRelease := filepath.Join(ctrlDir, "gc.release")
	bgScript := `( : > "$GC_READY"; while [ ! -f "$GC_RELEASE" ]; do sleep 0.02; done; printf 'grandchild-done' > "$UPPER_DIR/gc_out.txt" ) </dev/null >/dev/null 2>&1 &`
	runID, _, err := runner.RunInIsolatedSessionBackground(id, bgScript, map[string]string{
		"GC_READY":   gcReady,
		"GC_RELEASE": gcRelease,
		"UPPER_DIR":  upperDir,
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		snap, snapErr := runner.GetIsolatedBackgroundRun(id, runID)
		_, readyErr := os.Stat(gcReady)
		return snapErr == nil && !snap.Running && sess.activeBackgroundRuns.Load() == 0 && readyErr == nil
	}, 5*time.Second, 20*time.Millisecond)

	_, _, err = runner.PrepareIsolatedSessionDiff(id, wsOverlay)
	require.ErrorIs(t, err, ErrSessionBusy)
	_, err = runner.CommitIsolatedSession(id, IsolatedCommitOptions{Paths: []string{wsOverlay}})
	require.ErrorIs(t, err, ErrSessionBusy)

	require.NoError(t, os.WriteFile(gcRelease, []byte("ok"), 0o644))
	var commitRes *IsolatedCommitResult
	require.Eventually(t, func() bool {
		var commitErr error
		commitRes, commitErr = runner.CommitIsolatedSession(id, IsolatedCommitOptions{Paths: []string{wsOverlay}})
		return commitErr == nil
	}, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, 2, commitRes.FilesWritten)

	fgCommitted, err := os.ReadFile(filepath.Join(wsOverlay, "fg_out.txt"))
	require.NoError(t, err)
	assert.Equal(t, "fg-child-done", string(fgCommitted))
	gcCommitted, err := os.ReadFile(filepath.Join(wsOverlay, "gc_out.txt"))
	require.NoError(t, err)
	assert.Equal(t, "grandchild-done", string(gcCommitted))
}

func TestMatchSurvivingProcess_GraphAndNamespaceCases(t *testing.T) {
	bwrapRoots := sessionProcessRoots{cmdPID: 100, sandboxPID: 101, workloadPID: 102}
	stubRoots := sessionProcessRoots{cmdPID: 200, sandboxPID: 1, workloadPID: 200}

	// Idle bwrap session (outer bwrap + PID-ns init + persistent shell) is quiescent.
	assert.False(t, matchSurvivingProcess([]procEntry{
		{pid: 1, ppid: 0, pgid: 1},
		{pid: 100, ppid: 50, pgid: 100},
		{pid: 101, ppid: 100, pgid: 100, pidNSInode: 999},
		{pid: 102, ppid: 101, pgid: 102, pidNSInode: 999},
	}, bwrapRoots, 999))

	// Idle stub session with SandboxPID=1 must NOT treat unrelated host processes under PID 1 as descendants.
	assert.False(t, matchSurvivingProcess([]procEntry{
		{pid: 1, ppid: 0, pgid: 1},
		{pid: 200, ppid: 50, pgid: 200},
		{pid: 300, ppid: 1, pgid: 300},
	}, stubRoots, 0))

	// Double-forked setsid daemon inside bwrap reparented to sandboxPID=101 is detected via ancestry.
	assert.True(t, matchSurvivingProcess([]procEntry{
		{pid: 100, ppid: 50, pgid: 100},
		{pid: 101, ppid: 100, pgid: 100},
		{pid: 102, ppid: 101, pgid: 102},
		{pid: 555, ppid: 101, pgid: 555},
	}, bwrapRoots, 0))

	// Dedicated Linux PID namespace catches any non-infrastructure live task sharing isolatedPIDNS.
	assert.True(t, matchSurvivingProcess([]procEntry{
		{pid: 777, ppid: 1, pgid: 777, pidNSInode: 999},
	}, bwrapRoots, 999))

	// Exited zombie child does not block artifact operations, unless it has a live grandchild.
	assert.False(t, matchSurvivingProcess([]procEntry{
		{pid: 102, ppid: 101, pgid: 102},
		{pid: 103, ppid: 102, pgid: 102, dead: true},
	}, bwrapRoots, 0))
	assert.True(t, matchSurvivingProcess([]procEntry{
		{pid: 102, ppid: 101, pgid: 102},
		{pid: 103, ppid: 102, pgid: 888, dead: true},
		{pid: 104, ppid: 103, pgid: 888, dead: false},
	}, bwrapRoots, 0))
}
