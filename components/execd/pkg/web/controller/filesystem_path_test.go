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
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
	"github.com/stretchr/testify/require"
)

func literalFilePaths(t *testing.T, literal bool) {
	t.Helper()
	previous := flag.LiteralFilePaths
	flag.LiteralFilePaths = literal
	t.Cleanup(func() { flag.LiteralFilePaths = previous })
}

// literalFixture is a directory named "$HOME" holding file.txt: a name the
// default expansion cannot reach.
func literalFixture(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "$HOME")
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("content"), 0o644))
	return filepath.Join(dir, "file.txt")
}

func TestRequestPath(t *testing.T) {
	t.Setenv("EXECD_TEST_DIR", "/expanded")
	t.Setenv("EXECD_TEST_EMPTY", "")

	literalFilePaths(t, false)
	got, err := requestPath("/base/$EXECD_TEST_DIR/file.txt")
	require.NoError(t, err)
	require.Equal(t, "/base//expanded/file.txt", got)
	_, err = absRequestPath("/base/$EXECD_TEST_UNDEFINED/file.txt")
	require.Error(t, err)
	for _, path := range []string{"", "$EXECD_TEST_EMPTY", "${EXECD_TEST_EMPTY}"} {
		_, err = absRequestPath(path)
		require.Error(t, err, "path %q", path)
	}

	literalFilePaths(t, true)
	got, err = requestPath("/base/$EXECD_TEST_DIR/file.txt")
	require.NoError(t, err)
	require.Equal(t, "/base/$EXECD_TEST_DIR/file.txt", got)
	got, err = absRequestPath("/base/$EXECD_TEST_UNDEFINED/~/file.txt")
	require.NoError(t, err)
	require.Equal(t, filepath.Clean("/base/$EXECD_TEST_UNDEFINED/~/file.txt"), got)
	_, err = absRequestPath("")
	require.Error(t, err)
}

func TestFilesystemControllerLiteralFilePaths(t *testing.T) {
	file := literalFixture(t)
	info := fmt.Sprintf("/files/info?path=%s", url.QueryEscape(file))
	download := fmt.Sprintf("/files/download?path=%s", url.QueryEscape(file))

	t.Run("expanded by default", func(t *testing.T) {
		literalFilePaths(t, false)
		ctrl, rec := newFilesystemController(t, http.MethodGet, info, nil)
		ctrl.GetFilesInfo()
		require.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("taken as written", func(t *testing.T) {
		literalFilePaths(t, true)
		ctrl, rec := newFilesystemController(t, http.MethodGet, info, nil)
		ctrl.GetFilesInfo()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		ctrl, rec = newFilesystemController(t, http.MethodGet, download, nil)
		ctrl.DownloadFile()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "content", rec.Body.String())

		target := filepath.Join(filepath.Dir(file), "new.txt")
		resolved, uerr := resolveUploadTarget(target, model.Permission{})
		require.Nil(t, uerr)
		require.Nil(t, writeUploadStream(resolved, bytes.NewReader([]byte("new"))))
		require.FileExists(t, target)

		ctrl, rec = newFilesystemController(t, http.MethodDelete, fmt.Sprintf("/files?path=%s", url.QueryEscape(file)), nil)
		ctrl.RemoveFiles()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoFileExists(t, file)
	})
}
