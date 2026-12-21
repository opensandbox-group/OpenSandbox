// Copyright 2025 The OpenSandbox Authors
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
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/log"
)

var (
	// interruptGracePeriod is how long Interrupt waits after SIGTERM before
	// escalating to SIGKILL. Package-level var so tests can shorten it.
	interruptGracePeriod = 3 * time.Second
	// interruptPostKillWait bounds best-effort exit confirmation after SIGKILL.
	interruptPostKillWait = 150 * time.Millisecond
	// interruptDescendantPollInterval controls how often pidfd-anchored
	// surviving descendants are re-checked during the remaining grace period.
	interruptDescendantPollInterval = 50 * time.Millisecond
	// signalProcessGroup delivers sig to process group -pgid. Package-level var
	// so tests can intercept or assert signal delivery deterministically.
	signalProcessGroup = func(pgid int, sig syscall.Signal) error {
		return syscall.Kill(-pgid, sig)
	}
)

// Interrupt stops execution in the specified session.
func (c *Controller) Interrupt(sessionID string) error {
	switch {
	case c.getJupyterKernel(sessionID) != nil:
		kernel := c.getJupyterKernel(sessionID)
		log.Warn("jupyter: interrupt kernel %s", kernel.kernelID)
		return kernel.client.InterruptKernel(kernel.kernelID)
	case c.getCommandKernel(sessionID) != nil:
		// Snapshot under c.mu so running/pid/managed are observed consistently
		// with markCommandFinished. Signaling targets the entire process group,
		// so guarding against a stale or already-reaped PID is critical.
		snapshot := c.commandSnapshot(sessionID)
		if snapshot == nil || !snapshot.running || snapshot.pid <= 0 {
			return fmt.Errorf("command session %s is not running", sessionID)
		}
		return c.killCommandSnapshot(sessionID, snapshot)
	case c.getBashSession(sessionID) != nil:
		return c.interruptBashSession(sessionID)
	default:
		return errors.New("no such session")
	}
}

func (c *Controller) killCommandSnapshot(commandID string, snapshot *commandKernel) error {
	if snapshot.managed != nil {
		return c.interruptManagedCommand(
			commandID,
			snapshot.pid,
			snapshot.managed,
			snapshot.waitDone,
			snapshot.groupTracker,
		)
	}
	return c.killPid(commandID, snapshot.pid)
}

func signalManagedGroup(
	managed managedCommand,
	tracker *commandGroupTracker,
	pgid int,
	sig syscall.Signal,
) (signaled bool, err error) {
	managed.Cancel(func() {
		signaled = true
		err = signalProcessGroup(pgid, sig)
		if err == nil && tracker != nil {
			tracker.arm()
		}
	})
	return signaled, err
}

func waitForManagedExit(commandID string, pid int, waitDone <-chan struct{}) bool {
	if waitDone != nil {
		select {
		case <-waitDone:
			log.InfoWithCommandID(commandID, "interrupt: process group %d leader exited after SIGTERM", pid)
			return true
		default:
		}
	}

	timer := time.NewTimer(interruptGracePeriod)
	defer timer.Stop()
	select {
	case <-waitDone:
		log.InfoWithCommandID(commandID, "interrupt: process group %d leader exited after SIGTERM", pid)
		return true
	case <-timer.C:
		return false
	}
}

func waitForPostKillConfirmation(waitDone <-chan struct{}) bool {
	if waitDone == nil {
		return false
	}
	select {
	case <-waitDone:
		return true
	default:
	}

	timer := time.NewTimer(interruptPostKillWait)
	defer timer.Stop()
	select {
	case <-waitDone:
		return true
	case <-timer.C:
		return false
	}
}

// handleSurvivingDescendants escalates against same-group descendants that
// ignored SIGTERM after the leader already exited and was reaped. All liveness
// checks and SIGKILL delivery use pidfd anchors captured before leader reap,
// never a raw numeric PGID.
func handleSurvivingDescendants(
	commandID string,
	pid int,
	tracker *commandGroupTracker,
	sigtermAt time.Time,
) {
	if tracker == nil || !tracker.hasLiveMembers(pid) {
		return
	}

	deadline := sigtermAt.Add(interruptGracePeriod)
	for tracker.hasLiveMembers(pid) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			log.WarnWithCommandID(commandID, "interrupt: process group %d has surviving descendants after SIGTERM; escalating to SIGKILL", pid)
			tracker.killRemaining(pid)
			return
		}
		sleep := interruptDescendantPollInterval
		if remaining < sleep {
			sleep = remaining
		}
		timer := time.NewTimer(sleep)
		<-timer.C
	}
	log.InfoWithCommandID(commandID, "interrupt: process group %d descendants terminated gracefully", pid)
}

