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

package execd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/auth"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/commandlog"
	"github.com/alibaba/opensandbox/sandswap-adapter/pkg/sandswap"
)

// logPageBytes is the most one logs read returns (execd contract).
const logPageBytes = 16 << 20

// truncationMarker is what the warden appends when a sync exec hits its
// per-stream output cap.
const truncationMarker = "...[output truncated: per-exec cap reached]"

// Deps are the collaborators the handlers need.
type Deps struct {
	Client             *sandswap.Client
	Store              *commandlog.Store
	RecordsDir         string
	SyncExecCap        time.Duration
	ExecMargin         time.Duration
	PollInterval       time.Duration
	MaxBackgroundLease time.Duration
	MaxUploadBytes     int64
	Log                logger.Logger
}

// Handlers serve the execd command and filesystem routes of one sandbox.
type Handlers struct {
	deps *Deps
}

// NewHandlers wires the handlers.
func NewHandlers(deps *Deps) *Handlers { return &Handlers{deps: deps} }

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, ErrorBody{Code: code, Message: message})
}

func newCommandID() string {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Sprintf("cmd-%d", time.Now().UnixNano())
	}
	return "cmd-" + hex.EncodeToString(raw)
}

func (r *RunCommandRequest) validate() *ErrorBody {
	hasCommand, hasArgv := r.Command != "", r.Argv != nil
	if hasCommand == hasArgv {
		return &ErrorBody{Code: CodeInvalidRequest, Message: "exactly one of non-empty command or argv is required"}
	}
	if hasArgv {
		if len(r.Argv) == 0 || r.Argv[0] == "" {
			return &ErrorBody{Code: CodeInvalidRequest, Message: "argv must contain a non-empty executable"}
		}
		for _, arg := range r.Argv {
			if strings.ContainsRune(arg, 0) {
				return &ErrorBody{Code: CodeInvalidRequest, Message: "argv must not contain NUL"}
			}
		}
	}
	if strings.ContainsRune(r.Command, 0) {
		return &ErrorBody{Code: CodeInvalidRequest, Message: "command must not contain NUL"}
	}
	if r.Gid != nil && r.Uid == nil {
		return &ErrorBody{Code: CodeInvalidRequest, Message: "uid is required when gid is provided"}
	}
	if (r.Uid != nil && *r.Uid != 0) || (r.Gid != nil && *r.Gid != 0) {
		return &ErrorBody{Code: CodeNotSupported, Message: "sandswap runs every command as root; uid/gid cannot be changed"}
	}
	if r.TimeoutMs < 0 {
		return &ErrorBody{Code: CodeInvalidRequest, Message: "timeout must not be negative"}
	}
	return nil
}

// RunCommand is POST /command: SSE in both modes, like execd.
func (h *Handlers) RunCommand(w http.ResponseWriter, r *http.Request, sandboxID, sandfsID string) {
	var req RunCommandRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 10<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "error parsing request, MAYBE invalid body format. "+err.Error())
		return
	}
	if problem := req.validate(); problem != nil {
		status := http.StatusBadRequest
		if problem.Code == CodeNotSupported {
			status = http.StatusNotImplemented
		}
		writeError(w, status, problem.Code, "invalid request, validation error "+problem.Message)
		return
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout >= h.deps.MaxBackgroundLease {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest,
			fmt.Sprintf("timeout must stay below the Sandswap background lease cap of %s", h.deps.MaxBackgroundLease))
		return
	}
	script := buildScript(&req, auth.LoadSandboxRecord(h.deps.RecordsDir, sandboxID).Env)
	content := req.Command
	if content == "" {
		content = strings.Join(req.Argv, " ")
	}
	cmdID := newCommandID()
	started := time.Now()

	// Sync exec keeps stdout/stderr apart and reports the real exit code, but
	// Sandswap clamps it to SyncExecCap and truncates each stream. Foreground
	// commands take it, the default untimed one included: execd leaves an
	// omitted timeout unenforced and Sandswap has no unbounded sync exec, so
	// that limit is a documented platform limit (runSync requests the whole
	// cap). Background commands and timeouts beyond the cap are redirected to
	// files instead.
	useRedirect := req.Background || timeout > h.deps.SyncExecCap
	sse := newSSEWriter(w)
	if useRedirect {
		h.runRedirected(w, r, sse, &req, script, cmdID, content, sandfsID, started, timeout)
		return
	}
	h.runSync(r, sse, script, cmdID, content, sandfsID, started, timeout)
}

