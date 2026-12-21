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
	"context"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
)

// TestInterrupt_InitMode_AfterReapBeforeMarkFinished_SkipsSignaling verifies
// that in Linux --init mode, once initReaper has reaped the child and removed
// its PID from initReaper.owned, Interrupt skips signaling without deadlocking
// on initReaper.mu.
func TestInterrupt_InitMode_AfterReapBeforeMarkFinished_SkipsSignaling(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)

	rec := hookSignalProcessGroup(t, nil)
	c := NewController("", "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sessionCh := make(chan string, 1)
	inErrorHook := make(chan struct{})
	releaseErrorHook := make(chan struct{})

	req := &ExecuteCodeRequest{
		Code:    "exit 9",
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

	snap := c.commandSnapshot(session)
	require.NotNil(t, snap)
	require.True(t, snap.running)
	require.Positive(t, snap.pid)

	// Confirm the reaper has already dropped the PID from owned.
	initReaper.mu.Lock()
	_, stillOwned := initReaper.owned[snap.pid]
	initReaper.mu.Unlock()
	require.False(t, stillOwned, "reaped PID should already be removed from initReaper.owned")

	require.NoError(t, c.Interrupt(session))
	require.Empty(t, rec.snapshot(), "Interrupt must not signal a PID removed from initReaper.owned")

	close(releaseErrorHook)
	require.NoError(t, <-runDone)
}

// TestInterrupt_InitMode_QuickExitAndEscalation verifies both graceful SIGTERM
// exit and SIGKILL escalation under Linux --init mode without deadlocking
// initReaper.mu or leaking children.
func TestInterrupt_InitMode_QuickExitAndEscalation(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)

	t.Run("quick_exit_on_SIGTERM", func(t *testing.T) {
		setInterruptGracePeriodForTest(t, 3*time.Second)
		rec := hookSignalProcessGroup(t, nil)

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

		leaderPID := c.commandSnapshot(session).pid
		start := time.Now()
		require.NoError(t, c.Interrupt(session))
		require.Less(t, time.Since(start), 1500*time.Millisecond)
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}}, rec.snapshot())
		require.NoError(t, <-runDone)
	})

	t.Run("ignores_SIGTERM_escalates_to_SIGKILL", func(t *testing.T) {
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
		require.NoError(t, syscall.Kill(childPID, 0))

		require.NoError(t, c.Interrupt(session))
		require.NoError(t, <-runDone)

		require.Equal(t, []recordedGroupSignal{
			{pgid: leaderPID, sig: syscall.SIGTERM},
			{pgid: leaderPID, sig: syscall.SIGKILL},
		}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)

		initReaper.mu.Lock()
		_, stillOwned := initReaper.owned[leaderPID]
		initReaper.mu.Unlock()
		require.False(t, stillOwned)
	})
}
