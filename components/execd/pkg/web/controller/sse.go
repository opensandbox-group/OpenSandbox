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
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/internal/safego"
	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/telemetry"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

const defaultSSEWriteTimeout = 30 * time.Second

var sseHeaders = map[string]string{
	"Content-Type":      "text/event-stream",
	"Cache-Control":     "no-cache",
	"Connection":        "keep-alive",
	"X-Accel-Buffering": "no",
}

// ssePingInterval is the SSE keepalive period; it must stay well below
// gateway idle timeouts so silent commands cannot get the stream reaped.
var ssePingInterval = 3 * time.Second

// sseWriteTimeout bounds each individual SSE write+flush so an unreading TCP
// peer whose socket buffers fill up cannot block command output tailers,
// keepalive pings, or handler teardown indefinitely while still permitting
// multi-hour silent streams whose keepalive writes make progress.
var sseWriteTimeout = defaultSSEWriteTimeout

func effectiveSSEWriteTimeout() time.Duration {
	if sseWriteTimeout > 0 {
		return sseWriteTimeout
	}
	return defaultSSEWriteTimeout
}

func (c *basicController) sseBrokenDone() <-chan struct{} {
	c.sseBrokenMu.Lock()
	defer c.sseBrokenMu.Unlock()
	if c.sseBrokenCh == nil {
		c.sseBrokenCh = make(chan struct{})
	}
	if c.sseWriteBroken.Load() && !c.sseBrokenClosed {
		c.sseBrokenClosed = true
		close(c.sseBrokenCh)
	}
	return c.sseBrokenCh
}

func (c *basicController) markSSEWriteBroken() {
	if c.sseWriteBroken.CompareAndSwap(false, true) {
		c.sseBrokenMu.Lock()
		if c.sseBrokenCh == nil {
			c.sseBrokenCh = make(chan struct{})
		}
		if !c.sseBrokenClosed {
			c.sseBrokenClosed = true
			close(c.sseBrokenCh)
		}
		c.sseBrokenMu.Unlock()
	}
	// Keep an expired write deadline on the underlying connection so net/http's
	// final chunked-trailer flush on handler exit aborts immediately instead of
	// blocking again on the full TCP send window.
	_ = c.setSSEWriteDeadline(time.Now())
}

