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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

type customCapsIsolator struct {
	lifecycleTestIsolator
	commitSupported bool
	diffSupported   bool
}

func (c customCapsIsolator) Capabilities() isolation.Capabilities {
	caps := c.lifecycleTestIsolator.Capabilities()
	caps.CommitSupported = c.commitSupported
	caps.DiffSupported = c.diffSupported
	return caps
}

func (c customCapsIsolator) WrapWithLifecycle(cmd *exec.Cmd, opts isolation.WrapOptions) (isolation.WorkloadLifecycle, error) {
	return c.lifecycleTestIsolator.WrapWithLifecycle(cmd, opts)
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func setupIsolatedArtifactControllerTest(t *testing.T, iso isolation.Isolator, diffMaxBytes int64) *runtime.IsolatedRunner {
	t.Helper()
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		iso,
		isolation.Config{
			UpperRoot:     realTempDir(t),
			UpperMaxBytes: 8 << 30,
			DiffMaxBytes:  diffMaxBytes,
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		_ = runner.Close()
		isolatedRunner = previousRunner
	})
	return runner
}

func TestIsolatedController_CapabilitiesReflectDiffAndCommit(t *testing.T) {
	setupIsolatedArtifactControllerTest(t, customCapsIsolator{
		commitSupported: true,
		diffSupported:   true,
	}, 4<<30)

	ctx, recorder := newTestContext(http.MethodGet, "/v1/isolated/capabilities", nil)
	NewIsolatedSessionController(ctx).Capabilities()
	require.Equal(t, http.StatusOK, recorder.Code)

	var resp model.CapabilitiesResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))
	assert.True(t, resp.Available)
	assert.True(t, resp.CommitSupported)
	assert.True(t, resp.DiffSupported)
}

func TestIsolatedController_DiffAndCommitHTTPFlows(t *testing.T) {
	runner := setupIsolatedArtifactControllerTest(t, lifecycleTestIsolator{}, 64)

	ws := realTempDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(ws, "old.txt"), []byte("old"), 0o644))

	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		Profile:       "balanced",
		WorkspacePath: ws,
		WorkspaceMode: "overlay",
	})
	require.NoError(t, err)

	mv, err := runner.GetMergedView(sessionID)
	require.NoError(t, err)
	require.NoError(t, mv.Remove(filepath.Join(ws, "old.txt")))
	require.NoError(t, mv.WriteFile(filepath.Join(ws, "hello.txt"), []byte("world"), 0o644))

	// 1. GET /diff streams gzip tar archive.
	diffCtx, diffRec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/diff", nil)
	diffCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(diffCtx).Diff()
	require.Equal(t, http.StatusOK, diffRec.Code)
	assert.Equal(t, "application/gzip", diffRec.Header().Get("Content-Type"))

	gzr, err := gzip.NewReader(bytes.NewReader(diffRec.Body.Bytes()))
	require.NoError(t, err)
	tr := tar.NewReader(gzr)
	var names []string
	for {
		hdr, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		require.NoError(t, nextErr)
		names = append(names, hdr.Name)
	}
	_ = gzr.Close()
	assert.Equal(t, []string{".wh.old.txt", "hello.txt"}, names)

	// 2. POST /commit with EMPTY body succeeds using defaults!
	commitCtx, commitRec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/commit", nil)
	commitCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(commitCtx).Commit()
	require.Equal(t, http.StatusOK, commitRec.Code)

	var commitResp model.IsolatedCommitResponse
	require.NoError(t, json.Unmarshal(commitRec.Body.Bytes(), &commitResp))
	assert.Equal(t, []string{ws}, commitResp.CommittedPaths)
	assert.Equal(t, 1, commitResp.FilesWritten)
	assert.Equal(t, 1, commitResp.EntriesDeleted)
	assert.False(t, commitResp.UpperReset)

	committedBytes, err := os.ReadFile(filepath.Join(ws, "hello.txt"))
	require.NoError(t, err)
	assert.Equal(t, "world", string(committedBytes))

	// 3. Exceeding diff_max_bytes (64 bytes) returns HTTP 413 JSON ErrorResponse cleanly before headers!
	require.NoError(t, mv.WriteFile(filepath.Join(ws, "huge.bin"), bytes.Repeat([]byte("z"), 128), 0o644))
	bigCtx, bigRec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/diff", nil)
	bigCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(bigCtx).Diff()
	require.Equal(t, http.StatusRequestEntityTooLarge, bigRec.Code)
	var errResp model.ErrorResponse
	require.NoError(t, json.Unmarshal(bigRec.Body.Bytes(), &errResp))
	assert.Equal(t, model.ErrorCodePayloadTooLarge, errResp.Code)

	// 4. Malformed JSON on POST /commit returns 400.
	badCtx, badRec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/commit", []byte("{bad"))
	badCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(badCtx).Commit()
	require.Equal(t, http.StatusBadRequest, badRec.Code)
}

func TestIsolatedController_UnsupportedCommitReturns503WhileDiffWorks(t *testing.T) {
	runner := setupIsolatedArtifactControllerTest(t, customCapsIsolator{
		commitSupported: false,
		diffSupported:   true,
	}, 4<<30)

	ws := realTempDir(t)
	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		Profile:       "balanced",
		WorkspacePath: ws,
		WorkspaceMode: "overlay",
	})
	require.NoError(t, err)

	commitCtx, commitRec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/commit", nil)
	commitCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(commitCtx).Commit()
	require.Equal(t, http.StatusServiceUnavailable, commitRec.Code)

	diffCtx, diffRec := newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/diff", nil)
	diffCtx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	NewIsolatedSessionController(diffCtx).Diff()
	require.Equal(t, http.StatusOK, diffRec.Code)
}
