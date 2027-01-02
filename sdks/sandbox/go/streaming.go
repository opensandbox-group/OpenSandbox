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

package opensandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
)

var (
	errEmptySSEStream = errors.New("opensandbox: empty sse stream")
	// errSSERead wraps a failure to read the stream once it has started.
	errSSERead = errors.New("opensandbox: sse read")
)

// StreamEvent represents a single Server-Sent Event received from the server.
type StreamEvent struct {
	// Event is the event type (e.g. "stdout", "stderr", "result").
	// Empty string means no explicit event type was set.
	Event string

	// Data is the event payload. Multiple data lines are joined with newlines.
	Data string

	// ID is the optional event identifier sent by the server.
	ID string
}

// EventHandler is a callback invoked for each SSE event received from the
// server. Return a non-nil error to stop processing the stream.
type EventHandler func(event StreamEvent) error

// streamSSE reads Server-Sent Events from resp and calls handler for each
// complete event. It respects ctx cancellation and closes resp.Body on return.
func streamSSE(ctx context.Context, resp *http.Response, handler EventHandler) error {
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Split(splitSSELines(scanner.Err))
	// Do not cap the line length: execd writes each stdout/stderr line of a
	// command as one event line of unbounded size, and the event is kept in
	// memory by the handler anyway. The buffer starts at 64KiB and grows.
	scanner.Buffer(make([]byte, 64*1024), math.MaxInt)

	var current StreamEvent
	var dataLines []string
	eventCount := 0
	firstLine := true

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if !scanner.Scan() {
			// A failed read does not complete the pending event. In particular,
			// a terminal callback must not hide the original transport failure.
			if err := scanner.Err(); err != nil {
				return fmt.Errorf("%w: %w", errSSERead, err)
			}
			// Normal EOF retains the legacy pending-event dispatch behavior.
			if len(dataLines) > 0 {
				current.Data = strings.Join(dataLines, "\n")
				if err := handler(current); err != nil {
					return err
				}
				eventCount++
			}
			if eventCount == 0 {
				return errEmptySSEStream
			}
			return nil
		}

		line := scanner.Text()
		if firstLine {
			// SSE permits one UTF-8 BOM at the start of the response. Scanner
			// assembles the line even when the BOM spans multiple body reads.
			line = strings.TrimPrefix(line, "\ufeff")
			firstLine = false
		}

		// Empty line signals end of an event block.
		if line == "" {
			if len(dataLines) > 0 {
				current.Data = strings.Join(dataLines, "\n")
				if err := handler(current); err != nil {
					return err
				}
				eventCount++
			}
			// Reset for next event.
			current = StreamEvent{}
			dataLines = nil
			continue
		}

		// Comment lines (starting with ':') are ignored per SSE spec.
		if strings.HasPrefix(line, ":") {
			continue
		}

		// NDJSON support: if a line starts with '{', treat it as a raw JSON
		// event. The execd server writes raw JSON blobs instead of standard
		// SSE "data:" prefixed lines. Dispatch each one immediately: command
		// streams follow it with a blank line, but /metrics/watch writes one
		// object per line with no blank line, so waiting would never dispatch.
		if strings.HasPrefix(line, "{") {
			event := current
			event.Data = line
			// Extract "type" field to populate Event so downstream handlers
			// that switch on event.Event work consistently for NDJSON streams.
			var probe struct{ Type string }
			if json.Unmarshal([]byte(line), &probe) == nil && probe.Type != "" {
				event.Event = probe.Type
			}
			if err := handler(event); err != nil {
				return err
			}
			eventCount++
			current = StreamEvent{}
			continue
		}

		// Parse "field: value" or "field:value".
		field, value, _ := strings.Cut(line, ":")
		// Per SSE spec, if there is a space after the colon, remove it.
		value = strings.TrimPrefix(value, " ")

		switch field {
		case "data":
			dataLines = append(dataLines, value)
		case "event":
			current.Event = value
		case "id":
			current.ID = value
		}
	}
}

// splitSSELines recognizes LF, CRLF, and CR as required by the SSE format.
// Dispatch a line as soon as CR arrives; waiting for a possible LF would stall
// a complete event when the server keeps the stream open without more data.
func splitSSELines(readErr func() error) bufio.SplitFunc {
	skipLF := false
	scanned := 0
	return func(data []byte, atEOF bool) (advance int, token []byte, err error) {
		start := 0
		if skipLF && len(data) > 0 {
			skipLF = false
			if data[0] == '\n' {
				start = 1
			}
		}
		// Scanner retains the unfinished line across reads. Only scan the
		// newly appended bytes, excluding any LF consumed after a CR.
		for i := start + scanned; i < len(data); i++ {
			switch data[i] {
			case '\r', '\n':
				scanned = 0
				skipLF = data[i] == '\r'
				return i + 1, data[start:i], nil
			}
		}
		// Scanner sets atEOF for read errors too. Only a clean EOF can
		// terminate a line without a delimiter.
		if atEOF && len(data) > start && readErr() == nil {
			scanned = 0
			return len(data), data[start:], nil
		}
		scanned = len(data) - start
		return start, nil, nil
	}
}
