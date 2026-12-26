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
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/internal/recordcost"
)

func newTestAssembler(maxLineBytes int, timeout time.Duration) *assembler {
	return newAssembler(maxLineBytes, timeout, nil)
}

func consumeOne(t *testing.T, a *assembler, line criLine, span sourceSpan, now time.Time) *assembled {
	t.Helper()
	records := a.consume(line, span, now)
	switch len(records) {
	case 0:
		return nil
	case 1:
		return &records[0]
	default:
		t.Fatalf("consume returned %d records, want <= 1", len(records))
		return nil
	}
}

func TestMaxLineBudgetCoversTruncatedBodyCapacity(t *testing.T) {
	const maxLineBytes = 1 << 20
	now := time.Now()
	line := criLine{Timestamp: now, Stream: "stdout", Body: []byte(strings.Repeat("x", maxLineBytes+1))}
	record := consumeOne(t, newTestAssembler(maxLineBytes, time.Second), line, sourceSpan{}, now)
	if cap(record.body) != len(record.body) {
		t.Fatalf("body len=%d cap=%d, want exact preallocation", len(record.body), cap(record.body))
	}
	cost := recordcost.Delivery(&api.Delivery{Record: api.Record{Body: record.body}})
	if budget := recordcost.ContainerLogBytes(maxLineBytes, "/var/log/pods", "node-1", "prod-a"); cost > budget {
		t.Fatalf("body len=%d cap=%d costs %d, maximum-line budget=%d", len(record.body), cap(record.body), cost, budget)
	}
}

