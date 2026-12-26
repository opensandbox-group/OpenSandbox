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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/vfs"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func newIsolatedPermissionSession(t *testing.T) (workspace, sessionID string) {
	t.Helper()
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""), lifecycleTestIsolator{},
		isolation.Config{UpperRoot: t.TempDir(), UpperMaxBytes: 8 << 30},
	)
	require.NoError(t, err)
	previousRunner := isolatedRunner
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	workspace, err = filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	sessionID, err = runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: "rw",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })
	return workspace, sessionID
}

func postIsolatedPermissionRequest(t *testing.T, sessionID, route string, request map[string]map[string]int) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(request)
	require.NoError(t, err)
	ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+route, body)
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
	ctrl := NewIsolatedSessionController(ctx)
	if route == "/directories" {
		ctrl.MakeDirs()
	} else {
		ctrl.ChmodFiles()
	}
	return rec
}

func TestIsolatedMakeDirsNestedMode(t *testing.T) {
	workspace, sessionID := newIsolatedPermissionSession(t)
	parent := filepath.Join(workspace, "m")
	child := filepath.Join(parent, "a")
	target := filepath.Join(child, "b")
	t.Cleanup(func() { _ = os.Chmod(target, 0o700) })

	// Measure the default creation mode under the test process's umask.
	reference := filepath.Join(workspace, "reference")
	require.NoError(t, os.Mkdir(reference, 0o755))
	defaultDir, err := os.Stat(reference)
	require.NoError(t, err)
	rec := postIsolatedPermissionRequest(t, sessionID, "/directories", map[string]map[string]int{
		target: {"mode": 644},
	})
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, dir := range []string{parent, child} {
		info, err := os.Stat(dir)
		if assert.NoError(t, err) {
			assert.Equal(t, defaultDir.Mode().Perm(), info.Mode().Perm(), dir)
		}
	}
	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

func TestIsolatedPermissionModesValidateWholeRequest(t *testing.T) {
	for _, route := range []string{"/directories", "/files/permissions"} {
		t.Run(route, func(t *testing.T) {
			workspace, sessionID := newIsolatedPermissionSession(t)
			valid := filepath.Join(workspace, "valid")
			invalid := filepath.Join(workspace, "invalid")
			if route == "/files/permissions" {
				for _, path := range []string{valid, invalid} {
					require.NoError(t, os.WriteFile(path, nil, 0o600))
					require.NoError(t, os.Chmod(path, 0o600))
				}
			}
			rec := postIsolatedPermissionRequest(t, sessionID, route, map[string]map[string]int{
				valid:   {"mode": 0},
				invalid: {"mode": 8},
			})
			assertInvalidPermissionMode(t, rec)
			for _, path := range []string{valid, invalid} {
				info, err := os.Stat(path)
				if route == "/directories" {
					assert.ErrorIs(t, err, os.ErrNotExist, path)
				} else if assert.NoError(t, err) {
					assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), path)
				}
			}
		})
	}
}

func TestIsolatedMakeDirLowerOnlyMode(t *testing.T) {
	lower, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	upper, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	view := isolation.NewMergedView(lower, upper, isolation.WorkspaceOverlay, uint32(os.Getuid()), uint32(os.Getgid()))
	require.NoError(t, os.Mkdir(filepath.Join(lower, "existing"), 0o700))

	require.NoError(t, makeIsolatedDir(view, "existing", model.Permission{Mode: 700}))
	info, err := view.Stat("existing")
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm()&0o077)
}

// permissionView exercises the controller helpers without an isolation runtime.
// MkdirAll assigns ownership like the session views do; other methods are unused.
type permissionView struct {
	vfs.FS
	root         string
	creationMode os.FileMode
	mutations    []string
}

func (v *permissionView) Stat(path string) (os.FileInfo, error) {
	return os.Stat(filepath.Join(v.root, path))
}

func (v *permissionView) MkdirAll(path string, mode os.FileMode) error {
	v.mutations = append(v.mutations, "mkdir/chown")
	v.creationMode = mode
	view := isolation.NewBindView(v.root, false, uint32(os.Getuid()), uint32(os.Getgid()))
	return view.MkdirAll(path, mode)
}

