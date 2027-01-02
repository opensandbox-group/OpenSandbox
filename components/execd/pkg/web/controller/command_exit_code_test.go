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

//go:build !windows

package controller

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
	"github.com/stretchr/testify/require"
)

func commandWireEvents(t *testing.T, body string) []map[string]json.RawMessage {
	t.Helper()
	var events []map[string]json.RawMessage
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var event map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		events = append(events, event)
	}
	return events
}

func TestRunCommandSuccessfulExitCode(t *testing.T) {
	previousRunner, previousTimeout := codeRunner, flag.ApiGracefulShutdownTimeout
	flag.ApiGracefulShutdownTimeout = 0
	t.Cleanup(func() { codeRunner = previousRunner; flag.ApiGracefulShutdownTimeout = previousTimeout })

	for _, tc := range []struct {
		name, body, terminal string
		hasExitCode          bool
	}{
		{name: "zero", body: `{"argv":["/bin/sh","-c","exit 0"]}`, terminal: "execution_complete", hasExitCode: true},
		{name: "nonzero", body: `{"argv":["/bin/sh","-c","exit 7"]}`, terminal: "error"},
		{name: "start_failure", body: `{"argv":["/nonexistent-execd-exit-code-test"]}`, terminal: "error"},
		{name: "background", body: `{"argv":["/bin/sh","-c","exit 0"],"background":true}`, terminal: "execution_complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codeRunner = runtime.NewController("", "")
			ctx, w := newTestContext(http.MethodPost, "/command", []byte(tc.body))
			NewCodeInterpretingController(ctx).RunCommand()
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			found := false
			for _, event := range commandWireEvents(t, w.Body.String()) {
				if string(event["type"]) == `"`+tc.terminal+`"` {
					found = true
					if tc.hasExitCode {
						require.Contains(t, event, "exit_code")
						require.JSONEq(t, "0", string(event["exit_code"]))
					} else {
						require.NotContains(t, event, "exit_code")
					}
					if tc.name == "nonzero" {
						var payload map[string]json.RawMessage
						require.NoError(t, json.Unmarshal(event["error"], &payload))
						require.JSONEq(t, "7", string(payload["exit_code"]))
					}
					if tc.name == "start_failure" {
						var payload map[string]json.RawMessage
						require.NoError(t, json.Unmarshal(event["error"], &payload))
						require.NotContains(t, payload, "exit_code")
					}
				} else {
					require.NotContains(t, event, "exit_code")
				}
			}
			require.True(t, found, w.Body.String())
		})
	}
}

// The init event commits the 200 response, so a background command that fails
// before launch must return its error without sending one.
func TestRunCommandBackgroundLogSetupFailureReturnsJSONError(t *testing.T) {
	previousRunner := codeRunner
	codeRunner = runtime.NewController("", "")
	t.Cleanup(func() { codeRunner = previousRunner })

	notDir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notDir, nil, 0o600))
	t.Setenv("TMPDIR", notDir)

	ctx, w := newTestContext(http.MethodPost, "/command", []byte(`{"command":"true","background":true}`))
	NewCodeInterpretingController(ctx).RunCommand()

	require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
	require.Equal(t, model.ErrorCodeRuntimeError, resp.Code)
	require.Contains(t, resp.Message, "combined output descriptor")
}

