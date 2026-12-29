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
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/vfs"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func listedPaths(entries []model.FileInfo) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	return paths
}

func TestListDirectoryEntriesLeavesOutVanishedEntries(t *testing.T) {
	root := t.TempDir()
	kept := filepath.Join(root, "kept.txt")
	vanished := filepath.Join(root, "vanished.txt")
	subdir := filepath.Join(root, "subdir")
	inner := filepath.Join(subdir, "inner.txt")
	require.NoError(t, os.WriteFile(kept, []byte("kept"), 0o644))
	require.NoError(t, os.WriteFile(vanished, []byte("vanished"), 0o644))
	require.NoError(t, os.Mkdir(subdir, 0o755))
	require.NoError(t, os.WriteFile(inner, []byte("inner"), 0o644))

	t.Run("a file removed after its directory was read", func(t *testing.T) {
		entries, err := listDirectoryEntries(root, 2, func(dir string) ([]os.DirEntry, error) {
			read, err := os.ReadDir(dir)
			if dir == root {
				require.NoError(t, os.Remove(vanished))
				t.Cleanup(func() { _ = os.WriteFile(vanished, []byte("vanished"), 0o644) })
			}
			return read, err
		})

		require.NoError(t, err)
		paths := listedPaths(entries)
		require.Contains(t, paths, kept)
		require.Contains(t, paths, inner)
		if runtime.GOOS != "windows" {
			// Windows reads an entry's metadata with its directory, so there the
			// file is listed as it was read.
			require.NotContains(t, paths, vanished)
		}
	})

	t.Run("a subdirectory removed before it was read", func(t *testing.T) {
		entries, err := listDirectoryEntries(root, 2, func(dir string) ([]os.DirEntry, error) {
			if dir == subdir {
				require.NoError(t, os.RemoveAll(subdir))
			}
			return os.ReadDir(dir)
		})

		require.NoError(t, err)
		paths := listedPaths(entries)
		require.Contains(t, paths, kept)
		require.Contains(t, paths, subdir, "the subdirectory existed when its parent was read")
		require.NotContains(t, paths, inner)
	})
}

// A subdirectory replaced by a file before it is read is left out too: the
// read finds a file where its parent's read saw a directory.
func TestListDirectoryEntriesLeavesOutSubdirectoryReplacedByFile(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "inner.txt"), []byte("inner"), 0o644))

	entries, err := listDirectoryEntries(root, 2, func(dir string) ([]os.DirEntry, error) {
		if dir == sub {
			require.NoError(t, os.RemoveAll(sub))
			require.NoError(t, os.WriteFile(sub, []byte("now a file"), 0o644))
		}
		return os.ReadDir(dir)
	})

	require.NoError(t, err)
	require.Equal(t, []string{sub}, listedPaths(entries), "the subdirectory as its parent's read saw it, nothing below it")
}

func TestListDirectoryEntriesFailsOnOtherErrors(t *testing.T) {
	root := t.TempDir()
	subdir := filepath.Join(root, "subdir")
	require.NoError(t, os.Mkdir(subdir, 0o755))

	_, err := listDirectoryEntries(root, 2, func(dir string) ([]os.DirEntry, error) {
		if dir == subdir {
			return nil, &fs.PathError{Op: "open", Path: dir, Err: fs.ErrPermission}
		}
		return os.ReadDir(dir)
	})
	require.ErrorIs(t, err, fs.ErrPermission)

	// The directory asked for is not an entry of the listing: its removal still fails it.
	_, err = listDirectoryEntries(root, 1, func(dir string) ([]os.DirEntry, error) {
		return nil, &fs.PathError{Op: "open", Path: dir, Err: fs.ErrNotExist}
	})
	require.ErrorIs(t, err, fs.ErrNotExist)

	// Nor is its replacement by a file left out.
	file := filepath.Join(root, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("file"), 0o644))
	_, err = listDirectoryEntries(file, 1, os.ReadDir)
	require.ErrorIs(t, err, syscall.ENOTDIR)
}

// readDirFS serves ReadDir from a function and nothing else.
type readDirFS struct {
	vfs.FS
	readDir func(string) ([]os.DirEntry, error)
}

func (f readDirFS) ReadDir(path string) ([]os.DirEntry, error) {
	return f.readDir(path)
}

func TestListIsolatedDirLeavesOutVanishedEntries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, sub string)
	}{
		{"subdirectory removed", func(t *testing.T, sub string) {
			require.NoError(t, os.RemoveAll(sub))
		}},
		{"subdirectory replaced by a file", func(t *testing.T, sub string) {
			require.NoError(t, os.RemoveAll(sub))
			require.NoError(t, os.WriteFile(sub, []byte("now a file"), 0o644))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			sub := filepath.Join(root, "sub")
			vanished := filepath.Join(root, "vanished.txt")
			require.NoError(t, os.Mkdir(sub, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(sub, "inner.txt"), []byte("inner"), 0o644))
			require.NoError(t, os.WriteFile(vanished, []byte("vanished"), 0o644))

			view := readDirFS{readDir: func(dir string) ([]os.DirEntry, error) {
				if dir == sub {
					tc.change(t, sub)
				}
				read, err := os.ReadDir(dir)
				if dir == root {
					require.NoError(t, os.Remove(vanished))
				}
				return read, err
			}}
			entries, err := (&IsolatedSessionController{}).listIsolatedDir(view, root, 2)

			require.NoError(t, err)
			paths := listedPaths(entries)
			if runtime.GOOS == "windows" {
				// Windows reads an entry's metadata with its directory.
				require.Equal(t, []string{sub, vanished}, paths)
				return
			}
			require.Equal(t, []string{sub}, paths)
		})
	}
}

func TestListIsolatedDirFailsOnOtherErrors(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	ctrl := &IsolatedSessionController{}

	_, err := ctrl.listIsolatedDir(readDirFS{readDir: func(dir string) ([]os.DirEntry, error) {
		if dir == sub {
			return nil, &fs.PathError{Op: "open", Path: dir, Err: fs.ErrPermission}
		}
		return os.ReadDir(dir)
	}}, root, 2)
	require.ErrorIs(t, err, fs.ErrPermission)

	// The directory asked for is not an entry of the listing: its removal still fails it.
	_, err = ctrl.listIsolatedDir(readDirFS{readDir: os.ReadDir}, filepath.Join(root, "missing"), 1)
	require.ErrorIs(t, err, fs.ErrNotExist)

	// Nor is its replacement by a file left out.
	file := filepath.Join(root, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("file"), 0o644))
	_, err = ctrl.listIsolatedDir(readDirFS{readDir: os.ReadDir}, file, 1)
	require.ErrorIs(t, err, syscall.ENOTDIR)
}
