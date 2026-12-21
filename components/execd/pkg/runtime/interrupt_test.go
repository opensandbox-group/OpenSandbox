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
// +build !windows

package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
)

type recordedGroupSignal struct {
	pgid int
	sig  syscall.Signal
}

type signalRecorder struct {
	mu      sync.Mutex
	signals []recordedGroupSignal
}

func (r *signalRecorder) record(pgid int, sig syscall.Signal) {
	r.mu.Lock()
	r.signals = append(r.signals, recordedGroupSignal{pgid: pgid, sig: sig})
	r.mu.Unlock()
}

func (r *signalRecorder) snapshot() []recordedGroupSignal {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedGroupSignal, len(r.signals))
	copy(out, r.signals)
	return out
}

func hookSignalProcessGroup(t *testing.T, fn func(pgid int, sig syscall.Signal) error) *signalRecorder {
	t.Helper()
	rec := &signalRecorder{}
	orig := signalProcessGroup
	signalProcessGroup = func(pgid int, sig syscall.Signal) error {
		rec.record(pgid, sig)
		if fn != nil {
			return fn(pgid, sig)
		}
		return orig(pgid, sig)
	}
	t.Cleanup(func() {
		signalProcessGroup = orig
	})
	return rec
}

func setInterruptGracePeriodForTest(t *testing.T, d time.Duration) {
	t.Helper()
	orig := interruptGracePeriod
	interruptGracePeriod = d
	t.Cleanup(func() {
		interruptGracePeriod = orig
	})
}

func requireProcessDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool {
		err := syscall.Kill(pid, 0)
		return errors.Is(err, syscall.ESRCH)
	}, timeout, 20*time.Millisecond, "pid %d still alive after interrupt — process leak", pid)
}

// TestInterrupt_AfterReapBeforeMarkFinished_SkipsSignaling verifies that an
// Interrupt arriving after mp.Wait() has reaped the child, but while slow
// output draining or OnExecuteError still delays markCommandFinished, sends
// zero signals to the already-reaped PID/PGID.
func TestInterrupt_AfterReapBeforeMarkFinished_SkipsSignaling(t *testing.T) {
	requireBash(t)

	t.Run("blocked_in_OnExecuteError", func(t *testing.T) {
		rec := hookSignalProcessGroup(t, nil)
		c := NewController("", "")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sessionCh := make(chan string, 1)
		inErrorHook := make(chan struct{})
		releaseErrorHook := make(chan struct{})

		req := &ExecuteCodeRequest{
			Code:    "exit 7",
			Cwd:     t.TempDir(),
			Timeout: 10 * time.Second,
			Hooks: ExecuteResultHook{
				OnExecuteInit:   func(s string) { sessionCh <- s },
				OnExecuteStdout: func(string) {},
				OnExecuteStderr: func(string) {},
				OnExecuteError: func(*execute.ErrorOutput) {
					close(inErrorHook)
					<-releaseErrorHook
				},
				OnExecuteComplete: func(time.Duration) {},
			},
		}

		runDone := make(chan error, 1)
		go func() {
			runDone <- c.runCommand(ctx, req)
		}()

		var session string
		select {
		case session = <-sessionCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnExecuteInit")
		}

		select {
		case <-inErrorHook:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnExecuteError")
		}

		// Confirm we are strictly inside the post-reap, pre-markCommandFinished window.
		snap := c.commandSnapshot(session)
		require.NotNil(t, snap)
		require.True(t, snap.running, "command should still appear running before markCommandFinished")
		require.Positive(t, snap.pid)
		require.NotNil(t, snap.waitDone)
		select {
		case <-snap.waitDone:
		default:
			t.Fatal("expected waitDone to be closed once OnExecuteError is entered")
		}

		require.NoError(t, c.Interrupt(session))
		require.Empty(t, rec.snapshot(), "Interrupt must not signal an already-reaped PID/PGID")

		close(releaseErrorHook)
		require.NoError(t, <-runDone)

		// markCommandFinished must clear managed/waitDone handles to avoid leaks.
		finished := c.commandSnapshot(session)
		require.NotNil(t, finished)
		require.False(t, finished.running)
		require.Equal(t, 0, finished.pid)
		require.Nil(t, finished.managed)
		require.Nil(t, finished.waitDone)
		require.Nil(t, finished.groupTracker)
	})

	t.Run("blocked_in_slow_OnExecuteStdout", func(t *testing.T) {
		rec := hookSignalProcessGroup(t, nil)
		c := NewController("", "")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sessionCh := make(chan string, 1)
		inStdoutHook := make(chan struct{})
		releaseStdoutHook := make(chan struct{})
		var stdoutOnce sync.Once

		req := &ExecuteCodeRequest{
			Code:    "echo hello",
			Cwd:     t.TempDir(),
			Timeout: 10 * time.Second,
			Hooks: ExecuteResultHook{
				OnExecuteInit: func(s string) { sessionCh <- s },
				OnExecuteStdout: func(string) {
					stdoutOnce.Do(func() {
						close(inStdoutHook)
						<-releaseStdoutHook
					})
				},
				OnExecuteStderr:   func(string) {},
				OnExecuteError:    func(*execute.ErrorOutput) {},
				OnExecuteComplete: func(time.Duration) {},
			},
		}

		runDone := make(chan error, 1)
		go func() {
			runDone <- c.runCommand(ctx, req)
		}()

		var session string
		select {
		case session = <-sessionCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnExecuteInit")
		}

		select {
		case <-inStdoutHook:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnExecuteStdout")
		}

		// Wait until mp.Wait() has reaped the short-lived child while tailStdPipe
		// is still blocked in OnExecuteStdout.
		snap := c.commandSnapshot(session)
		require.NotNil(t, snap)
		require.NotNil(t, snap.waitDone)
		select {
		case <-snap.waitDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for process reap")
		}

		snap = c.commandSnapshot(session)
		require.True(t, snap.running)
		require.Positive(t, snap.pid)

		require.NoError(t, c.Interrupt(session))
		require.Empty(t, rec.snapshot(), "Interrupt must not signal an already-reaped PID/PGID")

		close(releaseStdoutHook)
		require.NoError(t, <-runDone)
	})
}

