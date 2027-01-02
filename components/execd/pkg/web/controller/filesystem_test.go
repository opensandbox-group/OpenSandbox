// Copyright 2025 The OpenSandbox Authors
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
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func newFilesystemController(t *testing.T, method, rawURL string, body []byte) (*FilesystemController, *httptest.ResponseRecorder) {
	t.Helper()
	ctx, rec := newTestContext(method, rawURL, body)
	ctrl := NewFilesystemController(ctx)
	return ctrl, rec
}

func TestFilesystemControllerGetFilesInfo(t *testing.T) {
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "foo.txt")
	require.NoError(t, os.WriteFile(target, []byte("demo"), 0o644))

	query := fmt.Sprintf("/files/info?path=%s", url.QueryEscape(target))
	ctrl, rec := newFilesystemController(t, http.MethodGet, query, nil)

	ctrl.GetFilesInfo()

	require.Equal(t, http.StatusOK, rec.Code)
	var resp map[string]model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	info, ok := resp[target]
	require.True(t, ok, "response missing entry for %s", target)
	require.NotEmpty(t, info.Path)
	require.Equal(t, "file", info.Type)
	require.NotZero(t, info.Size)
}

func TestFilesystemControllerGetFilesInfoReportsSymlink(t *testing.T) {
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "target.txt")
	linkPath := filepath.Join(tmpDir, "link.txt")
	require.NoError(t, os.WriteFile(target, []byte("demo"), 0o644))
	if err := os.Symlink(target, linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	query := fmt.Sprintf("/files/info?path=%s", url.QueryEscape(linkPath))
	ctrl, rec := newFilesystemController(t, http.MethodGet, query, nil)

	ctrl.GetFilesInfo()

	require.Equal(t, http.StatusOK, rec.Code)
	var resp map[string]model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	info, ok := resp[linkPath]
	require.True(t, ok, "response missing entry for %s", linkPath)
	require.Equal(t, "symlink", info.Type)
}

func TestFilesystemControllerGetFilesInfoReturnsNotFoundForMissingPath(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "definitely-does-not-exist.txt")
	query := fmt.Sprintf("/files/info?path=%s", url.QueryEscape(missing))
	ctrl, rec := newFilesystemController(t, http.MethodGet, query, nil)

	ctrl.GetFilesInfo()

	require.Equal(t, http.StatusNotFound, rec.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeFileNotFound, resp.Code)
}

func TestFilesystemControllerRenameFilesReturnsNotFoundForMissingSource(t *testing.T) {
	tmpDir := t.TempDir()
	missingSrc := filepath.Join(tmpDir, "missing.txt")
	dst := filepath.Join(tmpDir, "dest.txt")
	payload, err := json.Marshal([]model.RenameFileItem{{Src: missingSrc, Dest: dst}})
	require.NoError(t, err)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

	ctrl.RenameFiles()

	require.Equal(t, http.StatusNotFound, rec.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeFileNotFound, resp.Code)
}

func TestFilesystemControllerRenameFilesReturnsBadRequestForExistingDest(t *testing.T) {
	tmpDir := t.TempDir()
	src := filepath.Join(tmpDir, "src.txt")
	dst := filepath.Join(tmpDir, "dest.txt")
	require.NoError(t, os.WriteFile(src, []byte("src"), 0o644))
	require.NoError(t, os.WriteFile(dst, []byte("dst"), 0o644))
	payload, err := json.Marshal([]model.RenameFileItem{{Src: src, Dest: dst}})
	require.NoError(t, err)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

	ctrl.RenameFiles()

	require.Equal(t, http.StatusBadRequest, rec.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
	require.Contains(t, resp.Message, "destination path already exists")
	// Both files stay as they were.
	content, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "dst", string(content))
	require.FileExists(t, src)
}

// A directory cannot move below itself. The request is refused as a bad one
// before anything is created, so no empty directory is left inside the source.
func TestFilesystemControllerRenameFilesRejectsMoveIntoItself(t *testing.T) {
	tmpDir := t.TempDir()
	src := filepath.Join(tmpDir, "src")
	require.NoError(t, os.Mkdir(src, 0o755))
	payload, err := json.Marshal([]model.RenameFileItem{{Src: src, Dest: filepath.Join(src, "sub", "moved")}})
	require.NoError(t, err)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

	ctrl.RenameFiles()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	require.Empty(t, entries, "the failed move created a directory inside the source")
}

// The check follows symbolic links: a destination reached through a link that
// leaves the source is a valid move, and so is moving a link into its target.
func TestFilesystemControllerRenameFilesAllowsMovesThroughSymlinks(t *testing.T) {
	t.Run("destination through a link out of the source", func(t *testing.T) {
		tmpDir := t.TempDir()
		src := filepath.Join(tmpDir, "src")
		target := filepath.Join(tmpDir, "target")
		require.NoError(t, os.Mkdir(src, 0o755))
		require.NoError(t, os.Mkdir(target, 0o755))
		if err := os.Symlink(target, filepath.Join(src, "out")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		payload, err := json.Marshal([]model.RenameFileItem{{Src: src, Dest: filepath.Join(src, "out", "moved")}})
		require.NoError(t, err)
		ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

		ctrl.RenameFiles()

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.DirExists(t, filepath.Join(target, "moved"))
	})

	t.Run("link moved into its target", func(t *testing.T) {
		tmpDir := t.TempDir()
		target := filepath.Join(tmpDir, "target")
		link := filepath.Join(tmpDir, "link")
		require.NoError(t, os.Mkdir(target, 0o755))
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		payload, err := json.Marshal([]model.RenameFileItem{{Src: link, Dest: filepath.Join(link, "moved")}})
		require.NoError(t, err)
		ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

		ctrl.RenameFiles()

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		info, err := os.Lstat(filepath.Join(target, "moved"))
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&os.ModeSymlink, "the link itself should have moved")
	})

	t.Run("destination through a link back into the source", func(t *testing.T) {
		tmpDir := t.TempDir()
		src := filepath.Join(tmpDir, "src")
		require.NoError(t, os.Mkdir(src, 0o755))
		back := filepath.Join(tmpDir, "back")
		if err := os.Symlink(src, back); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		payload, err := json.Marshal([]model.RenameFileItem{{Src: src, Dest: filepath.Join(back, "sub", "moved")}})
		require.NoError(t, err)
		ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

		ctrl.RenameFiles()

		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		entries, err := os.ReadDir(src)
		require.NoError(t, err)
		require.Empty(t, entries, "the failed move created a directory inside the source")
	})
}

