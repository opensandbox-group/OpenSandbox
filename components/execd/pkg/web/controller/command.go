// Copyright 2025 The OpenSandbox Authors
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

package controller

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// maxRequestIDLen caps the X-Request-Id value length. Oversized ids are
// dropped entirely rather than truncated: a truncated id would silently
// diverge from the id the ingress layer logged, and byte-slicing could split
// a multi-byte UTF-8 sequence.
const maxRequestIDLen = 128

// requestIDCharset matches ids composed only of shell- and cmd.exe-safe
// characters (covers UUID-style ids). Anything else is rejected rather than
// sanitized, so the propagated id always matches the caller's id exactly.
var requestIDCharset = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// sanitizeRequestID validates a caller-supplied request id and returns ""
// for anything that must not be propagated (oversized, wrong charset).
func sanitizeRequestID(rid string) string {
	if rid == "" || len(rid) > maxRequestIDLen || !requestIDCharset.MatchString(rid) {
		return ""
	}
	return rid
}

// requestIDFromHeaders extracts the ingress request id from the X-Request-Id
// header. A nil ctx (unit-test construction without a request) yields "".
func requestIDFromHeaders(ctx *gin.Context) string {
	if ctx == nil {
		return ""
	}
	return sanitizeRequestID(ctx.GetHeader("X-Request-Id"))
}

// requestIDFromRequest returns the ingress request id of the current
// request, or "" when the controller has no request context (unit tests).
func requestIDFromRequest(b *basicController) string {
	if b == nil {
		return ""
	}
	return requestIDFromHeaders(b.ctx)
}

// RunCommand executes a shell command and streams the output via SSE.
func (c *CodeInterpretingController) RunCommand() {
	var request model.RunCommandRequest
	if err := c.bindJSON(&request); err != nil {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("error parsing request, MAYBE invalid body format. %v", err),
		)
		return
	}

	err := request.Validate()
	if err != nil {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("invalid request, validation error %v", err),
		)
		return
	}

	ctx, cancel := context.WithCancel(c.ctx.Request.Context())
	tracker := newExecutionTracker(ctx, "run_command")

	runCodeRequest := c.buildExecuteCommandRequest(request)
	runCodeRequest.RequestContext = c.ctx.Request.Context()
	eventsHandler, stopSSE := c.setServerEventsHandler(ctx)

	eventsHandler.OnExecuteComplete = func(executionTime time.Duration) {
		var exitCode *int
		if !request.Background {
			// The foreground runtime invokes this hook only after a successful wait.
			code := 0
			exitCode = &code
		}
		c.writeExecutionComplete(executionTime, exitCode)
	}
	tracker.wrap(&eventsHandler)
	runCodeRequest.Hooks = eventsHandler

	// Cancel the context first (signals the ping goroutine to stop), then
	// wait for it to fully exit before the handler returns. This prevents
	// the ping goroutine from writing to the response after Go's net/http
	// closes the response writer.
	defer func() { cancel(); stopSSE() }()

	// SSE headers are committed lazily on the first event write
	// (see writeSingleEvent), so a synchronous error from Execute below can
	// still be surfaced as a structured JSON error response.
	err = codeRunner.Execute(runCodeRequest)
	if err != nil {
		tracker.record("failure")
		c.respondRunError(runCodeRequest.Hooks, tracker.done, fmt.Sprintf("error running commands %v", err))
		return
	}

	waitForExecutionComplete(ctx, tracker.done)

	// Keep the SSE connection alive briefly so clients can read all
	// buffered events and downstream components (e.g. egress sidecar)
	// have time to synchronise state changes that were triggered
	// during command execution.
	time.Sleep(flag.ApiGracefulShutdownTimeout)
}

func (c *CodeInterpretingController) InterruptCommand() {
	c.interrupt()
}

func (c *CodeInterpretingController) GetCommandStatus() {
	commandID := c.ctx.Param("id")
	if commandID == "" {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, "missing command execution id")
		return
	}

	status, err := codeRunner.GetCommandStatus(commandID)
	if err != nil {
		if errors.Is(err, runtime.ErrCommandNotFound) {
			c.RespondError(http.StatusNotFound, model.ErrorCodeCommandNotFound, err.Error())
			return
		}
		c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
		return
	}

	resp := model.CommandStatusResponse{
		ID:       status.Session,
		Running:  status.Running,
		ExitCode: status.ExitCode,
		Error:    status.Error,
		Content:  status.Content,
	}
	if !status.StartedAt.IsZero() {
		resp.StartedAt = status.StartedAt
	}
	if status.FinishedAt != nil {
		resp.FinishedAt = status.FinishedAt
	}

	c.RespondSuccess(resp)
}