func (c *basicController) setSSEWriteDeadline(deadline time.Time) error {
	if c == nil || c.ctx == nil || c.ctx.Writer == nil {
		return nil
	}
	err := http.NewResponseController(c.ctx.Writer).SetWriteDeadline(deadline)
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

func (c *basicController) finishSSEResponse() {
	if c == nil || c.ctx == nil || c.ctx.Writer == nil {
		return
	}
	c.chunkWriter.Lock()
	defer c.chunkWriter.Unlock()
	if !c.ctx.Writer.Written() {
		return
	}
	if c.sseWriteBroken.Load() {
		_ = c.setSSEWriteDeadline(time.Now())
		return
	}
	_ = c.setSSEWriteDeadline(time.Now().Add(effectiveSSEWriteTimeout()))
}

func flushSSEResponse(w gin.ResponseWriter) error {
	if w == nil {
		return nil
	}
	w.WriteHeaderNow()
	type rwUnwrapper interface {
		Unwrap() http.ResponseWriter
	}
	type flushErrWriter interface {
		FlushError() error
	}
	for rw := http.ResponseWriter(w); rw != nil; {
		if fe, ok := rw.(flushErrWriter); ok {
			return fe.FlushError()
		}
		u, ok := rw.(rwUnwrapper)
		if !ok {
			break
		}
		rw = u.Unwrap()
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	return nil
}

func isFatalSSEWriteError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// setupSSEResponse is idempotent: once headers are committed, subsequent calls
// no-op. Callers that need the headers up front (e.g. long-running streaming
// endpoints with no early-error path) can call it explicitly. Endpoints that
// may fail synchronously before any event fires should leave header commit to
// the lazy path inside writeSingleEvent so pre-execution errors can return a
// proper JSON body instead of a half-formed text/event-stream response.
func (c *basicController) setupSSEResponse() {
	c.sseSetupOnce.Do(func() {
		for key, value := range sseHeaders {
			c.ctx.Writer.Header().Set(key, value)
		}
		if err := c.setSSEWriteDeadline(time.Now().Add(effectiveSSEWriteTimeout())); err != nil {
			log.ErrorWithCommandID(c.commandID, "sse: setup write deadline: %v", err)
			if isFatalSSEWriteError(err) {
				c.markSSEWriteBroken()
			}
			return
		}
		if err := flushSSEResponse(c.ctx.Writer); err != nil {
			log.ErrorWithCommandID(c.commandID, "sse: setup flush: %v", err)
			if isFatalSSEWriteError(err) {
				c.markSSEWriteBroken()
			}
			return
		}
		_ = c.setSSEWriteDeadline(time.Time{})
	})
}

// streamStarted reports whether the response has been committed. It takes the
// event write lock because the ping goroutine may be writing concurrently.
func (c *basicController) streamStarted() bool {
	c.chunkWriter.Lock()
	defer c.chunkWriter.Unlock()
	return c.ctx.Writer.Written()
}

// setServerEventsHandler adapts runtime callbacks to SSE events.
//
// It returns the hooks and a cleanup function. The cleanup function blocks
// until the background ping goroutine has fully stopped. Callers MUST invoke
// the cleanup function before their handler returns so that no goroutine
// races against the response-writer close that Go's net/http performs once
// the handler exits.
//
// Typical usage:
//
//	hooks, stopSSE := c.setServerEventsHandler(ctx)
//	defer func() { cancel(); stopSSE() }()
func (c *CodeInterpretingController) setServerEventsHandler(ctx context.Context) (runtime.ExecuteResultHook, func()) {
	var pingWg sync.WaitGroup

	hooks := runtime.ExecuteResultHook{
		OnCommandAllocated: func(commandID string) { c.commandID = commandID },
		OnExecuteInit: func(session string) {
			if c.sseWriteBroken.Load() {
				return
			}
			event := model.ServerStreamEvent{
				Type:      model.StreamEventTypeInit,
				Text:      session,
				Timestamp: time.Now().UnixMilli(),
			}
			payload := event.ToJSON()
			c.writeSingleEvent("OnExecuteInit", payload, true, event.Summary())
			if c.sseWriteBroken.Load() {
				return
			}

			pingWg.Add(1)
			safego.Go(func() {
				defer pingWg.Done()
				c.ping(ctx)
			})
		},
		OnExecuteResult: func(result map[string]any, count int) {
			c.writeExecuteResultEvents(result, count)
		},
		OnExecuteComplete: func(executionTime time.Duration) {
			c.writeExecutionComplete(executionTime, nil)
		},
		OnExecuteError: func(err *execute.ErrorOutput) {
			if err == nil || c.sseWriteBroken.Load() {
				return
			}

			event := sseLegacyCompatEvent(model.ServerStreamEvent{
				Type:      model.StreamEventTypeError,
				Error:     err,
				Timestamp: time.Now().UnixMilli(),
			})
			payload := event.ToJSON()
			c.writeSingleEvent("OnExecuteError", payload, true, event.Summary())
		},
		OnExecuteStatus: func(status string) {
			if c.sseWriteBroken.Load() {
				return
			}
			event := model.ServerStreamEvent{
				Type:      model.StreamEventTypeStatus,
				Text:      status,
				Timestamp: time.Now().UnixMilli(),
			}
			payload := event.ToJSON()
			c.writeSingleEvent("OnExecuteStatus", payload, true, event.Summary())
		},
		OnExecuteStdout: func(text string) {
			if text == "" || c.sseWriteBroken.Load() {
				return
			}

			event := model.ServerStreamEvent{
				Type:      model.StreamEventTypeStdout,
				Text:      text,
				Timestamp: time.Now().UnixMilli(),
			}
			payload := event.ToJSON()
			c.writeSingleEvent("OnExecuteStdout", payload, false, event.Summary())
		},
		OnExecuteStderr: func(text string) {
			if text == "" || c.sseWriteBroken.Load() {
				return
			}

			event := model.ServerStreamEvent{
				Type:      model.StreamEventTypeStderr,
				Text:      text,
				Timestamp: time.Now().UnixMilli(),
			}
			payload := event.ToJSON()
			c.writeSingleEvent("OnExecuteStderr", payload, false, event.Summary())
		},
	}

	stopSSE := func() {
		pingWg.Wait()
		c.finishSSEResponse()
	}

	return hooks, stopSSE
}

// executionTracker follows one streamed execution: it records the execution
// duration metric once and closes done when the terminal SSE event (complete
// or error) has been written. Handlers wait on done only as a safety check
// and return as soon as it closes, to avoid fixed tail latency.
type executionTracker struct {
	ctx        context.Context
	operation  string
	start      time.Time
	recordOnce sync.Once
	doneOnce   sync.Once
	done       chan struct{}
}

func newExecutionTracker(ctx context.Context, operation string) *executionTracker {
	return &executionTracker{ctx: ctx, operation: operation, start: time.Now(), done: make(chan struct{})}
}

// record reports the execution duration with result; only the first call counts.
func (t *executionTracker) record(result string) {
	t.recordOnce.Do(func() {
		telemetry.RecordExecutionDuration(t.ctx, t.operation, result, float64(time.Since(t.start))/float64(time.Millisecond))
	})
}

// wrap makes the terminal hooks record the result and close done after they
// write their event. Install any replacement hook before calling it.
func (t *executionTracker) wrap(hooks *runtime.ExecuteResultHook) {
	finish := func(result string) {
		t.record(result)
		t.doneOnce.Do(func() { close(t.done) })
	}
	complete, fail := hooks.OnExecuteComplete, hooks.OnExecuteError
	hooks.OnExecuteComplete = func(executionTime time.Duration) {
		complete(executionTime)
		finish("success")
	}
	hooks.OnExecuteError = func(err *execute.ErrorOutput) {
		fail(err)
		finish("failure")
	}
}

// respondRunError reports an error returned by a run. Before any event has
// been written it is a JSON error response. After that the status is already
// committed, so it is sent as an SSE error event through hooks instead, unless
// the run has already ended (ended is closed) with its own complete or error
// event.
func (c *CodeInterpretingController) respondRunError(hooks runtime.ExecuteResultHook, ended <-chan struct{}, message string) {
	if !c.streamStarted() {
		c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, message)
		return
	}
	select {
	case <-ended:
		return
	default:
	}
	hooks.OnExecuteError(&execute.ErrorOutput{
		EName:     "RuntimeError",
		EValue:    message,
		Traceback: []string{message},
	})
}

// sseLegacyCompatEvent drops the exit_code field (top level and inside the
// error payload) when --sse-legacy-compat is enabled. SDKs whose EventNode
// schema predates the field treat unknown keys as a compatibility hazard, and
// successful foreground commands carry no information in exit_code anyway
// (it is a constant 0; failures are reported via the error event). Newer SDKs
// infer 0 from a complete event without exit_code, so this is lossless for
// successful commands.
func sseLegacyCompatEvent(event model.ServerStreamEvent) model.ServerStreamEvent {
	if !flag.SseLegacyCompat {
		return event
	}
	event.ExitCode = nil
	if event.Error != nil {
		shallowCopy := *event.Error
		shallowCopy.ExitCode = nil
		event.Error = &shallowCopy
	}
	return event
}

func (c *CodeInterpretingController) writeExecuteResultEvents(result map[string]any, count int) {
	if c.sseWriteBroken.Load() {
		return
	}
	var mutated map[string]any
	if len(result) > 0 {
		mutated = make(map[string]any, len(result))
		for k, v := range result {
			if k == "text/plain" {
				mutated["text"] = v
			} else {
				mutated[k] = v
			}
		}
	}

	if count > 0 {
		event := model.ServerStreamEvent{
			Type:           model.StreamEventTypeCount,
			ExecutionCount: count,
			Timestamp:      time.Now().UnixMilli(),
		}
		c.writeSingleEvent("OnExecuteResult", event.ToJSON(), true, event.Summary())
	}
	if len(mutated) > 0 && !c.sseWriteBroken.Load() {
		event := model.ServerStreamEvent{
			Type:      model.StreamEventTypeResult,
			Results:   mutated,
			Timestamp: time.Now().UnixMilli(),
		}
		c.writeSingleEvent("OnExecuteResult", event.ToJSON(), true, event.Summary())
	}
}

func (c *CodeInterpretingController) writeExecutionComplete(executionTime time.Duration, exitCode *int) {
	if c.sseWriteBroken.Load() {
		return
	}
	event := sseLegacyCompatEvent(model.ServerStreamEvent{
		Type:          model.StreamEventTypeComplete,
		ExecutionTime: executionTime.Milliseconds(),
		ExitCode:      exitCode,
		Timestamp:     time.Now().UnixMilli(),
	})
	c.writeSingleEvent("OnExecuteComplete", event.ToJSON(), true, event.Summary())
}

func (c *basicController) writeSSEPayloadWithDeadline(payload []byte) error {
	if err := c.setSSEWriteDeadline(time.Now().Add(effectiveSSEWriteTimeout())); err != nil {
		if isFatalSSEWriteError(err) {
			c.markSSEWriteBroken()
		}
		return err
	}
	n, err := c.ctx.Writer.Write(payload)
	if err == nil && n != len(payload) {
		err = io.ErrShortWrite
	}
	if flushErr := flushSSEResponse(c.ctx.Writer); err == nil && flushErr != nil {
		err = flushErr
	}
	if err != nil {
		if isFatalSSEWriteError(err) {
			c.markSSEWriteBroken()
		} else {
			_ = c.setSSEWriteDeadline(time.Time{})
		}
		return err
	}
	_ = c.setSSEWriteDeadline(time.Time{})
	return nil
}

func (c *basicController) writeSingleEvent(handler string, data []byte, verbose bool, summary string) {
	if c == nil || c.ctx == nil || c.ctx.Writer == nil {
		return
	}
	if c.sseWriteBroken.Load() {
		return
	}

	select {
	case <-c.ctx.Request.Context().Done():
		log.ErrorWithCommandID(c.commandID, "sse: %s client disconnected", handler)
		return
	default:
	}

	c.chunkWriter.Lock()
	defer c.chunkWriter.Unlock()
	if c.sseWriteBroken.Load() {
		return
	}
	// Lazily commit SSE response headers on the first event. This lets the
	// surrounding handler return a proper JSON error via RespondError if the
	// runtime fails synchronously before any event fires.
	c.setupSSEResponse()
	if c.sseWriteBroken.Load() {
		return
	}

	payload := append(data, '\n', '\n')
	if err := c.writeSSEPayloadWithDeadline(payload); err != nil {
		log.ErrorWithCommandID(c.commandID, "sse: %s write %s: %v", handler, summary, err)
	} else if verbose {
		log.InfoWithCommandID(c.commandID, "sse: %s write %s", handler, summary)
	}
}

// ping periodically keeps the SSE connection alive until ctx ends or an SSE
// write fails fatally.
func (c *basicController) ping(ctx context.Context) {
	brokenCh := c.sseBrokenDone()
	sendPing := func() {
		if c.ctx == nil || c.ctx.Writer == nil || c.sseWriteBroken.Load() {
			return
		}
		event := model.ServerStreamEvent{
			Type:      model.StreamEventTypePing,
			Text:      "pong",
			Timestamp: time.Now().UnixMilli(),
		}
		payload := event.ToJSON()
		c.writeSingleEvent("Ping", payload, false, event.Summary())
	}

	select {
	case <-ctx.Done():
		return
	case <-brokenCh:
		return
	default:
	}
	sendPing()

	interval := ssePingInterval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-brokenCh:
			return
		case <-ticker.C:
			sendPing()
		}
	}
}
