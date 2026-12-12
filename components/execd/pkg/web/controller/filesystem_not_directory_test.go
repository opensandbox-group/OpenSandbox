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
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func requireNotDirectoryResponse(t *testing.T, rec *httptest.ResponseRecorder, file string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
	require.Contains(t, resp.Message, file)
}

// A move whose destination lies below a file is the client's mistake, not a
// missing source: the source exists, so the answer must not be 404.
func TestFilesystemControllerRenameFilesReturnsBadRequestForDestThroughFile(t *testing.T) {
	tmpDir := t.TempDir()
	src := filepath.Join(tmpDir, "src.txt")
	require.NoError(t, os.WriteFile(src, []byte("src"), 0o644))
	file := filepath.Join(tmpDir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("file"), 0o644))
	payload, err := json.Marshal([]model.RenameFileItem{{Src: src, Dest: filepath.Join(file, "x")}})
	require.NoError(t, err)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

	ctrl.RenameFiles()

	requireNotDirectoryResponse(t, rec, file)
	content, err := os.ReadFile(src)
	require.NoError(t, err)
	require.Equal(t, "src", string(content), "the source stays where it was")
	content, err = os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "file", string(content))
}

// A directory cannot be created below a file, nor where a file is.
func TestFilesystemControllerMakeDirsReturnsBadRequestThroughFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("file"), 0o644))

	for name, dir := range map[string]string{
		"below a file": filepath.Join(file, "sub"),
		"at a file":    file,
	} {
		t.Run(name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]model.Permission{dir: {Mode: 755}})
			require.NoError(t, err)
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/directories", payload)

			ctrl.MakeDirs()

			requireNotDirectoryResponse(t, rec, file)
			info, err := os.Lstat(file)
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular(), "the file stays a file")
		})
	}
}

// An upload below a file cannot create its directory either.
func TestFilesystemControllerUploadFileReturnsBadRequestThroughFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("file"), 0o644))

	for name, target := range map[string]string{
		"directly below a file": filepath.Join(file, "y.txt"),
		"deeper below a file":   filepath.Join(file, "x", "y.txt"),
	} {
		t.Run(name, func(t *testing.T) {
			body := &bytes.Buffer{}
			writer := multipart.NewWriter(body)
			metadata, err := writer.CreateFormFile("metadata", "metadata")
			require.NoError(t, err)
			require.NoError(t, json.NewEncoder(metadata).Encode(map[string]any{"path": target}))
			content, err := writer.CreateFormFile("file", "y.txt")
			require.NoError(t, err)
			_, err = content.Write([]byte("uploaded"))
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/upload", body.Bytes())
			ctrl.ctx.Request.Header.Set("Content-Type", writer.FormDataContentType())

			ctrl.UploadFile()

			requireNotDirectoryResponse(t, rec, file)
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, "file", string(data), "the file stays as it was")
		})
	}
}
