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
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func TestMakeDirsSetgidInheritance(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Chmod(root, os.ModeSetgid|0o755))
	info, err := os.Stat(root)
	require.NoError(t, err)
	if info.Mode()&os.ModeSetgid == 0 {
		t.Skip("filesystem did not retain setgid")
	}

	for _, tc := range []struct {
		name string
		mode int
		want os.FileMode
	}{
		{"explicit parent mode", 755, 0},
		{"default parent mode", 0, os.ModeSetgid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := filepath.Join(root, tc.name)
			child := filepath.Join(parent, "child")
			require.NoError(t, makeDirs(map[string]model.Permission{
				parent: {Mode: tc.mode},
				child:  {},
			}))
			info, err := os.Stat(child)
			require.NoError(t, err)
			require.Equal(t, tc.want, info.Mode()&os.ModeSetgid)
		})
	}
}

func TestFileOwnershipRoundTripsUnmappedIDs(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root with permission to assign test file ownership")
	}
	const uid, gid = 40123, 40124
	if _, err := user.LookupId("40123"); !errors.As(err, new(user.UnknownUserIdError)) {
		t.Skipf("requires an unmapped fixture UID: %v", err)
	}
	if _, err := user.LookupGroupId("40124"); !errors.As(err, new(user.UnknownGroupIdError)) {
		t.Skipf("requires an unmapped fixture GID: %v", err)
	}

	path := filepath.Join(t.TempDir(), "ordinary.txt")
	require.NoError(t, os.WriteFile(path, []byte("round trip"), 0o644))
	if err := os.Chown(path, uid, gid); errors.Is(err, syscall.EPERM) {
		t.Skip("requires permission to assign test file ownership")
	} else {
		require.NoError(t, err)
	}

	info, err := GetFileInfo(path)
	require.NoError(t, err)
	require.Equal(t, "40123", info.Owner)
	require.Equal(t, "40124", info.Group)

	require.NoError(t, SetFileOwnership(path, info.Owner, info.Group))
	require.NoError(t, SetFileOwnership(path, info.Owner, ""))
	require.NoError(t, SetFileOwnership(path, "", info.Group))
	after, err := os.Stat(path)
	require.NoError(t, err)
	stat := after.Sys().(*syscall.Stat_t)
	require.Equal(t, uint32(uid), stat.Uid)
	require.Equal(t, uint32(gid), stat.Gid)
}

func TestUploadFileRestoresOwnershipBeforeModifiedTime(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires permission to assign test file ownership")
	}
	if err := os.Chown(t.TempDir(), 40123, 40124); errors.Is(err, syscall.EPERM) {
		t.Skip("requires permission to assign test file ownership")
	} else {
		require.NoError(t, err)
	}
	target := filepath.Join(t.TempDir(), "restored")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))
	want := time.Unix(1_600_000_000, 123_456_789).UTC()
	metadata, err := json.Marshal(map[string]any{
		"path": target, "owner": "40123", "group": "40124", "mode": 640,
		"modified_at": want,
	})
	require.NoError(t, err)

	previous := uploadSetModifiedTime
	uploadSetModifiedTime = func(file *os.File, mtime time.Time) error {
		info, err := file.Stat()
		require.NoError(t, err)
		stat := info.Sys().(*syscall.Stat_t)
		require.Equal(t, uint32(40123), stat.Uid)
		require.Equal(t, uint32(40124), stat.Gid)
		require.Equal(t, os.FileMode(0o640), info.Mode().Perm())
		return previous(file, mtime)
	}
	t.Cleanup(func() { uploadSetModifiedTime = previous })

	resp := uploadFileWithMetadata(t, target, metadata, []byte("restored"))
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.True(t, info.ModTime().Equal(want))
}

func TestSetFileOwnershipRejectsInvalidNumericIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ordinary.txt")
	require.NoError(t, os.WriteFile(path, []byte("unchanged"), 0o644))

	for _, id := range []string{"-1", "+1", "0x1", "1_000", "4294967295", "4294967296"} {
		t.Run(id, func(t *testing.T) {
			require.ErrorContains(t, SetFileOwnership(path, id, ""), "failed to lookup user")
			require.ErrorContains(t, SetFileOwnership(path, "", id), "failed to lookup group")
		})
	}
}
