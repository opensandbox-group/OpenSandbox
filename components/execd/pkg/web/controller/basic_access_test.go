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

package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/binding"
)

// admit records what the access token middleware records: the request was
// admitted under the revision that is current now.
func admit(ctx *gin.Context) {
	ctx.Set(AdmittedRevisionKey, binding.CurrentSnapshot())
}

// requireOneResponse checks that the recorder holds a single JSON response
// with status, so a handler that failed on the same bind did not append another.
func requireOneResponse(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	require.Equal(t, status, w.Code, w.Body.String())
	decoder := json.NewDecoder(w.Body)
	var response any
	require.NoError(t, decoder.Decode(&response))
	require.ErrorIs(t, decoder.Decode(&response), io.EOF, "a second response was appended")
}

// TestCreateSessionRefusesTheAccessOfAPreviousAllocation verifies that a
// request is refused once its body is read, when another allocation was
// installed since. An empty body is allowed there, so the refusal cannot
// rely on the decode failing.
func TestCreateSessionRefusesTheAccessOfAPreviousAllocation(t *testing.T) {
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "original"})
	t.Cleanup(func() { binding.Apply(previous) })

	ctx, w := newTestContext(http.MethodPost, "/session", nil)
	admit(ctx)
	binding.Apply(&binding.RuntimeBinding{SandboxID: "next"})

	NewCodeInterpretingController(ctx).CreateSession()

	require.Contains(t, w.Body.String(), "Unauthorized: "+errAccessChanged.Error())
	requireOneResponse(t, w, http.StatusUnauthorized)
}

func TestBindJSONGoesOnWhenTheAccessIsInCharge(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, ctx *gin.Context)
	}{
		{
			// /internal/init without --init-auth skips the token check.
			name:    "not admitted through the token check",
			prepare: func(*testing.T, *gin.Context) {},
		},
		{
			name: "renewal of the same allocation",
			prepare: func(t *testing.T, ctx *gin.Context) {
				previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "same", Generation: 1})
				t.Cleanup(func() { binding.Apply(previous) })
				admit(ctx)
				binding.ApplyPreservingRuntime(&binding.RuntimeBinding{SandboxID: "same", Generation: 2})
			},
		},
		{
			name: "no allocation yet",
			prepare: func(t *testing.T, ctx *gin.Context) {
				previous := binding.Apply(nil)
				t.Cleanup(func() { binding.Apply(previous) })
				admit(ctx)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, w := newTestContext(http.MethodPost, "/", []byte(`{"path":"/tmp"}`))
			tt.prepare(t, ctx)

			var target struct{ Path string }
			err := newBasicController(ctx).bindJSON(&target)

			require.NoError(t, err)
			require.Equal(t, "/tmp", target.Path)
			require.Zero(t, w.Body.Len(), "nothing was answered")
		})
	}
}

func uploadRequest(t *testing.T, target string) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	metadata, err := writer.CreateFormFile("metadata", "metadata")
	require.NoError(t, err)
	_, err = metadata.Write([]byte(`{"path":"` + filepath.ToSlash(target) + `","mode":644}`))
	require.NoError(t, err)
	filePart, err := writer.CreateFormFile("file", "uploaded.txt")
	require.NoError(t, err)
	_, err = filePart.Write([]byte("multipart payload"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return body.Bytes(), writer.FormDataContentType()
}

// TestUploadFileRefusesTheAccessOfAPreviousAllocation verifies that an
// upload whose body arrived after another allocation was installed writes
// nothing under it.
func TestUploadFileRefusesTheAccessOfAPreviousAllocation(t *testing.T) {
	target := filepath.Join(t.TempDir(), "uploaded.txt")
	payload, contentType := uploadRequest(t, target)
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "original"})
	t.Cleanup(func() { binding.Apply(previous) })

	ctrl, w := newFilesystemController(t, http.MethodPost, "/files/upload", payload)
	ctrl.ctx.Request.Header.Set("Content-Type", contentType)
	admit(ctrl.ctx)
	binding.Apply(&binding.RuntimeBinding{SandboxID: "next"})

	ctrl.UploadFile()

	requireOneResponse(t, w, http.StatusUnauthorized)
	_, err := os.Stat(target)
	require.ErrorIs(t, err, os.ErrNotExist, "the file was written under the next allocation")
}

