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
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestBuildExecuteCommandRequestForwardsEnvs(t *testing.T) {
	ctrl := &CodeInterpretingController{}
	envs := map[string]string{"FOO": "bar", "BAZ": "qux"}
	req := model.RunCommandRequest{
		Command: "echo hi",
		Cwd:     "/tmp",
		Envs:    envs,
	}

	execReq := ctrl.buildExecuteCommandRequest(req)

	require.Equal(t, runtime.Command, execReq.Language)
	require.True(t, reflect.DeepEqual(execReq.Envs, envs), "expected envs to be forwarded")
	require.Equal(t, "/tmp", execReq.Cwd)
}

func TestBuildExecuteCommandRequestForwardsEnvsBackground(t *testing.T) {
	ctrl := &CodeInterpretingController{}
	envs := map[string]string{"FOO": "bar"}
	req := model.RunCommandRequest{
		Argv:       []string{"tool", "", "$HOME"},
		Background: true,
		Envs:       envs,
	}

	execReq := ctrl.buildExecuteCommandRequest(req)

	require.Equal(t, runtime.BackgroundCommand, execReq.Language)
	require.Equal(t, req.Argv, execReq.Argv)
	require.Empty(t, execReq.Code)
	require.True(t, reflect.DeepEqual(execReq.Envs, envs), "expected envs to be forwarded")
}

func TestBuildExecuteCommandRequestForwardsCancelOnDisconnect(t *testing.T) {
	ctrl := &CodeInterpretingController{}
	req := model.RunCommandRequest{Command: "echo hi", CancelOnDisconnect: true}

	execReq := ctrl.buildExecuteCommandRequest(req)
	require.True(t, execReq.CancelOnDisconnect)

	req.Background = true
	execReq = ctrl.buildExecuteCommandRequest(req)
	require.False(t, execReq.CancelOnDisconnect, "background commands stay detached")
}

func setupCommandController(method, path string) (*CodeInterpretingController, *httptest.ResponseRecorder) {
	ctx, w := newTestContext(method, path, nil)
	ctrl := NewCodeInterpretingController(ctx)
	return ctrl, w
}

func TestGetCommandStatus_MissingID(t *testing.T) {
	ctrl, w := setupCommandController(http.MethodGet, "/command/status/")

	ctrl.GetCommandStatus()

	require.Equal(t, http.StatusBadRequest, w.Code)

	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
	require.Equal(t, "missing command execution id", resp.Message)
}

type commandLogRunner struct {
	fakeCodeRunner
	output []byte
}

func (r *commandLogRunner) SeekBackgroundCommandOutput(_ string, cursor int64) ([]byte, int64, error) {
	return r.output, cursor + int64(len(r.output)), nil
}

func TestGetBackgroundCommandOutput_PreservesLogPage(t *testing.T) {
	previous := codeRunner
	t.Cleanup(func() { codeRunner = previous })

	for _, tc := range []struct {
		name   string
		output []byte
	}{
		{"empty", nil},
		{"raw bytes", []byte("99%\r\n世界\x00\xff")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codeRunner = &commandLogRunner{output: tc.output}
			ctrl, w := setupCommandController(http.MethodGet, "/command/cmd/logs?cursor=42")
			ctrl.ctx.Params = gin.Params{{Key: "id", Value: "cmd"}}

			ctrl.GetBackgroundCommandOutput()

			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"))
			require.Equal(t, strconv.Itoa(42+len(tc.output)), w.Header().Get("EXECD-COMMANDS-TAIL-CURSOR"))
			require.Equal(t, string(tc.output), w.Body.String())
		})
	}
}

func BenchmarkGetBackgroundCommandOutput(b *testing.B) {
	previous := codeRunner
	b.Cleanup(func() { codeRunner = previous })

	for _, size := range []int{1 << 20, 16 << 20} {
		b.Run(fmt.Sprintf("%dMiB", size>>20), func(b *testing.B) {
			codeRunner = &commandLogRunner{output: make([]byte, size)}
			b.ReportAllocs()
			for b.Loop() {
				ctrl, w := setupCommandController(http.MethodGet, "/command/cmd/logs")
				ctrl.ctx.Params = gin.Params{{Key: "id", Value: "cmd"}}
				// Discard writes so the recorder does not copy the page itself.
				w.Body = nil
				ctrl.GetBackgroundCommandOutput()
				if w.Code != http.StatusOK || ctrl.ctx.Writer.Size() != size {
					b.Fatalf("got HTTP %d with %d bytes", w.Code, ctrl.ctx.Writer.Size())
				}
			}
		})
	}
}

