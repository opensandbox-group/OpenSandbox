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
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func TestParseMode(t *testing.T) {
	mode, err := parseMode(755)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), mode)

	for _, bad := range []int{789, 8, -1} {
		_, err := parseMode(bad)
		require.ErrorIs(t, err, errInvalidMode, strconv.Itoa(bad))
	}
}

// The route tests can pass by luck when the bad entry comes first in the map, so
// the check over the whole request is pinned down here.
func TestValidateModes(t *testing.T) {
	require.NoError(t, validateModes(nil))
	request := map[string]model.Permission{"/a": {Mode: 755}, "/b": {Mode: 644}, "/c": {Mode: 600}}
	require.NoError(t, validateModes(request))

	request["/bad"] = model.Permission{Mode: 789}
	err := validateModes(request)
	require.ErrorIs(t, err, errInvalidMode)
	require.ErrorContains(t, err, "/bad")
}

func TestFilesystemControllerChmodFilesRejectsNonOctalMode(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "f")
	valid := filepath.Join(root, "g")
	require.NoError(t, os.WriteFile(target, nil, 0o644))
	require.NoError(t, os.WriteFile(valid, nil, 0o644))
	// A valid entry beside the bad one must stay unchanged, whatever the map order.
	payload := []byte(`{"` + filepath.ToSlash(valid) + `": {"mode": 600}, "` + filepath.ToSlash(target) + `": {"mode": 789}}`)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/permissions", payload)

	ctrl.ChmodFiles()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	info, err := os.Stat(valid)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "a refused request changed another entry")
}

func TestFilesystemControllerMakeDirsRejectsNonOctalModeBeforeCreating(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "new")
	valid := filepath.Join(root, "valid")
	payload := []byte(`{"` + filepath.ToSlash(valid) + `": {"mode": 755}, "` + filepath.ToSlash(dir) + `": {"mode": 789}}`)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/directories", payload)

	ctrl.MakeDirs()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	for _, p := range []string{dir, valid} {
		_, err := os.Stat(p)
		require.True(t, os.IsNotExist(err), "a refused request left %s behind: %v", p, err)
	}
}

func TestUploadFileRejectsNonOctalModeBeforeWriting(t *testing.T) {
	target := filepath.Join(t.TempDir(), "uploaded.txt")

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	metadata, err := writer.CreateFormFile("metadata", "metadata")
	require.NoError(t, err)
	_, err = metadata.Write([]byte(`{"path":"` + filepath.ToSlash(target) + `","mode":789}`))
	require.NoError(t, err)
	filePart, err := writer.CreateFormFile("file", "uploaded.txt")
	require.NoError(t, err)
	_, err = filePart.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/upload", body.Bytes())
	ctrl.ctx.Request.Header.Set("Content-Type", writer.FormDataContentType())
	ctrl.UploadFile()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	_, err = os.Stat(target)
	require.True(t, os.IsNotExist(err), "a refused upload left the file behind: %v", err)
}

// newModeTestSession starts an isolated session over a fresh rw workspace.
func newModeTestSession(t *testing.T) (sessionID, workspace string) {
	t.Helper()
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{UpperRoot: t.TempDir(), UpperMaxBytes: 8 << 30},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	workspace, err = filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	sessionID, err = runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: "rw",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })
	return sessionID, workspace
}

func TestIsolatedMakeDirsRejectsNonOctalModeBeforeCreating(t *testing.T) {
	sessionID, workspace := newModeTestSession(t)
	dir := filepath.Join(workspace, "new")
	valid := filepath.Join(workspace, "valid")
	payload := []byte(`{"` + filepath.ToSlash(valid) + `": {"mode": 755}, "` + filepath.ToSlash(dir) + `": {"mode": 789}}`)
	ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/directories", payload)
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}

	NewIsolatedSessionController(ctx).MakeDirs()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	for _, p := range []string{dir, valid} {
		ctx, rec = newTestContext(http.MethodGet, "/v1/isolated/session/"+sessionID+"/files/info?path="+p, nil)
		ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
		NewIsolatedSessionController(ctx).GetFilesInfo()
		require.Equal(t, http.StatusNotFound, rec.Code, "a refused request left %s behind: %s", p, rec.Body.String())
	}
}

func TestIsolatedUploadFileRejectsNonOctalMode(t *testing.T) {
	sessionID, workspace := newModeTestSession(t)
	target := filepath.Join(workspace, "uploaded.txt")

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	metadata, err := writer.CreateFormFile("metadata", "metadata")
	require.NoError(t, err)
	_, err = metadata.Write([]byte(`{"path":"` + filepath.ToSlash(target) + `","mode":789}`))
	require.NoError(t, err)
	filePart, err := writer.CreateFormFile("file", "uploaded.txt")
	require.NoError(t, err)
	_, err = filePart.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/upload", body.Bytes())
	ctx.Request.Header.Set("Content-Type", writer.FormDataContentType())
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}

	NewIsolatedSessionController(ctx).UploadFile()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidFileMetadata, resp.Code)
}