// TestInterrupt_QuickExitAfterSIGTERM_ReturnsImmediatelyWithoutProbesOrSIGKILL
// verifies that when a process exits promptly after SIGTERM, Interrupt returns
// as soon as waitDone closes rather than polling or waiting the 3s grace period,
// and never issues liveness probes or SIGKILL against a potentially recycled PGID.
func TestInterrupt_QuickExitAfterSIGTERM_ReturnsImmediatelyWithoutProbesOrSIGKILL(t *testing.T) {
	requireBash(t)

	// Keep the full default 3s grace period so an accidental wait is caught.
	setInterruptGracePeriodForTest(t, 3*time.Second)

	var sigtermSeen atomic.Bool
	rec := hookSignalProcessGroup(t, func(pgid int, sig syscall.Signal) error {
		if sig == syscall.SIGTERM {
			sigtermSeen.Store(true)
			return syscall.Kill(-pgid, sig)
		}
		// Simulate immediate PID/PGID reuse by an unrelated live process group:
		// any post-SIGTERM probe or SIGKILL would succeed against the wrong group.
		return nil
	})

	c := NewController("", "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sessionCh := make(chan string, 1)
	ready := make(chan struct{})
	var readyOnce sync.Once

	req := &ExecuteCodeRequest{
		Code:    "echo READY; exec sleep 30",
		Cwd:     t.TempDir(),
		Timeout: 10 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteInit: func(s string) { sessionCh <- s },
			OnExecuteStdout: func(s string) {
				if strings.Contains(s, "READY") {
					readyOnce.Do(func() { close(ready) })
				}
			},
			OnExecuteStderr:   func(string) {},
			OnExecuteError:    func(*execute.ErrorOutput) {},
			OnExecuteComplete: func(time.Duration) {},
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- c.runCommand(ctx, req)
	}()

	var session string
	select {
	case session = <-sessionCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnExecuteInit")
	}
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for READY")
	}

	pid := c.commandSnapshot(session).pid
	require.Positive(t, pid)

	start := time.Now()
	require.NoError(t, c.Interrupt(session))
	elapsed := time.Since(start)

	require.True(t, sigtermSeen.Load(), "expected SIGTERM to be sent")
	require.Less(t, elapsed, 1500*time.Millisecond, "Interrupt should return promptly after waitDone closes instead of waiting the 3s grace period")
	require.Equal(t, []recordedGroupSignal{{pgid: pid, sig: syscall.SIGTERM}}, rec.snapshot(),
		"Interrupt must not issue kill(0) probes or SIGKILL once the process exits on SIGTERM")

	require.NoError(t, <-runDone)
}

