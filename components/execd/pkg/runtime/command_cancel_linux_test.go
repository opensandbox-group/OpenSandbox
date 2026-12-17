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

package runtime

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// watchCtxGoroutines counts goroutines parked in os/exec's context watcher.
// In init mode nothing calls Cmd.Wait, so a watcher started by Cmd.Start
// blocks forever on its unbuffered result channel.
func watchCtxGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := goruntime.Stack(buf, true)
		if n < len(buf) {
			return bytes.Count(buf[:n], []byte("os/exec.(*Cmd).watchCtx"))
		}
		buf = make([]byte, 2*len(buf))
	}
}

func TestRunBackgroundCommandWithReaperDoesNotLeakWatchCtx(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	before := watchCtxGoroutines()

	c := NewController("", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var session string
	req := &ExecuteCodeRequest{
		Code: "exit 0",
		Cwd:  t.TempDir(),
		Hooks: ExecuteResultHook{
			OnExecuteInit: func(s string) { session = s },
		},
	}
	req.SetDefaultHooks()

	require.NoError(t, c.runBackgroundCommand(ctx, cancel, req))
	require.Eventually(t, func() bool {
		status, err := c.GetCommandStatus(session)
		return err == nil && !status.Running
	}, 5*time.Second, 10*time.Millisecond)

	require.LessOrEqual(t, watchCtxGoroutines(), before, "os/exec watchCtx goroutine leaked")
}

func TestBashSessionRunWithReaperDoesNotLeakWatchCtx(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())
	before := watchCtxGoroutines()

	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    "exit 0",
		Timeout: 5 * time.Second,
	}))

	require.LessOrEqual(t, watchCtxGoroutines(), before, "os/exec watchCtx goroutine leaked")
}

func runInBothModes(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	for _, tc := range []struct {
		name     string
		initMode bool
	}{
		{name: "ordinary_mode", initMode: false},
		{name: "init_mode", initMode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.initMode {
				startReaperForTest(t)
			}
			fn(t)
		})
	}
}

func startManagedShellForTest(t *testing.T, script string) (*managedProcess, int, func() error) {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd)
	require.NoError(t, err)
	pid := cmd.Process.Pid

	var waitOnce sync.Once
	var waitErr error
	wait := func() error {
		waitOnce.Do(func() { waitErr = mp.Wait() })
		return waitErr
	}
	t.Cleanup(func() {
		mp.Cancel(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		_ = wait()
	})
	return mp, pid, wait
}

func TestCancelCommandProcessGroup_SkipsAfterWait(t *testing.T) {
	runInBothModes(t, func(t *testing.T) {
		mp, pid, wait := startManagedShellForTest(t, "exit 0")
		require.NoError(t, wait())

		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		calls := 0
		timedOut := cancelCommandProcessGroup(ctx, mp, pid, func(int, syscall.Signal) error {
			calls++
			return nil
		})
		require.Equal(t, 0, calls, "must not signal process group after mp.Wait")
		require.False(t, timedOut, "skipped post-exit cancel must not classify as timeout")
	})
}

