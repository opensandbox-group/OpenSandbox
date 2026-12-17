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
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"sync/atomic"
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
	t.Run("ordinary_mode", fn)
	t.Run("init_mode", func(t *testing.T) {
		startReaperForTest(t)
		fn(t)
	})
}

func launchTestShell(t *testing.T, script string, stdout, stderr io.Writer) *managedProcess {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	mp, err := launchManaged(cmd)
	require.NoError(t, err)
	return mp
}

func startManagedShellForTest(t *testing.T, script string) (*managedProcess, int, func() error) {
	t.Helper()
	mp := launchTestShell(t, script, nil, nil)
	pid := mp.pid()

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

		assertCancelSkipped(t, mp, pid)
	})
}

func TestCancelCommandProcessGroup_SkipsDuringOutputDrain(t *testing.T) {
	testOutputDrain(t, 0, 5*time.Second, (*managedProcess).Wait)
}

// Block stdout until the child has been reaped to exercise cancellation during Cmd.Wait.
func testOutputDrain(t *testing.T, wantCode int, timeout time.Duration, wait func(*managedProcess) error) {
	t.Helper()
	reader, writer := io.Pipe()
	defer reader.Close()
	mp := launchTestShell(t, fmt.Sprintf("printf hello; exit %d", wantCode), writer, nil)
	pid := mp.pid()
	done := make(chan error, 1)
	go func() {
		defer writer.Close()
		done <- wait(mp)
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
		return errors.Is(err, os.ErrNotExist)
	}, timeout, time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Wait returned before stdout was drained: %v", err)
	default:
	}
	assertCancelSkipped(t, mp, pid)

	output := make([]byte, len("hello"))
	_, err := io.ReadFull(reader, output)
	require.NoError(t, err)
	require.Equal(t, "hello", string(output))
	select {
	case err := <-done:
		require.Equal(t, wantCode, mp.ExitCode())
		if wantCode == 0 {
			require.NoError(t, err)
		} else {
			var exitErr exitCoder
			require.ErrorAs(t, err, &exitErr)
			require.Equal(t, wantCode, exitErr.ExitCode())
		}
	case <-time.After(timeout):
		t.Fatal("Wait did not return after stdout was drained")
	}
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

		assertCancelSkipped(t, mp, pid)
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

type failingOutputWriter struct {
	err error
}

func (w failingOutputWriter) Write([]byte) (int, error) {
	return 0, w.err
}

type directWaitFixture struct {
	mp          *managedProcess
	pid         int
	barrierDone chan struct{}
	waitDone    chan struct{}
	waitErr     error
}

func startDirectWaitForTest(
	t *testing.T,
	waitidFn func(int) error,
	pidfdFn func(int) error,
	wait4Fn func(int) (int, syscall.WaitStatus, error),
) *directWaitFixture {
	t.Helper()
	mp := launchTestShell(t, "exec sleep 2", nil, nil)
	f := &directWaitFixture{
		mp:          mp,
		pid:         mp.pid(),
		barrierDone: make(chan struct{}),
		waitDone:    make(chan struct{}),
	}
	go func() {
		defer close(f.waitDone)
		f.waitErr = mp.waitDirect(waitidFn, pidfdFn, wait4Fn, func() { close(f.barrierDone) })
	}()
	t.Cleanup(func() {
		// All fixture commands are short-lived, even if cancellation is disabled.
		mp.Cancel(func() { _ = killCommandProcessGroup(f.pid, syscall.SIGKILL) })
		f.await(t, 3*time.Second)
	})
	return f
}

func (f *directWaitFixture) await(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case <-f.waitDone:
		return f.waitErr
	case <-time.After(timeout):
		t.Fatal("timed out waiting for child")
		return nil
	}
}

func requirePidfdOpen(t *testing.T) {
	t.Helper()
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		if isBarrierUnavailable(err) {
			t.Skipf("pidfd_open unavailable: %v", err)
		}
		t.Fatalf("probe pidfd_open: %v", err)
	}
	_ = unix.Close(fd)
}

