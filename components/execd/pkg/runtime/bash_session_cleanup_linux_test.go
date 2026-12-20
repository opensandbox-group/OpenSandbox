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
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
