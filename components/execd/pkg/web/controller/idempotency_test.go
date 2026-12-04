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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func useIdempotencyTestRunner(t *testing.T, runner codeExecutionRunner) {
	t.Helper()
	previousRunner, previousTimeout := codeRunner, flag.ApiGracefulShutdownTimeout
	codeRunner = runner
	flag.ApiGracefulShutdownTimeout = 0
	t.Cleanup(func() { codeRunner = previousRunner; flag.ApiGracefulShutdownTimeout = previousTimeout })
}

// backgroundAppendBody returns a background command request that appends one
// line to path, so a test can count how many processes ran.
func backgroundAppendBody(t *testing.T, path string) []byte {
	t.Helper()
	command := "echo x >> '" + path + "'"
	if goruntime.GOOS == "windows" {
		command = `echo x>>"` + path + `"`
	}
	body, err := json.Marshal(map[string]any{"command": command, "background": true})
	require.NoError(t, err)
	return body
}

func postCommand(body []byte, idempotencyKeys ...string) *httptest.ResponseRecorder {
	ctx, w := newTestContext(http.MethodPost, "/command", body)
	for _, key := range idempotencyKeys {
		ctx.Request.Header.Add(model.IdempotencyKeyHeader, key)
	}
	NewCodeInterpretingController(ctx).RunCommand()
	return w
}

func sseEvents(t *testing.T, body string) []model.ServerStreamEvent {
	t.Helper()
	var events []model.ServerStreamEvent
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var event model.ServerStreamEvent
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		if event.Type != model.StreamEventTypePing {
			events = append(events, event)
		}
	}
	return events
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) model.ErrorCode {
	t.Helper()
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
	return resp.Code
}

func appendedLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	require.NoError(t, err)
	return len(strings.Fields(string(data)))
}

func TestRunCommandIdempotencyKeyReplaysBackgroundCommand(t *testing.T) {
	runner := runtime.NewController("", "")
	useIdempotencyTestRunner(t, runner)
	counter := filepath.Join(t.TempDir(), "count.txt")
	body := backgroundAppendBody(t, counter)

	first := postCommand(body, "retry-1")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.Empty(t, first.Header().Get(model.IdempotencyKeyReplayedHeader))
	firstEvents := sseEvents(t, first.Body.String())
	require.Len(t, firstEvents, 2, first.Body.String())
	require.Equal(t, model.StreamEventTypeInit, firstEvents[0].Type)
	require.Equal(t, model.StreamEventTypeComplete, firstEvents[1].Type)
	commandID := firstEvents[0].Text

	require.Eventually(t, func() bool {
		status, err := runner.GetCommandStatus(commandID)
		return err == nil && !status.Running
	}, 10*time.Second, 20*time.Millisecond)

	replay := postCommand(body, "retry-1")
	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	require.Equal(t, "true", replay.Header().Get(model.IdempotencyKeyReplayedHeader))
	replayEvents := sseEvents(t, replay.Body.String())
	require.Len(t, replayEvents, 2, replay.Body.String())
	require.Equal(t, model.StreamEventTypeInit, replayEvents[0].Type)
	require.Equal(t, commandID, replayEvents[0].Text)
	require.Equal(t, model.StreamEventTypeComplete, replayEvents[1].Type)
	require.Nil(t, replayEvents[1].ExitCode, "background completion carries no exit code")

	require.Equal(t, 1, appendedLines(t, counter), "the replay must not start a second process")
}

func TestRunCommandIdempotencyKeyRejectsDifferentRequest(t *testing.T) {
	useIdempotencyTestRunner(t, runtime.NewController("", ""))
	dir := t.TempDir()

	first := postCommand(backgroundAppendBody(t, filepath.Join(dir, "a.txt")), "retry-1")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())

	other := filepath.Join(dir, "b.txt")
	w := postCommand(backgroundAppendBody(t, other), "retry-1")
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	require.Equal(t, model.ErrorCodeIdempotencyKeyMismatch, errorCode(t, w))
	require.Equal(t, 0, appendedLines(t, other))
}