// TestUploadFileGoesOnUnderARenewedAllocation verifies that an upload admitted
// under an allocation still lands when /internal/init renews it with the same
// access.
func TestUploadFileGoesOnUnderARenewedAllocation(t *testing.T) {
	target := filepath.Join(t.TempDir(), "uploaded.txt")
	payload, contentType := uploadRequest(t, target)
	previous := binding.Apply(&binding.RuntimeBinding{SandboxID: "same", Generation: 1})
	t.Cleanup(func() { binding.Apply(previous) })

	ctrl, w := newFilesystemController(t, http.MethodPost, "/files/upload", payload)
	ctrl.ctx.Request.Header.Set("Content-Type", contentType)
	admit(ctrl.ctx)
	binding.ApplyPreservingRuntime(&binding.RuntimeBinding{SandboxID: "same", Generation: 2})

	ctrl.UploadFile()

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "multipart payload", string(got))
}

// TestBindJSONRefusesWhileAnInitRuns verifies that a request is refused when
// its body is read while /internal/init is replacing the allocation: the
// previous access is still the current binding then, but no longer serves.
func TestBindJSONRefusesWhileAnInitRuns(t *testing.T) {
	withInitHeldAtReset(t)
	ctx, w := newTestContext(http.MethodPost, "/", []byte(`{"path":"/tmp"}`))
	admit(ctx)

	var target struct{ Path string }
	err := newBasicController(ctx).bindJSON(&target)

	require.ErrorIs(t, err, errAccessChanged)
	require.Contains(t, w.Body.String(), "Unauthorized: "+errAccessChanged.Error())
	requireOneResponse(t, w, http.StatusUnauthorized)
}

// TestRuntimeInitRequestGoesOnWhileAnInitRuns verifies that /internal/init is
// not refused while another init runs: it queues behind it on the manager's
// lock, where its fence is verified.
func TestRuntimeInitRequestGoesOnWhileAnInitRuns(t *testing.T) {
	withInitHeldAtReset(t)
	ctx, w := newTestContext(http.MethodPost, "/internal/init", []byte(`{"sandboxId":"next"}`))
	admit(ctx)

	var req struct {
		SandboxID string `json:"sandboxId"`
	}
	err := NewInitController(ctx).bindJSON(&req)

	require.NoError(t, err)
	require.Equal(t, "next", req.SandboxID)
	require.Zero(t, w.Body.Len(), "the init request was answered")
}

// TestUploadFileRefusesWhileAnInitRuns verifies that an upload whose body
// arrived while /internal/init was replacing the allocation writes nothing.
func TestUploadFileRefusesWhileAnInitRuns(t *testing.T) {
	withInitHeldAtReset(t)
	target := filepath.Join(t.TempDir(), "uploaded.txt")
	payload, contentType := uploadRequest(t, target)
	ctrl, w := newFilesystemController(t, http.MethodPost, "/files/upload", payload)
	ctrl.ctx.Request.Header.Set("Content-Type", contentType)
	admit(ctrl.ctx)

	ctrl.UploadFile()

	requireOneResponse(t, w, http.StatusUnauthorized)
	_, err := os.Stat(target)
	require.ErrorIs(t, err, os.ErrNotExist, "the file was written while the init was replacing the allocation")
}

// TestInitInProgressSpansTheApply verifies that an init counts as running from
// the moment it takes the manager's lock until it is ready, on both apply paths,
// and not before or after.
func TestInitInProgressSpansTheApply(t *testing.T) {
	for _, tt := range []struct {
		name     string
		preserve bool
	}{
		{name: "complete initialization"},
		{name: "runtime state preserved", preserve: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clearInitManager(t)
			prev := binding.Apply(nil)
			t.Cleanup(func() { binding.Apply(prev) })

			var seen []bool
			// The snapshot trigger runs inside the locked section, once the
			// binding is applied and before the init counts as done.
			var manager *RuntimeInitManager
			manager = newTestInitManager(t, RuntimeInitConfig{TriggerResourceSnapshot: func() {
				seen = append(seen, manager.InitInProgress())
			}})
			require.False(t, manager.InitInProgress())

			req := validInitRequest()
			req.PreserveRuntimeState = tt.preserve
			_, _, status, err := manager.Apply(req)

			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, []bool{true}, seen, "the init must count as running until it is ready")
			require.False(t, manager.InitInProgress())
		})
	}
}

// TestMarkingReadyEndsTheInit verifies that the init stops counting as running
// once the server is ready: a request of the new access that passes the gate
// from then on is not refused.
func TestMarkingReadyEndsTheInit(t *testing.T) {
	clearInitManager(t)
	manager := newTestInitManager(t, RuntimeInitConfig{})
	manager.initInProgress.Store(true)

	manager.markBindingReady()

	require.True(t, manager.Ready())
	require.False(t, manager.InitInProgress(), "a ready server must not count as replacing its binding")
}