func (h *Handlers) runSync(r *http.Request, sse *sseWriter, script, cmdID, content, sandfsID string, started time.Time, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(r.Context(), h.deps.SyncExecCap+h.deps.ExecMargin)
	defer cancel()
	cmd := h.deps.Store.Create(cmdID, content, sandfsID, "", started)
	cmd.SetCancel(cancel)
	_ = sse.emitInit(cmdID)
	stop := sse.keepAlive(ctx)

	// An untimed command gets Sandswap's whole sync ceiling rather than the
	// gateway's short default, which would otherwise cut it off at 30 s.
	execTimeout := timeout
	if execTimeout == 0 {
		execTimeout = h.deps.SyncExecCap
	}
	resp, apiErr := h.deps.Client.Execute(ctx, sandswap.ExecuteRequest{
		SandfsID: sandfsID, Code: script, Language: "shell",
		Timeout: int((execTimeout + time.Second - 1) / time.Second),
	})
	// Whether the client gave up must be read before the pinger is silenced:
	// cancel() below makes ctx.Err() non-nil for every path.
	interrupted := ctx.Err() != nil
	// Silence the pinger before the terminal event so the stream closes
	// right after it (cancel first: stop() only returns once ctx is done).
	cancel()
	stop()
	elapsed := time.Since(started)
	recordGatewayTiming(cmd, "sync", resp, apiErr)
	if apiErr != nil {
		var problem *ErrorOutput
		if interrupted {
			// A sync exec has no handle to kill: interrupting only detaches the
			// adapter; Sandswap runs the process to completion or to its timeout.
			code := -1
			msg := "command interrupted; the process keeps running on the Sandswap side until it finishes or times out"
			problem = &ErrorOutput{EName: "CommandExecError", EValue: msg, Traceback: []string{msg}, ExitCode: &code}
		} else {
			problem = terminalError(apiErr)
		}
		h.finish(cmd, nil, problem.EValue)
		_ = sse.emitError(problem)
		return
	}
	cmd.Log.Append([]byte(resp.Stdout))
	_ = sse.emitText(EventStdout, resp.Stdout)
	cmd.Log.Append([]byte(resp.Stderr))
	_ = sse.emitText(EventStderr, resp.Stderr)
	if strings.Contains(resp.Stdout, truncationMarker) || strings.Contains(resp.Stderr, truncationMarker) {
		warning := "\n[sandswap-adapter] output was truncated by the Sandswap per-exec output cap\n"
		cmd.Log.Append([]byte(warning))
		_ = sse.emitText(EventStderr, warning)
	}
	if resp.Status == "timed_out" {
		code := -1
		h.finish(cmd, nil, "timeout")
		_ = sse.emitError(&ErrorOutput{EName: "CommandTimeout", EValue: fmtCommandTimeout(timeout),
			Traceback: []string{"the command exceeded its timeout and was killed"}, ExitCode: &code})
		return
	}
	if resp.ExitCode != 0 {
		code := resp.ExitCode
		msg := fmt.Sprintf("command exited with code %d", code)
		h.finish(cmd, &code, msg)
		_ = sse.emitError(&ErrorOutput{EName: "CommandExecError", EValue: msg, Traceback: []string{msg}, ExitCode: &code})
		return
	}
	h.finish(cmd, intPtr(0), "")
	_ = sse.emitComplete(elapsed, intPtr(0))
}

