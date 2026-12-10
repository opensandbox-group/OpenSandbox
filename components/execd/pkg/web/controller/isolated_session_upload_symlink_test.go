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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
)

func isolatedUploadWithMetadata(t *testing.T, sessionID string, metadata map[string]any, content string) *httptest.ResponseRecorder {
	t.Helper()
	body, contentType := uploadForm(t, metadata, content)
	ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/upload", body)
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	ctx.Request.Header.Set("Content-Type", contentType)
	NewIsolatedSessionController(ctx).UploadFile()
	return rec
}

// An isolated-session upload honors replace_symlink as an ordinary one does:
// the link at the path is replaced and its target left as it was.
func TestIsolatedUploadFileReplaceSymlink(t *testing.T) {
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{
			UpperRoot:     t.TempDir(),
			UpperMaxBytes: 8 << 30,
		},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	workspace, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	target := filepath.Join(workspace, "target.txt")
	require.NoError(t, os.WriteFile(target, []byte("target"), 0o600))
	link := filepath.Join(workspace, "link")
	symlinkOrSkip(t, "target.txt", link)
	kept := filepath.Join(workspace, "kept")
	symlinkOrSkip(t, "target.txt", kept)
	sessionID, err := runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: "rw",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })

	rec := isolatedUploadWithMetadata(t, sessionID, map[string]any{"path": "link", "replace_symlink": true}, "uploaded")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	requireRegularFile(t, link, "uploaded")
	requireRegularFile(t, target, "target")

	// Without the option the workspace view still refuses a symlinked path.
	rec = isolatedUploadWithMetadata(t, sessionID, map[string]any{"path": "kept"}, "uploaded")

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	requireSymlink(t, kept, "target.txt")
	requireRegularFile(t, target, "target")
}