// interruptManagedCommand terminates a command whose reaping is synchronized
// through managed.Cancel, preventing signals to a recycled PID/PGID.
//
// Each managed.Cancel callback performs only a single non-blocking signal
// syscall (plus an atomic arm store) because Cancel holds initReaper.mu
// (init mode) or mp.stateMu (non-init mode) to block reaping across delivery.
func (c *Controller) interruptManagedCommand(
	commandID string,
	pid int,
	managed managedCommand,
	waitDone <-chan struct{},
	tracker *commandGroupTracker,
) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	log.WarnWithCommandID(commandID, "interrupt: terminating process group %d", pid)

	if tracker != nil {
		if tracker.retain() {
			defer tracker.release()
		} else {
			tracker = nil
		}
	}

	sigtermDelivered := false
	sigtermAt := time.Now()
	signaled, err := signalManagedGroup(managed, tracker, pid, syscall.SIGTERM)
	if !signaled {
		// Leader already entered the reap barrier or was reaped; never signal
		// a numeric PGID that may already belong to an unrelated process group.
		log.InfoWithCommandID(commandID, "interrupt: process group %d already exiting; skipping SIGTERM", pid)
		return nil
	}
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		log.WarnWithCommandID(commandID, "interrupt: SIGTERM process group %d: %v; escalating to SIGKILL", pid, err)
	} else {
		sigtermDelivered = true
		if waitForManagedExit(commandID, pid, waitDone) {
			handleSurvivingDescendants(commandID, pid, tracker, sigtermAt)
			return nil
		}
		log.WarnWithCommandID(commandID, "interrupt: process group %d did not exit after SIGTERM; escalating to SIGKILL", pid)
	}

	signaled, err = signalManagedGroup(managed, nil, pid, syscall.SIGKILL)
	if !signaled {
		if sigtermDelivered && tracker != nil {
			// The leader entered the reap barrier just before SIGKILL; wait
			// briefly for beforeReap/waitDone so any surviving descendants
			// captured before reap are still escalated safely via pidfd.
			waitForPostKillConfirmation(waitDone)
			if tracker.killRemaining(pid) {
				log.WarnWithCommandID(commandID, "interrupt: killed surviving descendants of process group %d via pidfd", pid)
			}
			return nil
		}
		log.InfoWithCommandID(commandID, "interrupt: process group %d already exiting; skipping SIGKILL", pid)
		return nil
	}
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if sigtermDelivered {
			// SIGTERM was already delivered to at least one member, so the
			// kill is in flight. SIGKILL failure here is commonly EPERM on
			// a group reduced to zombies — the kernel will reap them once
			// the parent runs Wait(). Surface as a warning rather than a
			// hard error.
			log.WarnWithCommandID(commandID, "interrupt: SIGKILL process group %d: %v; teardown likely already in progress", pid, err)
			return nil
		}
		return fmt.Errorf("failed to kill process group %d: %w", pid, err)
	}

	if waitDone == nil {
		return nil
	}
	if waitForPostKillConfirmation(waitDone) {
		log.InfoWithCommandID(commandID, "interrupt: process group %d confirmed terminated", pid)
	} else {
		log.WarnWithCommandID(commandID, "interrupt: process group %d still exiting after SIGKILL; teardown may complete asynchronously", pid)
	}
	return nil
}

// killPid sends SIGTERM followed by SIGKILL if needed.
//
// Commands are launched with Setpgid: true, so pid is also the process group
// id. We signal the entire group via syscall.Kill(-pid, sig) so child and
// grandchild processes are terminated, not just the group leader.
//
// kill(2) on a process group only guarantees delivery to at least one
// member, and kill(-pid, 0) keeps reporting the group as observable while
// any unreaped zombie lingers. The probe loops below are therefore
// best-effort logging — once a kill signal has been delivered, a slow or
// asynchronous teardown is not treated as a hard failure that would
// surface as a 500 from Interrupt.
func (c *Controller) killPid(commandID string, pid int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	log.WarnWithCommandID(commandID, "interrupt: terminating process group %d", pid)

	sigtermDelivered := false
	if err := signalProcessGroup(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		log.WarnWithCommandID(commandID, "interrupt: SIGTERM process group %d: %v; escalating to SIGKILL", pid, err)
	} else {
		sigtermDelivered = true
		// Probe the group for liveness. os.Process.Wait() doesn't apply
		// because the leader is not a child of this goroutine.
		deadline := time.Now().Add(interruptGracePeriod)
		for time.Now().Before(deadline) {
			if err := signalProcessGroup(pid, 0); err != nil {
				if errors.Is(err, syscall.ESRCH) {
					log.InfoWithCommandID(commandID, "interrupt: process group %d terminated gracefully", pid)
					return nil
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		log.WarnWithCommandID(commandID, "interrupt: process group %d did not exit after SIGTERM; escalating to SIGKILL", pid)
	}

	if err := signalProcessGroup(pid, syscall.SIGKILL); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if sigtermDelivered {
			// SIGTERM was already delivered to at least one member, so the
			// kill is in flight. SIGKILL failure here is commonly EPERM on
			// a group reduced to zombies — the kernel will reap them once
			// the parent runs Wait(). Surface as a warning rather than a
			// hard error.
			log.WarnWithCommandID(commandID, "interrupt: SIGKILL process group %d: %v; teardown likely already in progress", pid, err)
			return nil
		}
		return fmt.Errorf("failed to kill process group %d: %w", pid, err)
	}

	for range 3 {
		if err := signalProcessGroup(pid, 0); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				log.InfoWithCommandID(commandID, "interrupt: process group %d confirmed terminated", pid)
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	log.WarnWithCommandID(commandID, "interrupt: process group %d still observable after SIGKILL; teardown may complete asynchronously", pid)
	return nil
}