func (h *Handlers) runRedirected(w http.ResponseWriter, r *http.Request, sse *sseWriter, req *RunCommandRequest, script, cmdID, content, sandfsID string, started time.Time, timeout time.Duration) {
	// A background command outlives its response, so it must not ride the
	// request context (net/http cancels that once the handler returns).
	parent := r.Context()
	if req.Background {
		parent = context.WithoutCancel(parent)
	}
	ctx, cancel := context.WithCancel(parent)
	lease := int((timeout + h.deps.ExecMargin + time.Second - 1) / time.Second)
	if lease == 0 || lease > int(h.deps.MaxBackgroundLease/time.Second) {
		lease = int(h.deps.MaxBackgroundLease / time.Second)
	}
	resp, apiErr := h.deps.Client.Execute(ctx, sandswap.ExecuteRequest{
		SandfsID: sandfsID, Code: redirectScript(script, cmdID), Language: "shell",
		Background: true, LeaseDuration: lease,
	})
	if apiErr != nil {
		cancel()
		writeJSON(w, apiErr.Status, ErrorBody{Code: CodeRuntimeError, Message: apiErr.Error()})
		return
	}
	cmd := h.deps.Store.Create(cmdID, content, sandfsID, resp.ExecID, started)
	cmd.SetCancel(cancel)
	recordGatewayTiming(cmd, "redirect", resp, nil)
	emit := func(stream string, chunk []byte) {
		cmd.Log.Append(chunk)
		_ = sse.emitText(stream, string(chunk))
	}
	if req.Background {
		// Startup acknowledgement; the SDK stops reading at this event.
		_ = sse.emitInit(cmdID)
		_ = sse.emitComplete(0, nil)
		go h.followAndFinish(ctx, cmd, sandfsID, timeout, func(_ string, chunk []byte) { cmd.Log.Append(chunk) })
		return
	}
	defer cancel()
	_ = sse.emitInit(cmdID)
	stop := sse.keepAlive(ctx)
	outcome := h.follow(ctx, cmd, sandfsID, timeout, emit)
	// Terminal events come after the pinger is silent, so the stream closes
	// right after them.
	cancel()
	stop()
	h.finishWithOutcome(cmd, outcome, timeout, time.Since(started), func(ev *ErrorOutput) error {
		return sse.emitError(ev)
	}, func(elapsed time.Duration, code *int) error {
		return sse.emitComplete(elapsed, code)
	})
}

