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
	"time"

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
	t.Cleanup(func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = runner.DeleteIsolatedSession(sessionID)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("DeleteIsolatedSession(%s) blocked during cleanup", sessionID)
		}
	})
	return sessionID, workspace
}

func TestReplaceContentStagesThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "current")
	require.NoError(t, os.WriteFile(target, []byte("old old"), 0o640))
	require.NoError(t, os.Symlink("target", link))
	before, err := os.Stat(target)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]model.ReplaceFileContentItem{
		link: {Old: "old", New: "new"},
	})
	require.NoError(t, err)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace?verbose=true", body)

	ctrl.ReplaceContent()

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var results map[string]model.ReplaceFileContentResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &results))
	require.Equal(t, 2, results[link].ReplacedCount)
	dest, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, "target", dest)
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "new new", string(got))
	after, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, before.Mode(), after.Mode())
	require.False(t, os.SameFile(before, after))
	requireNoUploadStaging(t, dir)
}

func TestWriteReplacementRespectsReadOnlyFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "locked")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o444))
	if probe, err := os.OpenFile(target, os.O_WRONLY, 0); err == nil {
		require.NoError(t, probe.Close())
		t.Skip("process can write read-only files")
	}

	_, err := replaceFileContent(target, "old", "new")
	require.ErrorIs(t, err, os.ErrPermission)

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "old", string(got))
	requireNoUploadStaging(t, dir)
}

func TestWriteReplacementWithoutDirectoryWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(path, []byte("longer old content"), 0o600))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o755)) })

	_, err := replaceFileContent(path, "longer old content", "new")
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(got))
	requireNoUploadStaging(t, dir)
}

func TestReplacementNeedsInPlace(t *testing.T) {
	for _, cause := range []error{unix.EPERM, unix.EACCES, unix.EBUSY} {
		require.True(t, replacementNeedsInPlace(&os.LinkError{Op: "rename", Err: cause}))
	}
	for _, cause := range []error{unix.ENOSPC, unix.EIO, unix.EDQUOT} {
		require.False(t, replacementNeedsInPlace(&os.LinkError{Op: "rename", Err: cause}))
	}
	require.True(t, replacementNeedsInPlace(&os.PathError{Op: "chown", Err: unix.EPERM}))
	require.False(t, replacementNeedsInPlace(&os.PathError{Op: "write", Err: unix.EPERM}))
}

func TestWriteReplacementPreservesHardLinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "other")
	require.NoError(t, os.WriteFile(target, []byte("longer old content"), 0o600))
	if err := os.Link(target, link); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}

	_, err := replaceFileContent(target, "longer old content", "new")
	require.NoError(t, err)

	got, err := os.ReadFile(link)
	require.NoError(t, err)
	require.Equal(t, "new", string(got))
}

func TestWriteReplacementRejectsSymlinkToFIFO(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withReader bool
	}{
		{"no reader", false},
		{"with reader", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fifo := filepath.Join(dir, "pipe")
			link := filepath.Join(dir, "current")
			require.NoError(t, unix.Mkfifo(fifo, 0o600))
			require.NoError(t, os.Symlink("pipe", link))
			openReader := func() {
				reader, err := os.OpenFile(fifo, os.O_RDONLY|unix.O_NONBLOCK, 0)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reader.Close()) })
			}
			if tc.withReader {
				openReader()
			}

			done := make(chan error, 1)
			go func() {
				_, err := replaceFileContent(link, "old", "new")
				done <- err
			}()
			select {
			case err := <-done:
				require.ErrorIs(t, err, errNotRegularFile)
			case <-time.After(2 * time.Second):
				t.Fatal("replacement blocked on a FIFO")
			}

			info, err := os.Lstat(fifo)
			require.NoError(t, err)
			require.Equal(t, os.ModeNamedPipe, info.Mode().Type())
			dest, err := os.Readlink(link)
			require.NoError(t, err)
			require.Equal(t, "pipe", dest)
			requireNoUploadStaging(t, dir)
		})
	}
}

func TestStagedReplacementRejectsChangedDestination(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "notes")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
	source, info, err := openRegularFileNonBlocking(path, os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })

	require.NoError(t, os.Rename(path, path+".old"))
	require.NoError(t, os.WriteFile(path, []byte("other"), 0o600))
	tmp, err := createUploadTemp(dir, 0o600)
	require.NoError(t, err)
	err = commitStagedFile(tmp, path, info, strings.NewReader("new"), source)

	require.Error(t, err)
	require.False(t, replacementNeedsInPlace(err))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "other", string(got))
	requireNoUploadStaging(t, dir)
}