func TestParseAndAssembleCRI(t *testing.T) {
	now := time.Now()
	assembler := newTestAssembler(1024, time.Second)
	first, err := parseCRILine([]byte("2026-07-23T10:00:01.000000000Z stdout P hello \n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := consumeOne(t, assembler, first, sourceSpan{FileID: "f", Path: "0.log", EndOffset: 10}, now); got != nil {
		t.Fatalf("partial emitted early: %+v", got)
	}
	last, err := parseCRILine([]byte("2026-07-23T10:00:01.000000005Z stdout F world\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := consumeOne(t, assembler, last, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 10, EndOffset: 20}, now)
	if got == nil || string(got.body) != "hello world" || got.stream != "stdout" || got.spans[len(got.spans)-1].EndOffset != 20 {
		t.Fatalf("unexpected assembled record: %+v", got)
	}
}

func TestPartialAssemblerSeparatesContainerRestarts(t *testing.T) {
	now := time.Now()
	assembler := newTestAssembler(1024, time.Second)
	partialZero, err := parseCRILine([]byte("2026-07-23T10:00:00Z stdout P zero-"))
	if err != nil {
		t.Fatal(err)
	}
	partialOne, err := parseCRILine([]byte("2026-07-23T10:00:01Z stdout P one-"))
	if err != nil {
		t.Fatal(err)
	}
	final, err := parseCRILine([]byte("2026-07-23T10:00:02Z stdout F done"))
	if err != nil {
		t.Fatal(err)
	}
	if record := consumeOne(t, assembler, partialZero, sourceSpan{FileID: "zero-rotated", Path: "0.log.20260723", EndOffset: 10, restart: "0"}, now); record != nil {
		t.Fatalf("restart zero partial emitted early: %+v", record)
	}
	if record := consumeOne(t, assembler, partialOne, sourceSpan{FileID: "one", Path: "1.log", EndOffset: 10, restart: "1"}, now); record != nil {
		t.Fatalf("restart one partial emitted early: %+v", record)
	}
	if got := consumeOne(t, assembler, final, sourceSpan{FileID: "one", Path: "1.log", StartOffset: 10, EndOffset: 20, restart: "1"}, now); got == nil || string(got.body) != "one-done" {
		t.Fatalf("restart one record=%+v", got)
	}
	if got := consumeOne(t, assembler, final, sourceSpan{FileID: "zero-base", Path: "0.log", StartOffset: 10, EndOffset: 20, restart: "0"}, now); got == nil || string(got.body) != "zero-done" {
		t.Fatalf("restart zero record=%+v", got)
	}
}

func TestPartialAssemblerSeparatesGapRepairEpoch(t *testing.T) {
	now := time.Now()
	assembler := newTestAssembler(1024, time.Second)
	partial := criLine{Timestamp: now, Stream: "stdout", Partial: true, Body: []byte("original-")}
	if record := consumeOne(t, assembler, partial, sourceSpan{FileID: "file", Path: "0.log", EndOffset: 10}, now); record != nil {
		t.Fatalf("original partial emitted early: %+v", record)
	}
	repaired := criLine{Timestamp: now, Stream: "stdout", Partial: true, Body: []byte("repaired-")}
	repairSpan := sourceSpan{FileID: "file", Path: "0.log", EndOffset: 10, RepairGapID: "gap"}
	if record := consumeOne(t, assembler, repaired, repairSpan, now); record != nil {
		t.Fatalf("repair partial emitted early: %+v", record)
	}
	final := criLine{Timestamp: now, Stream: "stdout", Body: []byte("done")}
	repairSpan.StartOffset = 10
	repairSpan.EndOffset = 20
	record := consumeOne(t, assembler, final, repairSpan, now)
	if record == nil || string(record.body) != "repaired-done" || len(record.spans) != 1 || record.spans[0].RepairGapID != "gap" {
		t.Fatalf("repair record=%+v", record)
	}
	remaining := assembler.finish()
	if len(remaining) != 1 || string(remaining[0].body) != "original-[opensandbox: incomplete-partial]" {
		t.Fatalf("original partials=%+v", remaining)
	}
}

func TestParseCRIAcceptsExtendedTags(t *testing.T) {
	line, err := parseCRILine([]byte("2026-07-23T10:00:01Z stdout F:runtime-attribute hello\n"))
	if err != nil || line.Partial || string(line.Body) != "hello" {
		t.Fatalf("line=%+v err=%v", line, err)
	}
}

func TestPartialTimeout(t *testing.T) {
	now := time.Now()
	assembler := newTestAssembler(1024, time.Second)
	line, err := parseCRILine([]byte("2026-07-23T10:00:01Z stderr P partial\n"))
	if err != nil {
		t.Fatal(err)
	}
	consumeOne(t, assembler, line, sourceSpan{FileID: "f", Path: "0.log", EndOffset: 7}, now)
	got := assembler.expired(now.Add(2 * time.Second))
	if len(got) != 1 || string(got[0].body) != "partial[opensandbox: partial-timeout]" {
		t.Fatalf("unexpected timeout output: %+v", got)
	}
	continued, err := parseCRILine([]byte("2026-07-23T10:00:02Z stderr F rest\n"))
	if err != nil {
		t.Fatal(err)
	}
	record := consumeOne(t, assembler, continued, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 7, EndOffset: 14}, now.Add(3*time.Second))
	if record == nil || string(record.body) != "[opensandbox: continuation-after-timeout]rest" {
		t.Fatalf("continuation=%+v", record)
	}
}

func TestContinuationMarkersAreBounded(t *testing.T) {
	now := time.Now()
	assembler := newTestAssembler(1024, time.Second)
	line, err := parseCRILine([]byte("2026-07-23T10:00:01Z stdout P partial\n"))
	if err != nil {
		t.Fatal(err)
	}
	for restart := 0; restart < maxContinuationMarkers+32; restart++ {
		consumeOne(t, assembler, line, sourceSpan{FileID: fmt.Sprintf("file-%d", restart), Path: fmt.Sprintf("%d.log", restart), EndOffset: 1, restart: fmt.Sprintf("%d", restart)}, now)
	}
	assembler.expired(now.Add(2 * time.Second))
	if len(assembler.continuation) != maxContinuationMarkers {
		t.Fatalf("continuation markers=%d, want %d", len(assembler.continuation), maxContinuationMarkers)
	}
	oldest := partialKey{restart: "oldest", stream: "stdout"}
	ordered := newTestAssembler(1024, time.Second)
	ordered.setContinuation(oldest, "oldest")
	for index := 0; index < maxContinuationMarkers; index++ {
		ordered.setContinuation(partialKey{restart: fmt.Sprintf("new-%d", index), stream: "stdout"}, "new")
	}
	if _, found := ordered.continuation[oldest]; found {
		t.Fatal("oldest continuation marker was not evicted")
	}
	assembler.finish()
	if len(assembler.continuation) != maxContinuationMarkers {
		t.Fatalf("finish retained %d continuation markers, want %d", len(assembler.continuation), maxContinuationMarkers)
	}
}

func TestPartialAssemblerRetainsContinuationForLateData(t *testing.T) {
	now := time.Now()
	assembler := newTestAssembler(1024, time.Second)
	key := partialKey{restart: "restart", stream: "stdout"}
	assembler.setContinuation(key, "[opensandbox: continuation-after-timeout]")
	if records := assembler.finish(); len(records) != 0 {
		t.Fatalf("finish records=%+v, want none", records)
	}
	line := criLine{Timestamp: now, Stream: "stdout", Body: []byte("late")}
	record := consumeOne(t, assembler, line, sourceSpan{FileID: "file", Path: "0.log", EndOffset: 1, restart: key.restart}, now)
	if record == nil || string(record.body) != "[opensandbox: continuation-after-timeout]late" {
		t.Fatalf("late continuation=%+v", record)
	}
}

func TestPartialAssemblerEmitsInCreationOrder(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct {
		name string
		emit func(*assembler) []assembled
	}{
		{name: "expired", emit: func(a *assembler) []assembled { return a.expired(now.Add(2 * time.Second)) }},
		{name: "finish", emit: func(a *assembler) []assembled { return a.finish() }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assembler := newTestAssembler(1024, time.Second)
			for index, body := range []string{"first", "second", "third"} {
				line := criLine{Timestamp: now.Add(time.Duration(2-index) * time.Second), Stream: "stdout", Partial: true, Body: []byte(body)}
				span := sourceSpan{FileID: body, Path: fmt.Sprintf("%d.log", index), EndOffset: 1, restart: body}
				if record := consumeOne(t, assembler, line, span, now); record != nil {
					t.Fatalf("partial %q emitted early: %+v", body, record)
				}
			}
			records := tt.emit(assembler)
			if len(records) != 3 {
				t.Fatalf("records=%d, want 3", len(records))
			}
			for index, want := range []string{"first", "second", "third"} {
				if got := string(records[index].body); !strings.HasPrefix(got, want) {
					t.Fatalf("record %d body=%q, want prefix %q", index, got, want)
				}
			}
		})
	}
}

func TestTruncationProducesDropReason(t *testing.T) {
	line, err := parseCRILine([]byte("2026-07-23T10:00:00Z stdout F abcdef\n"))
	if err != nil {
		t.Fatal(err)
	}
	record := consumeOne(t, newTestAssembler(3, time.Second), line, sourceSpan{FileID: "f", Path: "0.log", EndOffset: 10}, time.Now())
	if record == nil || string(record.body) != "abc[opensandbox: truncated]" || len(record.dropReasons) != 1 || record.dropReasons[0] != "line-truncated" {
		t.Fatalf("record=%+v", record)
	}
}

func TestTruncatedPartialKeepsTerminalMarker(t *testing.T) {
	now := time.Now()
	assembler := newTestAssembler(3, time.Second)
	line, err := parseCRILine([]byte("2026-07-23T10:00:00Z stdout P abcdef\n"))
	if err != nil {
		t.Fatal(err)
	}
	consumeOne(t, assembler, line, sourceSpan{FileID: "f", Path: "0.log", EndOffset: 10}, now)
	records := assembler.expired(now.Add(2 * time.Second))
	if len(records) != 1 || string(records[0].body) != "abc[opensandbox: truncated][opensandbox: partial-timeout]" {
		t.Fatalf("records=%+v", records)
	}
}

func TestSpanLimitIncludesFinalCoveredFragment(t *testing.T) {
	assembler := newTestAssembler(8192, time.Second)
	line, err := parseCRILine([]byte("2026-07-23T10:00:00Z stdout P x\n"))
	if err != nil {
		t.Fatal(err)
	}
	var record *assembled
	for index := 0; index < 4097; index++ {
		record = consumeOne(t, assembler, line, sourceSpan{FileID: "f", Path: "0.log", StartOffset: int64(index), EndOffset: int64(index + 1)}, time.Now())
	}
	if record == nil || len(record.spans) != 1 || record.spans[0].EndOffset != 4097 || len(record.body) < 4097 || record.body[4096] != 'x' {
		t.Fatalf("record body=%d spans=%d", len(record.body), len(record.spans))
	}
	if len(record.dropReasons) != 1 || record.dropReasons[0] != "partial-span-limit" {
		t.Fatalf("4097-fragment limit dropReasons=%v, want [partial-span-limit]", record.dropReasons)
	}
	next := consumeOne(t, assembler, line, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 4097, EndOffset: 4098}, time.Now())
	if next != nil {
		t.Fatalf("continuation emitted early: %+v", next)
	}
	final, err := parseCRILine([]byte("2026-07-23T10:00:00Z stdout F y\n"))
	if err != nil {
		t.Fatal(err)
	}
	next = consumeOne(t, assembler, final, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 4098, EndOffset: 4099}, time.Now())
	if next == nil || string(next.body) != "[opensandbox: continuation-after-span-limit]xy" {
		t.Fatalf("continuation=%+v", next)
	}
}