func TestCancelCommandProcessGroup_WhileRunningClassifiesCancelAndDeadline(t *testing.T) {
	runInBothModes(t, func(t *testing.T) {
		mp, pid, wait := startManagedShellForTest(t, "sleep 30")

		canceledCtx, cancelFn := context.WithCancel(context.Background())
		cancelFn()
		var gotPID int
		var gotSig syscall.Signal
		calls := 0
		timedOut := cancelCommandProcessGroup(canceledCtx, mp, pid, func(p int, s syscall.Signal) error {
			calls++
			gotPID = p
			gotSig = s
			return nil
		})
		require.Equal(t, 1, calls)
		require.Equal(t, pid, gotPID)
		require.Equal(t, syscall.SIGKILL, gotSig)
		require.False(t, timedOut, "explicit cancel must not classify as timeout")

		expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancelExpired()

		calls = 0
		timedOut = cancelCommandProcessGroup(expiredCtx, mp, pid, func(int, syscall.Signal) error {
			calls++
			return syscall.ESRCH
		})
		require.Equal(t, 1, calls)
		require.False(t, timedOut, "failed signal delivery must not classify as timeout")

		calls = 0
		timedOut = cancelCommandProcessGroup(expiredCtx, mp, pid, func(p int, s syscall.Signal) error {
			calls++
			gotPID = p
			gotSig = s
			return syscall.Kill(-p, s)
		})
		require.Equal(t, 1, calls)
		require.Equal(t, pid, gotPID)
		require.Equal(t, syscall.SIGKILL, gotSig)
		require.True(t, timedOut, "delivered deadline signal must classify as timeout")

		require.Error(t, wait())

		calls = 0
		timedOut = cancelCommandProcessGroup(expiredCtx, mp, pid, func(int, syscall.Signal) error {
			calls++
			return nil
		})
		require.Equal(t, 0, calls, "must not signal process group after mp.Wait")
		require.False(t, timedOut)
	})
}

func TestForwardCommandSignal_FiltersAndSkipsAfterWait(t *testing.T) {
	runInBothModes(t, func(t *testing.T) {
		mp, pid, wait := startManagedShellForTest(t, "sleep 30")

		var forwarded []syscall.Signal
		record := func(p int, s syscall.Signal) error {
			require.Equal(t, pid, p)
			forwarded = append(forwarded, s)
			return nil
		}

		forwardCommandSignal(mp, pid, nil, record)
		forwardCommandSignal(mp, pid, syscall.SIGCHLD, record)
		forwardCommandSignal(mp, pid, syscall.SIGURG, record)
		require.Empty(t, forwarded, "nil, SIGCHLD, and SIGURG must be filtered")

		forwardCommandSignal(mp, pid, syscall.SIGTERM, record)
		forwardCommandSignal(mp, pid, syscall.SIGUSR1, record)
		require.Equal(t, []syscall.Signal{syscall.SIGTERM, syscall.SIGUSR1}, forwarded)

		mp.Cancel(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		require.Error(t, wait())

		forwarded = forwarded[:0]
		forwardCommandSignal(mp, pid, syscall.SIGTERM, record)
		require.Empty(t, forwarded, "must not forward signals after mp.Wait")
	})
}

func TestWaitDirect_BarrierUnavailablePreservesCancelAndPostWaitGuard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		errno syscall.Errno
	}{
		{name: "eperm", errno: unix.EPERM},
		{name: "eacces", errno: unix.EACCES},
		{name: "enosys", errno: unix.ENOSYS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("sh", "-c", "sleep 2")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			mp, err := launchManaged(cmd)
			require.NoError(t, err)
			pid := cmd.Process.Pid

			barrierDone := make(chan struct{})
			waitDone := make(chan struct{})
			var waitErr error
			go func() {
				defer close(waitDone)
				waitErr = mp.waitDirect(
					func(int) error { return tc.errno },
					func() { close(barrierDone) },
				)
			}()
			t.Cleanup(func() {
				select {
				case <-waitDone:
					return
				default:
				}
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				select {
				case <-waitDone:
				case <-time.After(2 * time.Second):
				}
			})

			<-barrierDone
			expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()

			timedOut := cancelCommandProcessGroup(expiredCtx, mp, pid, killCommandProcessGroup)
			require.True(t, timedOut, "cancel must remain active when waitid barrier returns %v", tc.errno)

			select {
			case <-waitDone:
			case <-time.After(1 * time.Second):
				t.Fatal("command was not terminated promptly after barrier failure")
			}
			require.ErrorIs(t, waitErr, tc.errno, "barrier error reporting must be preserved")
			var exitCodeErr exitCoder
			require.ErrorAs(t, waitErr, &exitCodeErr)
			require.Equal(t, -1, exitCodeErr.ExitCode())

			calls := 0
			timedOut = cancelCommandProcessGroup(expiredCtx, mp, pid, func(int, syscall.Signal) error {
				calls++
				return nil
			})
			require.Equal(t, 0, calls, "must not signal process group after waitDirect returns")
			require.False(t, timedOut)
		})
	}
}

