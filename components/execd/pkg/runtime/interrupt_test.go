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
	"context"
	"errors"
	"fmt"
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
	defer r.mu.Unlock()
	r.signals = append(r.signals, recordedGroupSignal{pgid: pgid, sig: sig})
}

func (r *signalRecorder) snapshot() []recordedGroupSignal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedGroupSignal(nil), r.signals...)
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
	t.Cleanup(func() { signalProcessGroup = orig })
	return rec
}

func setInterruptGracePeriodForTest(t *testing.T, d time.Duration) {
	t.Helper()
	orig := interruptGracePeriod
	interruptGracePeriod = d
	t.Cleanup(func() { interruptGracePeriod = orig })
}

func requireProcessDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) },
		timeout, 20*time.Millisecond, "pid %d still alive after interrupt — process leak", pid)
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for test signal")
	}
	var zero T
	return zero
}

func testHooks(sessionCh chan<- string, stdout func(string), errHook func(*execute.ErrorOutput)) ExecuteResultHook {
	return ExecuteResultHook{
		OnExecuteInit:     func(s string) { sessionCh <- s },
		OnExecuteStdout:   stdout,
		OnExecuteStderr:   func(string) {},
		OnExecuteError:    errHook,
		OnExecuteComplete: func(time.Duration) {},
	}
}

func newHookedController(t *testing.T, grace time.Duration) (*Controller, *signalRecorder) {
	t.Helper()
	setInterruptGracePeriodForTest(t, grace)
	return NewController("", ""), hookSignalProcessGroup(t, nil)
}

func startForegroundReady(t *testing.T, c *Controller, code, cwd string) (string, int, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	sessionCh, ready := make(chan string, 1), make(chan struct{})
	var readyOnce sync.Once
	req := &ExecuteCodeRequest{Code: code, Cwd: cwd, Timeout: 15 * time.Second, Hooks: testHooks(sessionCh, func(s string) {
		if strings.Contains(s, "READY") {
			readyOnce.Do(func() { close(ready) })
		}
	}, func(*execute.ErrorOutput) {})}
	runDone := make(chan error, 1)
	go func() { runDone <- c.runCommand(ctx, req) }()
	session := await(t, sessionCh)
	await(t, ready)
	pid := c.commandSnapshot(session).pid
	require.Positive(t, pid)
	return session, pid, runDone
}

func startForegroundWithChild(t *testing.T, c *Controller, codeFmt string) (string, int, int, <-chan error) {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	session, leaderPID, runDone := startForegroundReady(t, c, fmt.Sprintf(codeFmt, pidFile), dir)
	childPID := waitForPIDFile(t, pidFile, 5*time.Second)
	t.Cleanup(func() { _ = syscall.Kill(-leaderPID, syscall.SIGKILL); _ = syscall.Kill(childPID, syscall.SIGKILL) })
	require.NoError(t, syscall.Kill(childPID, 0), "child should be alive")
	return session, leaderPID, childPID, runDone
}

func startBackgroundWithChild(t *testing.T, c *Controller, codeFmt string) (string, int, int) {
	t.Helper()
	dir := t.TempDir()
	pidFile, readyFile := filepath.Join(dir, "child.pid"), filepath.Join(dir, "ready")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	var session string
	req := &ExecuteCodeRequest{Code: fmt.Sprintf(codeFmt, pidFile, readyFile), Cwd: dir, Hooks: ExecuteResultHook{OnExecuteInit: func(s string) { session = s }}}
	req.SetDefaultHooks()
	require.NoError(t, c.runBackgroundCommand(ctx, cancel, req))
	require.NotEmpty(t, session)
	require.Eventually(t, func() bool { _, err := os.Stat(readyFile); return err == nil },
		5*time.Second, 20*time.Millisecond, "background command did not become ready")
	leaderPID := c.commandSnapshot(session).pid
	childPID := waitForPIDFile(t, pidFile, 5*time.Second)
	t.Cleanup(func() { _ = syscall.Kill(-leaderPID, syscall.SIGKILL); _ = syscall.Kill(childPID, syscall.SIGKILL) })
	require.NoError(t, syscall.Kill(childPID, 0), "background child should be alive")
	return session, leaderPID, childPID
}