func assertCancelSkipped(t *testing.T, mp *managedProcess, pid int) {
	t.Helper()
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	calls := 0
	timedOut := cancelCommandProcessGroup(expiredCtx, mp, pid, func(int, syscall.Signal) error {
		calls++
		return nil
	})
	require.Equal(t, 0, calls, "must not signal process group")
	require.False(t, timedOut)
}

func TestWaitDirect_FallbacksPreserveTimeoutAndPreReapSafety(t *testing.T) {
	for _, tc := range []struct {
		name     string
		waitid   syscall.Errno
		pidfdErr error // nil = use real observeExitWithPidfd
	}{
		{name: "waitid_enosys_pidfd_ok", waitid: unix.ENOSYS},
		{name: "waitid_eperm_pidfd_ok", waitid: unix.EPERM},
		{name: "waitid_eacces_pidfd_ok", waitid: unix.EACCES},
		{name: "both_enosys_wait4_fallback", waitid: unix.ENOSYS, pidfdErr: unix.ENOSYS},
		{name: "both_eperm_wait4_fallback", waitid: unix.EPERM, pidfdErr: unix.EPERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pidfdErr == nil {
				requirePidfdOpen(t)
			}
			pidfdEntered := make(chan struct{})
			pidfdFn := func(p int) error {
				close(pidfdEntered)
				if tc.pidfdErr != nil {
					return tc.pidfdErr
				}
				return observeExitWithPidfd(p)
			}

			f := startDirectWaitForTest(
				t,
				func(int) error { return tc.waitid },
				pidfdFn,
				wait4NoHang,
			)

			<-pidfdEntered
			if tc.pidfdErr != nil {
				<-f.barrierDone
			} else {
				select {
				case <-f.barrierDone:
					t.Fatal("pidfd barrier fired while child was still running")
				default:
				}
			}

			expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			timedOut := cancelCommandProcessGroup(expiredCtx, f.mp, f.pid, killCommandProcessGroup)
			require.True(t, timedOut, "timeout cancellation must stay active")

			var exitCodeErr exitCoder
			require.ErrorAs(t, f.await(t, time.Second), &exitCodeErr)
			require.Equal(t, -1, exitCodeErr.ExitCode())
			require.Equal(t, -1, f.mp.ExitCode())
			assertCancelSkipped(t, f.mp, f.pid)
		})
	}
}

func testPidfdWait(t *testing.T, enabled bool) func(int) error {
	t.Helper()
	if !enabled {
		return noWaitSupport
	}
	requirePidfdOpen(t)
	return observeExitWithPidfd
}

func noWaitSupport(int) error { return unix.ENOSYS }