func TestDiscontiguousPartialHitsSpanCapWhileContiguousCoalesces(t *testing.T) {
	now := time.Now()
	a := newTestAssembler(8192, time.Second)
	part, err := parseCRILine([]byte("2026-07-23T10:00:00Z stdout P x\n"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxPartialSpans; i++ {
		off := int64(i * 10)
		records := a.consume(part, sourceSpan{FileID: "f", Path: "0.log", StartOffset: off, EndOffset: off + 1}, now)
		if len(records) != 0 {
			t.Fatalf("split early at discontiguous span %d: got %d records", i+1, len(records))
		}
	}
	final, err := parseCRILine([]byte("2026-07-23T10:00:00Z stdout F y\n"))
	if err != nil {
		t.Fatal(err)
	}
	off := int64(maxPartialSpans * 10)
	records := a.consume(final, sourceSpan{FileID: "f", Path: "0.log", StartOffset: off, EndOffset: off + 1}, now)
	if len(records) != 2 {
		t.Fatalf("expected 2 records when F arrives at maxPartialSpans, got %d", len(records))
	}
	if len(records[0].spans) != maxPartialSpans || string(records[0].body) != strings.Repeat("x", maxPartialSpans)+markerSpanLimit {
		t.Fatalf("first record spans=%d body=%q", len(records[0].spans), string(records[0].body))
	}
	if len(records[1].spans) != 1 || string(records[1].body) != markerContinuationSpanLimit+"y" {
		t.Fatalf("second record spans=%d body=%q", len(records[1].spans), string(records[1].body))
	}
	if len(records[0].dropReasons) != 0 || len(records[1].dropReasons) != 0 {
		t.Fatalf("untruncated discontiguous split must not record drops: r0=%v r1=%v", records[0].dropReasons, records[1].dropReasons)
	}
}

func TestBudgetCallbackSplitsBeforeOverflowOnPartialAndFinal(t *testing.T) {
	now := time.Now()
	part, err := parseCRILine([]byte("2026-07-23T10:00:00Z stdout P a\n"))
	if err != nil {
		t.Fatal(err)
	}
	final, err := parseCRILine([]byte("2026-07-23T10:00:00Z stdout F b\n"))
	if err != nil {
		t.Fatal(err)
	}
	span1 := sourceSpan{FileID: "f", Path: "0.log", StartOffset: 0, EndOffset: 1}
	span2 := sourceSpan{FileID: "f", Path: "0.log", StartOffset: 10, EndOffset: 11}
	twoSpanLimit := partialTokenWrapperWorstBytes + spanJSONLen(span2, false) + 1 + spanJSONLen(span2, true)
	a := newAssembler(1024, time.Second, func(tokenJSONLen int64, _ string, _ int, _ string) bool {
		return tokenJSONLen <= twoSpanLimit
	})
	if r := a.consume(part, span1, now); len(r) != 0 {
		t.Fatalf("unexpected split on span 1: %+v", r)
	}
	if r := a.consume(part, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 10, EndOffset: 11}, now); len(r) != 0 {
		t.Fatalf("unexpected split on span 2: %+v", r)
	}
	r := a.consume(part, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 20, EndOffset: 21}, now)
	if len(r) != 1 || len(r[0].spans) != 2 || string(r[0].body) != "aa"+markerSpanLimit || len(r[0].dropReasons) != 0 {
		t.Fatalf("partial split=%+v", r)
	}
	if r := a.consume(part, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 30, EndOffset: 31}, now); len(r) != 0 {
		t.Fatalf("unexpected split on new span 2: %+v", r)
	}
	records := a.consume(final, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 40, EndOffset: 41}, now)
	if len(records) != 2 {
		t.Fatalf("expected 2 records on overflowing final span, got %d", len(records))
	}
	if len(records[0].spans) != 2 || string(records[0].body) != markerContinuationSpanLimit+"aa"+markerSpanLimit || len(records[0].dropReasons) != 0 {
		t.Fatalf("first=%+v", records[0])
	}
	if len(records[1].spans) != 1 || string(records[1].body) != markerContinuationSpanLimit+"b" || len(records[1].dropReasons) != 0 {
		t.Fatalf("second=%+v", records[1])
	}

	// Truncated partial split preserves line-truncated without fabricating partial-span-limit.
	trunc := newAssembler(2, time.Second, func(_ int64, _ string, _ int, _ string) bool { return false })
	longPart := criLine{Timestamp: now, Stream: "stdout", Partial: true, Body: []byte("abcd")}
	if got := trunc.consume(longPart, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 0, EndOffset: 4}, now); len(got) != 0 {
		t.Fatalf("unexpected split on first span: %+v", got)
	}
	split := trunc.consume(longPart, sourceSpan{FileID: "f", Path: "0.log", StartOffset: 10, EndOffset: 14}, now)
	if len(split) != 1 || len(split[0].dropReasons) != 1 || split[0].dropReasons[0] != "line-truncated" {
		t.Fatalf("truncated split=%+v, want [line-truncated]", split)
	}
}

