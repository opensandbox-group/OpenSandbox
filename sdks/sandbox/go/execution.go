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
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

// OutputMessage represents a single stdout or stderr line from command execution.
type OutputMessage struct {
	Text      string `json:"text"`
	Timestamp int64  `json:"timestamp"`
}

// ExecutionResult represents a result output from code execution.
// Results maps MIME types to their string representations (e.g. "text/plain" → "4").
type ExecutionResult struct {
	// Results holds MIME-type keyed outputs (e.g. "text/plain", "text/html").
	Results   map[string]string `json:"results,omitempty"`
	Timestamp int64             `json:"timestamp"`
}

// Text returns the text/plain result, or empty string if not present.
func (r ExecutionResult) Text() string {
	return r.Results["text/plain"]
}

// ExecutionError represents an error during code/command execution.
type ExecutionError struct {
	Name      string   `json:"name"`
	Value     string   `json:"value"`
	Timestamp int64    `json:"timestamp"`
	Traceback []string `json:"traceback"`
	// ExitCode is the exit status for CommandExecError or CommandTimeout after
	// a command exits non-zero (-1 when terminated by a signal).
	// Nil when the process failed to start, no exit status was observed, or
	// the error is not from a command. Also nil on servers that predate error.exit_code.
	ExitCode *int `json:"exit_code,omitempty"`
}

// ExecutionComplete represents the completion event from the server.
type ExecutionComplete struct {
	Timestamp     int64 `json:"timestamp"`
	ExecutionTime int64 `json:"execution_time"`
	// ExitCode is the successful foreground POST /command process exit status
	// (0), present only on its execution_complete event after the process has
	// exited. Nil for background startup acknowledgements, code execution,
	// other events, and servers that predate execution_complete.exit_code.
	// Non-zero command exits use error.exit_code instead.
	ExitCode *int `json:"exit_code,omitempty"`
}

// ExecutionInit represents the initialization event from the server.
type ExecutionInit struct {
	ID        string `json:"text"`
	Timestamp int64  `json:"timestamp"`
}

// Execution is the structured result of a command or code execution.
type Execution struct {
	// ID is the execution/command identifier from the init event.
	ID string

	// Stdout contains all stdout messages in order.
	Stdout []OutputMessage

	// Stderr contains all stderr messages in order.
	Stderr []OutputMessage

	// Results contains execution results (for code interpreter).
	Results []ExecutionResult

	// ExecutionCount is the kernel's cell execution number in the session (for
	// code interpreter). Nil for commands and when the server reports no count.
	ExecutionCount *int

	// Error is set if the execution failed.
	Error *ExecutionError

	// Complete is set when execution finishes.
	Complete *ExecutionComplete

	// ExitCode is the process exit code. Nil if not available.
	ExitCode *int

	// codeExecution marks a language-backed code execution. Shell command
	// modes keep line-based joining; code output is streamed as fragments.
	codeExecution bool

	// commandOutput scopes the execd long-line split reconstruction to the
	// streams that carry execd's line terminators (foreground commands and
	// bash sessions). Isolated runs strip terminators, so their events must
	// keep the legacy line joining.
	commandOutput commandOutputKind
}

type commandOutputKind uint8

const (
	commandOutputDefault commandOutputKind = iota
	commandOutputCommand
	commandOutputSession
)

// maxCommandLineBytes matches maxScanLineBytes in
// components/execd/pkg/runtime/output_limits.go. execd delivers a longer
// line in pieces instead of buffering it whole.
var maxCommandLineBytes = 16 * 1024 * 1024

const (
	// bashSessionHoldBack matches holdBackMarkerPrefix: a session scanner
	// holds back len(envDumpStartMarker)-1 bytes for a marker that may follow
	// an unterminated piece of a long line.
	bashSessionHoldBack = len("__ENV_DUMP_START__") - 1

	// Each cut can retreat up to three bytes to avoid splitting a UTF-8 rune;
	// a held-back tail can therefore sit up to six bytes below the cut.
	commandCarrySlack = 3
	bashCarrySlack    = 6
)

