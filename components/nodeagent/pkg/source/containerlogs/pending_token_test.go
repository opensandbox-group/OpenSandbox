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
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
)

// blockedPartialAcks leaves delivered stderr records behind an unfinished stdout
// partial. Their acknowledgements must not advance the durable file checkpoint.
func blockedPartialAcks(tb testing.TB, count int) (*containerLogSource, api.AckResult) {
	tb.Helper()
	dir := filepath.Join(tb.TempDir(), "ns_pod_uid", "sandbox")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		tb.Fatal(err)
	}
	path := filepath.Join(dir, "0.log")
	var raw strings.Builder
	raw.WriteString("2026-07-23T10:00:00Z stdout P stuck\n")
	for i := range count {
		fmt.Fprintf(&raw, "2026-07-23T10:00:01Z stderr F line-%04d\n", i)
	}
	if err := os.WriteFile(path, []byte(raw.String()), 0o600); err != nil {
		tb.Fatal(err)
	}
	db, err := state.Open(tb.TempDir(), "target", 4<<20)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	resource := testResource(api.Resource{SandboxID: "sb", ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: "uid", NodeName: "node", Container: "sandbox"}, dir)
	view := &fakeView{resources: []streamResource{resource}, changes: make(chan struct{}, 1)}
	log, err := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	if err != nil {
		tb.Fatal(err)
	}
	source := newTestSource(tb, sourceConfig{ReconcileInterval: time.Hour, MaxLineBytes: 1024, PartialTimeout: time.Hour, EndedStateRetention: time.Hour}, view, db, log, nil)
	events := make(chan api.SourceEvent, count+1)
	source.out = events
	ref := streamRef(resource)
	runtime, err := source.getOrCreateRuntime(ref, resource)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := source.scanFile(context.Background(), ref, runtime, path); err != nil {
		tb.Fatal(err)
	}
	results := make([]api.AckResult, 0, count)
	for range count {
		select {
		case ev := <-events:
			if ev.Delivery == nil || ev.Delivery.Record.Attributes["stream"] != "stderr" {
				tb.Fatalf("unexpected delivery: %+v", ev)
			}
			results = append(results, api.AckResult{Token: ev.Delivery.AckToken, Disposition: api.AckIntentionalDrop, Reason: "pipeline-policy-drop", Guarantee: api.GuaranteeDurable})
		default:
			tb.Fatal("missing stderr delivery")
		}
	}
	if err := source.Acknowledge(context.Background(), results); err != nil {
		tb.Fatal(err)
	}
	if len(runtime.pending) != count+1 || runtime.pending[0].complete || runtime.files[path].committed != 0 {
		tb.Fatalf("blocked prefix lost: pending=%d complete=%v committed=%d", len(runtime.pending), runtime.pending[0].complete, runtime.files[path].committed)
	}
	return source, results[len(results)-1]
}

func TestAcknowledgeBlockedPartialAllocationDoesNotScaleWithPending(t *testing.T) {
	allocations := func(count int) float64 {
		source, result := blockedPartialAcks(t, count)
		return testing.AllocsPerRun(5, func() {
			if err := source.Acknowledge(context.Background(), []api.AckResult{result}); err != nil {
				t.Fatal(err)
			}
		})
	}
	small, large := allocations(8), allocations(512)
	// The repeated ACK touches one pending span in both cases. Its temporary
	// undo state should not copy drop reasons on hundreds of unrelated spans.
	t.Logf("8 blocked records: %.0f allocations/ACK; 512: %.0f", small, large)
	if large > small+20 {
		t.Fatalf("ACK allocations scale with unrelated pending spans: %.0f -> %.0f", small, large)
	}
}