type stubManagedCommand struct {
	mu     sync.Mutex
	exited bool
	onCall func()
}

func (s *stubManagedCommand) Wait() error   { return nil }
func (s *stubManagedCommand) ExitCode() int { return 0 }
func (s *stubManagedCommand) Cancel(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exited {
		return
	}
	fn()
	if s.onCall != nil {
		s.onCall()
	}
}

// TestInterrupt_GraceExpiryAfterBarrierEntered_SkipsSIGKILL verifies that even
// if the grace timer expires before waitDone closes, Stage 3 still respects the
// reap barrier in managed.Cancel and skips SIGKILL rather than signaling a
// recycled PGID.
func TestInterrupt_GraceExpiryAfterBarrierEntered_SkipsSIGKILL(t *testing.T) {
	setInterruptGracePeriodForTest(t, 20*time.Millisecond)

	rec := hookSignalProcessGroup(t, func(int, syscall.Signal) error {
		return nil
	})

	stub := &stubManagedCommand{}
	// Simulate the child entering the reap barrier immediately after SIGTERM,
	// while waitDone has not closed yet when the grace timer fires.
	stub.onCall = func() {
		stub.exited = true
	}

	c := NewController("", "")
	waitDone := make(chan struct{})
	c.storeCommandKernel("barrier-race", &commandKernel{
		pid:      424242,
		running:  true,
		managed:  stub,
		waitDone: waitDone,
	})

	require.NoError(t, c.Interrupt("barrier-race"))
	require.Equal(t, []recordedGroupSignal{{pgid: 424242, sig: syscall.SIGTERM}}, rec.snapshot(),
		"SIGKILL must be skipped once managed.Cancel observes the reap barrier")
}

// TestInterrupt_SigkillEPERMWhenSIGTERMDelivered_ReturnsNil verifies that
// EPERM on SIGKILL escalation after a delivered SIGTERM is logged as a warning
// and returns nil (matching zombie-group teardown semantics).
func TestInterrupt_SigkillEPERMWhenSIGTERMDelivered_ReturnsNil(t *testing.T) {
	setInterruptGracePeriodForTest(t, 10*time.Millisecond)

	rec := hookSignalProcessGroup(t, func(_ int, sig syscall.Signal) error {
		if sig == syscall.SIGKILL {
			return syscall.EPERM
		}
		return nil
	})

	stub := &stubManagedCommand{}
	c := NewController("", "")
	c.storeCommandKernel("eperm-after-sigterm", &commandKernel{
		pid:      434343,
		running:  true,
		managed:  stub,
		waitDone: make(chan struct{}),
	})

	require.NoError(t, c.Interrupt("eperm-after-sigterm"))
	require.Equal(t, []recordedGroupSignal{
		{pgid: 434343, sig: syscall.SIGTERM},
		{pgid: 434343, sig: syscall.SIGKILL},
	}, rec.snapshot())
}