func TestWaitDirect_ECHILDFailsClosedBeforeReap(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 2")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd)
	require.NoError(t, err)
	pid := cmd.Process.Pid

	barrierDone := make(chan struct{})
	waitDone := make(chan struct{})
	var waitErr error
	go func() {
		defer close(waitDone)
		waitErr = mp.waitDirect(
			func(int) error { return unix.ECHILD },
			func() { close(barrierDone) },
		)
	}()
	t.Cleanup(func() {
		select {
		case <-waitDone:
			return
		default:
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
		}
	})

	<-barrierDone
	select {
	case <-waitDone:
		t.Fatalf("cmd.Wait returned unexpectedly early: %v", waitErr)
	default:
	}

	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	calls := 0
	timedOut := cancelCommandProcessGroup(expiredCtx, mp, pid, func(int, syscall.Signal) error {
		calls++
		return nil
	})
	require.Equal(t, 0, calls, "ECHILD barrier failure must suppress numeric PID/PGID signaling")
	require.False(t, timedOut)

	require.NoError(t, syscall.Kill(-pid, syscall.SIGKILL))
	select {
	case <-waitDone:
		require.ErrorIs(t, waitErr, unix.ECHILD)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waitDirect after cleanup kill")
	}
}

func TestCommandTimeoutAndExitWithReaper(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)

	c := NewController("", "")

	t.Run("foreground_timeout", func(t *testing.T) {
		var got *execute.ErrorOutput
		req := &ExecuteCodeRequest{
			Language: Command,
			Code:     "sleep 30",
			Cwd:      t.TempDir(),
			Timeout:  100 * time.Millisecond,
		}
		req.SetDefaultHooks()
		req.Hooks.OnExecuteError = func(e *execute.ErrorOutput) { got = e }
		require.NoError(t, c.Execute(req))
		require.NotNil(t, got)
		require.Equal(t, "CommandTimeout", got.EName)
		require.NotNil(t, got.ExitCode)
		require.Equal(t, -1, *got.ExitCode)
	})

	t.Run("background_timeout", func(t *testing.T) {
		var session string
		req := &ExecuteCodeRequest{
			Language: BackgroundCommand,
			Code:     "sleep 30",
			Cwd:      t.TempDir(),
			Timeout:  100 * time.Millisecond,
		}
		req.SetDefaultHooks()
		req.Hooks.OnExecuteInit = func(id string) { session = id }
		require.NoError(t, c.Execute(req))

		var status *CommandStatus
		require.Eventually(t, func() bool {
			var err error
			status, err = c.GetCommandStatus(session)
			return err == nil && !status.Running
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, "command timed out after 100ms: signal: killed", status.Error)
		require.NotNil(t, status.ExitCode)
		require.Equal(t, -1, *status.ExitCode)
	})

	t.Run("background_normal_exit_keeps_child", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "child.done")
		var session string
		req := &ExecuteCodeRequest{
			Language: BackgroundCommand,
			Code:     `(sleep 0.2; echo ok > "` + marker + `") >/dev/null 2>&1 &`,
			Cwd:      t.TempDir(),
		}
		req.SetDefaultHooks()
		req.Hooks.OnExecuteInit = func(id string) { session = id }
		require.NoError(t, c.Execute(req))

		require.Eventually(t, func() bool {
			status, err := c.GetCommandStatus(session)
			return err == nil && !status.Running
		}, 5*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool {
			_, err := os.Stat(marker)
			return err == nil
		}, 5*time.Second, 20*time.Millisecond)
	})
}