func TestFilesystemControllerRemoveFilesReturnsBadRequestForDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "subdir")
	require.NoError(t, os.Mkdir(dir, 0o755))
	ctrl, rec := newFilesystemController(t, http.MethodDelete, "/files?path="+url.QueryEscape(dir), nil)

	ctrl.RemoveFiles()

	require.Equal(t, http.StatusBadRequest, rec.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
	require.Contains(t, resp.Message, "path is a directory")
	require.DirExists(t, dir)
}

func TestFilesystemControllerRemoveDirsReturnsBadRequestForFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keep.txt")
	require.NoError(t, os.WriteFile(file, []byte("keep"), 0o644))
	ctrl, rec := newFilesystemController(t, http.MethodDelete, "/directories?path="+url.QueryEscape(file), nil)

	ctrl.RemoveDirs()

	require.Equal(t, http.StatusBadRequest, rec.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
	require.Contains(t, resp.Message, "path is not a directory")
	require.FileExists(t, file)
}

func TestFilesystemControllerRemoveDirsRemovesLinkToDirectory(t *testing.T) {
	tmpDir := t.TempDir()
	targetDir := filepath.Join(tmpDir, "target")
	linkPath := filepath.Join(tmpDir, "link")
	require.NoError(t, os.Mkdir(targetDir, 0o755))
	if err := os.Symlink(targetDir, linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	ctrl, rec := newFilesystemController(t, http.MethodDelete, "/directories?path="+url.QueryEscape(linkPath), nil)

	ctrl.RemoveDirs()

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, err := os.Lstat(linkPath)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.DirExists(t, targetDir)
}

func TestFilesystemControllerRenameFilesRejectsEmptyPaths(t *testing.T) {
	t.Setenv("EXECD_RENAME_EMPTY_PATH", "")
	tests := []struct {
		name  string
		field string
		omit  bool
		value string
	}{
		{name: "missing_src", field: "src", omit: true},
		{name: "empty_src", field: "src"},
		{name: "missing_dest", field: "dest", omit: true},
		{name: "empty_dest", field: "dest"},
		// No "${}" case: expansion substitutes only valid variable names, so
		// "${}" stays literal (see pathutil.ExpandPathWithEnv) and is not an
		// empty-expanded path. "Expands to empty" is covered by empty_env_src
		// and empty_env_dest below.
		{name: "empty_env_src", field: "src", value: "$EXECD_RENAME_EMPTY_PATH"},
		{name: "empty_env_dest", field: "dest", value: "$EXECD_RENAME_EMPTY_PATH"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			workDir := filepath.Join(root, "cwd")
			require.NoError(t, os.Mkdir(workDir, 0o755))
			t.Chdir(workDir)
			originalCwd, err := os.Getwd()
			require.NoError(t, err)

			firstSrc := filepath.Join(root, "first.txt")
			badSrc := filepath.Join(root, "invalid.txt")
			lastSrc := filepath.Join(root, "last.txt")
			marker := filepath.Join(workDir, "marker.txt")
			sources := []string{firstSrc, badSrc, lastSrc, marker}
			for _, src := range sources {
				require.NoError(t, os.WriteFile(src, []byte(src), 0o644))
			}
			outputDir := filepath.Join(root, "renamed")
			firstDest := filepath.Join(outputDir, "first.txt")
			badDest := filepath.Join(root, "moved-cwd")
			lastDest := filepath.Join(outputDir, "last.txt")
			invalid := map[string]string{"src": badSrc, "dest": badDest}
			if tt.omit {
				delete(invalid, tt.field)
			} else {
				invalid[tt.field] = tt.value
			}
			payload, err := json.Marshal([]map[string]string{
				{"src": firstSrc, "dest": firstDest},
				invalid,
				{"src": lastSrc, "dest": lastDest},
			})
			require.NoError(t, err)
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

			ctrl.RenameFiles()

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
			}
			require.DirExists(t, workDir, "the daemon's working directory was moved")
			cwd, err := os.Getwd()
			require.NoError(t, err)
			require.Equal(t, originalCwd, cwd)
			for _, src := range sources {
				content, err := os.ReadFile(src)
				require.NoError(t, err, "source changed: %s", src)
				require.Equal(t, src, string(content))
			}
			for _, dest := range []string{firstDest, badDest, lastDest, outputDir} {
				_, err := os.Stat(dest)
				require.ErrorIs(t, err, os.ErrNotExist, "destination created: %s", dest)
			}
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
		})
	}
}

func TestFilesystemControllerRenameFilesPreservesExpansionErrors(t *testing.T) {
	t.Setenv("EXECD_RENAME_UNDEFINED_PATH", "")
	require.NoError(t, os.Unsetenv("EXECD_RENAME_UNDEFINED_PATH"))
	for _, field := range []string{"src", "dest"} {
		t.Run(field, func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "source.txt")
			dest := filepath.Join(root, "destination.txt")
			require.NoError(t, os.WriteFile(src, []byte(src), 0o644))
			item := map[string]string{"src": src, "dest": dest}
			item[field] = "$EXECD_RENAME_UNDEFINED_PATH"
			payload, err := json.Marshal([]map[string]string{item})
			require.NoError(t, err)
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

			ctrl.RenameFiles()

			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, model.ErrorCodeRuntimeError, resp.Code)
			content, err := os.ReadFile(src)
			require.NoError(t, err)
			require.Equal(t, src, string(content))
			require.NoFileExists(t, dest)
		})
	}
}

func TestFilesystemControllerRenameFilesValidBatch(t *testing.T) {
	root := t.TempDir()
	items := []model.RenameFileItem{
		{Src: filepath.Join(root, "first.txt"), Dest: filepath.Join(root, "moved-first.txt")},
		{Src: filepath.Join(root, "last.txt"), Dest: filepath.Join(root, "moved-last.txt")},
	}
	for _, item := range items {
		require.NoError(t, os.WriteFile(item.Src, []byte(item.Src), 0o644))
	}
	payload, err := json.Marshal(items)
	require.NoError(t, err)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/mv", payload)

	ctrl.RenameFiles()

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, item := range items {
		content, err := os.ReadFile(item.Dest)
		require.NoError(t, err)
		require.Equal(t, item.Src, string(content))
		require.NoFileExists(t, item.Src)
	}
}

func TestFilesystemControllerSearchFiles(t *testing.T) {
	tmpDir := t.TempDir()
	a := filepath.Join(tmpDir, "alpha.txt")
	b := filepath.Join(tmpDir, "beta.log")
	require.NoError(t, os.WriteFile(a, []byte("alpha"), 0o644))
	require.NoError(t, os.WriteFile(b, []byte("beta"), 0o644))

	rawURL := fmt.Sprintf("/files/search?path=%s&pattern=%s", url.QueryEscape(tmpDir), url.QueryEscape("*.txt"))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.SearchFiles()

	require.Equal(t, http.StatusOK, rec.Code)
	var files []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &files))
	require.Len(t, files, 1)
	require.Equal(t, a, files[0].Path)
	require.Equal(t, "file", files[0].Type)
}

