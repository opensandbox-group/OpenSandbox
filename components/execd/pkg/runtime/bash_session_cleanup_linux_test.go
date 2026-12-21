//go:build linux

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

package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestManagedProcessCancelBlocksWhileReaperReaps(t *testing.T) {
	startReaperForTest(t)

	preReapEntered := make(chan struct{})
	releasePreReap := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releasePreReap) }) }
	t.Cleanup(release)

	cmd := exec.Command("sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd, withPreReap(func() {
		close(preReapEntered)
		<-releasePreReap
	}))
	require.NoError(t, err)

	select {
	case <-preReapEntered:
	case <-time.After(3 * time.Second):
		release()
		require.Fail(t, "pre-reap barrier did not run")
	}

	var cancelInvoked atomic.Bool
	cancelReturned := make(chan struct{})
	go func() {
		mp.Cancel(func() { cancelInvoked.Store(true) })
		close(cancelReturned)
	}()

	select {
	case <-cancelReturned:
		release()
		require.Fail(t, "mp.Cancel returned while the reaper held its lock across reap")
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case <-cancelReturned:
	case <-time.After(3 * time.Second):
		require.Fail(t, "mp.Cancel did not return after the reaper finished")
	}
	require.False(t, cancelInvoked.Load(), "mp.Cancel signaled a reaped process group")
	require.NoError(t, mp.Wait())
}

func TestBashSessionReaperDetachedChildUnblocks(t *testing.T) {
	requireBash(t)
	requireSetsid(t)

	runCase := func(t *testing.T, timeout time.Duration, interrupt bool) {
		startReaperForTest(t)

		pidFile := filepath.Join(t.TempDir(), "escaped.pid")
		shellPidFile := filepath.Join(t.TempDir(), "shell.pid")
		workDir := t.TempDir()
		otherDir := t.TempDir()
		session := newBashSession("", map[string]string{
			"ESCAPED_PID_FILE": pidFile,
			"SHELL_PID_FILE":   shellPidFile,
		})
		t.Cleanup(func() { _ = session.close() })
		t.Cleanup(func() { killPIDFromFile(pidFile) })
		require.NoError(t, session.start())

		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    "cd " + shellEscape(workDir) + "\nexport KEEP_ME=kept",
			Timeout: 5 * time.Second,
		}))

		runDone := make(chan error, 1)
		go func() {
			runDone <- session.run(context.Background(), &ExecuteCodeRequest{
				Code: `echo $$ > "$SHELL_PID_FILE"
cd ` + shellEscape(otherDir) + `
export KEEP_ME=mutated
setsid sh -c 'echo $$ > "$ESCAPED_PID_FILE"; exec sleep 30' &`,
				Timeout: timeout,
			})
		}()

		shellPID := waitForPIDFile(t, shellPidFile, 3*time.Second)
		waitForPIDFile(t, pidFile, 3*time.Second)

		// The wrapper shell exits after launching the detached child and is
		// reaped asynchronously by the init reaper while stdout stays open.
		require.Eventually(t, func() bool {
			initReaper.mu.Lock()
			defer initReaper.mu.Unlock()
			_, owned := initReaper.owned[shellPID]
			return !owned
		}, 3*time.Second, 10*time.Millisecond, "shell pid %d was not reaped by the init reaper", shellPID)

		select {
		case err := <-runDone:
			require.Failf(t, "run returned before timeout/interrupt", "err=%v", err)
		default:
		}

		start := time.Now()
		if interrupt {
			session.interrupt()
		}
		select {
		case err := <-runDone:
			if !interrupt {
				require.ErrorContains(t, err, "timeout after")
			}
		case <-time.After(2 * time.Second):
			require.Fail(t, "run did not return within 2s after timeout/interrupt")
		}
		require.Less(t, time.Since(start), 2*time.Second)
		requireLinuxProcessReaped(t, shellPID)

		session.mu.Lock()
		gotEnv := session.env["KEEP_ME"]
		gotCwd := session.cwd
		session.mu.Unlock()
		require.Equal(t, "kept", gotEnv)
		require.Equal(t, workDir, gotCwd)

		var stdoutLines []string
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    `printf '%s\n' "$KEEP_ME"; pwd`,
			Timeout: 5 * time.Second,
			Hooks:   ExecuteResultHook{OnExecuteStdout: func(line string) { stdoutLines = append(stdoutLines, line) }},
		}))
		require.Contains(t, stdoutLines, "kept\n")
		require.Contains(t, stdoutLines, workDir+"\n")
	}

	t.Run("timeout", func(t *testing.T) {
		runCase(t, time.Second, false)
	})
	t.Run("interrupt", func(t *testing.T) {
		runCase(t, 60*time.Second, true)
	})
}

