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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// A symbolic link is removed and moved itself, as os.Remove and os.Rename
// do, whether its target is a directory or missing.
func TestDeleteFileRemovesSymlinkItself(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "dir")
	require.NoError(t, os.Mkdir(dir, 0o755))
	for name, target := range map[string]string{"to-dir": dir, "dangling": filepath.Join(tmp, "missing")} {
		t.Run(name, func(t *testing.T) {
			link := filepath.Join(tmp, name)
			require.NoError(t, os.Symlink(target, link))

			require.NoError(t, DeleteFile(link))
			_, err := os.Lstat(link)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
	_, err := os.Stat(dir)
	require.NoError(t, err, "the link's target must stay")
}

func TestRenameFileMovesSymlinkItself(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	require.NoError(t, os.Symlink(filepath.Join(tmp, "missing"), src))
	dst := filepath.Join(tmp, "dst")

	require.NoError(t, RenameFile(model.RenameFileItem{Src: src, Dest: dst}))
	_, err := os.Lstat(dst)
	require.NoError(t, err)

	// A dangling link at the destination is taken too.
	other := filepath.Join(tmp, "other.txt")
	require.NoError(t, os.WriteFile(other, []byte("data"), 0o644))
	err = RenameFile(model.RenameFileItem{Src: other, Dest: dst})
	require.ErrorIs(t, err, errDestinationExists)
	_, err = os.Stat(other)
	require.NoError(t, err)
}

func TestOwnershipNamesPerWalk(t *testing.T) {
	user := func(id string) (string, error) { return "owner-" + id, nil }
	group := func(id string) (string, error) { return "group-" + id, nil }
	unavailable := func(string) (string, error) { return "", os.ErrPermission }
	renamed := func(id string) (string, error) { return "new-" + id, nil }

	walk := newFileInfoBuilder()
	require.Equal(t, "owner-42", walk.users.lookup(42, user))
	require.Equal(t, "42", walk.groups.lookup(42, unavailable))
	require.Equal(t, "owner-43", walk.users.lookup(43, user))
	require.Equal(t, "group-42", walk.groups.lookup(42, group))
	require.Equal(t, "owner-42", walk.users.lookup(42, renamed))
	require.Equal(t, "group-42", walk.groups.lookup(42, unavailable))

	next := newFileInfoBuilder()
	require.Equal(t, "new-42", next.users.lookup(42, renamed))
	require.Equal(t, "42", next.groups.lookup(42, unavailable))
}
