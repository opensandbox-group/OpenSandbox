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
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/internal/recordcost"
)

var errMalformedCRI = errors.New("malformed CRI record")

const (
	maxContinuationMarkers      = 128
	maxPartialFragments         = 4096
	maxPartialSpans             = 64
	markerTruncated             = "[opensandbox: truncated]"
	markerSpanLimit             = "[opensandbox: span-limit]"
	markerPartialTimeout        = "[opensandbox: partial-timeout]"
	markerIncompletePartial     = "[opensandbox: incomplete-partial]"
	markerContinuationSpanLimit = "[opensandbox: continuation-after-span-limit]"
	markerContinuationTimeout   = "[opensandbox: continuation-after-timeout]"
)

type criLine struct {
	Timestamp time.Time
	Stream    string
	Partial   bool
	Body      []byte
}

func parseCRILine(raw []byte) (criLine, error) {
	raw = bytes.TrimSuffix(raw, []byte("\n"))
	first := bytes.IndexByte(raw, ' ')
	if first <= 0 {
		return criLine{}, errMalformedCRI
	}
	secondRel := bytes.IndexByte(raw[first+1:], ' ')
	if secondRel <= 0 {
		return criLine{}, errMalformedCRI
	}
	second := first + 1 + secondRel
	thirdRel := bytes.IndexByte(raw[second+1:], ' ')
	if thirdRel <= 0 {
		return criLine{}, errMalformedCRI
	}
	third := second + 1 + thirdRel
	timestamp, err := time.Parse(time.RFC3339Nano, string(raw[:first]))
	if err != nil {
		return criLine{}, fmt.Errorf("%w: timestamp", errMalformedCRI)
	}
	stream := string(raw[first+1 : second])
	if stream != "stdout" && stream != "stderr" {
		return criLine{}, fmt.Errorf("%w: stream", errMalformedCRI)
	}
	tag := raw[second+1 : third]
	if index := bytes.IndexByte(tag, ':'); index >= 0 {
		tag = tag[:index]
	}
	if len(tag) != 1 || tag[0] != 'F' && tag[0] != 'P' {
		return criLine{}, fmt.Errorf("%w: tag", errMalformedCRI)
	}
	body := append([]byte(nil), raw[third+1:]...)
	return criLine{Timestamp: timestamp, Stream: stream, Partial: tag[0] == 'P', Body: body}, nil
}

const (
	baseSpanJSONBytes             int64 = 104
	partialTokenWrapperWorstBytes int64 = 100
	finalTokenWrapperWorstBytes   int64 = 79
)

type partial struct {
	timestamp      time.Time
	updatedAt      time.Time
	body           []byte
	spans          []sourceSpan
	spansJSONBytes int64
	truncated      bool
	spanLimit      bool
	spanLimitDrop  bool
	fragments      int
	continued      string
	sequence       uint64
}

type spanBudgetFunc func(tokenJSONLen int64, lastPath string, bodyLen int, stream string) bool

type assembler struct {
	maxLineBytes        int
	timeout             time.Duration
	fitsBudget          spanBudgetFunc
	streams             map[partialKey]*partial
	continuation        map[partialKey]continuationMarker
	nextPartialSeq      uint64
	nextContinuationSeq uint64
}

type partialKey struct {
	restart     string
	stream      string
	repairGapID string
}

type continuationMarker struct {
	value    string
	sequence uint64
}

type assembled struct {
	timestamp   time.Time
	stream      string
	body        []byte
	spans       []sourceSpan
	dropReasons []string
}

func newAssembler(maxLineBytes int, timeout time.Duration, fitsBudget spanBudgetFunc) *assembler {
	return &assembler{maxLineBytes: maxLineBytes, timeout: timeout, fitsBudget: fitsBudget, streams: make(map[partialKey]*partial), continuation: make(map[partialKey]continuationMarker)}
}

func intDecimalDigits(v int64) int64 {
	if v == 0 {
		return 1
	}
	var digits int64
	if v < 0 {
		digits = 1
		u := uint64(-(v + 1)) + 1
		return digits + uintDecimalDigits(u)
	}
	return uintDecimalDigits(uint64(v))
}

func uintDecimalDigits(v uint64) int64 {
	if v == 0 {
		return 1
	}
	var digits int64
	for v > 0 {
		digits++
		v /= 10
	}
	return digits
}

func spanJSONLen(span sourceSpan, worstEndOffset bool) int64 {
	endDigits := intDecimalDigits(span.EndOffset)
	if worstEndOffset {
		endDigits = 19
	}
	n := baseSpanJSONBytes +
		recordcost.JSONStringContentLen(span.FileID) +
		recordcost.JSONStringContentLen(span.Path) +
		intDecimalDigits(span.StartOffset) +
		endDigits +
		uintDecimalDigits(span.Device) +
		uintDecimalDigits(span.Inode) +
		recordcost.JSONStringContentLen(span.PrefixHash) +
		intDecimalDigits(int64(span.HashBytes))
	if span.RepairGapID != "" {
		n += 19 + recordcost.JSONStringContentLen(span.RepairGapID)
	}
	return n
}