// The Windows CI job runs only tests with "_Windows" in the name.
func TestSearchFiles_WindowsSlashPattern(t *testing.T) {
	tmpDir := t.TempDir()
	top := filepath.Join(tmpDir, "top.py")
	deep := filepath.Join(tmpDir, "src", "deep.py")
	require.NoError(t, os.Mkdir(filepath.Dir(deep), 0o755))
	for _, file := range []string{top, deep, filepath.Join(tmpDir, "note.txt")} {
		require.NoError(t, os.WriteFile(file, nil, 0o644))
	}

	for pattern, want := range map[string][]string{
		"**/*.py":   {top, deep},
		"src/":      {},
		"[t/]op.py": {top},
	} {
		t.Run(pattern, func(t *testing.T) {
			rawURL := fmt.Sprintf("/files/search?path=%s&pattern=%s", url.QueryEscape(tmpDir), url.QueryEscape(pattern))
			ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

			ctrl.SearchFiles()

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var files []model.FileInfo
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &files))
			paths := make([]string, 0, len(files))
			for _, file := range files {
				paths = append(paths, file.Path)
			}
			require.ElementsMatch(t, want, paths)
		})
	}
}

func TestFilesystemControllerSearchFilesRejectsInvalidPattern(t *testing.T) {
	populated := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(populated, "alpha.txt"), []byte("alpha"), 0o644))

	for name, dir := range map[string]string{"populated": populated, "empty": t.TempDir()} {
		t.Run(name, func(t *testing.T) {
			rawURL := fmt.Sprintf("/files/search?path=%s&pattern=%s", url.QueryEscape(dir), url.QueryEscape("["))
			ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

			ctrl.SearchFiles()

			require.Equal(t, http.StatusBadRequest, rec.Code)
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
			require.Equal(t, "invalid pattern [", resp.Message)
		})
	}
}

func TestFilesystemControllerSearchFilesMatchesLiteralBang(t *testing.T) {
	tmpDir := t.TempDir()
	bang := filepath.Join(tmpDir, "report!.txt")
	require.NoError(t, os.WriteFile(bang, []byte("bang"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "report.txt"), []byte("plain"), 0o644))

	rawURL := fmt.Sprintf("/files/search?path=%s&pattern=%s", url.QueryEscape(tmpDir), url.QueryEscape("report!*"))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.SearchFiles()

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var files []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &files))
	require.Len(t, files, 1)
	require.Equal(t, bang, files[0].Path)
}

func TestFilesystemControllerSearchFilesNegatedGroupKeepsRestOfPattern(t *testing.T) {
	tmpDir := t.TempDir()
	mainPy := filepath.Join(tmpDir, "main.py")
	for _, name := range []string{"main.py", "test_main.py", "README.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, name), []byte(name), 0o644))
	}

	rawURL := fmt.Sprintf("/files/search?path=%s&pattern=%s", url.QueryEscape(tmpDir), url.QueryEscape("!(test_*).py"))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.SearchFiles()

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var files []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &files))
	require.Len(t, files, 1)
	require.Equal(t, mainPy, files[0].Path)
}

func TestFilesystemControllerSearchFilesRejectsUnclosedNegation(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "alpha.txt"), []byte("alpha"), 0o644))

	rawURL := fmt.Sprintf("/files/search?path=%s&pattern=%s", url.QueryEscape(tmpDir), url.QueryEscape("!(*.log"))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.SearchFiles()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
}

func TestFilesystemControllerSearchFilesHidesUploadStaging(t *testing.T) {
	tmpDir := t.TempDir()
	visible := filepath.Join(tmpDir, "visible.txt")
	staging := filepath.Join(tmpDir, uploadTempPattern+"0123456789abcdef")
	require.NoError(t, os.WriteFile(visible, []byte("visible"), 0o644))
	require.NoError(t, os.WriteFile(staging, []byte("in flight"), 0o600))

	rawURL := fmt.Sprintf("/files/search?path=%s&pattern=%s", url.QueryEscape(tmpDir), url.QueryEscape("**"))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.SearchFiles()

	require.Equal(t, http.StatusOK, rec.Code)
	var files []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &files))
	require.Len(t, files, 1)
	require.Equal(t, visible, files[0].Path)
}

func TestFilesystemControllerListDirectoryDefaultDepth(t *testing.T) {
	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "alpha.txt")
	dirPath := filepath.Join(tmpDir, "nested")
	deepFile := filepath.Join(dirPath, "deep.txt")
	require.NoError(t, os.MkdirAll(dirPath, 0o755))
	require.NoError(t, os.WriteFile(filePath, []byte("alpha"), 0o644))
	require.NoError(t, os.WriteFile(deepFile, []byte("deep"), 0o644))

	rawURL := fmt.Sprintf("/directories/list?path=%s", url.QueryEscape(tmpDir))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.ListDirectory()

	require.Equal(t, http.StatusOK, rec.Code)
	var entries []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entries))
	require.Len(t, entries, 2)

	byPath := map[string]model.FileInfo{}
	for _, entry := range entries {
		byPath[entry.Path] = entry
	}
	require.Equal(t, "file", byPath[filePath].Type)
	require.Equal(t, "directory", byPath[dirPath].Type)
	require.NotContains(t, byPath, deepFile)
}

func TestFilesystemControllerListDirectoryHidesUploadStaging(t *testing.T) {
	tmpDir := t.TempDir()
	visible := filepath.Join(tmpDir, "visible.txt")
	staging := filepath.Join(tmpDir, uploadTempPattern+"0123456789abcdef")
	require.NoError(t, os.WriteFile(visible, []byte("visible"), 0o644))
	require.NoError(t, os.WriteFile(staging, []byte("in flight"), 0o600))

	rawURL := fmt.Sprintf("/directories/list?path=%s", url.QueryEscape(tmpDir))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.ListDirectory()

	require.Equal(t, http.StatusOK, rec.Code)
	var entries []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entries))
	require.Len(t, entries, 1)
	require.Equal(t, visible, entries[0].Path)
}