// commandLineCarry reports how many bytes the previous event held back for
// the following one, and whether execd split one overlong output line across
// the two events instead of ending a line. When ok is false the events are
// separate lines (or cannot be told apart reliably), which keeps the caller's
// line join.
func commandLineCarry(previous, following string, mode commandOutputKind, carry int) (int, bool) {
	if mode == commandOutputDefault || following == "" {
		return 0, false
	}
	limit := maxCommandLineBytes + carry
	held := 0
	slack := commandCarrySlack
	if mode == commandOutputSession {
		held = bashSessionHoldBack
		slack = bashCarrySlack
	}
	// previous is valid UTF-8, so its byte length is its UTF-8 size.
	remaining := limit - len(previous)
	if remaining < held || remaining > held+slack {
		return 0, false
	}
	if strings.ContainsAny(previous, "\r\n") {
		return 0, false
	}
	_, width := utf8.DecodeRuneInString(following)
	if held == 0 {
		// A foreground command cuts only when the next rune did not fit.
		if remaining < width {
			return 0, true
		}
		return 0, false
	}
	// Back over UTF-8 continuation bytes to recover Bash's first cut. A
	// shorter last piece is followed by the stripped ASCII marker. Only the
	// first remaining+1 runes matter (at most 96 bytes), so bounded lookahead
	// avoids converting a whole 16 MiB event.
	prefix := following
	if maxPrefixBytes := 4 * (remaining + 1); len(prefix) > maxPrefixBytes {
		prefix = prefix[:maxPrefixBytes]
	}
	runeEnd := 0
	for runes := 0; runeEnd < len(prefix) && runes <= remaining; runes++ {
		_, size := utf8.DecodeRuneInString(prefix[runeEnd:])
		runeEnd += size
	}
	prefix = prefix[:runeEnd]
	for remaining >= 0 && remaining < len(prefix) && prefix[remaining] >= 0x80 && prefix[remaining] < 0xC0 {
		remaining--
	}
	if remaining >= held && remaining < held+width {
		return remaining, true
	}
	return 0, false
}

// Text returns the combined stdout text. For command output, a newline is
// inserted between two events only when the first ends in neither LF nor CR.
// execd delivers a line longer than 16 MiB in pieces; those pieces are joined
// without a newline so the output stays byte-exact. For a code execution, the
// stdout fragments are concatenated unchanged.
func (e *Execution) Text() string {
	if e.commandOutput == commandOutputDefault {
		var b strings.Builder
		for i, m := range e.Stdout {
			if i > 0 && !e.codeExecution {
				previous := e.Stdout[i-1].Text
				if !strings.HasSuffix(previous, "\n") && !strings.HasSuffix(previous, "\r") {
					b.WriteByte('\n')
				}
			}
			b.WriteString(m.Text)
		}
		return b.String()
	}

	var b strings.Builder
	previous := ""
	hasPrevious := false
	carry := 0
	for _, m := range e.Stdout {
		text := m.Text
		// Legacy execd streams strip line terminators and send an empty event
		// for a blank line. Keep that event as a line boundary instead of
		// dropping the blank line.
		if text == "" {
			if hasPrevious && !e.codeExecution && !strings.HasSuffix(previous, "\n") && !strings.HasSuffix(previous, "\r") {
				b.WriteByte('\n')
			}
			carry = 0
			previous = ""
			hasPrevious = true
			continue
		}
		if hasPrevious && !e.codeExecution && previous == "" {
			// The previous event was a blank line; the next line starts after it.
			b.WriteByte('\n')
			carry = 0
		} else if hasPrevious && !e.codeExecution &&
			previous[len(previous)-1] != '\n' && previous[len(previous)-1] != '\r' &&
			text[0] != '\n' && text[0] != '\r' {
			if next, split := commandLineCarry(previous, text, e.commandOutput, carry); split {
				carry = next
			} else {
				b.WriteByte('\n')
				carry = 0
			}
		} else {
			carry = 0
		}
		b.WriteString(text)
		previous = text
		hasPrevious = true
	}
	return b.String()
}