func TestSpanJSONLenMatchesJSONMarshal(t *testing.T) {
	s1 := sourceSpan{FileID: "file-1", Path: "/tmp/a&b/0.log", StartOffset: 0, EndOffset: 12, Device: 42, Inode: 999, PrefixHash: "abc123", HashBytes: 64}
	s2 := sourceSpan{FileID: "file-2", Path: "/tmp/<x>\"\\y\u2028/0.log", StartOffset: 100, EndOffset: 123456, Device: math.MaxUint64, Inode: 7, PrefixHash: "deadbeef", HashBytes: 4096, RepairGapID: "gap&1"}
	p := &partial{}
	appendPartialSpan(p, s1)
	appendPartialSpan(p, sourceSpan{FileID: s1.FileID, Path: s1.Path, StartOffset: 12, EndOffset: 987654, Device: s1.Device, Inode: s1.Inode, PrefixHash: s1.PrefixHash, HashBytes: s1.HashBytes})
	appendPartialSpan(p, s2)
	spansOnly, err := json.Marshal(p.spans)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.spansJSONBytes, int64(len(spansOnly)-2); got != want {
		t.Fatalf("incremental spansJSONBytes=%d, want %d (json=%s)", got, want, spansOnly)
	}
	worstPartialToken, err := json.Marshal(tokenValue{Spans: p.spans, DropReasons: []string{"partial-span-limit", "line-truncated"}, Revision: math.MaxUint64})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := partialTokenWrapperWorstBytes+p.spansJSONBytes, int64(len(worstPartialToken)); got < want {
		t.Fatalf("partial wrapper estimate %d < actual json len %d", got, want)
	}
	worstFinalToken, err := json.Marshal(tokenValue{Spans: p.spans, DropReasons: []string{"line-truncated"}, Revision: math.MaxUint64})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := finalTokenWrapperWorstBytes+p.spansJSONBytes, int64(len(worstFinalToken)); got < want {
		t.Fatalf("final wrapper estimate %d < actual json len %d", got, want)
	}
}

func TestDiscoverFilesOrdersRotationsBeforeBase(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"1.log", "0.log", "0.log.20260723", "0.log.20260722", "0.log.20260721.gz", "noise"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err := discoverDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"0.log.20260722", "0.log.20260723", "0.log", "1.log"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if filepath.Base(got[i]) != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestFingerprintRejectsInvalidPersistedHashLength(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.log")
	if err := os.WriteFile(path, []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, hashBytes := range []int{-2, maxFingerprintHashBytes + 1} {
		if _, err := fingerprintFile(file, hashBytes); err == nil {
			t.Fatalf("fingerprint accepted hash length %d", hashBytes)
		}
	}
}
