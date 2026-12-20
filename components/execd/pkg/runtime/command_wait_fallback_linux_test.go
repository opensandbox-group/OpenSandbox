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
	"errors"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func unavailableWaitid(int) error { return unix.ENOSYS }

func TestManagedWaitFallbackCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		waitidErr error
		pidfdErr  error
	}{
		{"pidfd", unix.ENOSYS, nil},
		{"denied", unix.EPERM, unix.EACCES},
		{"unsupported", unix.ENOSYS, unix.ENOSYS},
		{"fd_limit", unix.ENOSYS, unix.EMFILE},
		{"system_fd_limit", unix.ENOSYS, unix.ENFILE},
		{"out_of_memory", unix.ENOSYS, unix.ENOMEM},
		{"unexpected_waitid_error", unix.EINVAL, unix.ENOSYS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pidfdErr == nil {
				fd, err := unix.PidfdOpen(os.Getpid(), 0)
				if err != nil {
					t.Skipf("pidfd_open unavailable: %v", err)
				}
				unix.Close(fd)
			}
			cmd := exec.Command("sleep", "3")
			mp, err := launchManaged(cmd)
			require.NoError(t, err)
			entered := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- mp.waitDirect(func(int) error { return tc.waitidErr }, func(pid int) error {
					if tc.pidfdErr != nil {
						return tc.pidfdErr
					}
					close(entered)
					return observeExitWithPidfd(pid)
				}, wait4NoHang, func() {
					if tc.pidfdErr != nil {
						close(entered)
					}
				})
			}()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("early wait result: %v", err)
			case <-time.After(time.Second):
				t.Fatal("fallback did not start")
			}
			var delivered bool
			mp.Cancel(func() { delivered = cmd.Process.Kill() == nil })
			require.True(t, delivered)
			select {
			case err := <-done:
				var status exitCoder
				require.ErrorAs(t, err, &status)
				require.Equal(t, -1, status.ExitCode())
			case <-time.After(time.Second):
				t.Fatal("cancellation did not stop command")
			}
			mp.Cancel(func() { t.Error("cancel called after wait") })
		})
	}
}

func TestManagedWaitFallbackSerializesReap(t *testing.T) {
	mp, err := launchManaged(exec.Command("sh", "-c", "exit 7"))
	require.NoError(t, err)
	wait := func(pid int) (int, syscall.WaitStatus, error) {
		if mp.stateMu.TryLock() {
			mp.stateMu.Unlock()
			t.Error("wait4 must hold the cancellation lock")
		}
		return wait4NoHang(pid)
	}
	err = mp.waitDirect(unavailableWaitid, unavailableWaitid, wait, nil)
	var status exitCoder
	require.ErrorAs(t, err, &status)
	require.Equal(t, 7, status.ExitCode())
	require.Equal(t, 7, mp.ExitCode())
	mp.Cancel(func() { t.Error("cancel called after reap") })
}

func TestManagedWaitFallbackDuringOutputDrain(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	cmd := exec.Command("sh", "-c", "printf hello")
	cmd.Stdout = w
	mp, err := launchManaged(cmd)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- mp.waitDirect(unavailableWaitid, unavailableWaitid, wait4NoHang, nil) }()
	select {
	case <-mp.done:
	case <-time.After(time.Second):
		t.Fatal("child was not reaped")
	}
	mp.Cancel(func() { t.Error("cancel called during output drain") })
	select {
	case err := <-done:
		t.Fatalf("returned before output drain: %v", err)
	default:
	}
	writeErr := errors.New("output copy failed")
	require.NoError(t, r.CloseWithError(writeErr))
	require.ErrorIs(t, <-done, writeErr)
}

func TestCommandTimeoutWithWaitidENOSYS(t *testing.T) {
	requireBash(t)
	originalWaitid, originalPidfd := waitidNoWait, pidfdWaitNoReap
	t.Cleanup(func() { waitidNoWait, pidfdWaitNoReap = originalWaitid, originalPidfd })
	var calls atomic.Int64
	waitidNoWait = unavailableWaitid
	pidfdWaitNoReap = func(int) error { calls.Add(1); return unix.EMFILE }
	for _, tc := range []struct {
		name     string
		language Language
	}{{"foreground", Command}, {"background", BackgroundCommand}} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewController("", "")
			before := calls.Load()
			req := &ExecuteCodeRequest{Language: tc.language, Code: "sleep 3", Cwd: t.TempDir(), Timeout: 100 * time.Millisecond}
			req.SetDefaultHooks()
			var session string
			req.Hooks.OnExecuteInit = func(id string) { session = id }
			started := time.Now()
			require.NoError(t, c.Execute(req))
			var status *CommandStatus
			require.Eventually(t, func() bool {
				var err error
				status, err = c.GetCommandStatus(session)
				return err == nil && !status.Running
			}, time.Second, 10*time.Millisecond)
			require.Less(t, time.Since(started), 2*time.Second)
			require.Greater(t, calls.Load(), before)
			require.Equal(t, "command timed out after 100ms: signal: killed", status.Error)
			require.NotNil(t, status.ExitCode)
			require.Equal(t, -1, *status.ExitCode)
		})
	}
}