func TestWaitDirect_PidfdAndWait4SerializeOutputDrainAndPreserveErrors(t *testing.T) {
	t.Run("pidfd_pre_reap_proc_present", func(t *testing.T) {
		requirePidfdOpen(t)
		mp := launchTestShell(t, "exit 0", nil, nil)
		pid := mp.pid()
		var barrierErr, procStatErr error
		err := waitCommandWithExitBarrierUsing(mp.cmd, noWaitSupport, observeExitWithPidfd, func(err error) {
			barrierErr = err
			_, procStatErr = os.Stat(fmt.Sprintf("/proc/%d", pid))
		})
		require.NoError(t, barrierErr)
		require.NoError(t, procStatErr, "process must still be unreaped in markBeforeReap")
		require.NoError(t, err)
	})

	for _, tc := range []struct {
		name     string
		usePidfd bool
		code     int
	}{
		{"pidfd_drain_exit_zero", true, 0},
		{"wait4_drain_exit_zero", false, 0},
		{"wait4_drain_exit_nonzero", false, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidfd := testPidfdWait(t, tc.usePidfd)
			testOutputDrain(t, tc.code, 2*time.Second, func(mp *managedProcess) error {
				return mp.waitDirect(noWaitSupport, pidfd, wait4NoHang, nil)
			})
		})
	}

	type dynamicWriter struct {
		io.Writer
		meta any
	}
	writeErr := errors.New("stdout write failed")
	failing := failingOutputWriter{err: writeErr}
	dynamic := dynamicWriter{Writer: failing, meta: []int{1, 2}}
	for _, tc := range []struct {
		name           string
		stdout, stderr io.Writer
		want           error
		usePidfd       bool
	}{
		{"pidfd_preserves_writer_error", failing, nil, writeErr, true},
		{"wait4_preserves_writer_error", failing, nil, writeErr, false},
		{"uncomparable_dynamic_writer_does_not_panic", dynamic, dynamic, writeErr, false},
		{"wait4_preserves_short_write", failingOutputWriter{}, nil, io.ErrShortWrite, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidfd := testPidfdWait(t, tc.usePidfd)
			mp := launchTestShell(t, "printf hello; exit 0", tc.stdout, tc.stderr)
			require.ErrorIs(t, mp.waitDirect(noWaitSupport, pidfd, wait4NoHang, nil), tc.want)
		})
	}

	t.Run("wait4_serializes_cancel_with_reap", func(t *testing.T) {
		cancelEntered := make(chan struct{})
		releaseCancel := make(chan struct{})
		reapEntered := make(chan struct{})
		var reapOnce sync.Once

		mp := launchTestShell(t, "exit 0", nil, nil)
		pid := mp.pid()

		cancelDone := make(chan struct{})
		go func() {
			defer close(cancelDone)
			mp.Cancel(func() {
				close(cancelEntered)
				<-releaseCancel
			})
		}()
		<-cancelEntered

		barrierDone := make(chan struct{})
		waitDone := make(chan struct{})
		var waitErr error
		go func() {
			defer close(waitDone)
			waitErr = mp.waitDirect(
				noWaitSupport,
				noWaitSupport,
				func(p int) (int, syscall.WaitStatus, error) {
					reapOnce.Do(func() { close(reapEntered) })
					return wait4NoHang(p)
				},
				func() { close(barrierDone) },
			)
		}()
		t.Cleanup(func() {
			select {
			case <-releaseCancel:
			default:
				close(releaseCancel)
			}
			<-waitDone
		})

		<-barrierDone
		select {
		case <-reapEntered:
			t.Fatal("fallback wait4 reap bypassed an in-flight mp.Cancel")
		case <-time.After(20 * time.Millisecond):
		}

		close(releaseCancel)
		<-cancelDone
		<-waitDone
		require.NoError(t, waitErr)
		require.Equal(t, 0, mp.ExitCode())
		assertCancelSkipped(t, mp, pid)
	})
}

func TestWaitDirect_UnprovableErrorsFailClosedAndReapChild(t *testing.T) {
	for _, tc := range []struct {
		name      string
		waitidErr error
		pidfdErr  error
		wait4Err  error
		wantErr   error
		skipPidfd bool
	}{
		{name: "echild_skips_pidfd", waitidErr: unix.ECHILD, wantErr: unix.ECHILD, skipPidfd: true},
		{name: "waitid_enosys_pidfd_esrch", waitidErr: unix.ENOSYS, pidfdErr: unix.ESRCH, wantErr: unix.ESRCH},
		{name: "wait4_failure_still_reaps", waitidErr: unix.ENOSYS, pidfdErr: unix.ENOSYS, wait4Err: unix.EPERM, wantErr: unix.EPERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidfdCalled := false
			pidfdFn := func(int) error {
				pidfdCalled = true
				return tc.pidfdErr
			}
			wait4Fn := wait4NoHang
			if tc.wait4Err != nil {
				wait4Fn = func(int) (int, syscall.WaitStatus, error) {
					return 0, 0, tc.wait4Err
				}
			}

			f := startDirectWaitForTest(
				t,
				func(int) error { return tc.waitidErr },
				pidfdFn,
				wait4Fn,
			)

			<-f.barrierDone
			if tc.wait4Err != nil {
				require.Eventually(t, func() bool {
					f.mp.stateMu.Lock()
					defer f.mp.stateMu.Unlock()
					return f.mp.exited
				}, time.Second, time.Millisecond)
			}
			if tc.skipPidfd {
				require.False(t, pidfdCalled, "ECHILD must not fall back to pidfd")
			}
			select {
			case <-f.waitDone:
				t.Fatalf("cmd.Wait returned before child exited: %v", f.waitErr)
			default:
			}

			assertCancelSkipped(t, f.mp, f.pid)

			require.NoError(t, f.mp.cmd.Process.Kill())
			err := f.await(t, 2*time.Second)
			require.ErrorIs(t, err, tc.wantErr)
			var exitCodeErr exitCoder
			require.ErrorAs(t, err, &exitCodeErr)
		})
	}
}

