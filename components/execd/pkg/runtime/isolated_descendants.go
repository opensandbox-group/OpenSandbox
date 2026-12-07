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
	"fmt"
	"time"
)

const (
	// isolatedWorkloadQuiesceGrace gives a run wrapper subshell that has just
	// emitted its completion marker or .code file a brief window to finish its
	// _exit syscall before reporting ErrSessionBusy. Idle sessions return on
	// the first check without sleeping.
	isolatedWorkloadQuiesceGrace = 100 * time.Millisecond
	isolatedWorkloadQuiescePoll  = 5 * time.Millisecond
)

type sessionProcessRoots struct {
	cmdPID      int
	sandboxPID  int
	workloadPID int
}

type procEntry struct {
	pid        int
	ppid       int
	pgid       int
	pidNSInode uint64
	dead       bool
}

// snapshotProcessRootsLocked captures the host PIDs identifying the session's
// outer command, PID-namespace init (when > 1), and persistent shell workload.
// Callers must hold s.mu (RLock or Lock).
func (s *isolatedSession) snapshotProcessRootsLocked() sessionProcessRoots {
	var cmdPID int
	if s.cmd != nil && s.cmd.Process != nil {
		cmdPID = s.cmd.Process.Pid
	}
	return sessionProcessRoots{
		cmdPID:      cmdPID,
		sandboxPID:  s.identity.SandboxPID,
		workloadPID: s.identity.PID,
	}
}

func (s *isolatedSession) isProcessExited() bool {
	s.processSignalMu.Lock()
	defer s.processSignalMu.Unlock()
	return s.processExited
}

// ensureNoSurvivingWorkloadProcesses verifies while s.runMu and s.artifactMu
// are held that no backgrounded child or grandchild process outliving a
// foreground or detached run is still alive inside the session. Once this
// check passes, the idle persistent shell cannot spawn new children until
// runMu is released.
func (s *isolatedSession) ensureNoSurvivingWorkloadProcesses(roots sessionProcessRoots) error {
	if roots.cmdPID <= 0 && roots.workloadPID <= 0 {
		return nil
	}

	deadline := time.Now().Add(isolatedWorkloadQuiesceGrace)
	for {
		if s.dead() || s.isProcessExited() {
			return ErrSessionNotActive
		}
		procs, isolatedPIDNS, err := collectSessionProcessTable(roots)
		if s.dead() || s.isProcessExited() {
			return ErrSessionNotActive
		}
		if err != nil {
			return fmt.Errorf("inspect isolated session workload processes: %w", err)
		}
		if !matchSurvivingProcess(procs, roots, isolatedPIDNS) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: surviving background workload processes are still running", ErrSessionBusy)
		}
		time.Sleep(isolatedWorkloadQuiescePoll)
	}
}

func (r sessionProcessRoots) isInfrastructurePID(pid int) bool {
	if pid <= 1 {
		return false
	}
	return pid == r.cmdPID || pid == r.sandboxPID || pid == r.workloadPID
}

func matchSurvivingProcess(procs []procEntry, roots sessionProcessRoots, isolatedPIDNS uint64) bool {
	if len(procs) == 0 {
		return false
	}

	parentByPID := make(map[int]int, len(procs))
	for _, p := range procs {
		if p.pid > 0 {
			parentByPID[p.pid] = p.ppid
		}
	}

	maxDepth := len(parentByPID) + 1
	for _, p := range procs {
		if p.pid <= 1 || p.dead || roots.isInfrastructurePID(p.pid) {
			continue
		}
		if isolatedPIDNS != 0 && p.pidNSInode != 0 && p.pidNSInode == isolatedPIDNS {
			return true
		}
		if roots.workloadPID > 1 && p.pgid == roots.workloadPID {
			return true
		}
		cur := p.ppid
		for range maxDepth {
			if cur <= 1 {
				break
			}
			if roots.isInfrastructurePID(cur) {
				return true
			}
			next, ok := parentByPID[cur]
			if !ok || next == cur {
				break
			}
			cur = next
		}
	}
	return false
}