// ExecutionHandlers provides optional callbacks invoked during streaming execution.
// Return a non-nil error from any handler to abort the stream.
type ExecutionHandlers struct {
	OnInit     func(ExecutionInit) error
	OnStdout   func(OutputMessage) error
	OnStderr   func(OutputMessage) error
	OnResult   func(ExecutionResult) error
	OnComplete func(ExecutionComplete) error
	OnError    func(ExecutionError) error

	// SkipAccumulation, when true, prevents stdout/stderr messages from being
	// accumulated in the Execution struct. Messages are still delivered to handlers.
	// Use for long-running executions to prevent unbounded memory growth.
	SkipAccumulation bool
}

// sseErrorPayload is the nested error object in a ServerStreamEvent.
type sseErrorPayload struct {
	EName     string   `json:"ename,omitempty"`
	EValue    string   `json:"evalue,omitempty"`
	Traceback []string `json:"traceback,omitempty"`
	ExitCode  *int     `json:"exit_code,omitempty"`
}

// sseEvent is the raw JSON structure from execd SSE/NDJSON events.
// Supports both the spec format (nested error/results objects) and the
// legacy flat format (top-level ename/evalue/traceback) for backward compat.
type sseEvent struct {
	Type          string `json:"type"`
	Text          string `json:"text"`
	Timestamp     int64  `json:"timestamp"`
	ExitCode      *int   `json:"exit_code,omitempty"`
	ExecutionTime int64  `json:"execution_time,omitempty"`

	// Cell number carried by execution_count events.
	ExecutionCount *int `json:"execution_count,omitempty"`

	// Nested error object (spec: {"type":"error","error":{...}})
	Error *sseErrorPayload `json:"error,omitempty"`
	// Nested results object (spec: {"type":"result","results":{"text/plain":"..."}}).
	// Values stay raw because rich MIME outputs such as application/json are objects.
	Results map[string]json.RawMessage `json:"results,omitempty"`

	// Flat error fields kept for backward compatibility with older servers
	EName     string   `json:"ename,omitempty"`
	EValue    string   `json:"evalue,omitempty"`
	Traceback []string `json:"traceback,omitempty"`
}

// decodeResults converts a result event's MIME map into ExecutionResult.Results.
// String values are unquoted and other JSON values keep their encoded form.
// execd sends Jupyter's "text/plain" output under "text"; it is also stored as
// "text/plain" so Text() and MIME-keyed lookups work, unless the event already
// carries a "text/plain" value. The "text" entry itself is kept as sent.
func decodeResults(raw map[string]json.RawMessage) map[string]string {
	results := make(map[string]string, len(raw)+1)
	for key, value := range raw {
		var text string
		// Unmarshaling JSON null into a string succeeds without assigning to it.
		if string(value) == "null" || json.Unmarshal(value, &text) != nil {
			text = string(value)
		}
		results[key] = text
	}
	if text, ok := results["text"]; ok {
		if _, hasPlain := results["text/plain"]; !hasPlain {
			results["text/plain"] = text
		}
	}
	return results
}