func TestBashSessionReaperSameGroupBackgroundChildKilled(t *testing.T) {
	requireBash(t)

	runCase := func(t *testing.T, timeout time.Duration, trigger string) {
		startReaperForTest(t)

		childPidFile := filepath.Join(t.TempDir(), "child.pid")
		shellPidFile := filepath.Join(t.TempDir(), "shell.pid")
		workDir := t.TempDir()
		otherDir := t.TempDir()
		session := newBashSession("", map[string]string{
			"CHILD_PID_FILE": childPidFile,
			"SHELL_PID_FILE": shellPidFile,
		})
		t.Cleanup(func() { _ = session.close() })
		t.Cleanup(func() { killPIDFromFile(childPidFile) })
		require.NoError(t, session.start())

		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    "cd " + shellEscape(workDir) + "\nexport KEEP_ME=kept",
			Timeout: 5 * time.Second,
		}))

		runDone := make(chan error, 1)
		go func() {
			runDone <- session.run(context.Background(), &ExecuteCodeRequest{
				Code: `echo $$ > "$SHELL_PID_FILE"
cd ` + shellEscape(otherDir) + `
export KEEP_ME=mutated
(echo "$BASHPID" > "$CHILD_PID_FILE"; exec sleep 30) &`,
				Timeout: timeout,
			})
		}()

		shellPID := waitForPIDFile(t, shellPidFile, 3*time.Second)
		childPID := waitForPIDFile(t, childPidFile, 3*time.Second)
		require.NotEqual(t, shellPID, childPID)
		_, pgrp, _, ok := readProcStatFields(childPID)
		require.True(t, ok)
		require.Equal(t, shellPID, pgrp, "background child must stay in the run's process group")

		// The wrapper shell exits after launching the background child and is
		// reaped asynchronously by the init reaper while the same-group child
		// keeps stdout open.
		require.Eventually(t, func() bool {
			initReaper.mu.Lock()
			defer initReaper.mu.Unlock()
			_, owned := initReaper.owned[shellPID]
			return !owned
		}, 3*time.Second, 10*time.Millisecond, "shell pid %d was not reaped by the init reaper", shellPID)
		require.NoError(t, syscall.Kill(childPID, 0), "background child should still be running before cancellation")

		select {
		case err := <-runDone:
			require.Failf(t, "run returned before timeout/interrupt/close", "err=%v", err)
		default:
		}

		start := time.Now()
		switch trigger {
		case "timeout":
			// Let the run's timeout expire.
		case "interrupt":
			session.interrupt()
		case "close":
			require.NoError(t, session.close())
		}
		select {
		case err := <-runDone:
			if trigger == "timeout" {
				require.ErrorContains(t, err, "timeout after")
			}
		case <-time.After(2 * time.Second):
			require.Failf(t, "run did not return within 2s after trigger", "trigger=%s", trigger)
		}
		require.Less(t, time.Since(start), 2*time.Second)
		requireLinuxProcessReaped(t, shellPID)

		require.Eventually(t, func() bool {
			return errors.Is(syscall.Kill(childPID, 0), syscall.ESRCH)
		}, 3*time.Second, 10*time.Millisecond, "same-group background child %d survived %s", childPID, trigger)

		if trigger == "close" {
			return
		}

		session.mu.Lock()
		gotEnv := session.env["KEEP_ME"]
		gotCwd := session.cwd
		session.mu.Unlock()
		require.Equal(t, "kept", gotEnv)
		require.Equal(t, workDir, gotCwd)

		var stdoutLines []string
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    `printf '%s\n' "$KEEP_ME"; pwd`,
			Timeout: 5 * time.Second,
			Hooks:   ExecuteResultHook{OnExecuteStdout: func(line string) { stdoutLines = append(stdoutLines, line) }},
		}))
		require.Contains(t, stdoutLines, "kept\n")
		require.Contains(t, stdoutLines, workDir+"\n")
	}

	t.Run("timeout", func(t *testing.T) {
		runCase(t, time.Second, "timeout")
	})
	t.Run("interrupt", func(t *testing.T) {
		runCase(t, 60*time.Second, "interrupt")
	})
	t.Run("close", func(t *testing.T) {
		runCase(t, 60*time.Second, "close")
	})
}