func TestFilesystemControllerListDirectoryDepth(t *testing.T) {
	tmpDir := t.TempDir()
	nested := filepath.Join(tmpDir, "nested")
	deeper := filepath.Join(nested, "deeper")
	deepFile := filepath.Join(nested, "deep.txt")
	tooDeep := filepath.Join(deeper, "too-deep.txt")
	require.NoError(t, os.MkdirAll(deeper, 0o755))
	require.NoError(t, os.WriteFile(deepFile, []byte("deep"), 0o644))
	require.NoError(t, os.WriteFile(tooDeep, []byte("too deep"), 0o644))

	rawURL := fmt.Sprintf("/directories/list?path=%s&depth=2", url.QueryEscape(tmpDir))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.ListDirectory()

	require.Equal(t, http.StatusOK, rec.Code)
	var entries []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entries))

	byPath := map[string]model.FileInfo{}
	for _, entry := range entries {
		byPath[entry.Path] = entry
	}
	require.Equal(t, "directory", byPath[nested].Type)
	require.Equal(t, "directory", byPath[deeper].Type)
	require.Equal(t, "file", byPath[deepFile].Type)
	require.NotContains(t, byPath, tooDeep)
}

func TestFilesystemControllerListDirectoryDepthZero(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "alpha.txt"), []byte("alpha"), 0o644))

	rawURL := fmt.Sprintf("/directories/list?path=%s&depth=0", url.QueryEscape(tmpDir))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.ListDirectory()

	require.Equal(t, http.StatusOK, rec.Code)
	var entries []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entries))
	require.Empty(t, entries)
}

func TestFilesystemControllerListDirectoryReportsSymlinkWithoutRecursing(t *testing.T) {
	tmpDir := t.TempDir()
	targetDir := filepath.Join(tmpDir, "target")
	linkPath := filepath.Join(tmpDir, "link")
	targetFile := filepath.Join(targetDir, "target.txt")
	require.NoError(t, os.MkdirAll(targetDir, 0o755))
	require.NoError(t, os.WriteFile(targetFile, []byte("target"), 0o644))
	if err := os.Symlink(targetDir, linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	rawURL := fmt.Sprintf("/directories/list?path=%s&depth=2", url.QueryEscape(tmpDir))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.ListDirectory()

	require.Equal(t, http.StatusOK, rec.Code)
	var entries []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entries))

	byPath := map[string]model.FileInfo{}
	for _, entry := range entries {
		byPath[entry.Path] = entry
	}
	require.Equal(t, "symlink", byPath[linkPath].Type)
	require.NotContains(t, byPath, filepath.Join(linkPath, "target.txt"))
	require.Contains(t, byPath, targetFile)
}

func TestFilesystemControllerListDirectoryReturnsLexicalOrder(t *testing.T) {
	tmpDir := t.TempDir()
	// Create entries in non-lexical creation order to make sure the response
	// reflects the contracted lexical-by-name ordering rather than insertion
	// order or os-specific listing order.
	for _, name := range []string{"charlie.txt", "alpha", "bravo.txt"} {
		full := filepath.Join(tmpDir, name)
		if name == "alpha" {
			require.NoError(t, os.MkdirAll(full, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(full, "y.txt"), []byte("y"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(full, "x.txt"), []byte("x"), 0o644))
			continue
		}
		require.NoError(t, os.WriteFile(full, []byte(name), 0o644))
	}

	rawURL := fmt.Sprintf("/directories/list?path=%s&depth=2", url.QueryEscape(tmpDir))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.ListDirectory()

	require.Equal(t, http.StatusOK, rec.Code)
	var entries []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entries))

	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, e.Path)
	}
	require.Equal(t, []string{
		filepath.Join(tmpDir, "alpha"),
		filepath.Join(tmpDir, "alpha", "x.txt"),
		filepath.Join(tmpDir, "alpha", "y.txt"),
		filepath.Join(tmpDir, "bravo.txt"),
		filepath.Join(tmpDir, "charlie.txt"),
	}, paths)
}

func TestFilesystemControllerListDirectoryRejectsSymlinkRoot(t *testing.T) {
	tmpDir := t.TempDir()
	targetDir := filepath.Join(tmpDir, "real")
	linkPath := filepath.Join(tmpDir, "link-to-real")
	require.NoError(t, os.MkdirAll(targetDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(targetDir, "leak.txt"), []byte("leak"), 0o644))
	if err := os.Symlink(targetDir, linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	rawURL := fmt.Sprintf("/directories/list?path=%s", url.QueryEscape(linkPath))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.ListDirectory()

	require.Equal(t, http.StatusBadRequest, rec.Code, "symlink as root should be rejected per spec")
	// Make sure the response body does not leak the target directory contents.
	require.NotContains(t, rec.Body.String(), "leak.txt")
}

func TestFilesystemControllerListDirectoryRejectsInvalidRequests(t *testing.T) {
	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "file.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("file"), 0o644))

	tests := []struct {
		name   string
		rawURL string
		want   int
	}{
		{name: "missing path", rawURL: "/directories/list", want: http.StatusBadRequest},
		{name: "missing directory", rawURL: "/directories/list?path=/not/exists", want: http.StatusNotFound},
		{name: "file path", rawURL: fmt.Sprintf("/directories/list?path=%s", url.QueryEscape(filePath)), want: http.StatusBadRequest},
		{name: "invalid depth", rawURL: fmt.Sprintf("/directories/list?path=%s&depth=abc", url.QueryEscape(tmpDir)), want: http.StatusBadRequest},
		{name: "negative depth", rawURL: fmt.Sprintf("/directories/list?path=%s&depth=-1", url.QueryEscape(tmpDir)), want: http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, rec := newFilesystemController(t, http.MethodGet, tt.rawURL, nil)
			ctrl.ListDirectory()
			require.Equal(t, tt.want, rec.Code)
		})
	}
}

func TestFilesystemControllerReplaceContent(t *testing.T) {
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "content.txt")
	require.NoError(t, os.WriteFile(target, []byte("hello world"), 0o644))

	body, err := json.Marshal(map[string]model.ReplaceFileContentItem{
		target: {
			Old: "world",
			New: "universe",
		},
	})
	require.NoError(t, err)

	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", body)

	ctrl.ReplaceContent()

	require.Equal(t, http.StatusOK, rec.Code)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "hello universe", string(data))
}

func TestFilesystemControllerReplaceContentSupportsHomePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	target := filepath.Join(home, "content.txt")
	require.NoError(t, os.WriteFile(target, []byte("hello world"), 0o644))

	body, err := json.Marshal(map[string]model.ReplaceFileContentItem{
		"~/content.txt": {
			Old: "world",
			New: "home",
		},
	})
	require.NoError(t, err)

	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", body)
	ctrl.ReplaceContent()

	require.Equal(t, http.StatusOK, rec.Code)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "hello home", string(data))
}

