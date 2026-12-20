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
	"time"

	"github.com/stretchr/testify/require"
)

// uploadFileWithMetadata posts one multipart metadata/file pair to the upload
// route and returns the response recorder.
func uploadFileWithMetadata(t *testing.T, target string, metadata []byte, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	metadataPart, err := writer.CreateFormFile("metadata", "metadata")
	require.NoError(t, err)
	_, err = metadataPart.Write(metadata)
	require.NoError(t, err)
	filePart, err := writer.CreateFormFile("file", filepath.Base(target))
	require.NoError(t, err)
	_, err = filePart.Write(content)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/upload", body.Bytes())
	ctrl.ctx.Request.Header.Set("Content-Type", writer.FormDataContentType())
	ctrl.UploadFile()
	return rec
}

// An upload that carries modified_at must restore the caller's original mtime
// instead of the time the restore happened, and apply it after the requested
// mode.
func TestUploadFileAppliesModifiedAt(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "restored.txt")
	want := time.Unix(1_600_000_000, 123_456_789).UTC()

	metadata, err := json.Marshal(map[string]any{
		"path":        target,
		"mode":        644,
		"modified_at": want.Format(time.RFC3339Nano),
	})
	require.NoError(t, err)

	resp := uploadFileWithMetadata(t, target, metadata, []byte("restored payload"))
	require.Equal(t, http.StatusOK, resp.Code)

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "restored payload", string(got))

	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, want.UnixNano(), info.ModTime().UnixNano())
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

// Omitting modified_at keeps the existing behavior: the upload's own write
// time is the file mtime.
func TestUploadFileWithoutModifiedAtKeepsWriteTime(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "fresh.txt")
	before := time.Now().Add(-time.Minute)

	metadata, err := json.Marshal(map[string]any{"path": target, "mode": 644})
	require.NoError(t, err)

	resp := uploadFileWithMetadata(t, target, metadata, []byte("payload"))
	require.Equal(t, http.StatusOK, resp.Code)

	info, err := os.Stat(target)
	require.NoError(t, err)
	require.False(t, info.ModTime().Before(before), "a plain upload should keep its write time")
}

// An invalid timestamp is a metadata error, matching the other malformed
// metadata fields.
func TestUploadFileRejectsInvalidModifiedAt(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "bad-time.txt")

	metadata := []byte(`{"path":"` + filepath.ToSlash(target) + `","mode":644,"modified_at":"yesterday"}`)

	resp := uploadFileWithMetadata(t, target, metadata, []byte("payload"))
	require.Equal(t, http.StatusBadRequest, resp.Code)

	_, err := os.Stat(target)
	require.ErrorIs(t, err, os.ErrNotExist)
}
