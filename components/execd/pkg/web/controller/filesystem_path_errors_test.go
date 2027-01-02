// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
	"errors"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A regular file cannot contain a child. Looking up that child is equivalent
// to looking up an absent file, rather than a failed server operation.
func TestFilesystemLookupThroughRegularFile(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("original"), 0o644))
	missing := filepath.Join(file, "child")
	info, err := os.Stat(file)
	require.NoError(t, err)
	mode := info.Mode()

	for _, tt := range []struct {
		name, route string
		handler     func(*FilesystemController)
	}{
		{"info", "/files/info", (*FilesystemController).GetFilesInfo},
		{"list", "/directories/list", (*FilesystemController).ListDirectory},
		{"search", "/files/search", (*FilesystemController).SearchFiles},
		{"download", "/files/download", (*FilesystemController).DownloadFile},
	} {
		t.Run(tt.name, func(t *testing.T) {
			defer assertOrdinaryFileUnchanged(t, file, "original", mode)
			ctrl, rec := newFilesystemController(t, http.MethodGet, tt.route+"?path="+url.QueryEscape(missing), nil)
			tt.handler(ctrl)
			assertFilePathError(t, rec, http.StatusNotFound, model.ErrorCodeFileNotFound)
		})
	}

	t.Run("replace", func(t *testing.T) {
		defer assertOrdinaryFileUnchanged(t, file, "original", mode)
		payload, err := json.Marshal(map[string]model.ReplaceFileContentItem{missing: {Old: "original", New: "updated"}})
		require.NoError(t, err)
		ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", payload)
		ctrl.ReplaceContent()
		assertFilePathError(t, rec, http.StatusNotFound, model.ErrorCodeFileNotFound)
	})

	t.Run("move source", func(t *testing.T) {
		defer assertOrdinaryFileUnchanged(t, file, "original", mode)
		destDir := filepath.Join(root, "new-dir")
		payload, err := json.Marshal([]model.RenameFileItem{{Src: missing, Dest: filepath.Join(destDir, "moved")}})
		require.NoError(t, err)
		ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)
		ctrl.RenameFiles()
		assertFilePathError(t, rec, http.StatusNotFound, model.ErrorCodeFileNotFound)
		_, err = os.Stat(destDir)
		assert.ErrorIs(t, err, os.ErrNotExist, "an absent source must not create destination directories")
	})
}

// Creating a child below a non-directory is an invalid destination, not a
// missing source. None of these requests may alter the regular file in the way.
func TestFilesystemCreateBelowRegularFile(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "file.txt")
	src := filepath.Join(root, "source.txt")
	require.NoError(t, os.WriteFile(blocker, []byte("original"), 0o644))
	require.NoError(t, os.WriteFile(src, []byte("source"), 0o644))
	blockerInfo, err := os.Stat(blocker)
	require.NoError(t, err)
	sourceInfo, err := os.Stat(src)
	require.NoError(t, err)

	for _, destination := range []string{filepath.Join(blocker, "child"), filepath.Join(blocker, "subdir", "child")} {
		t.Run("move/"+filepath.Base(filepath.Dir(destination)), func(t *testing.T) {
			defer assertOrdinaryFileUnchanged(t, blocker, "original", blockerInfo.Mode())
			defer assertOrdinaryFileUnchanged(t, src, "source", sourceInfo.Mode())
			payload, err := json.Marshal([]model.RenameFileItem{{Src: src, Dest: destination}})
			require.NoError(t, err)
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)
			ctrl.RenameFiles()
			assertFilePathError(t, rec, http.StatusBadRequest, model.ErrorCodeInvalidRequest)
		})
		t.Run("upload/"+filepath.Base(filepath.Dir(destination)), func(t *testing.T) {
			defer assertOrdinaryFileUnchanged(t, blocker, "original", blockerInfo.Mode())
			defer assertOrdinaryFileUnchanged(t, src, "source", sourceInfo.Mode())
			body := &bytes.Buffer{}
			writer := multipart.NewWriter(body)
			metadata, err := writer.CreateFormFile("metadata", "metadata")
			require.NoError(t, err)
			require.NoError(t, json.NewEncoder(metadata).Encode(map[string]any{"path": destination, "mode": 644}))
			filePart, err := writer.CreateFormFile("file", "uploaded.txt")
			require.NoError(t, err)
			_, err = filePart.Write([]byte("upload payload"))
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/upload", body.Bytes())
			ctrl.ctx.Request.Header.Set("Content-Type", writer.FormDataContentType())
			ctrl.UploadFile()
			assertFilePathError(t, rec, http.StatusBadRequest, model.ErrorCodeInvalidRequest)
		})
	}
	for _, destination := range []string{blocker, filepath.Join(blocker, "child"), filepath.Join(blocker, "subdir", "child")} {
		t.Run("mkdir/"+destination[len(root)+1:], func(t *testing.T) {
			defer assertOrdinaryFileUnchanged(t, blocker, "original", blockerInfo.Mode())
			defer assertOrdinaryFileUnchanged(t, src, "source", sourceInfo.Mode())
			payload, err := json.Marshal(map[string]model.Permission{destination: {Mode: 755}})
			require.NoError(t, err)
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/directories", payload)
			ctrl.MakeDirs()
			assertFilePathError(t, rec, http.StatusBadRequest, model.ErrorCodeInvalidRequest)
		})
	}
}

// Preserve the native diagnostic and its original errno when classifying a
// lookup as missing. Already classified errors must not be wrapped again.
func TestFileLookupErrorPreservesDiagnostic(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("original"), 0o644))
	_, err := os.Lstat(filepath.Join(file, "child"))
	require.Error(t, err)
	require.ErrorIs(t, err, syscall.ENOTDIR)
	got := fileLookupError(err)
	require.ErrorIs(t, got, fs.ErrNotExist)
	require.ErrorIs(t, got, syscall.ENOTDIR)
	require.Equal(t, err.Error(), got.Error())
	require.Equal(t, got.Error(), fileLookupError(got).Error())
}

// Windows aliases ENOTDIR to ERROR_PATH_NOT_FOUND, which does not by itself
// establish that a directory creation is blocked by a non-directory. Use an
// absent local path to exercise that ambiguous error without an external volume.
func TestDirectoryCreateErrorWindowsAmbiguousPath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows error alias")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	err := &os.PathError{Op: "mkdir", Path: missing, Err: syscall.ENOTDIR}
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Same(t, err, directoryCreateError(err))
	require.False(t, errors.Is(directoryCreateError(err), errNotDirectory))
}

func assertOrdinaryFileUnchanged(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, contents, string(got))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, mode, info.Mode())
}

func assertFilePathError(t *testing.T, rec *httptest.ResponseRecorder, status int, code model.ErrorCode) {
	t.Helper()
	assert.Equal(t, status, rec.Code, rec.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, code, resp.Code)
	if status == http.StatusNotFound {
		assert.Equal(t, 1, strings.Count(resp.Message, "file not found"), resp.Message)
		assert.NotContains(t, resp.Message, "file does not exist: ")
	}
}
