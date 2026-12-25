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

package lifecycle

import (
	"bytes"
	"context"
	"io"
	"os"
	"sync"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/log"
)

// Events that POST /v1/lifecycle/run serves.
const (
	EventPrePause   = "prePause"
	EventPostResume = "postResume"
)

// Reasons reported together with Executed=false.
const (
	ReasonNotConfigured = "not_configured"
	ReasonHookTimeout   = "hook_timeout"
)

// maxReportedHookOutput bounds the stdout and the stderr a run reports.
const maxReportedHookOutput = 4 * 1024

// RunResult is the POST /v1/lifecycle/run response.
type RunResult struct {
	// Executed is false only when there was nothing to run or the run timed out.
	// A hook that ran and failed, or could not be started, is Executed with its
	// outcome in the other fields.
	Executed bool   `json:"executed"`
	Reason   string `json:"reason,omitempty"`
	// ExitCode is nil when the run has none: the command could not be started or
	// was killed.
	ExitCode   *int   `json:"exitCode,omitempty"`
	Error      string `json:"error,omitempty"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	DurationMs int64  `json:"durationMs"`
}

// Triggerable reports whether POST /v1/lifecycle/run serves event.
func Triggerable(event string) bool {
	return event == EventPrePause || event == EventPostResume
}

// HookFor returns the hook configured for a triggerable event, and whether
// there is one.
func (c *Config) HookFor(event string) (Hook, bool) {
	if c == nil || !Triggerable(event) {
		return Hook{}, false
	}
	var hook *Hook
	if event == EventPrePause {
		hook = c.PrePause
	} else {
		hook = c.PostResume
	}
	if hook == nil {
		return Hook{}, false
	}
	return *hook, true
}

// RunHookReported runs a hook that the server triggered and reports its
// outcome with the tail of its output. Like the hooks execd runs on its own,
// it writes to execd's stdout and stderr.
func RunHookReported(parent context.Context, hook Hook) RunResult {
	return runHookReported(parent, hook, os.Stdout, os.Stderr)
}

// runHookReported streams what the hook writes to logOut and logErr and keeps
// a tail of each for the response. The hook writes to the ends of a pipe,
// which are files: os/exec starts no copying goroutine of its own, which the
// init reaper would never join.
func runHookReported(parent context.Context, hook Hook, logOut, logErr *os.File) RunResult {
	stdout := newHookOutput(logOut)
	stderr := newHookOutput(logErr)

	result := runHook(parent, hook, stdout.sink(), stderr.sink())
	return reportHook(result, stdout.finish(), stderr.finish())
}

// hookOutputDrainGrace bounds the wait for a hook's output once its process is
// gone, for a descendant it started that keeps the pipe open.
const hookOutputDrainGrace = time.Second

// hookOutput is one output stream of a reported hook. A reader copies what the
// hook writes to log and keeps a tail. It ends when the last writer closes the
// pipe: what a process the hook left behind writes keeps going to the log
// until that process exits, and is stored nowhere.
type hookOutput struct {
	log       *os.File
	pipeWrite *os.File
	pipeRead  *os.File
	done      chan struct{}
	mu        sync.Mutex
	tail      outputTail
}

func newHookOutput(log *os.File) *hookOutput {
	read, write, err := os.Pipe()
	if err != nil {
		// Without a pipe the stream goes straight to the log, uncaptured.
		return &hookOutput{log: log, pipeWrite: log}
	}
	o := &hookOutput{
		log:       log,
		pipeWrite: write,
		pipeRead:  read,
		done:      make(chan struct{}),
		tail:      outputTail{limit: maxReportedHookOutput},
	}
	go o.copy()
	return o
}

// sink is the hook's end of the stream.
func (o *hookOutput) sink() *os.File {
	return o.pipeWrite
}

func (o *hookOutput) copy() {
	defer close(o.done)
	defer o.pipeRead.Close()
	_, _ = io.Copy(funcWriter(o.write), o.pipeRead)
}

// write keeps the tail of the stream, then copies to the log. The log is
// written without the lock: a stream that stops draining blocks here, and
// finish must still be able to read the tail.
func (o *hookOutput) write(p []byte) (int, error) {
	o.mu.Lock()
	_, _ = o.tail.Write(p)
	o.mu.Unlock()
	return o.log.Write(p)
}

// finish returns the tail once the hook's process is gone. It gives up the
// hook's end of the pipe: when every writer has closed it, the reader has
// copied all of the output.
func (o *hookOutput) finish() outputTail {
	if o.pipeRead == nil {
		return outputTail{}
	}
	_ = o.pipeWrite.Close()
	select {
	case <-o.done:
	case <-time.After(hookOutputDrainGrace):
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return outputTail{limit: o.tail.limit, buf: bytes.Clone(o.tail.buf)}
}

type funcWriter func([]byte) (int, error)

func (f funcWriter) Write(p []byte) (int, error) {
	return f(p)
}

// reportHook turns the outcome of a run into its response.
func reportHook(result Result, stdout, stderr outputTail) RunResult {
	reported := RunResult{
		Executed:   true,
		DurationMs: result.Duration.Milliseconds(),
		Stdout:     string(stdout.buf),
		Stderr:     string(stderr.buf),
	}
	if result.TimedOut {
		reported.Executed = false
		reported.Reason = ReasonHookTimeout
	}
	if result.ExitCode >= 0 {
		reported.ExitCode = &result.ExitCode
	}
	if result.ExitCode < 0 && result.Err != nil {
		reported.Error = result.Err.Error()
	}
	return reported
}

// outputTail keeps the last limit bytes written to it.
type outputTail struct {
	limit int
	buf   []byte
}

func (t *outputTail) Write(p []byte) (int, error) {
	if len(p) >= t.limit {
		t.buf = append(t.buf[:0], p[len(p)-t.limit:]...)
		return len(p), nil
	}
	excess := len(t.buf) + len(p) - t.limit
	if excess > 0 {
		t.buf = append(t.buf[:0], t.buf[excess:]...)
	}
	t.buf = append(t.buf, p...)
	return len(p), nil
}

// RunPreTerminate runs the preTerminate hook when the sandbox is terminated
// (OSEP-0020 R3) and logs its outcome. Termination is best effort (R4): the
// result never decides how the sandbox exits, so there is nothing to return.
// The run is bounded by the hook's own timeout.
func RunPreTerminate(hook Hook) {
	log.Info("lifecycle: preTerminate hook started")
	result := RunHook(context.Background(), hook)
	switch {
	case result.TimedOut:
		log.Warn("lifecycle: preTerminate hook timed out after %s", hook.timeout())
	case result.ExitCode == 0:
		log.Info("lifecycle: preTerminate hook completed duration=%dms", result.Duration.Milliseconds())
	default:
		log.Warn("lifecycle: preTerminate hook failed exit_code=%d duration=%dms: %v",
			result.ExitCode, result.Duration.Milliseconds(), result.Err)
	}
}
