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

package containerlogs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"github.com/fsnotify/fsnotify"
)

func TestScanAllPartialTimeoutBeforeFinalization(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "end-first"
		if expired {
			name = "timeout-first"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			newRes := func(uid string) (streamResource, string) {
				dir := filepath.Join(root, "ns_pod_"+uid, "sandbox")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				return testResource(api.Resource{SandboxID: "sb-" + uid, ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: uid, NodeName: "node", Container: "sandbox"}, dir), filepath.Join(dir, "0.log")
			}
			blocker, blockingPath := newRes("aaa")
			target, targetPath := newRes("zzz")
			lim := 600 * time.Millisecond
			if !expired {
				lim = time.Minute
			}
			const partial = "2026-07-23T10:00:00Z stdout P hanging\n"
			if err := os.WriteFile(targetPath, []byte(partial), 0600); err != nil {
				t.Fatal(err)
			}
			db, err := state.Open(t.TempDir(), "target", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			view := &fakeView{resources: []streamResource{blocker, target}, changes: make(chan struct{}, 1)}
			lg, err := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
			if err != nil {
				t.Fatal(err)
			}
			s := newTestSource(t, sourceConfig{LogRoot: root, ReconcileInterval: time.Minute, MaxLineBytes: 1024, PartialTimeout: lim, EndedStateRetention: time.Hour}, view, db, lg, nil)
			out := make(chan api.SourceEvent)
			s.out = out
			watcher, err := fsnotify.NewBufferedWatcher(watchBatchSize)
			if err != nil {
				t.Fatal(err)
			}
			defer watcher.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// First scan reads the target P. Second scan confirms one stable EOF.
			for range 2 {
				if err := s.scanAll(ctx, watcher); err != nil {
					t.Fatal(err)
				}
			}
			ref := streamRef(target)
			rt := s.streams[ref.ID]
			if rt.stableEOF != 1 {
				t.Fatalf("setup EOF counter=%d", rt.stableEOF)
			}
			var deadline time.Time
			for _, p := range rt.assembler.streams {
				deadline = p.updatedAt.Add(lim)
			}
			if deadline.IsZero() {
				t.Fatal("setup did not read target partial")
			}
			view.resources[1].Terminated = true
			if err := os.WriteFile(blockingPath, []byte("2026-07-23T10:00:01Z stderr F block\n"), 0600); err != nil {
				t.Fatal(err)
			}

			// Choose the order of the very next real reconciliation: blocked
			// container first, target (stable EOF but no new CRI line) second.
			for i, r := range s.allResources() {
				if r.PodUID == blocker.PodUID {
					s.scanCursor = i
					break
				}
			}
			blockerRT := s.streams[streamRef(blocker).ID]
			done := make(chan error, 1)
			go func() { done <- s.scanAll(ctx, watcher) }()
			defer func() {
				cancel()
				select {
				case err := <-done:
					if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("scan: %v", err)
					}
				case <-time.After(time.Second):
					t.Error("scan did not stop after cancellation")
				}
			}()
			for {
				blockerRT.mu.Lock()
				queued := len(blockerRT.pending) > 0 && blockerRT.pending[0].tokenID != ""
				blockerRT.mu.Unlock()
				if queued {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("did not block on delivery before target scan")
				case <-time.After(time.Millisecond):
				}
			}
			if !time.Now().Before(deadline) {
				t.Fatal("setup reached blocked delivery after deadline")
			}
			if expired {
				time.Sleep(time.Until(deadline) + 10*time.Millisecond)
			}

			read := func() *api.Delivery {
				t.Helper()
				select {
				case e := <-out:
					if e.Delivery == nil {
						t.Fatalf("not a delivery: %+v", e)
					}
					return e.Delivery
				case <-ctx.Done():
					t.Fatal("delivery timed out")
				}
				return nil
			}
			ack := func(d *api.Delivery) {
				t.Helper()
				if err := s.Acknowledge(ctx, []api.AckResult{{Token: d.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
					t.Fatal(err)
				}
			}
			first := read()
			if first.StreamRef != streamRef(blocker) || first.Record.Attributes["stream"] != "stderr" || string(first.Record.Body) != "block" {
				t.Fatalf("unexpected blocking delivery: %+v", first.Record)
			}
			ack(first)
			got := read()
			if got.StreamRef != ref || got.Record.Attributes["stream"] != "stdout" {
				t.Fatalf("unexpected target delivery: %+v", got.Record)
			}
			ack(got)
			cp, ok, err := db.GetFileCheckpoint(ref.ID, targetPath)
			if err != nil || !ok || cp.Offset != int64(len(partial)) {
				t.Fatalf("checkpoint=%+v ok=%v err=%v", cp, ok, err)
			}
			want := "hanging" + markerIncompletePartial
			if expired {
				want = "hanging" + markerPartialTimeout
			}
			if string(got.Record.Body) != want {
				t.Fatalf("first terminal outcome=%q, want %q; deadline elapsed=%t; checkpoint=%d", got.Record.Body, want, !time.Now().Before(deadline), cp.Offset)
			}
		})
	}
}