// Block init while the independent wait goroutine reaps the process. This
// keeps the original PID visible until the test releases runCommand.
func runBlockedInInitAfterReap(t *testing.T, c *Controller, code string) (string, func(), <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	sessionCh, released := make(chan string, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	t.Cleanup(release)
	req := &ExecuteCodeRequest{Code: code, Cwd: t.TempDir(), Timeout: 10 * time.Second}
	req.SetDefaultHooks()
	req.Hooks.OnExecuteInit = func(session string) {
		sessionCh <- session
		<-released
	}
	runDone := make(chan error, 1)
	go func() { runDone <- c.runCommand(ctx, req) }()
	session := await(t, sessionCh)
	snap := c.commandSnapshot(session)
	require.NotNil(t, snap)
	require.NotNil(t, snap.waitDone)
	await(t, snap.waitDone)
	return session, release, runDone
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
	if !s.exited {
		fn()
		if s.onCall != nil {
			s.onCall()
		}
	}
}

func TestInterrupt_AfterReapBeforeMarkFinished_SkipsSignaling(t *testing.T) {
	requireBash(t)
	t.Run("blocked_in_OnExecuteInit", func(t *testing.T) {
		c, rec := newHookedController(t, interruptGracePeriod)
		session, release, runDone := runBlockedInInitAfterReap(t, c, "exit 7")
		snap := c.commandSnapshot(session)
		require.NotNil(t, snap)
		require.True(t, snap.running, "command should still appear running before markCommandFinished")
		require.Positive(t, snap.pid)
		require.NotNil(t, snap.waitDone)
		select {
		case <-snap.waitDone:
		default:
			t.Fatal("expected waitDone to be closed while OnExecuteInit is blocked")
		}
		require.NoError(t, c.Interrupt(session))
		require.Empty(t, rec.snapshot(), "Interrupt must not signal an already-reaped PID/PGID")
		release()
		require.NoError(t, await(t, runDone))
		finished := c.commandSnapshot(session)
		require.NotNil(t, finished)
		require.False(t, finished.running)
		require.Zero(t, finished.pid)
		require.Nil(t, finished.managed)
		require.Nil(t, finished.waitDone)
		require.Nil(t, finished.groupTracker)
	})

	t.Run("blocked_in_slow_OnExecuteStdout", func(t *testing.T) {
		c, rec := newHookedController(t, interruptGracePeriod)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		sessionCh, inHook, release := make(chan string, 1), make(chan struct{}), make(chan struct{})
		var once sync.Once
		req := &ExecuteCodeRequest{Code: "echo hello", Cwd: t.TempDir(), Timeout: 10 * time.Second, Hooks: testHooks(sessionCh, func(string) {
			once.Do(func() { close(inHook); <-release })
		}, func(*execute.ErrorOutput) {})}
		runDone := make(chan error, 1)
		go func() { runDone <- c.runCommand(ctx, req) }()
		session := await(t, sessionCh)
		await(t, inHook)
		snap := c.commandSnapshot(session)
		require.NotNil(t, snap)
		require.NotNil(t, snap.waitDone)
		await(t, snap.waitDone)
		snap = c.commandSnapshot(session)
		require.True(t, snap.running)
		require.Positive(t, snap.pid)
		require.NoError(t, c.Interrupt(session))
		require.Empty(t, rec.snapshot(), "Interrupt must not signal an already-reaped PID/PGID")
		close(release)
		require.NoError(t, await(t, runDone))
	})
}

func TestInterrupt_QuickExitAfterSIGTERM_ReturnsImmediatelyWithoutProbesOrSIGKILL(t *testing.T) {
	requireBash(t)
	setInterruptGracePeriodForTest(t, 3*time.Second)
	var sigtermSeen atomic.Bool
	rec := hookSignalProcessGroup(t, func(pgid int, sig syscall.Signal) error {
		if sig == syscall.SIGTERM {
			sigtermSeen.Store(true)
			return syscall.Kill(-pgid, sig)
		}
		// Simulate immediate PID/PGID reuse: probes or SIGKILL would hit a foreign group.
		return nil
	})
	c := NewController("", "")
	session, pid, runDone := startForegroundReady(t, c, "echo READY; exec sleep 30", t.TempDir())
	start := time.Now()
	require.NoError(t, c.Interrupt(session))
	elapsed := time.Since(start)
	require.True(t, sigtermSeen.Load(), "expected SIGTERM to be sent")
	require.Less(t, elapsed, 1500*time.Millisecond, "Interrupt must return once waitDone closes instead of waiting the 3s grace period")
	require.Equal(t, []recordedGroupSignal{{pgid: pid, sig: syscall.SIGTERM}}, rec.snapshot(),
		"Interrupt must not issue kill(0) probes or SIGKILL once the process exits on SIGTERM")
	require.NoError(t, await(t, runDone))
}

func TestInterrupt_ManagedEdgeCases(t *testing.T) {
	t.Run("grace_expiry_after_barrier_entered_skips_SIGKILL", func(t *testing.T) {
		setInterruptGracePeriodForTest(t, 20*time.Millisecond)
		rec := hookSignalProcessGroup(t, func(int, syscall.Signal) error { return nil })
		stub := &stubManagedCommand{}
		stub.onCall = func() { stub.exited = true }
		c := NewController("", "")
		c.storeCommandKernel("barrier-race", &commandKernel{pid: 424242, running: true, managed: stub, waitDone: make(chan struct{})})
		require.NoError(t, c.Interrupt("barrier-race"))
		require.Equal(t, []recordedGroupSignal{{pgid: 424242, sig: syscall.SIGTERM}}, rec.snapshot(),
			"SIGKILL must be skipped once managed.Cancel observes the reap barrier")
	})
	t.Run("sigkill_EPERM_after_SIGTERM_returns_nil", func(t *testing.T) {
		setInterruptGracePeriodForTest(t, 10*time.Millisecond)
		rec := hookSignalProcessGroup(t, func(_ int, sig syscall.Signal) error {
			if sig == syscall.SIGKILL {
				return syscall.EPERM
			}
			return nil
		})
		c := NewController("", "")
		c.storeCommandKernel("eperm-after-sigterm", &commandKernel{pid: 434343, running: true, managed: &stubManagedCommand{}, waitDone: make(chan struct{})})
		require.NoError(t, c.Interrupt("eperm-after-sigterm"))
		require.Equal(t, []recordedGroupSignal{{pgid: 434343, sig: syscall.SIGTERM}, {pgid: 434343, sig: syscall.SIGKILL}}, rec.snapshot())
	})
	t.Run("reset_after_reap_skips_signaling", func(t *testing.T) {
		rec := hookSignalProcessGroup(t, nil)
		waitDone := make(chan struct{})
		close(waitDone)
		c := NewController("", "")
		c.storeCommandKernel("reaped-cmd", &commandKernel{pid: 454545, running: true, managed: &stubManagedCommand{exited: true}, waitDone: waitDone})
		c.Reset()
		require.Empty(t, rec.snapshot(), "Reset must not signal an already-reaped command PID/PGID")
		require.Nil(t, c.getCommandKernel("reaped-cmd"))
	})
}

func TestInterrupt_IgnoresSIGTERM_EscalatesToSIGKILLAndKillsChildren(t *testing.T) {
	requireBash(t)
	t.Run("foreground", func(t *testing.T) {
		c, rec := newHookedController(t, 100*time.Millisecond)
		session, leaderPID, childPID, runDone := startForegroundWithChild(t, c,
			`trap '' TERM; (trap '' TERM; sleep 30) & echo $! > "%s"; echo READY; wait`)
		require.NoError(t, c.Interrupt(session))
		require.NoError(t, await(t, runDone))
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}, {pgid: leaderPID, sig: syscall.SIGKILL}}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)
	})

	t.Run("background", func(t *testing.T) {
		c, rec := newHookedController(t, 100*time.Millisecond)
		session, leaderPID, childPID := startBackgroundWithChild(t, c,
			`trap '' TERM; (trap '' TERM; sleep 30) & echo $! > "%s"; touch "%s"; wait`)
		require.NoError(t, c.Interrupt(session))
		require.Eventually(t, func() bool { status, err := c.GetCommandStatus(session); return err == nil && !status.Running }, 5*time.Second, 20*time.Millisecond)
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}, {pgid: leaderPID, sig: syscall.SIGKILL}}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)
		finished := c.commandSnapshot(session)
		require.NotNil(t, finished)
		require.Nil(t, finished.managed)
		require.Nil(t, finished.waitDone)
		require.Nil(t, finished.groupTracker)
	})
}