// follow polls the redirected output files until the exit status lands, the
// deadline passes, the exec disappears or ctx is cancelled.
func (h *Handlers) follow(ctx context.Context, cmd *commandlog.Command, sandfsID string, timeout time.Duration, emit func(stream string, chunk []byte)) runOutcome {
	dir := commandDataDir + "/" + cmd.ID
	offsets := map[string]int64{EventStdout: 0, EventStderr: 0}
	var deadline time.Time
	if timeout > 0 {
		deadline = cmd.StartedAt.Add(timeout)
	}
	// Commands on this path are long tasks by declaration (background mode,
	// or a timeout beyond the sync ceiling), so they are polled at the fixed
	// PollInterval: the loop checks once right after the start and then every
	// interval, a few file reads per check.
	statusEvery := int(time.Second / h.deps.PollInterval)
	if statusEvery < 1 {
		statusEvery = 1
	}
	for tick := 0; ; tick++ {
		cmd.UpdateTiming(func(t *commandlog.Timing) { t.Polls = tick + 1 })
		// An interrupt cancels ctx; classify it before any API error the
		// cancelled context produces on the way out.
		if ctx.Err() != nil {
			h.abandon(sandfsID, cmd.ExecID, dir)
			return runOutcome{interrupted: true}
		}
		if rc, err := h.deps.Client.ReadFile(ctx, sandfsID, dir+"/rc", 0, 64); err == nil && len(rc) > 0 {
			h.drain(ctx, sandfsID, dir, offsets, emit)
			code, convErr := strconv.Atoi(strings.TrimSpace(string(rc)))
			if convErr != nil {
				msg := "unreadable exit status: " + string(rc)
				return runOutcome{err: &ErrorOutput{EName: CodeRuntimeError, EValue: msg, Traceback: []string{msg}}}
			}
			h.releaseExec(ctx, sandfsID, cmd.ExecID)
			h.cleanupOutput(ctx, sandfsID, dir)
			return runOutcome{exitCode: &code}
		} else if err != nil && !isFileMissing(err) {
			if ctx.Err() != nil {
				h.abandon(sandfsID, cmd.ExecID, dir)
				return runOutcome{interrupted: true}
			}
			return runOutcome{err: terminalError(err)}
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			h.killExec(sandfsID, cmd.ExecID)
			h.cleanupOutput(ctx, sandfsID, dir)
			return runOutcome{timeout: true}
		}
		h.drain(ctx, sandfsID, dir, offsets, emit)
		if tick%statusEvery == 0 {
			status, err := h.deps.Client.ExecStatus(ctx, sandfsID, cmd.ExecID)
			if err == nil && status.Status != "running" {
				// The VM dropped the exec (lease expiry, node loss) before rc landed.
				h.drain(ctx, sandfsID, dir, offsets, emit)
				h.cleanupOutput(ctx, sandfsID, dir)
				msg := fmt.Sprintf("background exec %s before reporting an exit status", status.Status)
				return runOutcome{err: &ErrorOutput{EName: CodeRuntimeError, EValue: msg, Traceback: []string{msg}}}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(h.deps.PollInterval):
		}
	}
}

func (h *Handlers) followAndFinish(ctx context.Context, cmd *commandlog.Command, sandfsID string, timeout time.Duration, emit func(string, []byte)) {
	outcome := h.follow(ctx, cmd, sandfsID, timeout, emit)
	h.finishWithOutcome(cmd, outcome, timeout, time.Since(cmd.StartedAt), func(*ErrorOutput) error { return nil },
		func(time.Duration, *int) error { return nil })
}

func (h *Handlers) finishWithOutcome(cmd *commandlog.Command, outcome runOutcome, timeout time.Duration, elapsed time.Duration,
	emitError func(*ErrorOutput) error, emitComplete func(time.Duration, *int) error) {
	switch {
	case outcome.err != nil:
		h.finish(cmd, nil, outcome.err.EValue)
		_ = emitError(outcome.err)
	case outcome.interrupted:
		code := -1
		msg := "command interrupted"
		h.finish(cmd, nil, msg)
		_ = emitError(&ErrorOutput{EName: "CommandExecError", EValue: msg, Traceback: []string{msg}, ExitCode: &code})
	case outcome.timeout:
		code := -1
		h.finish(cmd, nil, "timeout")
		_ = emitError(&ErrorOutput{EName: "CommandTimeout", EValue: fmtCommandTimeout(timeout),
			Traceback: []string{"the command exceeded its timeout and was killed"}, ExitCode: &code})
	default:
		if *outcome.exitCode != 0 {
			code := *outcome.exitCode
			msg := fmt.Sprintf("command exited with code %d", code)
			h.finish(cmd, &code, msg)
			_ = emitError(&ErrorOutput{EName: "CommandExecError", EValue: msg, Traceback: []string{msg}, ExitCode: &code})
			return
		}
		h.finish(cmd, intPtr(0), "")
		_ = emitComplete(elapsed, intPtr(0))
	}
}

// finish records the terminal state with the adapter-visible total and logs
// the breakdown, so every command leaves one line saying where time went.
func (h *Handlers) finish(cmd *commandlog.Command, exitCode *int, errMsg string) {
	cmd.UpdateTiming(func(t *commandlog.Timing) {
		if t.TotalMS == 0 {
			t.TotalMS = float64(time.Since(cmd.StartedAt).Microseconds()) / 1000
		}
	})
	// Finish is idempotent; only the caller that flipped the state logs.
	if !cmd.Finish(exitCode, errMsg) {
		return
	}
	exit := "none"
	if exitCode != nil {
		exit = strconv.Itoa(*exitCode)
	}
	h.deps.Log.Infof("command finished: sandbox=%s command=%s exit=%s %s", cmd.SandfsID, cmd.ID, exit, cmd.TimingSnapshot())
}

// recordGatewayTiming copies Sandswap's own breakdown of an exec call onto
// the command; resp is nil when the call failed.
func recordGatewayTiming(cmd *commandlog.Command, strategy string, resp *sandswap.ExecuteResponse, callErr *sandswap.APIError) {
	cmd.UpdateTiming(func(t *commandlog.Timing) { t.Strategy = strategy })
	if resp == nil {
		if callErr != nil {
			attempts := callErr.Attempts
			cmd.UpdateTiming(func(t *commandlog.Timing) { t.Attempts = attempts })
		}
		return
	}
	ms := func(ns uint64) float64 { return float64(ns) / 1e6 }
	lease, attempts := resp.Lease, resp.Attempts
	execMS, sandlotMS, gatewayMS := ms(resp.ExecDurationNS), ms(resp.SandlotDurationN), ms(resp.GatewayDurationN)
	roundTripMS := float64(resp.RoundTrip.Microseconds()) / 1000
	cmd.UpdateTiming(func(t *commandlog.Timing) {
		t.Lease, t.Attempts = lease, attempts
		t.ExecMS, t.SandlotMS, t.GatewayMS, t.RoundTripMS = execMS, sandlotMS, gatewayMS, roundTripMS
	})
}

// TimingHeader carries the breakdown on status and log responses.
const TimingHeader = "X-Sandswap-Timing"

type runOutcome struct {
	exitCode    *int
	timeout     bool
	interrupted bool
	err         *ErrorOutput
}

// drain reads whatever is new in both streams since the last pass.
func (h *Handlers) drain(ctx context.Context, sandfsID, dir string, offsets map[string]int64, emit func(string, []byte)) {
	for _, stream := range []string{EventStdout, EventStderr} {
		for i := 0; i < 64; i++ {
			chunk, err := h.deps.Client.ReadFile(ctx, sandfsID, dir+"/"+stream, offsets[stream], 0)
			if err != nil || len(chunk) == 0 {
				break
			}
			offsets[stream] += int64(len(chunk))
			emit(stream, chunk)
		}
	}
}

// releaseExec polls the status endpoint until Sandswap marks the exec done,
// which is what hands the VM back to the pool.
func (h *Handlers) releaseExec(ctx context.Context, sandfsID, execID string) {
	if execID == "" {
		return
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		status, err := h.deps.Client.ExecStatus(ctx, sandfsID, execID)
		if err != nil || status.Status != "running" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// abandon tears down a command nobody waits for anymore: kill the exec and
// remove its parked output.
func (h *Handlers) abandon(sandfsID, execID, dir string) {
	h.killExec(sandfsID, execID)
	h.cleanupOutput(context.Background(), sandfsID, dir)
}

func (h *Handlers) killExec(sandfsID, execID string) {
	if execID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = h.deps.Client.ExecKill(ctx, sandfsID, execID)
}

// cleanupOutput removes a finished command's files, then the shared parent
// directories when no other command uses them, so a sandbox workspace keeps
// only what the user put there.
func (h *Handlers) cleanupOutput(ctx context.Context, sandfsID, dir string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := h.deps.Client.File(cleanupCtx, sandswap.FileRequest{SandfsID: sandfsID, Action: "remove", Path: dir, Recursive: true}); err != nil && !isFileMissing(err) {
		h.deps.Log.Warnf("cleanup of %s failed: %v", dir, err)
		return
	}
	for _, parent := range []string{commandDataDir, path.Dir(commandDataDir)} {
		resp, err := h.deps.Client.File(cleanupCtx, sandswap.FileRequest{SandfsID: sandfsID, Action: "list_dir", Path: parent})
		if err != nil {
			h.deps.Log.Warnf("listing %s failed: %v", parent, err)
			return
		}
		if len(entriesOf(resp)) > 0 {
			return // another command is still using the directory
		}
		if _, err := h.deps.Client.File(cleanupCtx, sandswap.FileRequest{SandfsID: sandfsID, Action: "remove", Path: parent}); err != nil {
			h.deps.Log.Warnf("cleanup of %s failed: %v", parent, err)
			return
		}
	}
}

func entriesOf(resp *sandswap.FileResponse) []sandswap.FileEntry {
	entries, _ := resp.FileEntries()
	return entries
}

func isFileMissing(err *sandswap.APIError) bool {
	if err.Status != http.StatusBadRequest {
		return false
	}
	msg := strings.ToLower(err.Message)
	// The warden names the failing syscall first: "file_stat: stat x: No such
	// file or directory", "file_read: open x", "file_remove: path does not
	// exist: x". A read of a path that is not there yet is how the rc poll
	// learns a command is still running, so it must classify as missing.
	return strings.HasPrefix(msg, "file_read: open ") ||
		strings.Contains(msg, "no such file") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "does not exist")
}

// terminalError maps a gateway failure to the execd error event.
func terminalError(err *sandswap.APIError) *ErrorOutput {
	name := CodeRuntimeError
	switch {
	case err.IsNotFound():
		name = "SandboxNotFound"
	case err.Status == http.StatusServiceUnavailable:
		name = CodeServiceUnavail
	case err.Status == http.StatusConflict:
		name = "SandboxNotActive"
	}
	return &ErrorOutput{EName: name, EValue: err.Error(), Traceback: []string{err.Error()}}
}

// Interrupt is DELETE /command?id=.
func (h *Handlers) Interrupt(w http.ResponseWriter, r *http.Request, sandfsID string) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, CodeMissingQuery, "missing command execution id")
		return
	}
	cmd := h.deps.Store.Get(id)
	if cmd == nil || cmd.SandfsID != sandfsID {
		writeError(w, http.StatusNotFound, CodeInvalidRequest, "command not found: "+id)
		return
	}
	running, _, _, _, _ := cmd.State()
	if running {
		if cmd.ExecID != "" {
			h.killExec(sandfsID, cmd.ExecID)
		}
		cmd.Cancel()
		h.finish(cmd, nil, "command interrupted")
	}
	w.WriteHeader(http.StatusOK)
}