func appendPartialSpan(current *partial, span sourceSpan) {
	if len(current.spans) > 0 && spansCoalesce(current.spans[len(current.spans)-1], span) {
		last := &current.spans[len(current.spans)-1]
		current.spansJSONBytes += intDecimalDigits(span.EndOffset) - intDecimalDigits(last.EndOffset)
		last.EndOffset = span.EndOffset
		return
	}
	if len(current.spans) > 0 {
		current.spansJSONBytes++
	}
	current.spans = append(current.spans, span)
	current.spansJSONBytes += spanJSONLen(span, false)
}

func (a *assembler) shouldSplitBeforeSpan(current *partial, line criLine, span sourceSpan) bool {
	if current == nil || len(current.spans) == 0 {
		return false
	}
	if spansCoalesce(current.spans[len(current.spans)-1], span) {
		return false
	}
	if len(current.spans) >= maxPartialSpans {
		return true
	}
	if a.fitsBudget == nil {
		return false
	}
	if !line.Partial {
		combined := min(len(current.body)+len(line.Body), a.maxLineBytes)
		bodyLen := len(current.continued) + combined
		if current.truncated || len(current.body)+len(line.Body) > a.maxLineBytes {
			bodyLen += len(markerTruncated)
		}
		tokenJSONLen := finalTokenWrapperWorstBytes + current.spansJSONBytes + 1 + spanJSONLen(span, false)
		return !a.fitsBudget(tokenJSONLen, span.Path, bodyLen, line.Stream)
	}
	tokenJSONLen := partialTokenWrapperWorstBytes + current.spansJSONBytes + 1 + spanJSONLen(span, true)
	return !a.fitsBudget(tokenJSONLen, span.Path, a.maxLineBytes+int(recordcost.ContainerLogMaxMarkerBytes), line.Stream)
}

func (a *assembler) consume(line criLine, span sourceSpan, now time.Time) []assembled {
	key := partialKey{restart: span.restart, stream: line.Stream, repairGapID: span.RepairGapID}
	current := a.streams[key]
	var out []assembled
	if a.shouldSplitBeforeSpan(current, line, span) {
		// Split to protect budgets/state without recording a data loss drop;
		// the continuation marker preserves line lineage.
		current.spanLimit = true
		delete(a.streams, key)
		a.setContinuation(key, markerContinuationSpanLimit)
		body, reasons := finishPartial(current, "")
		out = append(out, assembled{timestamp: current.timestamp, stream: line.Stream, body: body, spans: current.spans, dropReasons: reasons})
		current = nil
	}
	if line.Partial {
		if current == nil {
			a.nextPartialSeq++
			current = &partial{timestamp: line.Timestamp, continued: a.continuation[key].value, sequence: a.nextPartialSeq}
			delete(a.continuation, key)
			a.streams[key] = current
		}
		current.updatedAt = now
		appendPartialSpan(current, span)
		current.fragments++
		before := len(current.body)
		current.body = appendLimited(current.body, line.Body, a.maxLineBytes)
		current.truncated = current.truncated || before+len(line.Body) > len(current.body)
		if current.fragments > maxPartialFragments {
			current.spanLimit = true
			current.spanLimitDrop = true
			delete(a.streams, key)
			a.setContinuation(key, markerContinuationSpanLimit)
			body, reasons := finishPartial(current, "")
			out = append(out, assembled{timestamp: current.timestamp, stream: line.Stream, body: body, spans: current.spans, dropReasons: reasons})
		}
		return out
	}
	if current == nil {
		payload := line.Body
		var reasons []string
		truncatedMarker := ""
		if len(payload) > a.maxLineBytes {
			payload = payload[:a.maxLineBytes]
			truncatedMarker = markerTruncated
			reasons = append(reasons, "line-truncated")
		}
		continuation := a.continuation[key].value
		if continuation != "" {
			delete(a.continuation, key)
		}
		body := assembleBody(continuation, payload, "", truncatedMarker, "")
		out = append(out, assembled{timestamp: line.Timestamp, stream: line.Stream, body: body, spans: []sourceSpan{span}, dropReasons: reasons})
		return out
	}
	delete(a.streams, key)
	before := len(current.body)
	current.body = appendLimited(current.body, line.Body, a.maxLineBytes)
	current.truncated = current.truncated || before+len(line.Body) > len(current.body)
	appendPartialSpan(current, span)
	body, reasons := finishPartial(current, "")
	out = append(out, assembled{timestamp: current.timestamp, stream: line.Stream, body: body, spans: current.spans, dropReasons: reasons})
	return out
}

