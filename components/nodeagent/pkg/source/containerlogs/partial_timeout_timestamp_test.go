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
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
)

func appendTimeoutTestLines(t *testing.T, path, lines string) {
	t.Helper()
	f, e := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	n, e := f.WriteString(lines)
	ce := f.Close()
	if e != nil || ce != nil || n != len(lines) {
		t.Fatalf("write=%d err=%v close=%v", n, e, ce)
	}
}

func waitTimeoutTestCondition(t *testing.T, ctx context.Context, cond func() bool) {
	t.Helper()
	for !cond() {
		select {
		case <-ctx.Done():
			t.Fatal("waiting for scan state")
		case <-time.After(time.Millisecond):
		}
	}
}

func receiveTimeoutTestDelivery(t *testing.T, ctx context.Context, out <-chan api.SourceEvent) *api.Delivery {
	t.Helper()
	select {
	case e := <-out:
		if e.Delivery == nil {
			t.Fatalf("delivery missing: %+v", e)
		}
		return e.Delivery
	case <-ctx.Done():
		t.Fatal("waiting for delivery")
	}
	return nil
}

func ackTimeoutTestDelivery(t *testing.T, ctx context.Context, s *containerLogSource, d *api.Delivery) {
	t.Helper()
	if err := s.Acknowledge(ctx, []api.AckResult{{Token: d.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
		t.Fatal(err)
	}
}

func TestScanAlreadyObservedFragmentSurvivesBlockedExpiryDelivery(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		name := "timely-F"
		if refresh {
			name = "timely-P-F"
		}
		t.Run(name, func(t *testing.T) {
			s, db, path, res := partialTimeoutSource(t)
			const lim = 1100 * time.Millisecond
			s.cfg.PartialTimeout = lim
			const old = "2026-07-23T10:00:00Z stdout P old\n"
			const live = "2026-07-23T10:00:01Z stderr P live\n"
			if err := os.WriteFile(path, []byte(old), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			out := make(chan api.SourceEvent)
			// Drive the actual scan path directly to establish staggered
			// deadlines without allowing the source timer to fire between scans.
			s.out = out
			ref := streamRef(res)
			rt, err := s.getOrCreateRuntime(ref, res)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.scanFile(ctx, ref, rt, path); err != nil {
				t.Fatal(err)
			}
			var oldDeadline, liveDeadline time.Time
			for _, p := range rt.assembler.streams {
				oldDeadline = p.updatedAt.Add(lim)
			}
			time.Sleep(time.Until(oldDeadline) - 600*time.Millisecond)
			appendTimeoutTestLines(t, path, live)
			if _, err = s.scanFile(ctx, ref, rt, path); err != nil {
				t.Fatal(err)
			}
			for key, p := range rt.assembler.streams {
				if key.stream == "stderr" {
					liveDeadline = p.updatedAt.Add(lim)
				}
			}
			if liveDeadline.Sub(oldDeadline) < 300*time.Millisecond {
				t.Fatal("setup insufficient deadline separation")
			}
			time.Sleep(time.Until(oldDeadline) + 15*time.Millisecond)
			tail := "2026-07-23T10:00:02Z stderr F end\n"
			want := "liveend"
			if refresh {
				tail = "2026-07-23T10:00:02Z stderr P update\n" + tail
				want = "liveupdateend"
			}
			appendTimeoutTestLines(t, path, tail)
			done := make(chan error, 1)
			exited := make(chan struct{})
			go func() {
				defer close(exited)
				_, err := s.scanFile(ctx, ref, rt, path)
				done <- err
			}()
			defer func() {
				cancel()
				<-exited
			}()
			waitTimeoutTestCondition(t, ctx, func() bool {
				rt.mu.Lock()
				defer rt.mu.Unlock()
				return len(rt.pending) > 0 && rt.pending[0].tokenID != ""
			})
			if !time.Now().Before(liveDeadline) {
				t.Fatal("B already due when first timeout emit entered")
			}
			// The next fragment was observed before B's deadline; only
			// delivery of A's timeout is blocked.
			if refresh {
				time.Sleep(time.Until(liveDeadline) + lim + 15*time.Millisecond)
			} else {
				time.Sleep(time.Until(liveDeadline) + 15*time.Millisecond)
			}
			earlier := receiveTimeoutTestDelivery(t, ctx, out)
			if string(earlier.Record.Body) != "old"+markerPartialTimeout {
				t.Fatalf("earlier=%q", earlier.Record.Body)
			}
			ackTimeoutTestDelivery(t, ctx, s, earlier)
			var bodies []string
			for {
				select {
				case d := <-out:
					if d.Delivery == nil {
						t.Fatal("unexpected event")
					}
					bodies = append(bodies, string(d.Delivery.Record.Body))
					ackTimeoutTestDelivery(t, ctx, s, d.Delivery)
				case e := <-done:
					if e != nil {
						t.Fatal(e)
					}
					cp, ok, e := db.GetFileCheckpoint(ref.ID, path)
					if e != nil || !ok || cp.Offset != int64(len(old+live+tail)) {
						t.Fatalf("cp=%+v ok=%v e=%v", cp, ok, e)
					}
					if len(bodies) != 1 || bodies[0] != want {
						t.Fatalf("B=%q want=%q", bodies, want)
					}
					return
				case <-ctx.Done():
					t.Fatal("scan did not complete")
				}
			}
		})
	}
}

type malformedTimeoutCommitGate struct {
	checkpointStore
	ctx              context.Context
	want             int64
	entered, release chan struct{}
	once             sync.Once
}

func (g *malformedTimeoutCommitGate) CommitSource(checkpoints []state.FileCheckpoint, stream state.SourceStream) error {
	for _, cp := range checkpoints {
		if cp.Offset == g.want {
			var e error
			g.once.Do(func() {
				close(g.entered)
				select {
				case <-g.release:
				case <-g.ctx.Done():
					e = g.ctx.Err()
				}
			})
			if e != nil {
				return e
			}
		}
	}
	return g.checkpointStore.CommitSource(checkpoints, stream)
}

func TestSourcePartialTimeoutAfterMalformedCheckpointStall(t *testing.T) {
	s, db, path, res := partialTimeoutSource(t)
	const lim = 400 * time.Millisecond
	s.cfg.PartialTimeout = lim
	const malformed = "malformed\n"
	const pair = "2026-07-23T10:00:00Z stdout P new\n2026-07-23T10:00:01Z stdout F end\n"
	if err := os.WriteFile(path, []byte(malformed+pair), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	g := &malformedTimeoutCommitGate{checkpointStore: s.state, ctx: ctx, want: int64(len(malformed)), entered: make(chan struct{}), release: make(chan struct{})}
	s.state = g
	out := make(chan api.SourceEvent)
	if err := s.Start(ctx, out); err != nil {
		cancel()
		t.Fatal(err)
	}
	defer stopSource(t, s, cancel)
	select {
	case <-g.entered:
	case <-ctx.Done():
		t.Fatal("missed malformed commit gate")
	}
	time.Sleep(lim + 30*time.Millisecond)
	close(g.release)
	var bodies []string
	for {
		d := receiveTimeoutTestDelivery(t, ctx, out)
		bodies = append(bodies, string(d.Record.Body))
		ackTimeoutTestDelivery(t, ctx, s, d)
		cp, ok, err := db.GetFileCheckpoint(streamRef(res).ID, path)
		if err != nil || !ok {
			t.Fatalf("cp=%+v ok=%v err=%v", cp, ok, err)
		}
		if cp.Offset == int64(len(malformed+pair)) {
			if len(bodies) != 1 || bodies[0] != "newend" {
				t.Fatalf("bodies=%q, cp=%d", bodies, cp.Offset)
			}
			return
		}
	}
}