// CommandStatus is GET /command/status/{id}.
func (h *Handlers) CommandStatus(w http.ResponseWriter, r *http.Request, sandfsID, id string) {
	cmd := h.deps.Store.Get(id)
	if cmd == nil || cmd.SandfsID != sandfsID {
		writeError(w, http.StatusNotFound, CodeInvalidRequest, "command not found: "+id)
		return
	}
	running, exitCode, errMsg, startedAt, finishedAt := cmd.State()
	w.Header().Set(TimingHeader, cmd.TimingSnapshot().String())
	resp := CommandStatusResponse{ID: id, Content: cmd.Content, Running: running, ExitCode: exitCode,
		Error: errMsg, StartedAt: startedAt.UTC().Format(time.RFC3339)}
	if finishedAt != nil {
		resp.FinishedAt = ptr(finishedAt.UTC().Format(time.RFC3339))
	}
	writeJSON(w, http.StatusOK, resp)
}

// CommandLogs is GET /command/{id}/logs?cursor=.
func (h *Handlers) CommandLogs(w http.ResponseWriter, r *http.Request, sandfsID, id string) {
	cmd := h.deps.Store.Get(id)
	if cmd == nil || cmd.SandfsID != sandfsID {
		writeError(w, http.StatusNotFound, CodeInvalidRequest, "command not found: "+id)
		return
	}
	cursor, err := sandswap.ParseCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
		return
	}
	chunk, next := cmd.Log.Read(cursor, logPageBytes)
	w.Header().Set(TailCursorHeader, strconv.FormatInt(next, 10))
	w.Header().Set(TimingHeader, cmd.TimingSnapshot().String())
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(chunk)
}

func ptr[T any](v T) *T { return &v }
