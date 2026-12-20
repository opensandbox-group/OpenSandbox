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
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
// instead of the time the restore happened, while keeping the requested mode.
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

// The mtime is stamped on the staging inode before the rename publishes it, so
// a second upload replacing the path right after the rename cannot end up with
// the first upload's timestamp.
func TestUploadFileStampsStagingFileBeforePublish(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new file"
		if existing {
			name = "existing file"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "notes.txt")
			if existing {
				require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))
			}
			want := time.Unix(1_600_000_000, 123_456_789).UTC()

			var stampedPath string
			stampedBeforePublish := false
			previous := uploadSetModifiedTime
			uploadSetModifiedTime = func(path string, mtime time.Time) error {
				stampedPath = path
				if existing {
					got, err := os.ReadFile(target)
					stampedBeforePublish = err == nil && string(got) == "old"
				} else {
					_, err := os.Stat(target)
					stampedBeforePublish = errors.Is(err, os.ErrNotExist)
				}
				return previous(path, mtime)
			}
			t.Cleanup(func() { uploadSetModifiedTime = previous })

			metadata, err := json.Marshal(map[string]any{
				"path":        target,
				"mode":        644,
				"modified_at": want.Format(time.RFC3339Nano),
			})
			require.NoError(t, err)

			resp := uploadFileWithMetadata(t, target, metadata, []byte("new"))
			require.Equal(t, http.StatusOK, resp.Code)

			require.True(t, stampedBeforePublish, "mtime was not stamped before the file was published")
			require.True(t, isUploadStagingName(filepath.Base(stampedPath)), "stamped %q, want a staging file", stampedPath)
			require.Equal(t, dir, filepath.Dir(stampedPath))
			got, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, "new", string(got))
			info, err := os.Stat(target)
			require.NoError(t, err)
			require.Equal(t, want.UnixNano(), info.ModTime().UnixNano())
			requireNoUploadStaging(t, dir)
		})
	}
}

// A failed timestamp call must abort the upload before publishing, leaving an
// existing destination untouched and a new path absent.
func TestUploadFileModifiedAtFailureKeepsDestination(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new file"
		if existing {
			name = "existing file"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "notes.txt")
			oldTime := time.Unix(1_500_000_000, 0).UTC()
			if existing {
				require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))
				require.NoError(t, os.Chtimes(target, oldTime, oldTime))
			}

			previous := uploadSetModifiedTime
			uploadSetModifiedTime = func(string, time.Time) error {
				return errors.New("utimensat failed")
			}
			t.Cleanup(func() { uploadSetModifiedTime = previous })

			metadata, err := json.Marshal(map[string]any{
				"path":        target,
				"modified_at": time.Unix(1_600_000_000, 0).UTC().Format(time.RFC3339Nano),
			})
			require.NoError(t, err)

			resp := uploadFileWithMetadata(t, target, metadata, []byte("new"))
			require.Equal(t, http.StatusInternalServerError, resp.Code)
			requireNoUploadStaging(t, dir)
			if !existing {
				_, err := os.Stat(target)
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			got, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, "old", string(got))
			info, err := os.Stat(target)
			require.NoError(t, err)
			require.Equal(t, oldTime.Unix(), info.ModTime().Unix())
		})
	}
}

// The legacy in-place fallback has no staging inode, so it stamps the
// destination after writing it.
func TestWriteUploadStreamInPlaceFallbackAppliesModifiedAt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not model directory write permission this way")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "notes.md")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o666))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	probe, probeErr := os.CreateTemp(dir, ".probe-")
	if probeErr == nil {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
		t.Skip("directory stays writable for this process")
	}

	want := time.Unix(1_600_000_000, 0).UTC()
	uerr := writeUploadStream(target, bytes.NewReader([]byte("new")), &want)

	require.Nil(t, uerr)
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "new", string(got))
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, want.UnixNano(), info.ModTime().UnixNano())
}