func testCommandTimeouts(t *testing.T, c *Controller, code string, limit time.Duration, waitidCalls *atomic.Int64) {
	t.Helper()
	for _, tc := range []struct {
		name     string
		language Language
	}{
		{"foreground_timeout", Command},
		{"background_timeout", BackgroundCommand},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var before int64
			if waitidCalls != nil {
				before = waitidCalls.Load()
			}
			var session string
			var got *execute.ErrorOutput
			req := &ExecuteCodeRequest{
				Language: tc.language,
				Code:     code,
				Cwd:      t.TempDir(),
				Timeout:  100 * time.Millisecond,
			}
			req.SetDefaultHooks()
			req.Hooks.OnExecuteInit = func(id string) { session = id }
			if tc.language == Command {
				req.Hooks.OnExecuteError = func(e *execute.ErrorOutput) { got = e }
			}

			started := time.Now()
			require.NoError(t, c.Execute(req))
			var status *CommandStatus
			if tc.language == Command {
				require.NotNil(t, got)
				require.Equal(t, "CommandTimeout", got.EName)
				require.NotNil(t, got.ExitCode)
				require.Equal(t, -1, *got.ExitCode)
				var err error
				status, err = c.GetCommandStatus(session)
				require.NoError(t, err)
				require.False(t, status.Running)
			} else {
				require.Eventually(t, func() bool {
					var err error
					status, err = c.GetCommandStatus(session)
					return err == nil && !status.Running
				}, limit, 10*time.Millisecond)
			}
			if waitidCalls != nil {
				require.Less(t, time.Since(started), limit)
				require.Greater(t, waitidCalls.Load(), before)
			}
			require.Equal(t, "command timed out after 100ms: signal: killed", status.Error)
			require.NotNil(t, status.ExitCode)
			require.Equal(t, -1, *status.ExitCode)
		})
	}
}

func TestCommandTimeoutWithWaitidENOSYS(t *testing.T) {
	requireBash(t)

	for _, tc := range []struct {
		name       string
		blockPidfd bool
	}{
		{name: "waitid_only_enosys", blockPidfd: false},
		{name: "waitid_and_pidfd_enosys", blockPidfd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalWaitid := waitidNoWait
			originalPidfd := pidfdWaitNoReap
			var waitidCalls atomic.Int64
			waitidNoWait = func(int) error {
				waitidCalls.Add(1)
				return unix.ENOSYS
			}
			if tc.blockPidfd {
				pidfdWaitNoReap = noWaitSupport
			}
			t.Cleanup(func() {
				waitidNoWait = originalWaitid
				pidfdWaitNoReap = originalPidfd
			})

			c := NewController("", "")

			testCommandTimeouts(t, c, "sleep 2", time.Second, &waitidCalls)

			t.Run("foreground_success", func(t *testing.T) {
				before := waitidCalls.Load()
				var completed bool
				var got *execute.ErrorOutput
				req := &ExecuteCodeRequest{
					Language: Command,
					Code:     "exit 0",
					Cwd:      t.TempDir(),
					Timeout:  time.Second,
				}
				req.SetDefaultHooks()
				req.Hooks.OnExecuteComplete = func(time.Duration) { completed = true }
				req.Hooks.OnExecuteError = func(e *execute.ErrorOutput) { got = e }

				require.NoError(t, c.Execute(req))
				require.Greater(t, waitidCalls.Load(), before)
				require.True(t, completed)
				require.Nil(t, got)
			})
		})
	}
}

func TestCommandTimeoutAndExitWithReaper(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)

	c := NewController("", "")

	testCommandTimeouts(t, c, "sleep 30", 5*time.Second, nil)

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