func TestGetBackgroundCommandOutput_UnknownIDReturnsNotFound(t *testing.T) {
	previous := codeRunner
	codeRunner = runtime.NewController("", "")
	t.Cleanup(func() { codeRunner = previous })

	ctrl, w := setupCommandController(http.MethodGet, "/command/missing/logs")
	ctrl.ctx.Params = gin.Params{{Key: "id", Value: "missing"}}

	ctrl.GetBackgroundCommandOutput()

	require.Equal(t, http.StatusNotFound, w.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeCommandNotFound, resp.Code)
	require.Contains(t, resp.Message, "command not found")
}

func TestGetBackgroundCommandOutput_MapsRuntimeErrors(t *testing.T) {
	cases := map[string]struct {
		err      error
		wantCode int
		wantErr  model.ErrorCode
	}{
		"not found":      {fmt.Errorf("%w: cmd-1", runtime.ErrCommandNotFound), http.StatusNotFound, model.ErrorCodeCommandNotFound},
		"not background": {fmt.Errorf("%w: cmd-1", runtime.ErrCommandNotBackground), http.StatusBadRequest, model.ErrorCodeInvalidRequest},
		"read failure":   {errors.New("error read file: input/output error"), http.StatusInternalServerError, model.ErrorCodeRuntimeError},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			previous := codeRunner
			codeRunner = &fakeCodeRunner{seekBackgroundOutput: func(string, int64) ([]byte, int64, error) {
				return nil, -1, tc.err
			}}
			t.Cleanup(func() { codeRunner = previous })

			ctrl, w := setupCommandController(http.MethodGet, "/command/cmd-1/logs")
			ctrl.ctx.Params = gin.Params{{Key: "id", Value: "cmd-1"}}

			ctrl.GetBackgroundCommandOutput()

			require.Equal(t, tc.wantCode, w.Code)
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, tc.wantErr, resp.Code)
		})
	}
}

func TestGetCommandStatus_UnknownIDReturnsNotFound(t *testing.T) {
	previous := codeRunner
	codeRunner = runtime.NewController("", "")
	t.Cleanup(func() { codeRunner = previous })

	ctrl, w := setupCommandController(http.MethodGet, "/command/status/missing")
	ctrl.ctx.Params = gin.Params{{Key: "id", Value: "missing"}}

	ctrl.GetCommandStatus()

	require.Equal(t, http.StatusNotFound, w.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeCommandNotFound, resp.Code)
	require.Contains(t, resp.Message, "command not found")
}

func TestGetBackgroundCommandOutput_RejectsInvalidCursor(t *testing.T) {
	cases := map[string]string{
		"abc": "cursor must be an integer",
		"1.5": "cursor must be an integer",
		"-1":  "cursor cannot be negative",
	}
	for cursor, message := range cases {
		t.Run(cursor, func(t *testing.T) {
			ctrl, w := setupCommandController(http.MethodGet, "/command/cmd-1/logs?cursor="+cursor)
			ctrl.ctx.Params = gin.Params{{Key: "id", Value: "cmd-1"}}

			ctrl.GetBackgroundCommandOutput()

			require.Equal(t, http.StatusBadRequest, w.Code)
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
			require.Equal(t, message, resp.Message)
		})
	}
}

func TestGetBackgroundCommandOutput_MissingID(t *testing.T) {
	ctrl, w := setupCommandController(http.MethodGet, "/command/logs/")

	ctrl.GetBackgroundCommandOutput()

	require.Equal(t, http.StatusBadRequest, w.Code)

	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeMissingQuery, resp.Code)
	require.Equal(t, "missing command execution id", resp.Message)
}

// TestSanitizeRequestID verifies the drop-not-mutate policy for caller
// supplied request ids: oversized ids and ids outside the safe charset are
// dropped entirely (returning ""), so the propagated id always matches the
// id the ingress layer logged and stays sound in POSIX and cmd.exe shells.
func TestSanitizeRequestID(t *testing.T) {
	cases := []struct {
		name string
		rid  string
		want string
	}{
		{"empty passes through as empty", "", ""},
		{"uuid style accepted", "3f2b9c1e-8d4a-4e7f-9b0c-1a2b3c4d5e6f", "3f2b9c1e-8d4a-4e7f-9b0c-1a2b3c4d5e6f"},
		{"plain alnum accepted", "req-abc_123", "req-abc_123"},
		{"oversized dropped", strings.Repeat("a", maxRequestIDLen+1), ""},
		{"exactly at cap accepted", strings.Repeat("a", maxRequestIDLen), strings.Repeat("a", maxRequestIDLen)},
		{"shell metacharacters dropped", "'; touch /tmp/pwned; '", ""},
		{"cmd metacharacters dropped", "a&calc", ""},
		{"variable expansion dropped", "$HOME", ""},
		{"space dropped", "req abc", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeRequestID(tc.rid); got != tc.want {
				t.Fatalf("sanitizeRequestID(%q) = %q, want %q", tc.rid, got, tc.want)
			}
		})
	}
}
