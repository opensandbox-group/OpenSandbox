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

package commandlog

import (
	"strings"
	"testing"
	"time"
)

func TestBufferCursorReads(t *testing.T) {
	b := NewBuffer(1024)
	b.Append([]byte("hello "))
	b.Append([]byte("world"))
	chunk, next := b.Read(0, 3)
	if string(chunk) != "hel" || next != 3 {
		t.Fatalf("got %q, %d", chunk, next)
	}
	chunk, next = b.Read(next, 100)
	if string(chunk) != "lo world" || next != 11 {
		t.Fatalf("got %q, %d", chunk, next)
	}
	if chunk, next = b.Read(next, 10); chunk != nil || next != 11 {
		t.Fatalf("read at EOF must return nothing and a stable cursor, got %q, %d", chunk, next)
	}
	if chunk, _ := b.Read(100, 10); chunk != nil {
		t.Fatal("a cursor past EOF must return nothing")
	}
}

func TestBufferCapMarksTruncationOnceSealed(t *testing.T) {
	b := NewBuffer(10)
	b.Append([]byte("0123456789"))
	b.Append([]byte("more"))
	if b.Len() != 10 {
		t.Fatalf("cap not enforced: %d", b.Len())
	}
	b.Seal()
	all, _ := b.Read(0, 1000)
	if !strings.Contains(string(all), "log buffer cap reached") {
		t.Fatalf("sealed buffer must carry the truncation marker: %q", all)
	}
	// Appending after seal is a no-op so cursors stay monotonic.
	b.Append([]byte("late"))
	if _, next := b.Read(0, 1<<20); next != int64(len(all)) {
		t.Fatalf("sealed buffer changed length: %d vs %d", next, len(all))
	}
}

func TestCommandFinishIsIdempotent(t *testing.T) {
	s := NewStore(64)
	cmd := s.Create("cmd-1", "echo", "sandfs-1", "", time.Now())
	if s.Get("cmd-1") != cmd || s.Get("nope") != nil {
		t.Fatal("Create/Get mismatch")
	}
	code := 0
	cmd.Finish(&code, "")
	select {
	case <-cmd.Done():
	default:
		t.Fatal("Done must be closed after Finish")
	}
	cmd.Finish(nil, "second")
	isRunning, exitCode, errMsg, _, finishedAt := cmd.State()
	if isRunning || *exitCode != 0 || errMsg != "" || finishedAt == nil {
		t.Fatalf("second Finish must not override: %v %v %q", isRunning, exitCode, errMsg)
	}
}

func TestSweepKeepsRunningAndRecent(t *testing.T) {
	s := NewStore(64)
	old := s.Create("old", "x", "sandfs-1", "", time.Now().Add(-48*time.Hour))
	old.Finish(intPtr(0), "")
	old.finishedAt = ptrOf(time.Now().Add(-48 * time.Hour)) // retention counts from the finish
	running := s.Create("running", "x", "sandfs-1", "", time.Now().Add(-48*time.Hour))
	recent := s.Create("recent", "x", "sandfs-1", "", time.Now())
	recent.Finish(intPtr(1), "boom")

	if removed := s.Sweep(time.Now(), 24*time.Hour); removed != 1 {
		t.Fatalf("removed %d, want 1", removed)
	}
	if s.Get("old") != nil || s.Get("running") != running || s.Get("recent") != recent {
		t.Fatal("sweep must only drop old finished commands")
	}
}

func intPtr(v int) *int            { return &v }
func ptrOf(t time.Time) *time.Time { return &t }