func TestRunCommandIdempotencyKeyInProgressReturnsConflict(t *testing.T) {
	useIdempotencyTestRunner(t, &fakeCodeRunner{execute: func(*runtime.ExecuteCodeRequest) error {
		return runtime.ErrIdempotencyKeyInProgress
	}})

	w := postCommand([]byte(`{"command":"echo hi","background":true}`), "retry-1")
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Equal(t, model.ErrorCodeIdempotencyKeyInProgress, errorCode(t, w))
}

func TestRunCommandIdempotencyKeyForwardsKeyAndFingerprint(t *testing.T) {
	var got *runtime.ExecuteCodeRequest
	useIdempotencyTestRunner(t, &fakeCodeRunner{execute: func(request *runtime.ExecuteCodeRequest) error {
		got = request
		request.Hooks.OnExecuteInit("cmd-1")
		request.Hooks.OnExecuteComplete(time.Millisecond)
		return nil
	}})

	w := postCommand([]byte(`{"command":"echo hi","background":true}`), "retry-1")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotNil(t, got)
	require.Equal(t, "retry-1", got.IdempotencyKey)
	want := model.RunCommandRequest{Command: "echo hi", Background: true}
	require.Equal(t, want.IdempotencyFingerprint(), got.IdempotencyFingerprint)
}

func TestRunCommandIdempotencyKeyRejectedBeforeExecution(t *testing.T) {
	useIdempotencyTestRunner(t, &fakeCodeRunner{execute: func(*runtime.ExecuteCodeRequest) error {
		t.Error("an invalid request must not reach the runtime")
		return nil
	}})

	for _, tc := range []struct {
		name string
		body string
		keys []string
		code model.ErrorCode
	}{
		{name: "foreground", body: `{"command":"echo hi"}`, keys: []string{"retry-1"}, code: model.ErrorCodeNotSupported},
		{name: "empty", body: `{"command":"echo hi","background":true}`, keys: []string{""}, code: model.ErrorCodeInvalidRequest},
		{name: "too_long", body: `{"command":"echo hi","background":true}`, keys: []string{strings.Repeat("k", model.MaxIdempotencyKeyLength+1)}, code: model.ErrorCodeInvalidRequest},
		{name: "control_character", body: `{"command":"echo hi","background":true}`, keys: []string{"retry\x01"}, code: model.ErrorCodeInvalidRequest},
		{name: "repeated", body: `{"command":"echo hi","background":true}`, keys: []string{"retry-1", "retry-2"}, code: model.ErrorCodeInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := postCommand([]byte(tc.body), tc.keys...)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			require.Equal(t, tc.code, errorCode(t, w))
		})
	}
}

func TestRunCommandIdempotencyKeyReplaysAfterWorkingDirectoryRemoved(t *testing.T) {
	runner := runtime.NewController("", "")
	useIdempotencyTestRunner(t, runner)
	workdir := filepath.Join(t.TempDir(), "work")
	require.NoError(t, os.Mkdir(workdir, 0o755))
	counter := filepath.Join(t.TempDir(), "count.txt")
	var request map[string]any
	require.NoError(t, json.Unmarshal(backgroundAppendBody(t, counter), &request))
	request["cwd"] = workdir
	body, err := json.Marshal(request)
	require.NoError(t, err)

	first := postCommand(body, "retry-1")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	commandID := sseEvents(t, first.Body.String())[0].Text
	require.Eventually(t, func() bool {
		status, err := runner.GetCommandStatus(commandID)
		return err == nil && !status.Running
	}, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, os.Remove(workdir))

	// Without the key, the request fails validation as before.
	plain := postCommand(body)
	require.Equal(t, http.StatusBadRequest, plain.Code, plain.Body.String())
	require.Equal(t, model.ErrorCodeInvalidRequest, errorCode(t, plain))

	// With the key, the retry still recovers the original command.
	replay := postCommand(body, "retry-1")
	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	require.Equal(t, "true", replay.Header().Get(model.IdempotencyKeyReplayedHeader))
	require.Equal(t, commandID, sseEvents(t, replay.Body.String())[0].Text)

	// A new key with the missing directory gets the usual validation error.
	fresh := postCommand(body, "retry-2")
	require.Equal(t, http.StatusBadRequest, fresh.Code, fresh.Body.String())
	require.Equal(t, model.ErrorCodeInvalidRequest, errorCode(t, fresh))
	require.Equal(t, 1, appendedLines(t, counter))
}