func TestBashSessionReaperSameGroupGrandchildKilled(t *testing.T) {
	requireBash(t)

	runCase := func(t *testing.T, timeout time.Duration, interrupt, delayChild bool) {
		startReaperForTest(t)

		childPidFile := filepath.Join(t.TempDir(), "child.pid")
		shellPidFile := filepath.Join(t.TempDir(), "shell.pid")
		workDir := t.TempDir()
		otherDir := t.TempDir()
		session := newBashSession("", map[string]string{
			"CHILD_PID_FILE": childPidFile,
			"SHELL_PID_FILE": shellPidFile,
		})
		t.Cleanup(func() { _ = session.close() })
		t.Cleanup(func() { killPIDFromFile(childPidFile) })
		require.NoError(t, session.start())

		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    "cd " + shellEscape(workDir) + "\nexport KEEP_ME=kept",
			Timeout: 5 * time.Second,
		}))

		childCode := `(sh -c 'echo $$ > "$CHILD_PID_FILE"; exec sleep 30' &) &`
		if delayChild {
			// The leader is already reaped and the only same-group process
			// alive at pre-reap time (the intermediate subshell and its sleep)
			// exits before the grandchild appears, so only the stdout-pipe
			// anchor scan can prove the PGID still belongs to this run.
			childCode = `(sleep 0.3; sh -c 'echo $$ > "$CHILD_PID_FILE"; exec sleep 30' &) &`
		}

		runDone := make(chan error, 1)
		go func() {
			runDone <- session.run(context.Background(), &ExecuteCodeRequest{
				Code: `echo $$ > "$SHELL_PID_FILE"
cd ` + shellEscape(otherDir) + `
export KEEP_ME=mutated
` + childCode,
				Timeout: timeout,
			})
		}()

		shellPID := waitForPIDFile(t, shellPidFile, 3*time.Second)
		childPID := waitForPIDFile(t, childPidFile, 3*time.Second)
		require.NotEqual(t, shellPID, childPID)
		_, pgrp, _, ok := readProcStatFields(childPID)
		require.True(t, ok)
		require.Equal(t, shellPID, pgrp, "grandchild must stay in the run's process group")

		// The wrapper shell exits and is reaped asynchronously by the init
		// reaper while the intermediate subshell is gone and the grandchild in
		// the same process group keeps stdout open.
		require.Eventually(t, func() bool {
			initReaper.mu.Lock()
			defer initReaper.mu.Unlock()
			_, owned := initReaper.owned[shellPID]
			return !owned
		}, 3*time.Second, 10*time.Millisecond, "shell pid %d was not reaped by the init reaper", shellPID)
		require.Eventually(t, func() bool {
			pids := pidsInGroup(shellPID, os.Getpid())
			return len(pids) == 1 && pids[0] == childPID
		}, 3*time.Second, 10*time.Millisecond, "intermediate subshell in group %d did not exit", shellPID)

		select {
		case err := <-runDone:
			require.Failf(t, "run returned before timeout/interrupt", "err=%v", err)
		default:
		}

		start := time.Now()
		if interrupt {
			session.interrupt()
		}
		select {
		case err := <-runDone:
			if !interrupt {
				require.ErrorContains(t, err, "timeout after")
			}
		case <-time.After(2 * time.Second):
			require.Fail(t, "run did not return within 2s after timeout/interrupt")
		}
		require.Less(t, time.Since(start), 2*time.Second)
		requireLinuxProcessReaped(t, shellPID)

		require.Eventually(t, func() bool {
			return errors.Is(syscall.Kill(childPID, 0), syscall.ESRCH)
		}, 3*time.Second, 10*time.Millisecond, "same-group grandchild %d survived timeout/interrupt", childPID)
	}

	t.Run("timeout", func(t *testing.T) {
		runCase(t, time.Second, false, false)
	})
	t.Run("interrupt", func(t *testing.T) {
		runCase(t, 60*time.Second, true, false)
	})
	t.Run("timeout_after_anchor_exit", func(t *testing.T) {
		runCase(t, time.Second, false, true)
	})
	t.Run("interrupt_after_anchor_exit", func(t *testing.T) {
		runCase(t, 60*time.Second, true, true)
	})
}

