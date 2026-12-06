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

// Package commandlog keeps the per-command state behind the execd status and
// log endpoints. Sandswap keeps no output once a VM is released, so the
// adapter is the only place a finished command's output survives.
package commandlog

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// truncationMarker is appended once when a buffer hits its cap so a reader at
// the tail learns that output was dropped rather than silently missing.
const truncationMarker = "\n...[sandswap-adapter: log buffer cap reached; later output dropped]\n"

// Buffer is a bounded, append-only byte log addressable by cursor.
type Buffer struct {
	mu        sync.Mutex
	data      []byte
	cap       int64
	truncated bool
	sealed    bool
}

// NewBuffer creates a buffer keeping at most capBytes.
func NewBuffer(capBytes int64) *Buffer {
	return &Buffer{cap: capBytes}
}

// Append adds bytes, dropping whatever exceeds the cap.
func (b *Buffer) Append(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sealed {
		return
	}
	room := b.cap - int64(len(b.data))
	if room <= 0 {
		b.truncated = true
		return
	}
	if int64(len(p)) > room {
		b.data = append(b.data, p[:room]...)
		b.truncated = true
		return
	}
	b.data = append(b.data, p...)
}

// Seal freezes the buffer after the command finished, marking dropped output.
func (b *Buffer) Seal() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sealed {
		return
	}
	b.sealed = true
	if b.truncated {
		b.data = append(b.data, truncationMarker...)
	}
}

// Read returns at most max bytes after cursor and the cursor for the next read.
func (b *Buffer) Read(cursor int64, max int) ([]byte, int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cursor >= int64(len(b.data)) {
		return nil, int64(len(b.data))
	}
	end := cursor + int64(max)
	if end > int64(len(b.data)) {
		end = int64(len(b.data))
	}
	out := make([]byte, end-cursor)
	copy(out, b.data[cursor:end])
	return out, end
}

// Len is the current byte length (the cursor of EOF).
func (b *Buffer) Len() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return int64(len(b.data))
}

// Timing is the latency breakdown of one command in milliseconds. The
// Exec/Sandlot/Gateway triple is Sandswap's own (warden exec, sandlot handler,
// gateway end to end); the rest is what the adapter observed, so
// RoundTrip-Gateway is the adapter's share of the exec call and Total is what
// the request cost inside the adapter.
type Timing struct {
	Strategy string // "sync" or "redirect"
	// Lease is "hit" when the gateway reused a still-mounted VM (warm path);
	// empty means the command paid a cold mount.
	Lease    string
	Attempts int
	Polls    int

	ExecMS      float64
	SandlotMS   float64
	GatewayMS   float64
	RoundTripMS float64
	TotalMS     float64
}

// AdapterMS is the adapter's own share of the gateway call.
func (t Timing) AdapterMS() float64 { return t.RoundTripMS - t.GatewayMS }

// String renders the breakdown for a header or a log line.
func (t Timing) String() string {
	parts := []string{"strategy=" + t.Strategy, "lease=miss"}
	if t.Lease != "" {
		parts[1] = "lease=" + t.Lease
	}
	if t.Attempts > 1 {
		parts = append(parts, fmt.Sprintf("attempts=%d", t.Attempts))
	}
	if t.Polls > 0 {
		parts = append(parts, fmt.Sprintf("polls=%d", t.Polls))
	}
	return strings.Join(parts, " ") + fmt.Sprintf(
		" total_ms=%.1f adapter_ms=%.1f gateway_ms=%.1f sandlot_ms=%.1f exec_ms=%.1f",
		t.TotalMS, t.AdapterMS(), t.GatewayMS, t.SandlotMS, t.ExecMS)
}

// Command is one execution tracked by the adapter.
type Command struct {
	ID       string
	Content  string
	SandfsID string
	// ExecID is the Sandswap background exec handle (file-redirected runs).
	ExecID    string
	StartedAt time.Time

	Log  *Buffer
	done chan struct{}

	mu         sync.Mutex
	running    bool
	finishedAt *time.Time
	exitCode   *int
	errMsg     string
	timing     Timing
	// cancel tears down whatever keeps the command alive (poller, kill).
	cancel context.CancelFunc
}

// Done is closed once the command reached a terminal state.
func (c *Command) Done() <-chan struct{} { return c.done }

// Finish records the terminal state exactly once and reports whether this
// call is the one that did.
func (c *Command) Finish(exitCode *int, errMsg string) bool {
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return false
	}
	now := time.Now()
	c.running, c.finishedAt, c.exitCode, c.errMsg = false, &now, exitCode, errMsg
	c.Log.Seal()
	c.mu.Unlock()
	close(c.done)
	return true
}

// UpdateTiming applies a change to the timing record under the command lock.
func (c *Command) UpdateTiming(apply func(*Timing)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	apply(&c.timing)
}

// TimingSnapshot returns a copy of the timing record.
func (c *Command) TimingSnapshot() Timing {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timing
}

// State returns a snapshot for the status endpoint.
func (c *Command) State() (running bool, exitCode *int, errMsg string, startedAt time.Time, finishedAt *time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running, c.exitCode, c.errMsg, c.StartedAt, c.finishedAt
}

// Cancel requests teardown of a still-running command.
func (c *Command) Cancel() {
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// SetCancel registers the teardown callback Interrupt() and deadlines invoke.
func (c *Command) SetCancel(cancel context.CancelFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancel = cancel
}

func (c *Command) age(now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finishedAt == nil {
		return 0
	}
	return now.Sub(*c.finishedAt)
}

// Store holds every command this adapter process served.
type Store struct {
	mu       sync.Mutex
	commands map[string]*Command
	cap      int64
}

// NewStore creates a store whose buffers keep capBytes each.
func NewStore(capBytes int64) *Store {
	return &Store{commands: make(map[string]*Command), cap: capBytes}
}

// Create registers a new running command.
func (s *Store) Create(id, content, sandfsID, execID string, startedAt time.Time) *Command {
	cmd := &Command{
		ID: id, Content: content, SandfsID: sandfsID, ExecID: execID,
		StartedAt: startedAt, Log: NewBuffer(s.cap), running: true, done: make(chan struct{}),
	}
	s.mu.Lock()
	s.commands[id] = cmd
	s.mu.Unlock()
	return cmd
}

// Get returns the command or nil.
func (s *Store) Get(id string) *Command {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commands[id]
}

// Sweep drops finished commands older than retention; running ones are never removed.
func (s *Store) Sweep(now time.Time, retention time.Duration) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for id, cmd := range s.commands {
		if age := cmd.age(now); age > retention {
			delete(s.commands, id)
			removed++
		}
	}
	return removed
}