func TestFilesystemControllerReplaceContentRejectsEmptyOldBeforeWriting(t *testing.T) {
	tmpDir := t.TempDir()
	request := make(map[string]model.ReplaceFileContentItem)
	// Map order is random, so give the invalid entry plenty of valid siblings
	// that would be rewritten if validation ran per entry.
	for i := range 10 {
		target := filepath.Join(tmpDir, fmt.Sprintf("valid-%d.txt", i))
		require.NoError(t, os.WriteFile(target, []byte("foo"), 0o644))
		request[target] = model.ReplaceFileContentItem{Old: "foo", New: "bar"}
	}
	emptyOld := filepath.Join(tmpDir, "empty-old.txt")
	require.NoError(t, os.WriteFile(emptyOld, []byte("foo"), 0o644))
	request[emptyOld] = model.ReplaceFileContentItem{Old: "", New: "x"}
	body, err := json.Marshal(request)
	require.NoError(t, err)

	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", body)
	ctrl.ReplaceContent()

	require.Equal(t, http.StatusBadRequest, rec.Code)
	for path := range request {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "foo", string(data), "%s was rewritten by a rejected request", path)
	}
}

func TestValidateReplaceItems(t *testing.T) {
	require.NoError(t, validateReplaceItems(map[string]model.ReplaceFileContentItem{
		"/a": {Old: "x"},
		"/b": {Old: "y", New: "z"},
	}))
	require.EqualError(t, validateReplaceItems(map[string]model.ReplaceFileContentItem{
		"/a": {Old: "x"},
		"/b": {New: "z"},
	}), "old content must not be empty")
}

func TestFilesystemControllerSearchFilesHandlesAbsentDir(t *testing.T) {
	rawURL := "/files/search?path=/not/exists"
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.SearchFiles()

	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestReplaceContentFailsUnknownFile(t *testing.T) {
	payload, _ := json.Marshal(map[string]model.ReplaceFileContentItem{
		filepath.Join(t.TempDir(), "missing.txt"): {
			Old: "old",
			New: "new",
		},
	})
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", payload)

	ctrl.ReplaceContent()

	require.Equal(t, http.StatusNotFound, rec.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeFileNotFound, resp.Code)
}

func TestFilesystemDirectoryRoutesRejectStagingNames(t *testing.T) {
	for _, stagingName := range []string{
		".osb-staging-0123456789abcdef",
		uploadTempPattern + "0123456789abcdef",
	} {
		t.Run(stagingName, func(t *testing.T) {
			t.Run("make", func(t *testing.T) {
				target := filepath.Join(t.TempDir(), stagingName)
				payload, err := json.Marshal(map[string]model.Permission{
					target + string(os.PathSeparator) + ".": {Mode: 0o755},
				})
				require.NoError(t, err)

				ctrl, rec := newFilesystemController(t, http.MethodPost, "/directories", payload)
				ctrl.MakeDirs()

				require.Equal(t, http.StatusNotFound, rec.Code)
				_, err = os.Stat(target)
				require.ErrorIs(t, err, os.ErrNotExist)
			})

			t.Run("remove", func(t *testing.T) {
				target := filepath.Join(t.TempDir(), stagingName)
				require.NoError(t, os.WriteFile(target, []byte("in flight"), 0o600))

				rawURL := fmt.Sprintf("/directories?path=%s", url.QueryEscape(target+string(os.PathSeparator)+"."))
				ctrl, rec := newFilesystemController(t, http.MethodDelete, rawURL, nil)
				ctrl.RemoveDirs()

				require.Equal(t, http.StatusNotFound, rec.Code)
				got, err := os.ReadFile(target)
				require.NoError(t, err)
				require.Equal(t, "in flight", string(got), "an in-flight staging file must not be removed through the directory API")
			})
		})
	}
}

// ReplaceContent reads and truncates the target in place, so it must resolve a
// trailing "/." the same way the filesystem helpers do before checking the
// reserved staging names. Otherwise it can expose or corrupt an upload another
// route is still staging.
func TestReplaceContentRejectsStagingPath(t *testing.T) {
	for _, stagingName := range []string{
		".osb-staging-0123456789abcdef",
		uploadTempPattern + "0123456789abcdef",
	} {
		t.Run(stagingName, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), stagingName)
			require.NoError(t, os.WriteFile(target, []byte("hello world"), 0o644))

			requestPath := target + string(os.PathSeparator) + "."
			body, err := json.Marshal(map[string]model.ReplaceFileContentItem{
				requestPath: {
					Old: "world",
					New: "universe",
				},
			})
			require.NoError(t, err)

			ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", body)
			ctrl.ReplaceContent()

			require.Equal(t, http.StatusNotFound, rec.Code)
			got, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, "hello world", string(got), "the in-flight staging file must not be rewritten")
		})
	}
}

func TestFormatContentDisposition(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		want     string
	}{
		{
			name:     "ASCII filename",
			filename: "test.txt",
			want:     "attachment; filename=\"test.txt\"",
		},
		{
			name:     "Chinese filename",
			filename: "测试文件.txt",
			want:     "attachment; filename=\"%E6%B5%8B%E8%AF%95%E6%96%87%E4%BB%B6.txt\"; filename*=UTF-8''%E6%B5%8B%E8%AF%95%E6%96%87%E4%BB%B6.txt",
		},
		{
			name:     "Japanese filename",
			filename: "テスト.txt",
			want:     "attachment; filename=\"%E3%83%86%E3%82%B9%E3%83%88.txt\"; filename*=UTF-8''%E3%83%86%E3%82%B9%E3%83%88.txt",
		},
		{
			name:     "Special characters in filename",
			filename: "file with spaces.txt",
			want:     "attachment; filename=\"file with spaces.txt\"",
		},
		{
			name:     "Mixed ASCII and non-ASCII",
			filename: "report-报告.pdf",
			want:     "attachment; filename=\"report-%E6%8A%A5%E5%91%8A.pdf\"; filename*=UTF-8''report-%E6%8A%A5%E5%91%8A.pdf",
		},
		{
			name:     "Double quote in filename",
			filename: `a"b.txt`,
			want:     "attachment; filename=\"a%22b.txt\"; filename*=UTF-8''a%22b.txt",
		},
		{
			name:     "Backslash in filename",
			filename: `a\b.txt`,
			want:     "attachment; filename=\"a%5Cb.txt\"; filename*=UTF-8''a%5Cb.txt",
		},
		{
			name:     "CRLF in filename",
			filename: "ok\r\nSet-Cookie: x",
			want:     "attachment; filename=\"ok%0D%0ASet-Cookie%3A%20x\"; filename*=UTF-8''ok%0D%0ASet-Cookie%3A%20x",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatContentDisposition(tt.filename)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestFormatContentDispositionRoundTrips(t *testing.T) {
	// filename* must stick to RFC 8187 attr-chars so standard parsers accept it.
	for _, filename := range []string{"ü=1.txt", "报告:v1@2.txt", "测试 文件.txt", `a"b.txt`, "a'b(1).txt"} {
		t.Run(filename, func(t *testing.T) {
			_, params, err := mime.ParseMediaType(formatContentDisposition(filename))
			require.NoError(t, err)
			require.Equal(t, filename, params["filename"])
		})
	}
}

func TestDownloadFileContentDispositionParsesForQuotedFilename(t *testing.T) {
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, `a"b.txt`)
	require.NoError(t, os.WriteFile(target, []byte("demo"), 0o644))

	rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape(target))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	_, params, err := mime.ParseMediaType(rec.Header().Get("Content-Disposition"))
	require.NoError(t, err)
	require.Equal(t, `a"b.txt`, params["filename"])
}

