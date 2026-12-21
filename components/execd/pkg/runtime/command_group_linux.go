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
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// commandGroupTracker preserves a PID-reuse-safe way to detect and escalate
// surviving process-group descendants after the command leader exits on
// SIGTERM and is reaped (in either classic Linux mode or --init mode).
//
// Normal (non-interrupted) exits observe armed == false in beforeReap and do
// zero /proc scanning. When Interrupt/Reset delivers SIGTERM, it arms the
// tracker while holding the reap barrier lock so beforeReap is guaranteed to
// capture pidfd anchors for any surviving same-group members before the leader
// is reaped and the numeric PGID can be recycled.
//
// mu is strictly a leaf lock: beforeReap may run under initReaper.mu, and
// openGroupTargetsFn runs outside mu so /proc scanning never stalls reaping.
type commandGroupTracker struct {
	armed atomic.Bool

	mu      sync.Mutex
	refs    int
	closed  bool
	anchors []groupAnchor
}

func newCommandGroupTracker() *commandGroupTracker {
	return &commandGroupTracker{refs: 1}
}

func (g *commandGroupTracker) arm() {
	if g != nil {
		g.armed.Store(true)
	}
}

func (g *commandGroupTracker) retain() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.refs++
	return true
}

func (g *commandGroupTracker) release() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.refs--
	if g.refs > 0 {
		g.mu.Unlock()
		return
	}
	g.closed = true
	anchors := g.anchors
	g.anchors = nil
	g.mu.Unlock()
	closeGroupAnchors(anchors)
}

func (g *commandGroupTracker) beforeReapOption(cmd *exec.Cmd) launchOption {
	return withBeforeReap(func() {
		if g == nil || !g.armed.Load() || cmd == nil || cmd.Process == nil {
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

// isLiveAnchorInGroup checks that an anchor pidfd still refers to a live
// (non-zombie) process in pgid. Excluding zombies avoids waiting the full
// grace period when only unreaped zombies remain.
func isLiveAnchorInGroup(pid, fd, pgid int) bool {
	if err := unix.PidfdSendSignal(fd, 0, nil, 0); err != nil {
		return false
	}
	state, pgrp, _, ok := readProcStatFields(pid)
	if !ok || state == 'Z' || pgrp != pgid {
		return false
	}
	return unix.PidfdSendSignal(fd, 0, nil, 0) == nil
}

func (g *commandGroupTracker) hasLiveMembers(pgid int) bool {
	if g == nil || pgid <= 0 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || len(g.anchors) == 0 {
		return false
	}
	for _, a := range g.anchors {
		if isLiveAnchorInGroup(a.pid, a.fd, pgid) {
			return true
		}
	}
	return false
}

// killRemaining SIGKILLs surviving members of pgid using only pidfd-verified
// targets while a pre-reap anchor continuously pins pgid across /proc scanning.
// It never signals a raw numeric PGID.
func (g *commandGroupTracker) killRemaining(pgid int) bool {
	if g == nil || pgid <= 0 {
		return false
	}

	g.mu.Lock()
	if g.closed || !hasLiveAnchorInGroup(g.anchors, pgid) {
		g.mu.Unlock()
		return false
	}
	g.mu.Unlock()

	targets := openGroupTargetsFn(pgid, 0)
	defer closeGroupAnchors(targets)

	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return false
	}
	anchored := false
	for _, a := range g.anchors {
		if isAnchorInGroup(a.pid, a.fd, pgid) {
			anchored = true
			_ = unix.PidfdSendSignal(a.fd, syscall.SIGKILL, nil, 0)
		}
	}
	g.mu.Unlock()
	if !anchored {
		return false
	}

	for _, t := range targets {
		_ = unix.PidfdSendSignal(t.fd, syscall.SIGKILL, nil, 0)
	}
	return true
}