func assembleBody(prefix string, payload []byte, spanLimit, truncated, terminal string) []byte {
	total := len(prefix) + len(payload) + len(spanLimit) + len(truncated) + len(terminal)
	if total == 0 {
		return nil
	}
	body := make([]byte, 0, total)
	if prefix != "" {
		body = append(body, prefix...)
	}
	body = append(body, payload...)
	if spanLimit != "" {
		body = append(body, spanLimit...)
	}
	if truncated != "" {
		body = append(body, truncated...)
	}
	if terminal != "" {
		body = append(body, terminal...)
	}
	return body
}

func finishPartial(current *partial, terminal string) ([]byte, []string) {
	var reasons []string
	spanLimitMarker := ""
	if current.spanLimit {
		spanLimitMarker = markerSpanLimit
		if current.spanLimitDrop {
			reasons = append(reasons, "partial-span-limit")
		}
	}
	truncatedMarker := ""
	if current.truncated {
		truncatedMarker = markerTruncated
		reasons = append(reasons, "line-truncated")
	}
	return assembleBody(current.continued, current.body, spanLimitMarker, truncatedMarker, terminal), reasons
}

func (a *assembler) earliestExpiry() (time.Time, bool) {
	var earliest time.Time
	for _, current := range a.streams {
		deadline := current.updatedAt.Add(a.timeout)
		if earliest.IsZero() || deadline.Before(earliest) {
			earliest = deadline
		}
	}
	return earliest, !earliest.IsZero()
}

func (a *assembler) expired(now time.Time) []assembled {
	if deadline, ok := a.earliestExpiry(); !ok || now.Before(deadline) {
		return nil
	}
	var out []assembled
	for _, entry := range a.orderedPartials(func(current *partial) bool {
		return now.Sub(current.updatedAt) >= a.timeout
	}) {
		key, current := entry.key, entry.current
		body, reasons := finishPartial(current, markerPartialTimeout)
		out = append(out, assembled{timestamp: current.timestamp, stream: key.stream, body: body, spans: current.spans, dropReasons: reasons})
		delete(a.streams, key)
		a.setContinuation(key, markerContinuationTimeout)
	}
	return out
}

func (a *assembler) finish() []assembled {
	var out []assembled
	for _, entry := range a.orderedPartials(nil) {
		key, current := entry.key, entry.current
		body, reasons := finishPartial(current, markerIncompletePartial)
		out = append(out, assembled{timestamp: current.timestamp, stream: key.stream, body: body, spans: current.spans, dropReasons: reasons})
		delete(a.streams, key)
	}
	return out
}

type partialEntry struct {
	key     partialKey
	current *partial
}

func (a *assembler) orderedPartials(include func(*partial) bool) []partialEntry {
	entries := make([]partialEntry, 0, len(a.streams))
	for key, current := range a.streams {
		if include == nil || include(current) {
			entries = append(entries, partialEntry{key: key, current: current})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].current.sequence < entries[j].current.sequence
	})
	return entries
}

func (a *assembler) setContinuation(key partialKey, value string) {
	if _, exists := a.continuation[key]; !exists && len(a.continuation) >= maxContinuationMarkers {
		var oldest partialKey
		var oldestSequence uint64
		first := true
		for candidate, marker := range a.continuation {
			if first || marker.sequence < oldestSequence {
				oldest = candidate
				oldestSequence = marker.sequence
				first = false
			}
		}
		delete(a.continuation, oldest)
	}
	a.nextContinuationSeq++
	a.continuation[key] = continuationMarker{value: value, sequence: a.nextContinuationSeq}
}

func restartIdentity(path string) string {
	base := filepath.Base(path)
	if match := logNamePattern.FindStringSubmatch(base); match != nil {
		return match[1]
	}
	return path
}

func spansCoalesce(last, span sourceSpan) bool {
	return last.Path == span.Path && last.FileID == span.FileID && last.RepairGapID == span.RepairGapID && last.EndOffset == span.StartOffset && last.fingerprint == span.fingerprint
}

func appendSourceSpan(spans []sourceSpan, span sourceSpan) []sourceSpan {
	if len(spans) > 0 {
		last := &spans[len(spans)-1]
		if spansCoalesce(*last, span) {
			last.EndOffset = span.EndOffset
			return spans
		}
	}
	return append(spans, span)
}

func appendLimited(dst, src []byte, limit int) []byte {
	remaining := limit - len(dst)
	if remaining <= 0 {
		return dst
	}
	if len(src) > remaining {
		src = src[:remaining]
	}
	return append(dst, src...)
}
