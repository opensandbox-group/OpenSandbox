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
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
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

func TestFilesystemControllerChmodFilesRejectsNonOctalMode(t *testing.T) {
	target := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(target, nil, 0o644))
	payload := []byte(`{"` + filepath.ToSlash(target) + `": {"mode": 789}}`)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/permissions", payload)

	ctrl.ChmodFiles()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

func TestFilesystemControllerMakeDirsRejectsNonOctalModeBeforeCreating(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	payload := []byte(`{"` + filepath.ToSlash(dir) + `": {"mode": 789}}`)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/directories", payload)

	ctrl.MakeDirs()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	_, err := os.Stat(dir)
	require.True(t, os.IsNotExist(err), "a refused request left the directory behind: %v", err)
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
