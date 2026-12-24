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
	"context"
	"io"
	"os"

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

// runHookReported captures the hook's output in files and, once the hook is
// done, copies it to logOut and logErr. A pipe would need os/exec's copying
// goroutine, which the init reaper's wait path never joins.
func runHookReported(parent context.Context, hook Hook, logOut, logErr io.Writer) RunResult {
	stdout, stderr, cleanup, err := captureHookOutput()
	if err != nil {
		// The hook has to run whether or not its output can be captured.
		return reportHook(runHook(parent, hook, logOut, logErr), outputTail{}, outputTail{})
	}
	defer cleanup()

	result := runHook(parent, hook, stdout, stderr)
	return reportHook(result, drainHookOutput(stdout, logOut), drainHookOutput(stderr, logErr))
}

// captureHookOutput creates the files a hook's output is captured in. cleanup
// removes them.
func captureHookOutput() (stdout, stderr *os.File, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "execd-hook-")
	if err != nil {
		return nil, nil, nil, err
	}
	stdout, err = os.CreateTemp(dir, "stdout-")
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, nil, err
	}
	stderr, err = os.CreateTemp(dir, "stderr-")
	if err != nil {
		_ = stdout.Close()
		_ = os.RemoveAll(dir)
		return nil, nil, nil, err
	}
	return stdout, stderr, func() {
		_ = stdout.Close()
		_ = stderr.Close()
		_ = os.RemoveAll(dir)
	}, nil
}

// drainHookOutput copies what the hook wrote to file into log, and returns the
// tail it kept of it.
func drainHookOutput(file *os.File, log io.Writer) outputTail {
	tail := outputTail{limit: maxReportedHookOutput}
	_, _ = file.Seek(0, io.SeekStart)
	_, _ = io.Copy(io.MultiWriter(&tail, log), file)
	return tail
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
