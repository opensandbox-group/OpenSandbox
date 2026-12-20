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
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// Reading a directory fails and reading a FIFO blocks until a writer shows up,
// so both are refused before their content is read.
func TestReplaceContentRefusesNonRegularFile(t *testing.T) {
	sessionID, workspace := newTestIsolatedSession(t, "rw")

	routes := map[string]func(t *testing.T, body []byte) int{
		"ordinary": func(t *testing.T, body []byte) int {
			ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", body)
			ctrl.ReplaceContent()
			return rec.Code
		},
		"isolated": func(t *testing.T, body []byte) int {
			ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/replace", body)
			ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
			NewIsolatedSessionController(ctx).ReplaceContent()
			return rec.Code
		},
	}
	targets := map[string]func(path string) error{
		"directory": func(path string) error { return os.Mkdir(path, 0o755) },
		"fifo":      func(path string) error { return unix.Mkfifo(path, 0o644) },
	}

	for route, replace := range routes {
		for kind, create := range targets {
			t.Run(route+"/"+kind, func(t *testing.T) {
				target := filepath.Join(workspace, route+"-"+kind)
				require.NoError(t, create(target))
				body, err := json.Marshal(map[string]model.ReplaceFileContentItem{
					target: {Old: "a", New: "b"},
				})
				require.NoError(t, err)

				require.Equal(t, http.StatusBadRequest, replace(t, body))
			})
		}
	}
}

// The overlay view reports a lower-layer symlink without following it, and the
// replacement still goes through to the file it points at.
func TestIsolatedReplaceContentReadsThroughLowerSymlink(t *testing.T) {
	sessionID, workspace := newTestIsolatedSession(t, "overlay")
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "file"), []byte("a"), 0o640))
	link := filepath.Join(workspace, "link")
	require.NoError(t, os.Symlink("file", link))
	body, err := json.Marshal(map[string]model.ReplaceFileContentItem{link: {Old: "a", New: "b"}})
	require.NoError(t, err)
	ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/replace", body)
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}

	NewIsolatedSessionController(ctx).ReplaceContent()

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	mv, err := isolatedRunner.GetMergedView(sessionID)
	require.NoError(t, err)
	info, err := mv.Stat(link)
	require.NoError(t, err)
	// The copy keeps the target's permissions, not the link's 0777.
	require.Equal(t, os.FileMode(0o640), info.Mode())
	data, err := mv.ReadFile(link)
	require.NoError(t, err)
	require.Equal(t, "b", string(data))
}

func TestIsolatedReplaceContentRefusesLowerSymlinkToDirectory(t *testing.T) {
	sessionID, workspace := newTestIsolatedSession(t, "overlay")
	require.NoError(t, os.Mkdir(filepath.Join(workspace, "dir"), 0o755))
	link := filepath.Join(workspace, "link")
	require.NoError(t, os.Symlink("dir", link))
	body, err := json.Marshal(map[string]model.ReplaceFileContentItem{link: {Old: "a", New: "b"}})
	require.NoError(t, err)
	ctx, rec := newTestContext(http.MethodPost, "/v1/isolated/session/"+sessionID+"/files/replace", body)
	ctx.Params = gin.Params{{Key: "sessionId", Value: sessionID}}

	NewIsolatedSessionController(ctx).ReplaceContent()

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

func newTestIsolatedSession(t *testing.T, workspaceMode string) (sessionID, workspace string) {
	t.Helper()
	previousRunner := isolatedRunner
	runner, err := runtime.NewIsolatedRunner(
		runtime.NewController("", ""),
		lifecycleTestIsolator{},
		isolation.Config{UpperRoot: t.TempDir(), UpperMaxBytes: 8 << 30},
	)
	require.NoError(t, err)
	isolatedRunner = runner
	t.Cleanup(func() {
		runner.StopGC()
		isolatedRunner = previousRunner
	})

	workspace, err = filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	sessionID, err = runner.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		WorkspacePath: workspace,
		WorkspaceMode: workspaceMode,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(sessionID) })
	return sessionID, workspace
}

// A replacement that fails partway must keep the file it was replacing. The
// in-place write truncated the destination before writing, so an ENOSPC/EFBIG
// or an interrupted daemon left the sandbox's only copy empty or half-written.
func TestReplaceContentFailureKeepsTheReplacedFile(t *testing.T) {
	const fileSizeLimit = 32

	target := filepath.Join(t.TempDir(), "notes.md")
	original := strings.Repeat("previous content\n", 8)
	require.NoError(t, os.WriteFile(target, []byte(original), 0o640))

	payload, err := json.Marshal(map[string]model.ReplaceFileContentItem{
		target: {Old: "previous", New: "replacement"},
	})
	require.NoError(t, err)

	var oldLimit syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_FSIZE, &oldLimit))
	signal.Ignore(syscall.SIGXFSZ)
	t.Cleanup(func() {
		signal.Reset(syscall.SIGXFSZ)
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &oldLimit); err != nil {
			t.Errorf("restore RLIMIT_FSIZE: %v", err)
		}
	})

	limited := oldLimit
	limited.Cur = fileSizeLimit
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limited))

	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", payload)
	ctrl.ReplaceContent()

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, original, string(got), "a failed replacement must not destroy the original content")
	require.Equal(t, os.FileMode(0o640), fileMode(t, target))
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}
