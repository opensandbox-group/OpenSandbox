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
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInterrupt_InitMode(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	t.Run("after_reap_skips_signaling", func(t *testing.T) {
		c, rec := newHookedController(t, interruptGracePeriod)
		session, release, runDone := runBlockedInInitAfterReap(t, c, "exit 9")
		snap := c.commandSnapshot(session)
		require.NotNil(t, snap)
		require.True(t, snap.running)
		require.Positive(t, snap.pid)
		initReaper.mu.Lock()
		_, stillOwned := initReaper.owned[snap.pid]
		initReaper.mu.Unlock()
		require.False(t, stillOwned, "reaped PID should already be removed from initReaper.owned")
		require.NoError(t, c.Interrupt(session))
		require.Empty(t, rec.snapshot(), "Interrupt must not signal a PID removed from initReaper.owned")
		release()
		require.NoError(t, await(t, runDone))
	})

	t.Run("quick_exit_on_SIGTERM", func(t *testing.T) {
		c, rec := newHookedController(t, 3*time.Second)
		session, leaderPID, runDone := startForegroundReady(t, c, "echo READY; exec sleep 30", t.TempDir())
		start := time.Now()
		require.NoError(t, c.Interrupt(session))
		require.Less(t, time.Since(start), 1500*time.Millisecond)
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}}, rec.snapshot())
		require.NoError(t, await(t, runDone))
	})

	t.Run("ignores_SIGTERM_escalates_to_SIGKILL", func(t *testing.T) {
		c, rec := newHookedController(t, 100*time.Millisecond)
		session, leaderPID, childPID, runDone := startForegroundWithChild(t, c,
			`trap '' TERM; (trap '' TERM; sleep 30) & echo $! > "%s"; echo READY; wait`)
		require.NoError(t, c.Interrupt(session))
		require.NoError(t, await(t, runDone))
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}, {pgid: leaderPID, sig: syscall.SIGKILL}}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)
		initReaper.mu.Lock()
		_, stillOwned := initReaper.owned[leaderPID]
		initReaper.mu.Unlock()
		require.False(t, stillOwned)
	})

	t.Run("only_child_ignores_SIGTERM_escalates_via_pidfd", func(t *testing.T) {
		c, rec := newHookedController(t, 150*time.Millisecond)
		session, leaderPID, childPID, runDone := startForegroundWithChild(t, c,
			`(trap '' TERM; exec sleep 30) & echo $! > "%s"; echo READY; wait`)
		require.NoError(t, c.Interrupt(session))
		require.NoError(t, await(t, runDone))
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)
	})
}

func TestInterrupt_OnlyChildIgnoresSIGTERM_EscalatesViaPidfd(t *testing.T) {
	requireBash(t)
	t.Run("foreground_interrupt", func(t *testing.T) {
		c, rec := newHookedController(t, 150*time.Millisecond)
		session, leaderPID, childPID, runDone := startForegroundWithChild(t, c,
			`(trap '' TERM; exec sleep 30) & echo $! > "%s"; echo READY; wait`)
		require.NoError(t, c.Interrupt(session))
		require.NoError(t, await(t, runDone))
		// Only the initial SIGTERM uses the numeric PGID; escalation after reap is pidfd-only.
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)
		finished := c.commandSnapshot(session)
		require.NotNil(t, finished)
		require.Nil(t, finished.groupTracker)
	})

	t.Run("background_interrupt", func(t *testing.T) {
		c, rec := newHookedController(t, 150*time.Millisecond)
		session, leaderPID, childPID := startBackgroundWithChild(t, c,
			`(trap '' TERM; exec sleep 30) & echo $! > "%s"; touch "%s"; wait`)
		require.NoError(t, c.Interrupt(session))
		require.Eventually(t, func() bool { status, err := c.GetCommandStatus(session); return err == nil && !status.Running }, 5*time.Second, 20*time.Millisecond)
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)
	})

	t.Run("reset_background_command", func(t *testing.T) {
		c, rec := newHookedController(t, 150*time.Millisecond)
		session, leaderPID, childPID := startBackgroundWithChild(t, c,
			`(trap '' TERM; exec sleep 30) & echo $! > "%s"; touch "%s"; wait`)
		c.Reset()
		require.Nil(t, c.getCommandKernel(session))
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}}, rec.snapshot())
		requireProcessDead(t, leaderPID, 3*time.Second)
		requireProcessDead(t, childPID, 3*time.Second)
	})

	t.Run("delayed_graceful_child_exit", func(t *testing.T) {
		c, rec := newHookedController(t, 3*time.Second)
		session, leaderPID, childPID, runDone := startForegroundWithChild(t, c,
			`bash -c 'trap "sleep 0.1; exit 0" TERM; while true; do sleep 0.05; done' & echo $! > "%s"; echo READY; wait`)
		start := time.Now()
		require.NoError(t, c.Interrupt(session))
		elapsed := time.Since(start)
		require.NoError(t, await(t, runDone))
		require.Less(t, elapsed, 1500*time.Millisecond, "Interrupt should return once the child exits cleanly without waiting 3s")
		require.Equal(t, []recordedGroupSignal{{pgid: leaderPID, sig: syscall.SIGTERM}}, rec.snapshot())
		requireProcessDead(t, childPID, 3*time.Second)
	})
}