func TestBashSessionReaperNormalExitKeepsSameGroupBackgroundChild(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)

	marker := filepath.Join(t.TempDir(), "marker")
	session := newBashSession("", map[string]string{"MARKER": marker})
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `(sleep 0.5; touch "$MARKER") >/dev/null 2>&1 &`,
		Timeout: 5 * time.Second,
	}))

	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond, "normal exit killed the same-group background child")
}

func TestBashSessionGroupTrackerFallbackAnchorAndUnlockedScan(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)

	dir := t.TempDir()
	a1File := filepath.Join(dir, "a1.pid")
	a2File := filepath.Join(dir, "a2.pid")
	targetFile := filepath.Join(dir, "target.pid")
	t.Cleanup(func() { killPIDFromFile(a1File) })
	t.Cleanup(func() { killPIDFromFile(a2File) })
	t.Cleanup(func() { killPIDFromFile(targetFile) })

	cmd := exec.Command("bash", "-c", `
(echo "$BASHPID" > "$A1_PID"; exec sleep 30) &
(echo "$BASHPID" > "$A2_PID"; exec sleep 30) &
(echo "$BASHPID" > "$TARGET_PID"; exec sleep 30) &
`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(),
		"A1_PID="+a1File,
		"A2_PID="+a2File,
		"TARGET_PID="+targetFile,
	)

	mp, err := launchManaged(cmd)
	require.NoError(t, err)
	pgid := cmd.Process.Pid

	a1PID := waitForPIDFile(t, a1File, 3*time.Second)
	a2PID := waitForPIDFile(t, a2File, 3*time.Second)
	targetPID := waitForPIDFile(t, targetFile, 3*time.Second)
	require.NoError(t, mp.Wait())

	for _, pid := range []int{a1PID, a2PID, targetPID} {
		_, pgrp, _, ok := readProcStatFields(pid)
		require.True(t, ok)
		require.Equal(t, pgid, pgrp)
	}

	a1FD, err := unix.PidfdOpen(a1PID, 0)
	require.NoError(t, err)
	a2FD, err := unix.PidfdOpen(a2PID, 0)
	require.NoError(t, err)

	// Leave stdoutIno zero so cleanup cannot rely on the stdout-pipe fallback.
	tracker := &bashSessionGroupTracker{
		anchors: []groupAnchor{
			{pid: a1PID, fd: a1FD},
			{pid: a2PID, fd: a2FD},
		},
	}
	t.Cleanup(tracker.close)

	origOpenGroupTargets := openGroupTargetsFn
	t.Cleanup(func() { openGroupTargetsFn = origOpenGroupTargets })
	var scanHookRan atomic.Bool
	openGroupTargetsFn = func(scanPGID, anchorPID int) []groupAnchor {
		scanHookRan.Store(true)
		require.True(t, tracker.mu.TryLock(), "killRemaining must not hold g.mu while scanning /proc")
		tracker.mu.Unlock()

		targets := origOpenGroupTargets(scanPGID, anchorPID)

		// Kill the first anchor mid-scan so post-scan re-verification must
		// recover using the remaining anchor (A2).
		require.NoError(t, syscall.Kill(a1PID, syscall.SIGKILL))
		require.Eventually(t, func() bool {
			return !isAnchorInGroup(a1PID, a1FD, pgid)
		}, 3*time.Second, 10*time.Millisecond, "first anchor %d did not exit mid-scan", a1PID)

		return targets
	}

	tracker.killRemaining(pgid)
	require.True(t, scanHookRan.Load())

	require.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(a2PID, 0), syscall.ESRCH)
	}, 3*time.Second, 10*time.Millisecond, "remaining anchor %d survived killRemaining", a2PID)
	require.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(targetPID, 0), syscall.ESRCH)
	}, 3*time.Second, 10*time.Millisecond, "same-group target %d survived killRemaining after first anchor exited mid-scan", targetPID)
}

// pidsInGroup returns every process still present in /proc for pgid,
// including zombies, excluding self.
func pidsInGroup(pgid, selfPID int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == selfPID {
			continue
		}
		_, pgrp, _, ok := readProcStatFields(pid)
		if ok && pgrp == pgid {
			pids = append(pids, pid)
		}
	}
	return pids
}
