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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/config"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
)

func partialTimeoutSource(t *testing.T) (*containerLogSource, *state.DB, string, streamResource) {
	t.Helper()
	dir := testLogDirectory(t)
	path := filepath.Join(dir, "0.log")
	if err := os.WriteFile(path, []byte("2026-07-23T10:00:00Z stdout P stuck\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	resource := testResource(api.Resource{SandboxID: "sb", ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: "uid", NodeName: "node", Container: "sandbox"}, dir)
	view := &fakeView{resources: []streamResource{resource}, changes: make(chan struct{}, 1)}
	log, err := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	if err != nil {
		t.Fatal(err)
	}
	// Use the actual production reconciliation interval, and a short valid
	// partial timeout so a regression fails well before the first rescan.
	source := newTestSource(t, sourceConfig{ReconcileInterval: config.InternalReconcileInterval, MaxLineBytes: 1024, PartialTimeout: 100 * time.Millisecond, EndedStateRetention: time.Hour}, view, db, log, nil)
	return source, db, path, resource
}

func TestSourcePartialTimeoutBeforeReconcile(t *testing.T) {
	for _, busy := range []bool{false, true} {
		name := "idle"
		if busy {
			name = "continuous-stderr"
		}
		t.Run(name, func(t *testing.T) {
			source, db, path, _ := partialTimeoutSource(t)
			ctx, cancel := context.WithCancel(context.Background())
			events := make(chan api.SourceEvent, 64)
			start := time.Now()
			if err := source.Start(ctx, events); err != nil {
				t.Fatal(err)
			}
			defer stopSource(t, source, cancel)

			writerErr := make(chan error, 1)
			if busy {
				stopWriter, writerDone := make(chan struct{}), make(chan struct{})
				go func() {
					defer close(writerDone)
					f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
					if err != nil {
						writerErr <- err
						return
					}
					defer f.Close()
					ticker := time.NewTicker(10 * time.Millisecond)
					defer ticker.Stop()
					seq := 0
					for {
						select {
						case <-stopWriter:
							return
						case <-ticker.C:
							if _, err := fmt.Fprintf(f, "2026-07-23T10:00:01Z stderr F busy-%d\n", seq); err != nil {
								writerErr <- err
								return
							}
							seq++
						}
					}
				}()
				defer func() { close(stopWriter); <-writerDone }()
			}

			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
			for {
				select {
				case err := <-writerErr:
					t.Fatal(err)
				case ev, ok := <-events:
					if !ok {
						t.Fatal("event stream closed before partial timeout")
					}
					if ev.Delivery == nil {
						continue
					}
					delivery := ev.Delivery
					if err := source.Acknowledge(ctx, []api.AckResult{{Token: delivery.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
						t.Fatal(err)
					}
					if delivery.Record.Attributes["stream"] != "stdout" {
						continue
					}
					if string(delivery.Record.Body) != "stuck"+markerPartialTimeout {
						t.Fatalf("partial body=%q", delivery.Record.Body)
					}
					cp, found, err := db.GetFileCheckpoint(delivery.StreamRef.ID, path)
					if err != nil || !found || cp.Offset < int64(len("2026-07-23T10:00:00Z stdout P stuck\n")) {
						t.Fatalf("checkpoint=%+v found=%v err=%v", cp, found, err)
					}
					t.Logf("partial emitted and acknowledged in %v", time.Since(start))
					return
				case <-deadline.C:
					t.Fatal("partial timeout waited for the reconciliation interval")
				}
			}
		})
	}
}

func TestScanExpiresPartialWhileReadingAnotherRecord(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		name := "valid-stderr"
		if malformed {
			name = "malformed"
		}
		t.Run(name, func(t *testing.T) {
			testScanExpiresPartial(t, malformed)
		})
	}
}

func testScanExpiresPartial(t *testing.T, malformed bool) {
	t.Helper()
	source, db, path, resource := partialTimeoutSource(t)
	events := make(chan api.SourceEvent, 3)
	source.out = events
	ref := streamRef(resource)
	runtime, err := source.getOrCreateRuntime(ref, resource)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := source.scanFile(ctx, ref, runtime, path); err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 || len(runtime.assembler.streams) != 1 {
		t.Fatal("first partial was not retained")
	}

	// Wait for the actual source deadline; do not mutate assembler time
	// behind the scheduler's back.
	time.Sleep(time.Until(source.partialDeadline))
	appendLine := func(line string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(line); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if malformed {
		appendLine("malformed CRI payload\n")
	} else {
		appendLine("2026-07-23T10:00:01Z stderr F other\n")
	}
	if _, err := source.scanFile(ctx, ref, runtime, path); err != nil {
		t.Fatal(err)
	}
	wantDeliveries := 2
	if malformed {
		wantDeliveries = 1
	}
	if len(events) != wantDeliveries {
		t.Fatalf("scan emitted %d deliveries, want %d", len(events), wantDeliveries)
	}
	first := (<-events).Delivery
	if string(first.Record.Body) != "stuck"+markerPartialTimeout {
		t.Fatalf("first delivery: %q", first.Record.Body)
	}
	acks := []api.AckResult{{Token: first.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}
	if !malformed {
		second := (<-events).Delivery
		if string(second.Record.Body) != "other" {
			t.Fatalf("second delivery: %q", second.Record.Body)
		}
		acks = append(acks, api.AckResult{Token: second.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable})
	}
	if err := source.Acknowledge(ctx, acks); err != nil {
		t.Fatal(err)
	}
	appendLine("2026-07-23T10:00:02Z stdout F finish\n")
	if _, err := source.scanFile(ctx, ref, runtime, path); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("continuation events=%d", len(events))
	}
	continuation := (<-events).Delivery
	if string(continuation.Record.Body) != markerContinuationTimeout+"finish" {
		t.Fatalf("continuation=%q", continuation.Record.Body)
	}
	if err := source.Acknowledge(ctx, []api.AckResult{{Token: continuation.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	cp, found, err := db.GetFileCheckpoint(ref.ID, path)
	if err != nil || !found || cp.Offset != info.Size() {
		t.Fatalf("checkpoint=%+v found=%v err=%v", cp, found, err)
	}
}

func TestPartialDeadlineTracksRefreshAndCompletion(t *testing.T) {
	a := newTestAssembler(1024, 5*time.Second)
	now := time.Now()
	assertDeadline := func(want time.Time) {
		t.Helper()
		got, ok := a.earliestExpiry()
		if ok != !want.IsZero() || !got.Equal(want) {
			t.Fatalf("deadline=%v present=%v, want %v", got, ok, want)
		}
	}
	consume := func(stream, tag, body string, at time.Time, offset int64) []assembled {
		t.Helper()
		line, err := parseCRILine([]byte(fmt.Sprintf("2026-07-23T10:00:00Z %s %s %s\n", stream, tag, body)))
		if err != nil {
			t.Fatal(err)
		}
		return a.consume(line, sourceSpan{FileID: "f", Path: "0.log", StartOffset: offset, EndOffset: offset + 1}, at)
	}
	assertDeadline(time.Time{})
	consume("stdout", "P", "a", now, 0)
	assertDeadline(now.Add(5 * time.Second))
	consume("stderr", "P", "b", now.Add(time.Second), 1)
	consume("stdout", "P", "c", now.Add(2*time.Second), 2)
	assertDeadline(now.Add(6 * time.Second))
	if records := a.expired(now.Add(5 * time.Second)); len(records) != 0 {
		t.Fatalf("expired before refreshed deadline: %+v", records)
	}
	if records := consume("stderr", "F", "d", now.Add(5*time.Second), 3); len(records) != 1 || string(records[0].body) != "bd" {
		t.Fatalf("complete partial: %+v", records)
	}
	assertDeadline(now.Add(7 * time.Second))
	if records := a.expired(now.Add(7 * time.Second)); len(records) != 1 || string(records[0].body) != "ac"+markerPartialTimeout {
		t.Fatalf("expired at deadline: %+v", records)
	}
	assertDeadline(time.Time{})
}

func TestCrossRuntimeExpiredDuringScan(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := "already-expired"
		if during {
			name = "expires-during-scan"
		}
		t.Run(name, func(t *testing.T) { testCrossRuntimeExpiration(t, during) })
	}
}

func testCrossRuntimeExpiration(t *testing.T, during bool) {
	t.Helper()
	source, _, pathA, resourceA := partialTimeoutSource(t)
	if during {
		source.cfg.PartialTimeout = 500 * time.Millisecond
	}
	events := make(chan api.SourceEvent, 128)
	if during {
		events = make(chan api.SourceEvent)
	}
	source.out = events
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	refA := streamRef(resourceA)
	rtA, err := source.getOrCreateRuntime(refA, resourceA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.scanFile(ctx, refA, rtA, pathA); err != nil {
		t.Fatal(err)
	}
	if len(rtA.assembler.streams) != 1 {
		t.Fatal("A partial absent")
	}
	// The actual elapsed deadline must drive the source-level hint.
	deadline := source.partialDeadline
	if !during {
		time.Sleep(time.Until(deadline))
	}
	dirB := filepath.Join(t.TempDir(), "ns_pod_uid2", "sandbox")
	if err := os.MkdirAll(dirB, 0700); err != nil {
		t.Fatal(err)
	}
	pathB := filepath.Join(dirB, "0.log")
	var body strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&body, "2026-07-23T10:00:02Z stderr F busy-%d\n", i)
	}
	if err := os.WriteFile(pathB, []byte(body.String()), 0600); err != nil {
		t.Fatal(err)
	}
	resourceB := testResource(api.Resource{SandboxID: "sb2", ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: "uid2", NodeName: "node", Container: "sandbox"}, dirB)
	refB := streamRef(resourceB)
	rtB, err := source.getOrCreateRuntime(refB, resourceB)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := source.scanFile(ctx, refB, rtB, pathB)
		done <- err
	}()
	aSeen := false
	bCount := 0
	for bCount < 50 || !aSeen {
		select {
		case ev := <-events:
			if ev.Delivery == nil {
				t.Fatal("unexpected non-delivery")
			}
			d := ev.Delivery
			if d.StreamRef == refA {
				if string(d.Record.Body) != "stuck"+markerPartialTimeout || aSeen {
					t.Fatalf("unexpected A delivery: %q", d.Record.Body)
				}
				if during && (bCount == 0 || bCount >= 50) {
					t.Fatalf("A delivered outside active B scan: B count=%d", bCount)
				}
				aSeen = true
			} else if d.StreamRef == refB {
				bCount++
				if during && bCount == 1 {
					// Keep B's scan active across A's actual timeout using
					// delivery backpressure, then allow it to make progress.
					time.Sleep(time.Until(deadline))
				}
			} else {
				t.Fatalf("unexpected stream: %v", d.StreamRef)
			}
			if err := source.Acknowledge(ctx, []api.AckResult{{Token: d.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatalf("A seen=%v, B deliveries=%d: %v", aSeen, bCount, ctx.Err())
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(rtA.assembler.streams) != 0 || len(rtA.pending) != 0 || len(rtB.pending) != 0 {
		t.Fatal("expired or completed spans remained pending")
	}

}

func TestCancelBlockedTimeoutDelivery(t *testing.T) {
	source, _, _, resource := partialTimeoutSource(t)
	events := make(chan api.SourceEvent)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := source.Start(ctx, events); err != nil {
		t.Fatal(err)
	}
	ref := streamRef(resource)
	until := time.Now().Add(3 * time.Second)
	seen := false
	for time.Now().Before(until) {
		source.mu.Lock()
		rt := source.streams[ref.ID]
		source.mu.Unlock()
		if rt != nil {
			rt.mu.Lock()
			for _, p := range rt.pending {
				if p.tokenID != "" {
					seen = true
				}
			}
			rt.mu.Unlock()
		}
		if seen {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !seen {
		t.Fatal("timeout delivery never reached blocked emit")
	}
	cancel()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	defer stopCancel()
	if err := source.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if _, ok := <-events; ok {
		t.Fatal("channel stayed open")
	}
}

func BenchmarkPartialDeadlineNotDue(b *testing.B) {
	for _, count := range []int{1, 512, 4096} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			now := time.Now()
			s := &containerLogSource{partialDeadline: now.Add(time.Hour), streams: make(map[string]*streamRuntime, count)}
			for i := 0; i < count; i++ {
				s.streams[fmt.Sprint(i)] = &streamRuntime{assembler: newTestAssembler(1024, time.Second)}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := s.flushExpiredIfDue(context.Background(), now); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestPartialDeadlineHintRefreshAndCompletion(t *testing.T) {
	source, _, path, resource := partialTimeoutSource(t)
	source.cfg.PartialTimeout = time.Hour
	events := make(chan api.SourceEvent, 4)
	source.out = events
	ctx := context.Background()
	ref := streamRef(resource)
	runtime, err := source.getOrCreateRuntime(ref, resource)
	if err != nil {
		t.Fatal(err)
	}
	scan := func() {
		t.Helper()
		if _, err := source.scanFile(ctx, ref, runtime, path); err != nil {
			t.Fatal(err)
		}
	}
	appendLine := func(line string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(line)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatalf("append: %v; close: %v", err, closeErr)
		}
	}
	scan()
	oldDeadline := source.partialDeadline
	if oldDeadline.IsZero() {
		t.Fatal("no deadline after partial")
	}
	appendLine("2026-07-23T10:00:01Z stdout P second\n")
	scan()
	if source.partialDeadline != oldDeadline {
		t.Fatal("refresh must retain the conservative old hint")
	}
	// An early wake recomputes the refreshed deadline but emits nothing.
	if err := source.flushExpiredIfDue(ctx, oldDeadline); err != nil {
		t.Fatal(err)
	}
	refreshed := source.partialDeadline
	if !refreshed.After(oldDeadline) || len(events) != 0 {
		t.Fatalf("refreshed deadline=%v, old=%v, events=%d", refreshed, oldDeadline, len(events))
	}
	appendLine("2026-07-23T10:00:02Z stdout F finish\n")
	scan()
	if len(events) != 1 {
		t.Fatalf("completed deliveries=%d", len(events))
	}
	d := (<-events).Delivery
	if string(d.Record.Body) != "stucksecondfinish" {
		t.Fatalf("body=%q", d.Record.Body)
	}
	if err := source.Acknowledge(ctx, []api.AckResult{{Token: d.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
		t.Fatal(err)
	}
	if source.partialDeadline != refreshed {
		t.Fatal("completion should leave at most a stale early hint")
	}
	if err := source.flushExpiredIfDue(ctx, refreshed); err != nil {
		t.Fatal(err)
	}
	if !source.partialDeadline.IsZero() || len(events) != 0 {
		t.Fatal("stale deadline emitted a duplicate or remained scheduled")
	}
}

func TestPartialDeadlineHintAfterFinalizationAndPrune(t *testing.T) {
	source, _, path, resource := partialTimeoutSource(t)
	source.cfg.PartialTimeout = time.Hour
	events := make(chan api.SourceEvent, 4)
	source.out = events
	ctx := context.Background()
	ref := streamRef(resource)
	runtime, err := source.getOrCreateRuntime(ref, resource)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.scanFile(ctx, ref, runtime, path); err != nil {
		t.Fatal(err)
	}
	deadline := source.partialDeadline
	if deadline.IsZero() {
		t.Fatal("partial deadline missing")
	}
	if err := source.finishStream(ctx, ref, runtime); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("finalization events=%d", len(events))
	}
	d := (<-events).Delivery
	if d == nil || string(d.Record.Body) != "stuck"+markerIncompletePartial {
		t.Fatalf("final partial=%+v", d)
	}
	if err := source.Acknowledge(ctx, []api.AckResult{{Token: d.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}}); err != nil {
		t.Fatal(err)
	}
	if err := source.finishStream(ctx, ref, runtime); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("end events=%d", len(events))
	}
	end := (<-events).End
	if end == nil {
		t.Fatal("stream end missing")
	}
	if err := source.AcknowledgeEnd(ctx, end.EndToken); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(resource.LogDirectory); err != nil {
		t.Fatal(err)
	}
	if runtime.persisted.RepairDeadline == nil {
		t.Fatal("repair deadline missing")
	}
	pruned, err := source.pruneEndedRuntime(ref, runtime, *runtime.persisted.RepairDeadline)
	if err != nil || !pruned {
		t.Fatalf("pruned=%v err=%v", pruned, err)
	}
	if source.partialDeadline != deadline {
		t.Fatal("expected only a stale early hint")
	}
	if err := source.flushExpiredIfDue(ctx, deadline); err != nil {
		t.Fatal(err)
	}
	if !source.partialDeadline.IsZero() || len(events) != 0 || len(source.streams) != 0 {
		t.Fatal("pruned stream remained scheduled or emitted a duplicate")
	}
}