func writeTestFileWithLines(t *testing.T, lines []string) string {
	t.Helper()
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "lines.txt")
	content := ""
	for i, l := range lines {
		if i > 0 {
			content += "\n"
		}
		content += l
	}
	require.NoError(t, os.WriteFile(target, []byte(content), 0o644))
	return target
}

func TestDownloadFileLineBasedReading(t *testing.T) {
	target := writeTestFileWithLines(t, []string{"line1", "line2", "line3", "line4", "line5"})
	rawURL := fmt.Sprintf("/files/download?path=%s&offset=2&limit=2", url.QueryEscape(target))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "line2\nline3", rec.Body.String())
	require.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
}

func TestDownloadFileLineBasedOffsetOnly(t *testing.T) {
	target := writeTestFileWithLines(t, []string{"line1", "line2", "line3"})
	rawURL := fmt.Sprintf("/files/download?path=%s&offset=2", url.QueryEscape(target))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "line2\nline3", rec.Body.String())
}

func TestDownloadFileLimitOnly(t *testing.T) {
	target := writeTestFileWithLines(t, []string{"line1", "line2", "line3"})
	rawURL := fmt.Sprintf("/files/download?path=%s&limit=2", url.QueryEscape(target))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "line1\nline2", rec.Body.String())
}

func TestDownloadFileOffsetBeyondEOF(t *testing.T) {
	target := writeTestFileWithLines(t, []string{"line1", "line2"})
	rawURL := fmt.Sprintf("/files/download?path=%s&offset=100", url.QueryEscape(target))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, rec.Body.String())
}

func TestDownloadFileLimitBeyondRemaining(t *testing.T) {
	target := writeTestFileWithLines(t, []string{"line1", "line2", "line3"})
	rawURL := fmt.Sprintf("/files/download?path=%s&offset=2&limit=100", url.QueryEscape(target))
	ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)

	ctrl.DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "line2\nline3", rec.Body.String())
}

func TestDownloadFileLineRangeConflict(t *testing.T) {
	target := writeTestFileWithLines(t, []string{"line1"})
	rawURL := fmt.Sprintf("/files/download?path=%s&offset=1&limit=1", url.QueryEscape(target))
	ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
	ctx.Request.Header.Set("Range", "bytes=0-10")
	ctrl := NewFilesystemController(ctx)

	ctrl.DownloadFile()

	require.Equal(t, http.StatusBadRequest, rec.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
}

func TestDownloadFileRangeHeader(t *testing.T) {
	target := filepath.Join(t.TempDir(), "data.bin")
	require.NoError(t, os.WriteFile(target, []byte("0123456789"), 0o644))
	rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape(target))

	ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
	ctx.Request.Header.Set("Range", "bytes=2-5")
	NewFilesystemController(ctx).DownloadFile()

	require.Equal(t, http.StatusPartialContent, rec.Code)
	require.Equal(t, "2345", rec.Body.String())
	require.Equal(t, "bytes 2-5/10", rec.Header().Get("Content-Range"))
	require.Equal(t, "4", rec.Header().Get("Content-Length"))

	// The 416 for a malformed Range is a JSON error. It must not declare the
	// file's Content-Length, or clients wait for bytes that never arrive.
	for _, header := range []string{"bytes=abc", "2-5", "bytes=5-2"} {
		t.Run(header, func(t *testing.T) {
			ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
			ctx.Request.Header.Set("Range", header)
			NewFilesystemController(ctx).DownloadFile()

			require.Equal(t, http.StatusRequestedRangeNotSatisfiable, rec.Code)
			require.Empty(t, rec.Header().Get("Content-Length"))
			require.Empty(t, rec.Header().Get("Content-Disposition"))
			require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		})
	}
}

func TestDownloadFileConditionalRange(t *testing.T) {
	target := filepath.Join(t.TempDir(), "data.bin")
	require.NoError(t, os.WriteFile(target, []byte("0123456789"), 0o644))
	modified := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(target, modified, modified))
	for _, tt := range []struct {
		name, header, value string
		status              int
		body, contentRange  string
	}{
		{name: "ordinary range", status: 206, body: "2345", contentRange: "bytes 2-5/10"},
		{name: "stale if-range tag", header: "If-Range", value: `"old"`, status: 200, body: "0123456789"},
		{name: "stale if-range date", header: "If-Range", value: modified.Add(-time.Hour).Format(http.TimeFormat), status: 200, body: "0123456789"},
		{name: "matching if-range date", header: "If-Range", value: modified.Format(http.TimeFormat), status: 206, body: "2345", contentRange: "bytes 2-5/10"},
		{name: "not modified", header: "If-Modified-Since", value: modified.Format(http.TimeFormat), status: 304},
		{name: "failed precondition", header: "If-Unmodified-Since", value: modified.Add(-time.Hour).Format(http.TimeFormat), status: 412},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, rec := newTestContext(http.MethodGet, "/files/download?path="+url.QueryEscape(target), nil)
			ctx.Request.Header.Set("Range", "bytes=2-5")
			if tt.header != "" {
				ctx.Request.Header.Set(tt.header, tt.value)
			}
			NewFilesystemController(ctx).DownloadFile()
			ctx.Writer.WriteHeaderNow()
			require.Equal(t, tt.status, rec.Code)
			require.Equal(t, tt.body, rec.Body.String())
			require.Equal(t, tt.contentRange, rec.Header().Get("Content-Range"))
		})
	}
}

func TestDownloadFilePreconditionResponseFraming(t *testing.T) {
	target := filepath.Join(t.TempDir(), "data.bin")
	require.NoError(t, os.WriteFile(target, []byte("0123456789"), 0o644))
	modified := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(target, modified, modified))
	router := gin.New()
	router.GET("/files/download", func(ctx *gin.Context) { NewFilesystemController(ctx).DownloadFile() })
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	request, err := http.NewRequest(http.MethodGet, server.URL+"/files/download?path="+url.QueryEscape(target), nil)
	require.NoError(t, err)
	request.Header.Set("Range", "bytes=2-5")
	request.Header.Set("If-Unmodified-Since", modified.Add(-time.Hour).Format(http.TimeFormat))
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusPreconditionFailed, response.StatusCode)
	require.Empty(t, body)
	require.NotEqual(t, "10", response.Header.Get("Content-Length"))
}

