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
	"io"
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

func TestMergedView_WriteFileReaderRecreatesDeletedFileOverKernelWhiteout(t *testing.T) {
	mv := newTestMergedView(t, WorkspaceOverlay)
	lower := filepath.Join(mv.LowerDir, "tool")
	require.NoError(t, os.WriteFile(lower, []byte("deleted"), 0o755))
	require.NoError(t, os.Chmod(lower, 0o755))
	mkKernelWhiteout(t, filepath.Join(mv.UpperDir, "tool"))

	_, err := mv.WriteFileReader("tool", &hookedReader{err: io.ErrUnexpectedEOF}, 0o666)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assertNotInView(t, mv, "tool")

	_, err = mv.WriteFileReader("tool", strings.NewReader("fresh"), 0o666)
	require.NoError(t, err)
	data, err := mv.ReadFile("tool")
	require.NoError(t, err)
	require.Equal(t, "fresh", string(data))

	// Compare against creat under the process umask without changing it.
	control := filepath.Join(mv.UpperDir, "control")
	require.NoError(t, os.WriteFile(control, nil, 0o666))
	want, err := os.Stat(control)
	require.NoError(t, err)
	got, err := mv.Stat("tool")
	require.NoError(t, err)
	require.Equal(t, want.Mode(), got.Mode())
}

func TestBindView_WriteFileReaderRejectsWhiteoutDevice(t *testing.T) {
	dir := t.TempDir()
	mkKernelWhiteout(t, filepath.Join(dir, "device"))
	bind := NewBindView(dir, false, uint32(os.Getuid()), uint32(os.Getgid()))
	_, err := bind.WriteFileReader("device", strings.NewReader("data"), 0o666)
	require.ErrorIs(t, err, ErrNotRegularFile)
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
