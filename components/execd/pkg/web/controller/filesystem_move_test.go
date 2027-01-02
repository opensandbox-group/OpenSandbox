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

//go:build linux
// +build linux

package controller

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// twoFilesystems returns a directory on each of two filesystems, so a rename
// between them fails with EXDEV.
func twoFilesystems(t *testing.T) (string, string) {
	t.Helper()
	src := t.TempDir()
	dst, err := os.MkdirTemp("/dev/shm", "osb-move-")
	if err != nil {
		t.Skipf("no second filesystem: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dst) })

	var a, b syscall.Stat_t
	require.NoError(t, syscall.Stat(src, &a))
	require.NoError(t, syscall.Stat(dst, &b))
	if a.Dev == b.Dev {
		t.Skip("the temp directory and /dev/shm are on one filesystem")
	}
	return src, dst
}

func TestRenameFileAcrossFilesystems(t *testing.T) {
	srcDir, dstDir := twoFilesystems(t)
	src, dst := filepath.Join(srcDir, "app"), filepath.Join(dstDir, "app")
	modTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, os.MkdirAll(filepath.Join(src, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "sub", "run.sh"), []byte("hi"), 0o600))
	require.NoError(t, os.Chmod(filepath.Join(src, "sub", "run.sh"), 0o751))
	require.NoError(t, os.Chtimes(filepath.Join(src, "sub", "run.sh"), modTime, modTime))
	require.NoError(t, os.Symlink("sub/run.sh", filepath.Join(src, "link")))
	ts := unix.NsecToTimespec(modTime.UnixNano())
	require.NoError(t, unix.UtimesNanoAt(unix.AT_FDCWD, filepath.Join(src, "link"), []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW))
	require.NoError(t, os.Chmod(filepath.Join(src, "sub"), 0o750))
	require.NoError(t, os.Chtimes(filepath.Join(src, "sub"), modTime, modTime))

	require.NoError(t, RenameFile(model.RenameFileItem{Src: src, Dest: dst}))

	require.NoDirExists(t, src)
	target, err := os.Readlink(filepath.Join(dst, "link"))
	require.NoError(t, err)
	require.Equal(t, "sub/run.sh", target)
	link, err := os.Lstat(filepath.Join(dst, "link"))
	require.NoError(t, err)
	require.True(t, link.ModTime().Equal(modTime), "link")
	content, err := os.ReadFile(filepath.Join(dst, "link"))
	require.NoError(t, err)
	require.Equal(t, "hi", string(content))
	for name, mode := range map[string]os.FileMode{"sub": os.ModeDir | 0o750, "sub/run.sh": 0o751} {
		info, err := os.Stat(filepath.Join(dst, name))
		require.NoError(t, err)
		require.Equal(t, mode, info.Mode(), name)
		require.True(t, info.ModTime().Equal(modTime), name)
	}
	requireOnlyEntry(t, dstDir, "app")
}

func TestRenameFileAcrossFilesystemsKeepsSourceOnError(t *testing.T) {
	srcDir, dstDir := twoFilesystems(t)
	src := filepath.Join(srcDir, "app")
	require.NoError(t, os.Mkdir(src, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o644))
	require.NoError(t, syscall.Mkfifo(filepath.Join(src, "pipe"), 0o644))

	err := RenameFile(model.RenameFileItem{Src: src, Dest: filepath.Join(dstDir, "app")})

	require.ErrorContains(t, err, "cannot move special file")
	require.FileExists(t, filepath.Join(src, "a.txt"))
	requireOnlyEntry(t, dstDir)
}

// RenameFile checks the destination before a copy that can take long, so moveFile
// has to check again.
func TestMoveFileAcrossFilesystemsKeepsExistingDestination(t *testing.T) {
	srcDir, dstDir := twoFilesystems(t)
	src, dst := filepath.Join(srcDir, "out"), filepath.Join(dstDir, "out")
	require.NoError(t, os.WriteFile(src, []byte("moved"), 0o644))
	require.NoError(t, os.WriteFile(dst, []byte("existing"), 0o644))

	require.ErrorIs(t, moveFile(src, dst), errDestinationExists)

	content, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "existing", string(content))
	require.FileExists(t, src)
	requireOnlyEntry(t, dstDir, "out")
}

// The copy can take long enough for another process to replace the parent of src
// with a symbolic link. The removal must not follow it.
func TestMoveFileAcrossFilesystemsRemovesOnlyTheCopiedSource(t *testing.T) {
	srcDir, dstDir := twoFilesystems(t)
	parent, victim := filepath.Join(srcDir, "parent"), filepath.Join(srcDir, "victim")
	require.NoError(t, os.Mkdir(parent, 0o755))
	require.NoError(t, os.Mkdir(victim, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(victim, "f"), []byte("keep"), 0o644))
	src := filepath.Join(parent, "f")
	// Large enough that the copy is still running when the staging file appears.
	require.NoError(t, os.WriteFile(src, make([]byte, 32<<20), 0o644))

	swapped := make(chan error, 1)
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			if entries, _ := os.ReadDir(dstDir); len(entries) > 0 {
				err := os.Rename(parent, parent+"-moved")
				if err == nil {
					err = os.Symlink(victim, parent)
				}
				swapped <- err
				return
			}
		}
		swapped <- os.ErrDeadlineExceeded
	}()
	require.NoError(t, moveFile(src, filepath.Join(dstDir, "f")))

	require.NoError(t, <-swapped)
	require.FileExists(t, filepath.Join(victim, "f"))
}

// copyTree checks the type before copyRegularFile opens the file, so another
// process can replace the file with a FIFO in between.
func TestCopyRegularFileRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "src"), 0o644))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	require.ErrorContains(t, copyRegularFile(root, "src", root, "dst"), "cannot move special file")
	require.NoFileExists(t, filepath.Join(dir, "dst"))
}

func TestIsInside(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "data"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(root, "app2"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(src, "data"), filepath.Join(root, "link")))

	for dir, want := range map[string]bool{"app": true, "app/data": true, "link": true, "app2": false, ".": false} {
		got, err := isInside(src, filepath.Join(root, dir))
		require.NoError(t, err, dir)
		require.Equal(t, want, got, dir)
	}
}

// A move across filesystems stages whole directories, so search must not look
// inside them.
func TestSearchFilesSkipsStagingDirectory(t *testing.T) {
	root := t.TempDir()
	staged := filepath.Join(root, uploadTempPattern+"0123456789abcdef")
	require.NoError(t, os.Mkdir(staged, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staged, "a.txt"), []byte("a"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "b.txt"), []byte("b"), 0o644))

	query := url.Values{"path": {root}, "pattern": {"*.txt"}}
	ctrl, rec := newFilesystemController(t, http.MethodGet, "/files/search?"+query.Encode(), nil)
	ctrl.SearchFiles()

	require.Equal(t, http.StatusOK, rec.Code)
	var files []model.FileInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &files))
	require.Len(t, files, 1)
	require.Equal(t, filepath.Join(root, "b.txt"), files[0].Path)
}

// requireOnlyEntry checks that dir holds just names, so no staged copy is left.
func requireOnlyEntry(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	require.Equal(t, names, got)
}
