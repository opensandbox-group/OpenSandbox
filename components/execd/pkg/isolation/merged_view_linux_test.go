//go:build linux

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

package isolation

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// mkKernelWhiteout creates the 0/0 character device kernel overlayfs leaves
// in upper when a process deletes a lower entry. Linux 5.8+ lets any user
// create it.
func mkKernelWhiteout(t *testing.T, path string) {
	t.Helper()
	if err := unix.Mknod(path, unix.S_IFCHR, 0); err != nil {
		t.Skipf("cannot create a whiteout device: %v", err)
	}
}

func TestMergedView_KernelWhiteoutHidesLowerFile(t *testing.T) {
	mv := newTestMergedView(t, WorkspaceRW)
	require.NoError(t, os.WriteFile(filepath.Join(mv.LowerDir, "f.txt"), []byte("deleted"), 0o644))
	mkKernelWhiteout(t, filepath.Join(mv.UpperDir, "f.txt"))

	assertNotInView(t, mv, "f.txt")
}

func TestMergedView_KernelWhiteoutHidesLowerDirectory(t *testing.T) {
	mv := newTestMergedView(t, WorkspaceRW)
	require.NoError(t, os.MkdirAll(filepath.Join(mv.LowerDir, "d"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(mv.LowerDir, "d", "x.txt"), []byte("deleted"), 0o644))
	mkKernelWhiteout(t, filepath.Join(mv.UpperDir, "d"))

	assertNotInView(t, mv, "d")
	assertNotInView(t, mv, filepath.Join("d", "x.txt"))
	_, err := mv.ReadDir("d")
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestMergedView_OpaqueDirectoryHidesLowerContents(t *testing.T) {
	mv := newTestMergedView(t, WorkspaceRW)
	require.NoError(t, os.MkdirAll(filepath.Join(mv.LowerDir, "d"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(mv.LowerDir, "d", "old.txt"), []byte("old"), 0o644))
	upperDir := filepath.Join(mv.UpperDir, "d")
	require.NoError(t, os.MkdirAll(upperDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upperDir, "new.txt"), []byte("new"), 0o644))
	// What a process's `rm -r d && mkdir d` leaves behind; bwrap always
	// mounts the overlay with userxattr.
	if err := unix.Setxattr(upperDir, "user.overlay.opaque", []byte("y"), 0); err != nil {
		t.Skipf("cannot set user xattrs here: %v", err)
	}

	assertNotInView(t, mv, filepath.Join("d", "old.txt"))
	entries, err := mv.ReadDir("d")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "new.txt", entries[0].Name())
	results, err := mv.Search(".", "*.txt")
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join("d", "new.txt")}, results)
}

func TestMergedView_RenameOfKernelWhiteoutIsNotFound(t *testing.T) {
	mv := newTestMergedView(t, WorkspaceRW)
	require.NoError(t, os.WriteFile(filepath.Join(mv.LowerDir, "f.txt"), []byte("deleted"), 0o644))
	mkKernelWhiteout(t, filepath.Join(mv.UpperDir, "f.txt"))

	assert.ErrorIs(t, mv.Rename("f.txt", "g.txt"), os.ErrNotExist)
	assertNotInView(t, mv, "f.txt")
	assertNotInView(t, mv, "g.txt")
}

// A directory whose copy-up stops partway still gets its lower mode, since a
// retry finds it in upper and does not set the mode again.
func TestMergedView_PartialDirectoryCopyUpIsRemoved(t *testing.T) {
	mv := newTestMergedView(t, WorkspaceRW)
	require.NoError(t, os.MkdirAll(filepath.Join(mv.LowerDir, "d", "a"), 0o751))
	require.NoError(t, os.WriteFile(filepath.Join(mv.LowerDir, "d", "a", "a.txt"), []byte("a"), 0o644))
	require.NoError(t, os.Chmod(filepath.Join(mv.LowerDir, "d", "a"), 0o555))
	require.NoError(t, unix.Mkfifo(filepath.Join(mv.LowerDir, "d", "pipe"), 0o644))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(mv.LowerDir, "d", "a"), 0o755) })

	assert.Error(t, mv.Rename("d", "e"))

	entries, err := os.ReadDir(mv.UpperDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "a failed copy-up must not leave a partial copy in upper")
	info, err := mv.Stat("d")
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o751), info.Mode().Perm(), "the lower directory stays visible")
}

// A lookup that fails for another reason than a missing path must not read
// as a file that is already gone: callers treat that as a successful delete.
func TestMergedView_RemoveReportsUnsearchableParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for _, layer := range []string{"lower", "upper"} {
		t.Run(layer, func(t *testing.T) {
			mv := newTestMergedView(t, WorkspaceRW)
			parent := filepath.Join(mv.LowerDir, "locked")
			if layer == "upper" {
				parent = filepath.Join(mv.UpperDir, "locked")
			}
			require.NoError(t, os.Mkdir(parent, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(parent, "file.txt"), []byte("x"), 0o644))
			require.NoError(t, os.Chmod(parent, 0))
			t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

			err := mv.Remove("locked/file.txt")

			require.ErrorIs(t, err, fs.ErrPermission)
		})
	}
}

// A FIFO that exists only in lower is refused like a lower directory, so a
// write cannot hide it behind a regular file in upper.
func TestMergedView_WriteRefusesLowerOnlyFIFO(t *testing.T) {
	mv := newTestMergedView(t, WorkspaceOverlay)
	require.NoError(t, unix.Mkfifo(filepath.Join(mv.LowerDir, "pipe"), 0o644))

	_, err := mv.WriteFileReader("pipe", strings.NewReader("x"), 0o644)
	require.ErrorIs(t, err, ErrNotRegularFile)

	info, err := mv.Stat("pipe")
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeNamedPipe, "lower FIFO hidden by the write")
}