func TestRunCommandFinalOutputFailure(t *testing.T) {
	previousRunner, previousDir, previousTimeout := codeRunner, flag.CommandOutputDir, flag.ApiGracefulShutdownTimeout
	flag.ApiGracefulShutdownTimeout = 0
	t.Cleanup(func() {
		codeRunner, flag.CommandOutputDir, flag.ApiGracefulShutdownTimeout = previousRunner, previousDir, previousTimeout
	})

	// Moving a file keeps the child's descriptor writable but makes the final open fail.
	const moveStdout = "mv ./*.stdout saved-out || exit 99; "
	const moveStderr = "mv ./*.stderr saved-err || exit 99; "
	const writeBoth = "printf out; printf err >&2; "
	for _, tc := range []struct {
		name      string
		script    string
		timeoutMS int
		exitCode  int
		outputErr string
	}{
		{"stdout", moveStdout + writeBoth, 0, 0, "failed to open stdout"},
		{"both", moveStdout + moveStderr + writeBoth, 0, 0, "failed to open stdout; failed to open stderr"},
		{"stderr", moveStderr + writeBoth + "exit 7", 0, 7, "failed to open stderr"},
		{"timeout", moveStderr + writeBoth + "exec sleep 30", 500, -1, "failed to open stderr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flag.CommandOutputDir = t.TempDir()
			require.NoError(t, os.Chmod(flag.CommandOutputDir, 0o700))
			codeRunner = runtime.NewController("", "")
			body, err := json.Marshal(map[string]any{
				"cwd":     flag.CommandOutputDir,
				"argv":    []string{"/bin/sh", "-c", tc.script},
				"timeout": tc.timeoutMS,
			})
			require.NoError(t, err)
			ctx, w := newTestContext(http.MethodPost, "/command", body)
			NewCodeInterpretingController(ctx).RunCommand()
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.NotContains(t, w.Body.String(), flag.CommandOutputDir)

			var id string
			var failure *execute.ErrorOutput
			for _, event := range commandWireEvents(t, w.Body.String()) {
				switch string(event["type"]) {
				case `"init"`:
					require.NoError(t, json.Unmarshal(event["text"], &id))
				case `"execution_complete"`:
					t.Fatal("incomplete output reported as success")
				case `"error"`:
					require.Nil(t, failure)
					require.NoError(t, json.Unmarshal(event["error"], &failure))
				}
			}
			require.NotNil(t, failure)
			status, err := codeRunner.GetCommandStatus(id)
			require.NoError(t, err)
			require.Equal(t, &tc.exitCode, status.ExitCode)
			require.False(t, status.Running)
			require.NotContains(t, status.Error, flag.CommandOutputDir)
			if tc.exitCode == 0 {
				require.Equal(t, "RuntimeError", failure.EName)
				require.Nil(t, failure.ExitCode)
				require.Contains(t, failure.EValue, tc.outputErr)
				require.Equal(t, tc.outputErr, status.Error)
				return
			}

			require.Equal(t, strconv.Itoa(tc.exitCode), failure.EValue)
			require.Equal(t, &tc.exitCode, failure.ExitCode)
			require.Len(t, failure.Traceback, 2)
			require.Equal(t, tc.outputErr, failure.Traceback[1])
			if tc.timeoutMS > 0 {
				require.Equal(t, "CommandTimeout", failure.EName)
				require.Contains(t, failure.Traceback[0], "command timed out")
			} else {
				require.Equal(t, "CommandExecError", failure.EName)
				require.Equal(t, "exit status 7", failure.Traceback[0])
			}
		})
	}
}

func TestRunCommandTimeoutDoesNotReportSuccess(t *testing.T) {
	previousRunner, previousTimeout := codeRunner, flag.ApiGracefulShutdownTimeout
	codeRunner = runtime.NewController("", "")
	flag.ApiGracefulShutdownTimeout = 0
	t.Cleanup(func() { codeRunner = previousRunner; flag.ApiGracefulShutdownTimeout = previousTimeout })
	ctx, w := newTestContext(http.MethodPost, "/command", []byte(`{"argv":["/bin/sh","-c","sleep 30"],"timeout":100}`))
	NewCodeInterpretingController(ctx).RunCommand()
	found := false
	for _, event := range commandWireEvents(t, w.Body.String()) {
		require.NotEqual(t, `"execution_complete"`, string(event["type"]))
		require.NotContains(t, event, "exit_code")
		if string(event["type"]) == `"error"` {
			found = true
			var payload map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(event["error"], &payload))
			require.JSONEq(t, "-1", string(payload["exit_code"]))
			require.JSONEq(t, `"CommandTimeout"`, string(payload["ename"]))
		}
	}
	require.True(t, found, w.Body.String())
}

func TestRunCodeCompletionOmitsProcessExitCode(t *testing.T) {
	previousRunner := codeRunner
	codeRunner = &fakeCodeRunner{execute: func(request *runtime.ExecuteCodeRequest) error {
		request.Hooks.OnExecuteComplete(time.Millisecond)
		return nil
	}}
	t.Cleanup(func() { codeRunner = previousRunner })
	ctx, w := newTestContext(http.MethodPost, "/code", []byte(`{"code":"print(1)","language":"python"}`))
	NewCodeInterpretingController(ctx).RunCode()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	events := commandWireEvents(t, w.Body.String())
	require.Len(t, events, 1)
	require.JSONEq(t, `"execution_complete"`, string(events[0]["type"]))
	require.NotContains(t, events[0], "exit_code")
}
