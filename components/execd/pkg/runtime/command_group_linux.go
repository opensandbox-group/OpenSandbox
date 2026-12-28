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

// commandGroupTracker detects and escalates surviving process-group
// descendants after the leader exits on SIGTERM and is reaped.
//
// Normal exits see armed == false and skip /proc scanning. Interrupt/Reset arms
// the tracker under the reap barrier so beforeReap captures pidfd anchors
// before the leader is reaped and the numeric PGID can be recycled.
//
// mu is a leaf lock: beforeReap may run under initReaper.mu, and /proc scans
// run outside mu so they never stall reaping.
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
	var anchors []groupAnchor
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	if g.refs--; g.refs <= 0 {
		g.closed = true
		anchors, g.anchors = g.anchors, nil
	}
	g.mu.Unlock()
	closeGroupAnchors(anchors)
}

// beforeReapHook returns the pre-reap callback that captures anchors for
// same-group members while the leader still pins pgid.
func (g *commandGroupTracker) beforeReapHook(cmd *exec.Cmd) func() {
	return func() {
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
	}
}

// isLiveAnchorInGroup checks that fd still refers to a live non-zombie in
// pgid; excluding zombies avoids waiting out the grace period for unreaped
// corpses.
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
// targets while a pre-reap anchor pins pgid across /proc scanning. It never
// signals a raw numeric PGID.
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