// processStreamEvent parses a raw StreamEvent into the Execution accumulator
// and invokes the appropriate handler.
func processStreamEvent(exec *Execution, event StreamEvent, handlers *ExecutionHandlers) error {
	data := event.Data
	if data == "" {
		return nil
	}

	var ev sseEvent
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		// Not JSON — treat as raw stdout
		msg := OutputMessage{Text: data}
		if handlers == nil || !handlers.SkipAccumulation {
			exec.Stdout = append(exec.Stdout, msg)
		}
		if handlers != nil && handlers.OnStdout != nil {
			return handlers.OnStdout(msg)
		}
		return nil
	}

	switch ev.Type {
	case "init":
		initEvent := ExecutionInit{ID: ev.Text, Timestamp: ev.Timestamp}
		exec.ID = ev.Text
		if handlers != nil && handlers.OnInit != nil {
			return handlers.OnInit(initEvent)
		}

	case "stdout":
		msg := OutputMessage{Text: ev.Text, Timestamp: ev.Timestamp}
		if handlers == nil || !handlers.SkipAccumulation {
			exec.Stdout = append(exec.Stdout, msg)
		}
		if handlers != nil && handlers.OnStdout != nil {
			return handlers.OnStdout(msg)
		}

	case "stderr":
		msg := OutputMessage{Text: ev.Text, Timestamp: ev.Timestamp}
		if handlers == nil || !handlers.SkipAccumulation {
			exec.Stderr = append(exec.Stderr, msg)
		}
		if handlers != nil && handlers.OnStderr != nil {
			return handlers.OnStderr(msg)
		}

	case "result":
		res := ExecutionResult{Timestamp: ev.Timestamp}
		if ev.Results != nil {
			// Spec format: MIME-keyed map under "results"
			res.Results = decodeResults(ev.Results)
		} else if ev.Text != "" {
			// Legacy flat format: bare "text" field
			res.Results = map[string]string{"text/plain": ev.Text}
		}
		exec.Results = append(exec.Results, res)
		if handlers != nil && handlers.OnResult != nil {
			return handlers.OnResult(res)
		}

	case "error":
		var ename, evalue string
		var traceback []string
		var exitCode *int
		// Prefer nested error object per spec; fall back to flat fields
		if ev.Error != nil {
			ename = ev.Error.EName
			evalue = ev.Error.EValue
			traceback = ev.Error.Traceback
			exitCode = ev.Error.ExitCode
		} else {
			ename = ev.EName
			evalue = ev.EValue
			traceback = ev.Traceback
		}
		execErr := ExecutionError{
			Name:      ename,
			Value:     evalue,
			Timestamp: ev.Timestamp,
			Traceback: traceback,
			ExitCode:  exitCode,
		}
		exec.Error = &execErr
		// Prefer the authoritative error.exit_code; fall back to parsing the
		// error value for servers that predate it.
		if exitCode != nil {
			code := *exitCode
			exec.ExitCode = &code
		} else if code, err := strconv.Atoi(evalue); err == nil {
			exec.ExitCode = &code
		}
		if handlers != nil && handlers.OnError != nil {
			return handlers.OnError(execErr)
		}

	case "execution_count":
		if ev.ExecutionCount != nil {
			exec.ExecutionCount = ev.ExecutionCount
		}

	case "execution_complete":
		complete := ExecutionComplete{
			Timestamp:     ev.Timestamp,
			ExecutionTime: ev.ExecutionTime,
			ExitCode:      ev.ExitCode,
		}
		exec.Complete = &complete
		// Prefer the wire execution_complete.exit_code when present; otherwise
		// infer 0 for a successful foreground completion (older servers omit it).
		if exec.ExitCode == nil {
			if ev.ExitCode != nil {
				code := *ev.ExitCode
				exec.ExitCode = &code
			} else if exec.Error == nil {
				zero := 0
				exec.ExitCode = &zero
			}
		}
		if handlers != nil && handlers.OnComplete != nil {
			return handlers.OnComplete(complete)
		}

	case "ping":
		// Ignore ping events

	default:
		// Unknown event type — treat as stdout
		if ev.Text != "" {
			msg := OutputMessage{Text: ev.Text, Timestamp: ev.Timestamp}
			if handlers == nil || !handlers.SkipAccumulation {
				exec.Stdout = append(exec.Stdout, msg)
			}
			if handlers != nil && handlers.OnStdout != nil {
				return handlers.OnStdout(msg)
			}
		}
	}

	return nil
}
