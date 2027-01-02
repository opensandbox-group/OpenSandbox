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
	"bytes"
	"errors"
	"os"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// waitPTYProcessExitBarrier observes a PTY/pipe shell exit with WNOWAIT (both
// in non-init mode and via initReaper's deferred-reap path in --init mode). If
// onExit returns true, the exited shell remains unreaped (reserving its numeric
// PID/PGID/SID in the kernel) until waitForReap returns, so close() or a
// subsequent Start*() can terminate lingering background jobs without PID-reuse
// mis-signaling. When no background jobs remain and close() is not actively
// cleaning up, onExit returns false and the shell is reaped immediately to
// avoid leaking zombies.
func waitPTYProcessExitBarrier(
	mp *managedProcess,
	isPTY bool,
	onExit func(exitCode int, canHoldReap, hasResidual bool) bool,
	waitForReap func(),
) {
	if mp == nil || mp.cmd == nil || mp.cmd.Process == nil {
		if mp != nil {
			_ = mp.Wait()
			_ = onExit(mp.ExitCode(), false, false)
			return
		}
		_ = onExit(-1, false, false)
		return
	}

	if mp.reaper != nil {
		if !mp.deferReap.Load() {
			_ = mp.Wait()
			_ = onExit(mp.ExitCode(), false, false)
			return
		}
		select {
		case <-mp.observed:
			if !mp.observedHeld {
				_ = mp.Wait()
				_ = onExit(mp.ExitCode(), false, false)
				return
			}
		case <-mp.done:
			_ = mp.Wait()
			_ = onExit(mp.ExitCode(), false, false)
			return
		}
		pid := mp.pid()
		if mp.isForceReleased() {
			killResidualPTYJobs(pid, isPTY)
		}
		exitCode := -1
		if mp.observedWS.Exited() {
			exitCode = mp.observedWS.ExitStatus()
		}
		hasResidual := hasResidualPTYJobs(pid, isPTY)
		if onExit(exitCode, true, hasResidual) {
			waitForReap()
		}
		mp.reaper.reapHeld(mp)
		_ = mp.Wait()
		return
	}

	pid := mp.pid()
	var (
		info       siginfoWait
		barrierErr error
	)
	for {
		_, _, errno := unix.Syscall6(
			unix.SYS_WAITID,
			uintptr(unix.P_PID),
			uintptr(pid),
			uintptr(unsafe.Pointer(&info)),
			uintptr(unix.WEXITED|unix.WNOWAIT),
			0, 0,
		)
		if errno == 0 {
			break
		}
		if errors.Is(errno, unix.EINTR) {
			continue
		}
		barrierErr = errno
		break
	}

	if barrierErr != nil {
		_ = mp.Wait()
		_ = onExit(mp.ExitCode(), false, false)
		return
	}

	ws := info.waitStatus()
	exitCode := -1
	if ws.Exited() {
		exitCode = ws.ExitStatus()
	}

	hasResidual := hasResidualPTYJobs(pid, isPTY)
	if onExit(exitCode, true, hasResidual) {
		waitForReap()
	}
	_ = mp.Wait()
}

// hasResidualPTYJobs reports whether any non-zombie descendant still belongs to
// the shell's process group (pipe mode) or session (PTY mode).
func hasResidualPTYJobs(pid int, isPTY bool) bool {
	if pid <= 0 {
		return false
	}
	return len(findResidualJobs(pid, isPTY, os.Getpid())) > 0
}

// killResidualPTYJobs is called while the shell's PID is still reserved.
func killResidualPTYJobs(pid int, isPTY bool) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	if !isPTY {
		return
	}

	// Job control can put PTY jobs into other groups within the session.
	// A pidfd ensures a process exiting during the sweep cannot redirect a
	// signal to a different process that was assigned the same PID.
	selfPID := os.Getpid()
	for pass := range 3 {
		targets := findResidualJobs(pid, true, selfPID)
		if len(targets) == 0 {
			return
		}
		for _, target := range targets {
			signalPTYJob(target, pid)
		}
		if pass < 2 {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func signalPTYJob(pid, sid int) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		// Older kernels may lack pidfds. Never fall back to a numeric PID.
		return
	}
	defer unix.Close(fd)

	state, _, _, currentSID, ok := readProcStat(pid)
	if ok && state != 'Z' && currentSID == sid {
		_ = unix.PidfdSendSignal(fd, syscall.SIGKILL, nil, 0)
	}
}

func findResidualJobs(leaderPID int, isPTY bool, selfPID int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == leaderPID || pid == selfPID {
			continue
		}
		state, _, pgrp, sid, ok := readProcStat(pid)
		if ok && state != 'Z' && (pgrp == leaderPID || (isPTY && sid == leaderPID)) {
			out = append(out, pid)
		}
	}
	return out
}

// readProcStatFields parses /proc/<pid>/stat for state, pgrp, and session.
func readProcStatFields(pid int) (state byte, pgrp, sid int, ok bool) {
	state, _, pgrp, sid, ok = readProcStat(pid)
	return state, pgrp, sid, ok
}

// readProcStat parses /proc/<pid>/stat for state, ppid, pgrp, and session.
// After the closing ')' of comm, the space-separated fields are:
// 0: state, 1: ppid, 2: pgrp, 3: session.
func readProcStat(pid int) (state byte, ppid, pgrp, sid int, ok bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, 0, 0, false
	}
	closeIdx := bytes.LastIndexByte(data, ')')
	if closeIdx < 0 || closeIdx+2 >= len(data) {
		return 0, 0, 0, 0, false
	}
	fields := bytes.Fields(data[closeIdx+1:])
	if len(fields) < 4 || len(fields[0]) == 0 {
		return 0, 0, 0, 0, false
	}
	ppid, err0 := strconv.Atoi(string(fields[1]))
	pgrp, err1 := strconv.Atoi(string(fields[2]))
	sid, err2 := strconv.Atoi(string(fields[3]))
	if err0 != nil || err1 != nil || err2 != nil {
		return 0, 0, 0, 0, false
	}
	return fields[0][0], ppid, pgrp, sid, true
}