func TestDownloadFileInvalidOffset(t *testing.T) {
	target := writeTestFileWithLines(t, []string{"line1"})
	tests := []struct {
		name   string
		rawURL string
	}{
		{name: "non-numeric", rawURL: fmt.Sprintf("/files/download?path=%s&offset=abc", url.QueryEscape(target))},
		{name: "zero", rawURL: fmt.Sprintf("/files/download?path=%s&offset=0", url.QueryEscape(target))},
		{name: "negative", rawURL: fmt.Sprintf("/files/download?path=%s&offset=-1", url.QueryEscape(target))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, rec := newFilesystemController(t, http.MethodGet, tt.rawURL, nil)
			ctrl.DownloadFile()
			require.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

func TestDownloadFileInvalidLimit(t *testing.T) {
	target := writeTestFileWithLines(t, []string{"line1"})
	tests := []struct {
		name   string
		rawURL string
	}{
		{name: "non-numeric", rawURL: fmt.Sprintf("/files/download?path=%s&limit=abc", url.QueryEscape(target))},
		{name: "zero", rawURL: fmt.Sprintf("/files/download?path=%s&limit=0", url.QueryEscape(target))},
		{name: "negative", rawURL: fmt.Sprintf("/files/download?path=%s&limit=-1", url.QueryEscape(target))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, rec := newFilesystemController(t, http.MethodGet, tt.rawURL, nil)
			ctrl.DownloadFile()
			require.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

// requireDirectoryRejected checks the 400 that a download of a directory gets,
// whichever download mode the request selects.
func requireDirectoryRejected(t *testing.T, rec *httptest.ResponseRecorder, dir string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Empty(t, rec.Header().Get("Content-Disposition"))
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
	require.Contains(t, resp.Message, dir)
}

func TestDownloadFileRejectsDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "docs")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "inside.txt"), []byte("inside\n"), 0o644))

	tests := []struct {
		name  string
		query string
		rng   string
	}{
		{name: "plain"},
		{name: "range header", rng: "bytes=0-3"},
		{name: "offset and limit", query: "&offset=1&limit=2"},
		{name: "offset only", query: "&offset=1"},
		{name: "limit only", query: "&limit=2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rawURL := fmt.Sprintf("/files/download?path=%s%s", url.QueryEscape(dir), tt.query)
			ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
			if tt.rng != "" {
				ctx.Request.Header.Set("Range", tt.rng)
			}
			NewFilesystemController(ctx).DownloadFile()

			requireDirectoryRejected(t, rec, dir)
		})
	}
}

func TestDownloadFileRejectsSymlinkToDirectory(t *testing.T) {
	tmpDir := t.TempDir()
	dir := filepath.Join(tmpDir, "docs")
	link := filepath.Join(tmpDir, "docs-link")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	for _, tt := range []struct{ name, query string }{
		{name: "plain"},
		{name: "offset and limit", query: "&offset=1&limit=2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rawURL := fmt.Sprintf("/files/download?path=%s%s", url.QueryEscape(link), tt.query)
			ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)
			ctrl.DownloadFile()

			requireDirectoryRejected(t, rec, link)
		})
	}
}

func TestDownloadFileMalformedRangeErrorBody(t *testing.T) {
	target := filepath.Join(t.TempDir(), "data.bin")
	require.NoError(t, os.WriteFile(target, []byte("0123456789"), 0o644))
	rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape(target))

	for _, header := range []string{"bytes=abc", "2-5", "bytes=5-2", "bytes=a-b", "bytes=99-", "bytes=-0"} {
		t.Run(header, func(t *testing.T) {
			ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
			ctx.Request.Header.Set("Range", header)
			NewFilesystemController(ctx).DownloadFile()

			require.Equal(t, http.StatusRequestedRangeNotSatisfiable, rec.Code)
			require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
			require.NotContains(t, rec.Header(), "Content-Disposition")
			require.NotContains(t, rec.Header(), "Content-Length")
			if header == "bytes=99-" || header == "bytes=-0" {
				require.Equal(t, "bytes */10", rec.Header().Get("Content-Range"))
			} else {
				require.Empty(t, rec.Header().Get("Content-Range"))
			}

			// The error schema in specs/execd-api.yaml requires both fields.
			var body map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Equal(t, string(model.ErrorCodeUnknown), body["code"])
			require.NotEmpty(t, body["message"])
			require.Contains(t, body["message"], header)
			if header == "bytes=99-" || header == "bytes=-0" {
				require.Equal(t, "requested range not satisfiable: "+header, body["message"])
			} else {
				require.Equal(t, "invalid Range header: "+header, body["message"])
			}
		})
	}
}