const (
	defaultListCommandsLimit = 50
	maxListCommandsLimit     = 100
)

// ListCommands returns one page of the commands that are running now.
func (c *CodeInterpretingController) ListCommands() {
	limit := defaultListCommandsLimit
	if raw := c.ctx.Query("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > maxListCommandsLimit {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
				fmt.Sprintf("limit must be an integer between 1 and %d", maxListCommandsLimit))
			return
		}
		limit = parsed
	}

	var after *runtime.CommandListPosition
	if raw := c.ctx.Query("cursor"); raw != "" {
		position, err := decodeCommandListCursor(raw)
		if err != nil {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, "invalid cursor")
			return
		}
		after = position
	}

	commands, hasMore := codeRunner.ListRunningCommands(after, limit)
	resp := model.ListCommandsResponse{
		Commands:   make([]model.CommandStatusResponse, 0, len(commands)),
		Pagination: model.CommandListPagination{Limit: limit},
	}
	for _, status := range commands {
		resp.Commands = append(resp.Commands, model.CommandStatusResponse{
			ID:        status.Session,
			Running:   status.Running,
			StartedAt: status.StartedAt,
		})
	}
	if hasMore && len(commands) > 0 {
		last := commands[len(commands)-1]
		resp.Pagination.NextCursor = encodeCommandListCursor(runtime.CommandListPosition{StartedAt: last.StartedAt, ID: last.Session})
	}

	c.RespondSuccess(resp)
}

// encodeCommandListCursor turns a list position into an opaque cursor.
func encodeCommandListCursor(position runtime.CommandListPosition) string {
	raw := strconv.FormatInt(position.StartedAt.UnixNano(), 10) + ":" + position.ID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCommandListCursor(cursor string) (*runtime.CommandListPosition, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, err
	}
	nanos, id, ok := strings.Cut(string(raw), ":")
	if !ok || id == "" {
		return nil, errors.New("malformed cursor")
	}
	startedAt, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil {
		return nil, err
	}
	if startedAt < 0 {
		return nil, errors.New("malformed cursor")
	}
	return &runtime.CommandListPosition{StartedAt: time.Unix(0, startedAt), ID: id}, nil
}

func (c *CodeInterpretingController) GetBackgroundCommandOutput() {
	id := c.ctx.Param("id")
	if id == "" {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeMissingQuery, "missing command execution id")
		return
	}

	var cursor int64
	if raw := c.ctx.Query("cursor"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, "cursor must be an integer")
			return
		}
		cursor = parsed
	}
	if cursor < 0 {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, "cursor cannot be negative")
		return
	}

	output, lastCursor, err := codeRunner.SeekBackgroundCommandOutput(id, cursor)
	if err != nil {
		if errors.Is(err, runtime.ErrCommandNotFound) {
			c.RespondError(http.StatusNotFound, model.ErrorCodeCommandNotFound, err.Error())
			return
		}
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, err.Error())
		return
	}

	c.ctx.Header("EXECD-COMMANDS-TAIL-CURSOR", strconv.FormatInt(lastCursor, 10))
	c.ctx.Data(http.StatusOK, "text/plain; charset=utf-8", output)
}

func (c *CodeInterpretingController) buildExecuteCommandRequest(request model.RunCommandRequest) *runtime.ExecuteCodeRequest {
	timeout := time.Duration(request.TimeoutMs) * time.Millisecond
	if request.Background {
		return &runtime.ExecuteCodeRequest{
			Language:           runtime.BackgroundCommand,
			Code:               request.Command,
			Argv:               request.Argv,
			Cwd:                request.Cwd,
			Timeout:            timeout,
			Gid:                request.Gid,
			Uid:                request.Uid,
			Envs:               request.Envs,
			RequestID:          requestIDFromRequest(c.basicController),
			CancelOnDisconnect: false,
		}
	} else {
		return &runtime.ExecuteCodeRequest{
			Language:           runtime.Command,
			Code:               request.Command,
			Argv:               request.Argv,
			Cwd:                request.Cwd,
			Timeout:            timeout,
			Gid:                request.Gid,
			Uid:                request.Uid,
			Envs:               request.Envs,
			RequestID:          requestIDFromRequest(c.basicController),
			CancelOnDisconnect: request.CancelOnDisconnect,
		}
	}
}
