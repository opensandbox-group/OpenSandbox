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
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
	"github.com/stretchr/testify/require"
)

func TestFileErrorStatus(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   model.ErrorCode
	}{
		{"access denied", &fs.PathError{Op: "lstat", Path: "/x", Err: fs.ErrPermission}, http.StatusForbidden, model.ErrorCodePermissionDenied},
		{"other failure", &fs.PathError{Op: "lstat", Path: "/x", Err: errors.New("input/output error")}, http.StatusInternalServerError, model.ErrorCodeRuntimeError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, code := fileErrorStatus(tc.err)
			require.Equal(t, tc.status, status)
			require.Equal(t, tc.code, code)
		})
	}
}

// deniedDir is a directory with the given mode holding file.txt, for a check the
// process must be refused (lstatIn, readDir or createIn); it skips where the
// process is not (root, Windows).
func deniedDir(t *testing.T, mode os.FileMode, denied func(dir string) error) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permissions are unavailable")
	}
	dir := filepath.Join(t.TempDir(), "denied")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("content"), 0o644))
	require.NoError(t, os.Chmod(dir, mode))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	if err := denied(dir); !errors.Is(err, fs.ErrPermission) {
		t.Skipf("the process is not refused here (%v)", err)
	}
	return dir
}

func lstatIn(dir string) error {
	_, err := os.Lstat(filepath.Join(dir, "file.txt"))
	return err
}

func readDir(dir string) error {
	_, err := os.ReadDir(dir)
	return err
}

func createIn(dir string) error {
	f, err := os.CreateTemp(dir, "probe")
	if err == nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}
	return err
}

func requireErrorCode(t *testing.T, body []byte, code model.ErrorCode) {
	t.Helper()
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(body, &resp))
	require.Equal(t, code, resp.Code)
}

func TestFilesystemControllerGetFilesInfoReturnsForbiddenWhenAccessDenied(t *testing.T) {
	dir := deniedDir(t, 0o000, lstatIn)
	query := fmt.Sprintf("/files/info?path=%s", url.QueryEscape(filepath.Join(dir, "file.txt")))
	ctrl, rec := newFilesystemController(t, http.MethodGet, query, nil)

	ctrl.GetFilesInfo()

	require.Equal(t, http.StatusForbidden, rec.Code)
	requireErrorCode(t, rec.Body.Bytes(), model.ErrorCodePermissionDenied)
}

func TestFilesystemControllerRemoveFilesReturnsForbiddenWhenAccessDenied(t *testing.T) {
	dir := deniedDir(t, 0o500, createIn)
	query := fmt.Sprintf("/files?path=%s", url.QueryEscape(filepath.Join(dir, "file.txt")))
	ctrl, rec := newFilesystemController(t, http.MethodDelete, query, nil)

	ctrl.RemoveFiles()

	require.Equal(t, http.StatusForbidden, rec.Code)
	requireErrorCode(t, rec.Body.Bytes(), model.ErrorCodePermissionDenied)
	require.FileExists(t, filepath.Join(dir, "file.txt"))
}

func TestFilesystemControllerChmodFilesReturnsForbiddenWhenAccessDenied(t *testing.T) {
	dir := deniedDir(t, 0o000, lstatIn)
	body, err := json.Marshal(map[string]model.Permission{filepath.Join(dir, "file.txt"): {Mode: 600}})
	require.NoError(t, err)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/permissions", body)

	ctrl.ChmodFiles()

	require.Equal(t, http.StatusForbidden, rec.Code)
	requireErrorCode(t, rec.Body.Bytes(), model.ErrorCodePermissionDenied)
}

func TestFilesystemControllerRemoveDirsReturnsForbiddenWhenAccessDenied(t *testing.T) {
	dir := deniedDir(t, 0o500, createIn)
	query := fmt.Sprintf("/directories?path=%s", url.QueryEscape(filepath.Join(dir, "file.txt")))
	ctrl, rec := newFilesystemController(t, http.MethodDelete, query, nil)

	ctrl.RemoveDirs()

	require.Equal(t, http.StatusForbidden, rec.Code)
	requireErrorCode(t, rec.Body.Bytes(), model.ErrorCodePermissionDenied)
	require.FileExists(t, filepath.Join(dir, "file.txt"))
}

func TestFilesystemControllerListDirectoryReturnsForbiddenWhenAccessDenied(t *testing.T) {
	dir := deniedDir(t, 0o300, readDir)
	query := fmt.Sprintf("/directories/list?path=%s", url.QueryEscape(dir))
	ctrl, rec := newFilesystemController(t, http.MethodGet, query, nil)

	ctrl.ListDirectory()

	require.Equal(t, http.StatusForbidden, rec.Code)
	requireErrorCode(t, rec.Body.Bytes(), model.ErrorCodePermissionDenied)
}

func TestWriteUploadStreamReturnsForbiddenWhenAccessDenied(t *testing.T) {
	dir := deniedDir(t, 0o500, createIn)

	uerr := writeUploadStream(filepath.Join(dir, "new.txt"), bytes.NewReader([]byte("new")))

	require.NotNil(t, uerr)
	require.Equal(t, http.StatusForbidden, uerr.status)
	require.Equal(t, model.ErrorCodePermissionDenied, uerr.code)
	require.NoFileExists(t, filepath.Join(dir, "new.txt"))
}