// TestInterrupt_IgnoresSIGTERM_EscalatesToSIGKILLAndKillsChildren verifies that
// foreground and background commands ignoring SIGTERM are escalated to SIGKILL
// after interruptGracePeriod and both the leader and descendant processes exit.
func TestInterrupt_IgnoresSIGTERM_EscalatesToSIGKILLAndKillsChildren(t *testing.T) {
	requireBash(t)

	t.Run("foreground", func(t *testing.T) {
		setInterruptGracePeriodForTest(t, 100*time.Millisecond)
		rec := hookSignalProcessGroup(t, nil)

		dir := t.TempDir()
		pidFile := filepath.Join(dir, "child.pid")

		c := NewController("", "")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		sessionCh := make(chan string, 1)
		ready := make(chan struct{})
		var readyOnce sync.Once

		req := &ExecuteCodeRequest{
			Code:    `trap '' TERM; (trap '' TERM; sleep 30) & echo $! > "` + pidFile + `"; echo READY; wait`,
			Cwd:     dir,
			Timeout: 15 * time.Second,
			Hooks: ExecuteResultHook{
				OnExecuteInit: func(s string) { sessionCh <- s },
				OnExecuteStdout: func(s string) {
					if strings.Contains(s, "READY") {
						readyOnce.Do(func() { close(ready) })
					}
				},
				OnExecuteStderr:   func(string) {},
				OnExecuteError:    func(*execute.ErrorOutput) {},
				OnExecuteComplete: func(time.Duration) {},
			},
		}

		runDone := make(chan error, 1)
		go func() {
			runDone <- c.runCommand(ctx, req)
		}()

		var session string
		select {
		case session = <-sessionCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnExecuteInit")
		}
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for READY")
		}

		leaderPID := c.commandSnapshot(session).pid
		childPID := waitForPIDFile(t, pidFile, 5*time.Second)
		t.Cleanup(func() {
			_ = syscall.Kill(-leaderPID, syscall.SIGKILL)
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		})
		require.NoError(t, syscall.Kill(childPID, 0), "child should be alive before Interrupt")

		require.NoError(t, c.Interrupt(session))
		require.NoError(t, <-runDone)

		require.Equal(t, []recordedGroupSignal{
			{pgid: leaderPID, sig: syscall.SIGTERM},
			{pgid: leaderPID, sig: syscall.SIGKILL},
		}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)
	})

	t.Run("background", func(t *testing.T) {
		setInterruptGracePeriodForTest(t, 100*time.Millisecond)
		rec := hookSignalProcessGroup(t, nil)

		dir := t.TempDir()
		pidFile := filepath.Join(dir, "child.pid")
		readyFile := filepath.Join(dir, "ready")

		c := NewController("", "")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var session string
		req := &ExecuteCodeRequest{
			Code: `trap '' TERM; (trap '' TERM; sleep 30) & echo $! > "` + pidFile + `"; touch "` + readyFile + `"; wait`,
			Cwd:  dir,
			Hooks: ExecuteResultHook{
				OnExecuteInit: func(s string) { session = s },
			},
		}
		req.SetDefaultHooks()

		require.NoError(t, c.runBackgroundCommand(ctx, cancel, req))
		require.NotEmpty(t, session)
		require.Eventually(t, func() bool {
			_, err := os.Stat(readyFile)
			return err == nil
		}, 5*time.Second, 20*time.Millisecond, "background command did not become ready")

		leaderPID := c.commandSnapshot(session).pid
		childPID := waitForPIDFile(t, pidFile, 5*time.Second)
		t.Cleanup(func() {
			_ = syscall.Kill(-leaderPID, syscall.SIGKILL)
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		})
		require.NoError(t, syscall.Kill(childPID, 0), "background child should be alive before Interrupt")

		require.NoError(t, c.Interrupt(session))
		require.Eventually(t, func() bool {
			status, err := c.GetCommandStatus(session)
			return err == nil && !status.Running
		}, 5*time.Second, 20*time.Millisecond)

		require.Equal(t, []recordedGroupSignal{
			{pgid: leaderPID, sig: syscall.SIGTERM},
			{pgid: leaderPID, sig: syscall.SIGKILL},
		}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)

		finished := c.commandSnapshot(session)
		require.NotNil(t, finished)
		require.Nil(t, finished.managed)
		require.Nil(t, finished.waitDone)
		require.Nil(t, finished.groupTracker)
	})
}

// TestReset_AfterReapBeforeMarkFinished_SkipsSignaling verifies that Controller.Reset
// also uses the reap-synchronized termination path for command sessions.
func TestReset_AfterReapBeforeMarkFinished_SkipsSignaling(t *testing.T) {
	rec := hookSignalProcessGroup(t, nil)

	stub := &stubManagedCommand{exited: true}
	waitDone := make(chan struct{})
	close(waitDone)

	c := NewController("", "")
	c.storeCommandKernel("reaped-cmd", &commandKernel{
		pid:      454545,
		running:  true,
		managed:  stub,
		waitDone: waitDone,
	})

	c.Reset()
	require.Empty(t, rec.snapshot(), "Reset must not signal an already-reaped command PID/PGID")
	require.Nil(t, c.getCommandKernel("reaped-cmd"))
}