// The controls keep the paths around the directory check as they were: a
// whole-file read, byte ranges, an unsatisfiable range, a symlink
// to a file and a missing file.
func TestDownloadFileRegularFileControls(t *testing.T) {
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "data.bin")
	require.NoError(t, os.WriteFile(target, []byte("0123456789"), 0o644))
	modtime := time.Unix(1_700_000_000, 500_000_000)
	require.NoError(t, os.Chtimes(target, modtime, modtime))
	empty := filepath.Join(tmpDir, "empty.bin")
	require.NoError(t, os.WriteFile(empty, nil, 0o644))
	link := filepath.Join(tmpDir, "data-link.bin")
	symlinked := os.Symlink(target, link) == nil

	tests := []struct {
		name              string
		path              string
		rng               string
		ifMatch           string
		ifRange           string
		ifModifiedSince   string
		ifNoneMatch       string
		ifUnmodifiedSince string
		wantStatus        int
		wantBody          string
		wantRange         string
	}{
		{name: "whole file", path: target, wantStatus: http.StatusOK, wantBody: "0123456789"},
		{name: "empty file", path: empty, wantStatus: http.StatusOK},
		{name: "first byte", path: target, rng: "bytes=0-0", wantStatus: http.StatusPartialContent, wantBody: "0", wantRange: "bytes 0-0/10"},
		{name: "suffix", path: target, rng: "bytes=-3", wantStatus: http.StatusPartialContent, wantBody: "789", wantRange: "bytes 7-9/10"},
		{name: "open ended", path: target, rng: "bytes=8-", wantStatus: http.StatusPartialContent, wantBody: "89", wantRange: "bytes 8-9/10"},
		{name: "past end with neighbour", path: target, rng: "bytes=99-,0-1", wantStatus: http.StatusPartialContent, wantBody: "01", wantRange: "bytes 0-1/10"},
		{name: "empty file open range", path: empty, rng: "bytes=0-", wantStatus: http.StatusOK},
		{name: "empty file at one", path: empty, rng: "bytes=1-", wantStatus: http.StatusOK},
		{name: "empty file past end", path: empty, rng: "bytes=99-", wantStatus: http.StatusOK},
		{name: "empty file start-end", path: empty, rng: "bytes=2-5", wantStatus: http.StatusOK},
		{name: "empty file suffix", path: empty, rng: "bytes=-5", wantStatus: http.StatusOK},
		{name: "empty file zero suffix", path: empty, rng: "bytes=-0", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantRange: "bytes */0"},
		{name: "zero suffix", path: target, rng: "bytes=-0", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantRange: "bytes */10"},
		{name: "201 ranges ignored", path: target, rng: "bytes=" + strings.Repeat("99-,", 200) + "99-", wantStatus: http.StatusOK, wantBody: "0123456789"},
		{name: "start past end", path: target, rng: "bytes=99-", wantStatus: http.StatusRequestedRangeNotSatisfiable, wantRange: "bytes */10"},
		{name: "past end If-Match etag", path: target, rng: "bytes=99-", ifMatch: `"etag"`, wantStatus: http.StatusPreconditionFailed},
		{name: "past end If-Match before If-None-Match", path: target, rng: "bytes=99-", ifMatch: `"e"`, ifNoneMatch: "*", wantStatus: http.StatusPreconditionFailed},
		{name: "past end If-Match wildcard before old If-Unmodified-Since", path: target, rng: "bytes=99-", ifMatch: "*", ifUnmodifiedSince: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusRequestedRangeNotSatisfiable, wantRange: "bytes */10"},
		{name: "past end If-None-Match wildcard", path: target, rng: "bytes=99-", ifNoneMatch: " * ", wantStatus: http.StatusNotModified},
		{name: "past end old If-Unmodified-Since", path: target, rng: "bytes=99-", ifUnmodifiedSince: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusPreconditionFailed},
		{name: "past end If-Unmodified-Since before If-None-Match", path: target, rng: "bytes=99-", ifUnmodifiedSince: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), ifNoneMatch: "*", wantStatus: http.StatusPreconditionFailed},
		{name: "past end If-None-Match before stale If-Modified-Since", path: target, rng: "bytes=99-", ifNoneMatch: "*", ifModifiedSince: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusNotModified},
		{name: "past end If-None-Match suppresses If-Modified-Since", path: target, rng: "bytes=99-", ifNoneMatch: `"etag"`, ifModifiedSince: modtime.UTC().Format(http.TimeFormat), wantStatus: http.StatusRequestedRangeNotSatisfiable, wantRange: "bytes */10"},
		{name: "past end stale If-Range", path: target, rng: "bytes=99-", ifRange: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusOK, wantBody: "0123456789"},
		{name: "past end If-Modified-Since", path: target, rng: "bytes=99-", ifModifiedSince: modtime.UTC().Format(http.TimeFormat), wantStatus: http.StatusNotModified},
		{name: "past end matching If-Range", path: target, rng: "bytes=99-", ifRange: modtime.UTC().Format(http.TimeFormat), wantStatus: http.StatusRequestedRangeNotSatisfiable, wantRange: "bytes */10"},
		{name: "past end future If-Range", path: target, rng: "bytes=99-", ifRange: modtime.Add(time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusOK, wantBody: "0123456789"},
		{name: "past end If-Modified-Since before If-Range", path: target, rng: "bytes=99-", ifModifiedSince: modtime.UTC().Format(http.TimeFormat), ifRange: modtime.Add(-time.Hour).UTC().Format(http.TimeFormat), wantStatus: http.StatusNotModified},
		{name: "past end strong If-Range", path: target, rng: "bytes=99-", ifRange: `"etag"`, wantStatus: http.StatusOK, wantBody: "0123456789"},
		{name: "past end weak If-Range", path: target, rng: "bytes=99-", ifRange: `W/"etag"`, wantStatus: http.StatusOK, wantBody: "0123456789"},
		{name: "past end invalid If-Range", path: target, rng: "bytes=99-", ifRange: "invalid", wantStatus: http.StatusOK, wantBody: "0123456789"},
		{name: "symlink to file", path: link, wantStatus: http.StatusOK, wantBody: "0123456789"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.path == link && !symlinked {
				t.Skip("symlink unavailable")
			}
			rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape(tt.path))
			ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
			if tt.rng != "" {
				ctx.Request.Header.Set("Range", tt.rng)
			}
			if tt.ifMatch != "" {
				ctx.Request.Header.Set("If-Match", tt.ifMatch)
			}
			if tt.ifRange != "" {
				ctx.Request.Header.Set("If-Range", tt.ifRange)
			}
			if tt.ifModifiedSince != "" {
				ctx.Request.Header.Set("If-Modified-Since", tt.ifModifiedSince)
			}
			if tt.ifNoneMatch != "" {
				ctx.Request.Header.Set("If-None-Match", tt.ifNoneMatch)
			}
			if tt.ifUnmodifiedSince != "" {
				ctx.Request.Header.Set("If-Unmodified-Since", tt.ifUnmodifiedSince)
			}
			NewFilesystemController(ctx).DownloadFile()

			require.Equal(t, tt.wantStatus, rec.Code)
			require.Equal(t, tt.wantRange, rec.Header().Get("Content-Range"))
			require.Equal(t, tt.rng, ctx.Request.Header.Get("Range"))
			if tt.wantStatus == http.StatusRequestedRangeNotSatisfiable {
				require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
				var resp model.ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				require.Equal(t, model.ErrorCodeUnknown, resp.Code)
				require.Equal(t, "requested range not satisfiable: "+tt.rng, resp.Message)
			} else {
				require.Equal(t, tt.wantBody, rec.Body.String())
			}
			if tt.wantStatus == http.StatusNotModified {
				require.Equal(t, modtime.UTC().Format(http.TimeFormat), rec.Header().Get("Last-Modified"))
				require.NotContains(t, rec.Header(), "Content-Type")
				require.NotContains(t, rec.Header(), "Content-Disposition")
				require.NotContains(t, rec.Header(), "Content-Length")
			}
		})
	}

	missing := filepath.Join(tmpDir, "missing.bin")
	for _, tt := range []struct{ name, query string }{
		{name: "missing file", query: ""},
		{name: "missing file with line parameters", query: "&offset=1&limit=2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rawURL := fmt.Sprintf("/files/download?path=%s%s", url.QueryEscape(missing), tt.query)
			ctrl, rec := newFilesystemController(t, http.MethodGet, rawURL, nil)
			ctrl.DownloadFile()

			require.Equal(t, http.StatusNotFound, rec.Code)
			var resp model.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, model.ErrorCodeFileNotFound, resp.Code)
			require.NotEmpty(t, resp.Message)
		})
	}
}