func BenchmarkAcknowledgeBlockedPartial(b *testing.B) {
	for _, count := range []int{64, 1024, 4096} {
		b.Run(fmt.Sprintf("pending-%d", count), func(b *testing.B) {
			source, result := blockedPartialAcks(b, count)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := source.Acknowledge(context.Background(), []api.AckResult{result}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestAcknowledgeInterleavedTokenRollbackAndPrefixCommit exercises a record whose
// two physical spans surround another record. It must keep the original prefix
// commit and retry semantics even across a rejected group and failed transaction.
func TestAcknowledgeInterleavedTokenRollbackAndPrefixCommit(t *testing.T) {
	dir := testLogDirectory(t)
	path := filepath.Join(dir, "0.log")
	first := "2026-07-23T10:00:00Z stdout P first\n"
	raw := first +
		"2026-07-23T10:00:01Z stderr F side\n" +
		"2026-07-23T10:00:02Z stdout F last\n" +
		"2026-07-23T10:00:03Z stderr F final\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(t.TempDir(), "target", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resource := testResource(api.Resource{SandboxID: "sb", ClusterName: "cluster", Namespace: "ns", PodName: "pod", PodUID: "uid", NodeName: "node", Container: "sandbox"}, dir)
	view := &fakeView{resources: []streamResource{resource}, changes: make(chan struct{}, 1)}
	log, err := logger.New(logger.Config{OutputPaths: []string{"stdout"}})
	if err != nil {
		t.Fatal(err)
	}
	source := newTestSource(t, sourceConfig{MaxLineBytes: 1024, PartialTimeout: time.Hour}, view, db, log, nil)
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
	get := func() api.AckResult {
		t.Helper()
		select {
		case ev := <-events:
			if ev.Delivery == nil {
				t.Fatal("missing delivery")
			}
			return api.AckResult{Token: ev.Delivery.AckToken, Disposition: api.AckDelivered, Guarantee: api.GuaranteeDurable}
		default:
			t.Fatal("missing delivery")
			return api.AckResult{}
		}
	}
	side, partial, final := get(), get(), get()
	partialIndex := runtime.pendingByToken[partial.Token.ID]
	if len(partialIndex) != 2 || len(runtime.pendingByToken) != 3 {
		t.Fatalf("index not populated for emitted tokens: %d partial spans, %d tokens", len(partialIndex), len(runtime.pendingByToken))
	}
	partial.Disposition = api.AckIntentionalDrop
	partial.Reason = "policy"
	assertUnchanged := func() {
		t.Helper()
		if len(runtime.pending) != 4 || runtime.persisted.Guarantee != "" || runtime.files[path].committed != 0 {
			t.Fatalf("rollback lost original state: pending=%d guarantee=%q committed=%d", len(runtime.pending), runtime.persisted.Guarantee, runtime.files[path].committed)
		}
		if len(runtime.pendingByToken) != 3 || len(runtime.pendingByToken[partial.Token.ID]) != 2 || partialIndex[0] == nil || partialIndex[1] == nil {
			t.Fatal("rollback changed token index")
		}
		for _, span := range runtime.pending {
			if span.complete || len(span.dropReasons) != 0 {
				t.Fatalf("rollback left changed span: %+v", span)
			}
		}
	}
	bad := side
	bad.Token.ID = "unrecognized"
	second := partial
	second.Reason = "other-policy"
	if err := source.Acknowledge(ctx, []api.AckResult{partial, second, bad}); err == nil {
		t.Fatal("unexpected success for invalid group")
	}
	assertUnchanged()
	checkpoints := &countingCheckpointStore{checkpointStore: source.state, failCommitCall: 1}
	source.state = checkpoints
	if err := source.Acknowledge(ctx, []api.AckResult{partial, side, final}); err == nil {
		t.Fatal("unexpected success for failed checkpoint")
	}
	assertUnchanged()

	if err := source.Acknowledge(ctx, []api.AckResult{partial}); err != nil {
		t.Fatal(err)
	}
	if len(runtime.pending) != 3 || runtime.files[path].committed != int64(len(first)) {
		t.Fatalf("partial commit advanced wrong prefix: pending=%d committed=%d", len(runtime.pending), runtime.files[path].committed)
	}
	if partialIndex[0] != nil || len(runtime.pendingByToken[partial.Token.ID]) != 1 || runtime.pendingByToken[partial.Token.ID][0] != partialIndex[1] {
		t.Fatal("committed prefix not retired from token index")
	}
	if err := source.Acknowledge(ctx, []api.AckResult{partial}); err == nil {
		t.Fatal("partially committed token unexpectedly accepted as fully committed")
	}
	final.Disposition = api.AckIntentionalDrop
	final.Reason = "final-policy"
	if err := source.Acknowledge(ctx, []api.AckResult{final}); err != nil {
		t.Fatal(err)
	}
	if len(runtime.pending) != 3 || runtime.files[path].committed != int64(len(first)) {
		t.Fatal("later ACK crossed an unacknowledged span")
	}
	// Rolling back a later group must restore an already-complete span's
	// original reason set as well as newly completed spans.
	changed := final
	changed.Reason = "uncommitted-policy"
	if err := source.Acknowledge(ctx, []api.AckResult{changed, side, bad}); err == nil {
		t.Fatal("unexpected success for invalid group with prior completion")
	}
	last := runtime.pending[2]
	if !last.complete || len(last.dropReasons) != 1 || last.dropReasons[0] != final.Reason || runtime.pending[0].complete {
		t.Fatal("rollback did not preserve prior completion and drop reason")
	}
	if err := source.Acknowledge(ctx, []api.AckResult{side}); err != nil {
		t.Fatal(err)
	}
	checkpoint, found, err := db.GetFileCheckpoint(ref.ID, path)
	if err != nil || !found || checkpoint.Offset != int64(len(raw)) || len(runtime.pending) != 0 {
		t.Fatalf("final checkpoint=%+v found=%v pending=%d err=%v", checkpoint, found, len(runtime.pending), err)
	}
	if runtime.pendingByToken != nil || partialIndex[1] != nil {
		t.Fatal("committed token index retained source spans")
	}
	for _, result := range []api.AckResult{partial, side, final} {
		if err := source.Acknowledge(ctx, []api.AckResult{result}); err != nil {
			t.Fatalf("fully committed duplicate: %v", err)
		}
	}
	stored, found, err := db.GetSourceStream(ref.ID)
	if err != nil || !found || len(stored.Drops) != 3 || !stored.HadDrops {
		t.Fatalf("committed drop state=%+v found=%v err=%v", stored, found, err)
	}
}