// Delay only the final unterminated-tail gap transaction, delegating every
// operation (including the eventual write) to the real checkpoint store.
type terminalGapGate struct {
	checkpointStore
	ctx     context.Context
	entered chan time.Time
	release chan struct{}
	once    sync.Once
}

func (g *terminalGapGate) PutSourceStream(s state.SourceStream) error {
	for _, gap := range s.Gaps {
		if gap.Reason != "unterminated-cri-tail" {
			continue
		}
		var blockedErr error
		g.once.Do(func() {
			g.entered <- time.Now()
			select {
			case <-g.release:
			case <-g.ctx.Done():
				blockedErr = g.ctx.Err()
			}
		})
		if blockedErr != nil {
			return blockedErr
		}
		break
	}
	return g.checkpointStore.PutSourceStream(s)
}

func TestStableEOFFirstDespiteCheckpointWriteBackpressure(t *testing.T) {
	dir := testLogDirectory(t)
	path := filepath.Join(dir, "0.log")
	const data = "2026-07-23T10:00:00Z stdout P hanging\nunterminated"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	entered, release := make(chan time.Time, 1), make(chan struct{})
	gate := &terminalGapGate{checkpointStore: newTestCheckpointStore(t, db), ctx: ctx, entered: entered, release: release}
	resource := testResource(api.Resource{SandboxID: "sb", ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: "uid", NodeName: "node", Container: "sandbox"}, dir, true)
	view := &fakeView{resources: []streamResource{resource}, changes: make(chan struct{}, 1)}
	log, err := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	if err != nil {
		t.Fatal(err)
	}
	const lim = 1000 * time.Millisecond
	s := newTestSource(t, sourceConfig{ReconcileInterval: time.Minute, MaxLineBytes: 1024, PartialTimeout: lim, EndedStateRetention: time.Hour}, view, gate, log, nil)
	out := make(chan api.SourceEvent)
	if err = s.Start(ctx, out); err != nil {
		t.Fatal(err)
	}
	defer stopSource(t, s, cancel)
	ref := streamRef(resource)
	stable := func() (int, time.Time) {
		s.mu.Lock()
		rt := s.streams[ref.ID]
		s.mu.Unlock()
		if rt == nil {
			return -1, time.Time{}
		}
		rt.mu.Lock()
		defer rt.mu.Unlock()
		for _, p := range rt.assembler.streams {
			return rt.stableEOF, p.updatedAt.Add(lim)
		}
		return -1, time.Time{}
	}
	wait := func(test func() bool) {
		t.Helper()
		for !test() {
			select {
			case <-ctx.Done():
				t.Fatal("scan setup timed out")
			case <-time.After(time.Millisecond):
			}
		}
	}
	sendChange := func() {
		t.Helper()
		select {
		case view.changes <- struct{}{}:
		case <-ctx.Done():
			t.Fatal("could not request reconciliation")
		}
	}
	wait(func() bool { _, deadline := stable(); return !deadline.IsZero() })
	sendChange()
	var deadline time.Time
	wait(func() bool { var n int; n, deadline = stable(); return n == 1 && !deadline.IsZero() })
	sendChange()

	// The stream has observed its second stable EOF and proceeded past watch
	// draining, but the sink-independent, durable tail-gap update is delayed.
	select {
	case when := <-entered:
		if !when.Before(deadline) {
			t.Fatal("stable EOF was not established before deadline")
		}
	case <-ctx.Done():
		t.Fatal("never entered tail-gap persistence")
	}
	time.Sleep(time.Until(deadline) + 10*time.Millisecond)
	close(release)
	select {
	case e := <-out:
		d := e.Delivery
		if d == nil || d.StreamRef != ref || d.Record.Attributes["stream"] != "stdout" {
			t.Fatalf("expected stdout partial, got %+v", e)
		}
		if err = s.Acknowledge(ctx, []api.AckResult{{Token: d.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
			t.Fatal(err)
		}
		cp, ok, err := db.GetFileCheckpoint(ref.ID, path)
		if err != nil || !ok || cp.Offset != int64(len(data)) {
			t.Fatalf("cp=%+v ok=%t err=%v", cp, ok, err)
		}
		if got := string(d.Record.Body); got != "hanging"+markerIncompletePartial {
			t.Fatalf("stable EOF predated deadline; after slow tail-gap persistence got %q, checkpoint=%d", got, cp.Offset)
		}
	case <-ctx.Done():
		t.Fatal("no final partial after release")
	}
}
