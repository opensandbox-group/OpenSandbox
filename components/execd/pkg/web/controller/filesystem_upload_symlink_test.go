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
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// uploadForm returns the multipart body of an upload of content with metadata,
// and its content type.
func uploadForm(t *testing.T, metadata map[string]any, content string) ([]byte, string) {
	t.Helper()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	metadataPart, err := writer.CreateFormFile("metadata", "metadata")
	require.NoError(t, err)
	require.NoError(t, json.NewEncoder(metadataPart).Encode(metadata))
	filePart, err := writer.CreateFormFile("file", "upload")
	require.NoError(t, err)
	_, err = filePart.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return body.Bytes(), writer.FormDataContentType()
}

func uploadWithMetadata(t *testing.T, metadata map[string]any, content string) *httptest.ResponseRecorder {
	t.Helper()
	body, contentType := uploadForm(t, metadata, content)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/upload", body)
	ctrl.ctx.Request.Header.Set("Content-Type", contentType)
	ctrl.UploadFile()
	return rec
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func requireRegularFile(t *testing.T, path, content string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "%s must be a regular file, is %s", path, info.Mode())
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, string(got))
	return info
}

func requireSymlink(t *testing.T, path, target string) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink, "%s must still be a symlink", path)
	got, err := os.Readlink(path)
	require.NoError(t, err)
	require.Equal(t, target, got)
}

func TestUploadFileReplaceSymlinkReplacesLinkToFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	require.NoError(t, os.WriteFile(target, []byte("target"), 0o600))
	link := filepath.Join(dir, "link")
	symlinkOrSkip(t, target, link)
	before, err := os.Stat(target)
	require.NoError(t, err)

	rec := uploadWithMetadata(t, map[string]any{"path": link, "replace_symlink": true}, "uploaded")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	replaced := requireRegularFile(t, link, "uploaded")
	after := requireRegularFile(t, target, "target")
	require.True(t, os.SameFile(before, after), "the link's target must be left as it was")
	require.Equal(t, before.Mode(), after.Mode())
	requireNoUploadStaging(t, dir)

	// Nothing is taken from where the link led: the file has a new upload's mode.
	fresh := filepath.Join(dir, "fresh.txt")
	rec = uploadWithMetadata(t, map[string]any{"path": fresh}, "fresh")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, requireRegularFile(t, fresh, "fresh").Mode(), replaced.Mode())
}

func TestUploadFileReplaceSymlinkReplacesDanglingLink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "dangling")
	symlinkOrSkip(t, "missing.txt", link)

	rec := uploadWithMetadata(t, map[string]any{"path": link, "replace_symlink": true, "mode": 640}, "uploaded")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	info := requireRegularFile(t, link, "uploaded")
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	}
	_, err := os.Lstat(filepath.Join(dir, "missing.txt"))
	require.ErrorIs(t, err, os.ErrNotExist, "nothing may be created where the link led")
	requireNoUploadStaging(t, dir)
}

func TestUploadFileReplaceSymlinkReplacesLinkToDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a link to a directory is a directory reparse point that a file cannot be renamed over")
	}
	dir := t.TempDir()
	targetDir := filepath.Join(dir, "target")
	require.NoError(t, os.Mkdir(targetDir, 0o755))
	link := filepath.Join(dir, "link")
	symlinkOrSkip(t, targetDir, link)

	rec := uploadWithMetadata(t, map[string]any{"path": link, "replace_symlink": true}, "uploaded")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	requireRegularFile(t, link, "uploaded")
	entries, err := os.ReadDir(targetDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// Without the option, or with it false, an upload keeps writing to where a
// final-component link leads.
func TestUploadFileWithoutReplaceSymlinkWritesThroughLink(t *testing.T) {
	for name, metadata := range map[string]map[string]any{
		"omitted": {},
		"false":   {"replace_symlink": false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "target.txt")
			require.NoError(t, os.WriteFile(target, []byte("target"), 0o644))
			link := filepath.Join(dir, "link")
			symlinkOrSkip(t, target, link)
			metadata["path"] = link

			rec := uploadWithMetadata(t, metadata, "uploaded")

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			requireSymlink(t, link, target)
			requireRegularFile(t, target, "uploaded")
		})
	}
}

func TestUploadFileReplaceSymlinkFollowsParentLinks(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	require.NoError(t, os.Mkdir(realDir, 0o755))
	linkDir := filepath.Join(dir, "linked")
	symlinkOrSkip(t, realDir, linkDir)

	rec := uploadWithMetadata(t, map[string]any{"path": filepath.Join(linkDir, "file.txt"), "replace_symlink": true}, "uploaded")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	requireSymlink(t, linkDir, realDir)
	requireRegularFile(t, filepath.Join(realDir, "file.txt"), "uploaded")
}

// The in-place write an upload otherwise falls back to when its directory is
// not writable would write through a link put at the path, so the option
// fails the upload instead.
func TestUploadFileReplaceSymlinkNeverWritesInPlace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not model directory write permission this way")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "notes.md")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o666))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if probe, err := os.CreateTemp(dir, ".probe-"); err == nil {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
		t.Skip("directory stays writable for this process")
	}

	rec := uploadWithMetadata(t, map[string]any{"path": target, "replace_symlink": true}, "new")

	require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, rec.Body.String())
	requireRegularFile(t, target, "old")
}

// The owner, group and mode go on the staged file before it is renamed, so one
// that cannot be applied fails the upload with the path untouched.
func TestUploadFileReplaceSymlinkAppliesPermissionBeforeRename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uploads do not apply an owner")
	}
	if os.Geteuid() == 0 {
		t.Skip("root may give a file any owner")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	require.NoError(t, os.WriteFile(target, []byte("target"), 0o644))
	link := filepath.Join(dir, "link")
	symlinkOrSkip(t, target, link)

	rec := uploadWithMetadata(t, map[string]any{"path": link, "replace_symlink": true, "owner": "0"}, "uploaded")

	require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, rec.Body.String())
	requireSymlink(t, link, target)
	requireRegularFile(t, target, "target")
	requireNoUploadStaging(t, dir)
}
