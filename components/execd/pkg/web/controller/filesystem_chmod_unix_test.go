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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func TestFilesystemControllerMakeDirsNestedModes(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode int
		want os.FileMode
	}{
		{"writable parent", 711, 0o711},
		{"read-only parent", 555, 0o555},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := t.TempDir()
			require.NoError(t, os.Chmod(existing, 0o700))
			parent := filepath.Join(existing, "parent")
			child := filepath.Join(parent, "child")
			t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

			t.Setenv("EXECD_PARENT", parent)
			payload, err := json.Marshal(map[string]model.Permission{
				"$EXECD_PARENT/child": {Mode: 750},
				parent:                {Mode: tc.mode},
				existing:              {Mode: 789, Owner: "-1"},
			})
			require.NoError(t, err)
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/directories", payload)
			ctrl.MakeDirs()

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			for path, want := range map[string]os.FileMode{existing: 0o700, parent: tc.want, child: 0o750} {
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.Equalf(t, want, info.Mode().Perm(), "%s: got %o, want %o", path, info.Mode().Perm(), want)
			}
		})
	}
}

func TestFilesystemControllerMakeDirsRejectsInvalidPermissionsOnRetry(t *testing.T) {
	for name, perm := range map[string]model.Permission{
		"mode":  {Mode: 789},
		"owner": {Owner: "-1", Mode: 751},
		"group": {Group: "-1", Mode: 751},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			payload, err := json.Marshal(map[string]model.Permission{
				filepath.Join(root, "valid"):     {Mode: 755},
				filepath.Join(root, "invalid-a"): perm,
				filepath.Join(root, "invalid-b"): perm,
			})
			require.NoError(t, err)

			for range 2 {
				ctrl, rec := newFilesystemController(t, http.MethodPost, "/directories", payload)
				ctrl.MakeDirs()
				require.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
			}
			entries, err := os.ReadDir(root)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestFilesystemControllerMakeDirsDuplicatePaths(t *testing.T) {
	for _, tc := range []struct {
		name   string
		alias  string
		perm   model.Permission
		status int
	}{
		{"identical", "$EXECD_ROOT/dir", model.Permission{Mode: 711}, http.StatusOK},
		{"mode", "$EXECD_ROOT/dir", model.Permission{Mode: 750}, http.StatusBadRequest},
		{"owner", "$EXECD_ROOT/a/../dir", model.Permission{Mode: 711, Owner: "0"}, http.StatusBadRequest},
		{"group", "$EXECD_ROOT/./dir", model.Permission{Mode: 711, Group: "0"}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("EXECD_ROOT", root)
			target := filepath.Join(root, "dir")
			payload, err := json.Marshal(map[string]model.Permission{
				target:                   {Mode: 711},
				tc.alias:                 tc.perm,
				filepath.Join(root, "a"): {Mode: 755},
			})
			require.NoError(t, err)
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/directories", payload)
			ctrl.MakeDirs()

			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusBadRequest {
				entries, err := os.ReadDir(root)
				require.NoError(t, err)
				require.Empty(t, entries)
				return
			}
			info, err := os.Stat(target)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o711), info.Mode().Perm())
		})
	}
}

func TestFilesystemControllerMakeDirsAppliesModeOnPartialFailure(t *testing.T) {
	root := t.TempDir()
	created := filepath.Join(root, "dir")
	// An overlong child name fails after its parent has been created.
	blocked := filepath.Join(created, strings.Repeat("x", 300))
	payload, err := json.Marshal(map[string]model.Permission{
		created: {Mode: 711},
		blocked: {Mode: 750},
	})
	require.NoError(t, err)

	ctrl, rec := newFilesystemController(t, http.MethodPost, "/directories", payload)
	ctrl.MakeDirs()

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	info, err := os.Stat(created)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o711), info.Mode().Perm())
}

func TestFilesystemControllerChmodFilesEmptyPathLeavesWorkingDirectory(t *testing.T) {
	t.Setenv("EXECD_CHMOD_EMPTY_PATH", "")
	for _, path := range []string{"", "$EXECD_CHMOD_EMPTY_PATH"} {
		t.Run(path, func(t *testing.T) {
			workDir := filepath.Join(t.TempDir(), "cwd")
			require.NoError(t, os.Mkdir(workDir, 0o755))
			t.Chdir(workDir)
			payload := []byte(`{"` + path + `": {"mode": 700}}`)
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/permissions", payload)

			ctrl.ChmodFiles()

			info, err := os.Stat(workDir)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "the daemon's working directory was chmodded")
			require.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
		})
	}
}
