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
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// Isolated routes report entry types as the ordinary routes do, so a FIFO is
// "other" rather than a file a client might try to download.
func TestBuildIsolatedFileInfoType(t *testing.T) {
	dir := t.TempDir()
	paths := map[string]string{
		"file":      filepath.Join(dir, "file"),
		"directory": filepath.Join(dir, "dir"),
		"symlink":   filepath.Join(dir, "link"),
		"other":     filepath.Join(dir, "fifo"),
	}
	require.NoError(t, os.WriteFile(paths["file"], nil, 0o644))
	require.NoError(t, os.Mkdir(paths["directory"], 0o755))
	require.NoError(t, os.Symlink(paths["file"], paths["symlink"]))
	require.NoError(t, syscall.Mkfifo(paths["other"], 0o644))

	for want, path := range paths {
		info, err := os.Lstat(path)
		require.NoError(t, err)
		require.Equal(t, want, buildIsolatedFileInfo(path, info).Type, path)
	}
}

// Downloading a FIFO or a symlink to a FIFO must fail instead of blocking the
// handler in open; a blocked handler also holds the session operation lease
// and prevents the session from being deleted.
func TestIsolatedDownloadFileRejectsNonRegularTarget(t *testing.T) {
	for _, mode := range []string{"rw", "overlay"} {
		t.Run(mode, func(t *testing.T) {
			sessionID, workspace := newTestIsolatedSession(t, mode)
			fifo := filepath.Join(workspace, "pipe")
			require.NoError(t, syscall.Mkfifo(fifo, 0o644))
			targets := map[string]string{"fifo": "pipe"}
			if mode == "overlay" {
				require.NoError(t, os.Symlink("pipe", filepath.Join(workspace, "pipe-link")))
				targets["symlink to fifo"] = "pipe-link"
			}

			for targetName, target := range targets {
				for _, tt := range []struct {
					name     string
					query    string
					rangeHdr string
				}{
					{name: "plain"},
					{name: "range header", rangeHdr: "bytes=0-3"},
					{name: "offset and limit", query: "&offset=1&limit=2"},
				} {
					t.Run(targetName+"/"+tt.name, func(t *testing.T) {
						ctx, rec := newTestContext(http.MethodGet,
							"/v1/isolated/session/"+sessionID+"/files/download?path="+target+tt.query, nil)
						ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
						if tt.rangeHdr != "" {
							ctx.Request.Header.Set("Range", tt.rangeHdr)
						}

						done := make(chan struct{})
						go func() {
							defer close(done)
							NewIsolatedSessionController(ctx).DownloadFile()
						}()
						select {
						case <-done:
						case <-time.After(5 * time.Second):
							t.Fatal("DownloadFile blocked on non-regular target")
						}

						require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
						var resp model.ErrorResponse
						require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
						require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
						require.Contains(t, resp.Message, "not a regular file")
					})
				}
			}

			deleteDone := make(chan error, 1)
			go func() {
				deleteDone <- isolatedRunner.DeleteIsolatedSession(sessionID)
			}()
			select {
			case err := <-deleteDone:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("DeleteIsolatedSession blocked after rejected downloads")
			}
		})
	}
}

// ReplaceContent opens the target before it can validate the opened file. A
// lower-layer symlink to a FIFO must not block that open or hold the session
// lease.
func TestIsolatedReplaceContentRejectsLowerSymlinkToFIFO(t *testing.T) {
	sessionID, workspace := newTestIsolatedSession(t, "overlay")
	fifo := filepath.Join(workspace, "pipe")
	require.NoError(t, syscall.Mkfifo(fifo, 0o644))
	link := filepath.Join(workspace, "pipe-link")
	require.NoError(t, os.Symlink("pipe", link))

	body, err := json.Marshal(map[string]model.ReplaceFileContentItem{
		link: {Old: "a", New: "b"},
	})
	require.NoError(t, err)
	ctx, rec := newTestContext(http.MethodPost,
		"/v1/isolated/session/"+sessionID+"/files/replace", body)
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		NewIsolatedSessionController(ctx).ReplaceContent()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ReplaceContent blocked on lower symlink to FIFO")
	}

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
	require.Contains(t, resp.Message, "not a regular file")
	info, err := os.Lstat(fifo)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeNamedPipe)
}