func (v *permissionView) Chmod(path string, mode os.FileMode) error {
	v.mutations = append(v.mutations, "chmod")
	return os.Chmod(filepath.Join(v.root, path), mode)
}

func permissionFromJSON(t *testing.T, data string) model.Permission {
	t.Helper()
	var perm model.Permission
	require.NoError(t, json.Unmarshal([]byte(data), &perm))
	return perm
}

func TestIsolatedPermissionHelpersApplyExplicitModes(t *testing.T) {
	for _, tt := range []struct {
		mode int
		want os.FileMode
	}{
		{2775, 0o775 | os.ModeSetgid},
		{20000775, 0o775 | os.ModeSetgid},
		{1777, 0o777 | os.ModeSticky},
		{700, 0o700},
		{0, 0},
	} {
		t.Run(fmt.Sprint(tt.mode), func(t *testing.T) {
			if tt.want&^os.ModePerm != 0 {
				requireSpecialBitSupport(t)
			}
			view := &permissionView{root: t.TempDir()}
			perm := permissionFromJSON(t, fmt.Sprintf(`{"mode":%d,"owner":"ignored","group":"ignored"}`, tt.mode))
			target := filepath.Join(view.root, "parent", "directory")
			t.Cleanup(func() { _ = os.Chmod(target, 0o700) })
			require.NoError(t, makeIsolatedDir(view, "parent/directory", perm))
			require.Equal(t, tt.want.Perm()&0o755, view.creationMode)
			info, err := view.Stat("parent/directory")
			require.NoError(t, err)
			require.Equal(t, tt.want, info.Mode()&^os.ModeDir)
			require.Equal(t, []string{"mkdir/chown", "chmod"}, view.mutations)

			file := filepath.Join(view.root, "file")
			require.NoError(t, os.WriteFile(file, nil, 0o640))
			require.NoError(t, chmodIsolatedFile(view, "file", perm))
			info, err = view.Stat("file")
			require.NoError(t, err)
			require.Equal(t, tt.want, info.Mode())
		})
	}
}

func TestIsolatedPermissionHelpersRejectInvalidBeforeChanges(t *testing.T) {
	for _, mode := range []int{-1, 8, 7778, 10000, 100644, 4001777} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			view := &permissionView{root: t.TempDir()}
			perm := permissionFromJSON(t, fmt.Sprintf(`{"mode":%d}`, mode))
			require.Error(t, makeIsolatedDir(view, "parent/directory", perm))
			require.Error(t, chmodIsolatedFile(view, "file", perm))
			require.Empty(t, view.mutations)
			entries, err := os.ReadDir(view.root)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestIsolatedPermissionHelpersKeepOmittedDefaults(t *testing.T) {
	for _, data := range []string{`{}`, `{"mode":null}`} {
		t.Run(data, func(t *testing.T) {
			view := &permissionView{root: t.TempDir()}
			perm := permissionFromJSON(t, data)
			reference := filepath.Join(view.root, "reference")
			require.NoError(t, os.Mkdir(reference, 0o755))
			before, err := os.Stat(reference)
			require.NoError(t, err)
			require.NoError(t, makeIsolatedDir(view, "new", perm))
			after, err := view.Stat("new")
			require.NoError(t, err)
			require.Equal(t, before.Mode(), after.Mode())
			require.NoError(t, chmodIsolatedFile(view, "new", perm))
			require.Equal(t, []string{"mkdir/chown"}, view.mutations)
		})
	}
}

func TestIsolatedMakeDirPreservesExistingMode(t *testing.T) {
	view := &permissionView{root: t.TempDir()}
	require.NoError(t, os.Mkdir(filepath.Join(view.root, "existing"), 0o750))
	require.NoError(t, os.Chmod(filepath.Join(view.root, "existing"), 0o750))
	perm := permissionFromJSON(t, `{"mode":0}`)
	require.NoError(t, makeIsolatedDir(view, "existing", perm))
	info, err := view.Stat("existing")
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o750), info.Mode().Perm())
	require.Equal(t, []string{"mkdir/chown"}, view.mutations)
}
