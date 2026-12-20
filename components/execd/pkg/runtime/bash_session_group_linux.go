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
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// groupAnchor holds a pidfd for a process observed in a run's process group at
// leader reap time. As long as that process remains alive (or unreaped) in the
// same process group, the kernel keeps the numeric PGID occupied and unrecycled.
type groupAnchor struct {
	pid int
	fd  int
}

// bashSessionGroupTracker preserves the ability to safely signal surviving
// members of a bash session run's original process group after initReaper
// asynchronously reaps the group leader. mu is strictly a leaf lock: preReap
// runs while initReaper.mu is held, so no other lock may be acquired here.
type bashSessionGroupTracker struct {
	mu        sync.Mutex
	closed    bool
	stdoutIno uint64
	anchors   []groupAnchor
}

func newBashSessionGroupTracker(stdoutR *os.File) *bashSessionGroupTracker {
	g := &bashSessionGroupTracker{}
	if stdoutR != nil {
		if info, err := stdoutR.Stat(); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				g.stdoutIno = uint64(st.Ino)
			}
		}
	}
	return g
}

// preReapOption captures anchors inside the reaper's pre-reap barrier, while
// the leader is still unreaped and its PGID cannot be recycled.
func (g *bashSessionGroupTracker) preReapOption(cmd *exec.Cmd) launchOption {
	return withPreReap(func() {
		if cmd == nil || cmd.Process == nil {
			return
		}
		pgid := cmd.Process.Pid
		anchors := openGroupAnchors(pgid)

		g.mu.Lock()
		defer g.mu.Unlock()
		if g.closed {
			closeGroupAnchors(anchors)
			return
		}
		g.anchors = append(g.anchors, anchors...)
	})
}

// openGroupAnchors opens pidfds for processes currently in pgid, verifying
// membership again after each open so a process exiting mid-scan cannot leave
// a mismatched anchor behind.
func openGroupAnchors(pgid int) []groupAnchor {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	selfPID := os.Getpid()
	var anchors []groupAnchor
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == pgid || pid == selfPID {
			continue
		}
		_, pgrp, _, ok := readProcStatFields(pid)
		if !ok || pgrp != pgid {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		_, pgrp, _, ok = readProcStatFields(pid)
		if !ok || pgrp != pgid {
			_ = unix.Close(fd)
			continue
		}
		anchors = append(anchors, groupAnchor{pid: pid, fd: fd})
	}
	return anchors
}

// isAnchorInGroup proves pid's pidfd still refers to an unreaped process in
// pgid: re-checking the pidfd after reading /proc closes any TOCTOU window
// where pid could exit and be reused mid-check.
func isAnchorInGroup(pid, fd, pgid int) bool {
	if err := unix.PidfdSendSignal(fd, 0, nil, 0); err != nil {
		return false
	}
	_, pgrp, _, ok := readProcStatFields(pid)
	if !ok || pgrp != pgid {
		return false
	}
	return unix.PidfdSendSignal(fd, 0, nil, 0) == nil
}

// killRemaining SIGKILLs surviving members of pgid using only pidfd-verified
// targets. It never signals a numeric PGID: without a live anchor proving the
// group still belongs to this run, it returns without signaling anything.
func (g *bashSessionGroupTracker) killRemaining(pgid int) {
	if pgid <= 0 || initReaper == nil {
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}

	anchorPID, anchorFD := 0, -1
	for _, a := range g.anchors {
		if isAnchorInGroup(a.pid, a.fd, pgid) {
			anchorPID, anchorFD = a.pid, a.fd
			break
		}
	}
	freshAnchor := false
	if anchorPID <= 0 && g.stdoutIno != 0 {
		anchorPID, anchorFD = g.findStdoutPipeAnchor(pgid)
		freshAnchor = anchorPID > 0
	}
	if anchorPID <= 0 {
		return
	}
	if freshAnchor {
		defer func() { _ = unix.Close(anchorFD) }()
	}

	targets := openGroupTargets(pgid, anchorPID)
	defer func() {
		for _, t := range targets {
			_ = unix.Close(t.fd)
		}
	}()

	// Re-verify the anchor after opening every target: the anchor pinned the
	// numeric PGID across the scan, so each target pidfd belongs to the
	// original process group and never to a recycled PGID.
	if !isAnchorInGroup(anchorPID, anchorFD, pgid) {
		return
	}

	_ = unix.PidfdSendSignal(anchorFD, syscall.SIGKILL, nil, 0)
	for _, t := range targets {
		_ = unix.PidfdSendSignal(t.fd, syscall.SIGKILL, nil, 0)
	}
	for _, a := range g.anchors {
		if a.pid == anchorPID && a.fd == anchorFD {
			continue
		}
		if isAnchorInGroup(a.pid, a.fd, pgid) {
			_ = unix.PidfdSendSignal(a.fd, syscall.SIGKILL, nil, 0)
		}
	}
}

// findStdoutPipeAnchor finds a live process in pgid that still holds the run's
// stdout pipe write end. Such a member keeps the numeric PGID reserved even
// after every process observed at pre-reap time has exited.
func (g *bashSessionGroupTracker) findStdoutPipeAnchor(pgid int) (int, int) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, -1
	}
	selfPID := os.Getpid()
	want := fmt.Sprintf("pipe:[%d]", g.stdoutIno)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == selfPID {
			continue
		}
		state, pgrp, _, ok := readProcStatFields(pid)
		if !ok || state == 'Z' || pgrp != pgid || !holdsPipe(pid, want) {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		state, pgrp, _, ok = readProcStatFields(pid)
		if !ok || state == 'Z' || pgrp != pgid || !holdsPipe(pid, want) {
			_ = unix.Close(fd)
			continue
		}
		return pid, fd
	}
	return 0, -1
}

// openGroupTargets opens pidfds for every other live process in pgid.
func openGroupTargets(pgid, anchorPID int) []groupAnchor {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	selfPID := os.Getpid()
	var targets []groupAnchor
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == selfPID || pid == anchorPID {
			continue
		}
		state, pgrp, _, ok := readProcStatFields(pid)
		if !ok || state == 'Z' || pgrp != pgid {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		state, pgrp, _, ok = readProcStatFields(pid)
		if !ok || state == 'Z' || pgrp != pgid {
			_ = unix.Close(fd)
			continue
		}
		targets = append(targets, groupAnchor{pid: pid, fd: fd})
	}
	return targets
}

func holdsPipe(pid int, want string) bool {
	fdDir := "/proc/" + strconv.Itoa(pid) + "/fd"
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		link, err := os.Readlink(fdDir + "/" + entry.Name())
		if err == nil && link == want {
			return true
		}
	}
	return false
}

func (g *bashSessionGroupTracker) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.closed = true
	closeGroupAnchors(g.anchors)
	g.anchors = nil
}

func closeGroupAnchors(anchors []groupAnchor) {
	for _, a := range anchors {
		_ = unix.Close(a.fd)
	}
}
