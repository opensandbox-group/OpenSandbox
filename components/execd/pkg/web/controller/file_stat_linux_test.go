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

//go:build linux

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

func lstatChangeTime(path string) (time.Time, error) {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return time.Time{}, err
	}
	return time.Unix(int64(stat.Ctim.Sec), int64(stat.Ctim.Nsec)), nil
}

// requireStatIdentity checks that info carries the inode, device and status
// change time lstat(2) reports for path.
func requireStatIdentity(t *testing.T, path string, info model.FileInfo) {
	t.Helper()
	var stat unix.Stat_t
	require.NoError(t, unix.Lstat(path, &stat))
	require.NotNil(t, info.Inode, "inode of %s", path)
	require.NotNil(t, info.Device, "device of %s", path)
	require.NotNil(t, info.ChangedAt, "changed_at of %s", path)
	require.Equal(t, stat.Ino, *info.Inode, "inode of %s", path)
	require.Equal(t, stat.Dev, *info.Device, "device of %s", path)
	// Field by field rather than through Timespec.Unix, as the code under test
	// reads st_ctim, so a lost sub-second part shows.
	require.Equal(t, int64(stat.Ctim.Sec), info.ChangedAt.Unix(), "changed_at seconds of %s", path)
	require.Equal(t, int(stat.Ctim.Nsec), info.ChangedAt.Nanosecond(), "changed_at nanoseconds of %s", path)
}

// A rewrite in the same second as the change before it moves only the
// nanoseconds of st_ctim, so changed_at must keep them.
func TestStatChangeTimeKeepsNanoseconds(t *testing.T) {
	stat := syscall.Stat_t{Ctim: syscall.Timespec{Sec: 1700000000, Nsec: 123456789}}

	changedAt := statChangeTime(&stat)

	require.Equal(t, int64(1700000000), changedAt.Unix())
	require.Equal(t, 123456789, changedAt.Nanosecond())
}

// changeUntilLaterCtime repeats change until the status change time of path
// differs from since, so the test also holds on a file system whose clock is
// coarser than the time between two calls.
func changeUntilLaterCtime(t *testing.T, path string, since time.Time, change func() error) {
	t.Helper()
	require.Eventually(t, func() bool {
		if change() != nil {
			return false
		}
		changedAt, err := lstatChangeTime(path)
		return err == nil && !changedAt.Equal(since)
	}, 3*time.Second, time.Millisecond)
}

func TestFilesystemControllerFileInfoReportsStatIdentity(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("content"), 0o644))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(file, link))

	// The entry itself, as lstat describes it: a link is not its target.
	requireStatIdentity(t, file, fileInfoFromHandler(t, file))
	requireStatIdentity(t, link, fileInfoFromHandler(t, link))

	for _, test := range []struct {
		route string
		serve func(*FilesystemController)
	}{
		{"/directories/list?path=" + url.QueryEscape(dir), (*FilesystemController).ListDirectory},
		{"/files/search?pattern=*&path=" + url.QueryEscape(dir), (*FilesystemController).SearchFiles},
	} {
		ctrl, rec := newFilesystemController(t, http.MethodGet, test.route, nil)
		test.serve(ctrl)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var entries []model.FileInfo
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entries))
		require.Len(t, entries, 2, test.route)
		for _, entry := range entries {
			requireStatIdentity(t, entry.Path, entry)
		}
	}
}

func TestFilesystemControllerFileInfoTellsReplacedFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("content"), 0o644))
	original := fileInfoFromHandler(t, file)
	require.NotNil(t, original.Inode)
	require.NotNil(t, original.Device)

	// Same content, size and modification time: only the identity tells the
	// file renamed over the path from the one it replaced.
	replacement := filepath.Join(dir, "replacement.txt")
	require.NoError(t, os.WriteFile(replacement, []byte("content"), 0o644))
	require.NoError(t, os.Chtimes(replacement, original.ModifiedAt, original.ModifiedAt))
	require.NoError(t, os.Rename(replacement, file))
	replaced := fileInfoFromHandler(t, file)

	require.Equal(t, original.Size, replaced.Size)
	require.True(t, original.ModifiedAt.Equal(replaced.ModifiedAt))
	require.NotNil(t, replaced.Inode)
	require.NotEqual(t, *original.Inode, *replaced.Inode)
	require.Equal(t, *original.Device, *replaced.Device)
}

func TestFilesystemControllerFileInfoChangedAt(t *testing.T) {
	t.Run("chmod", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file.txt")
		require.NoError(t, os.WriteFile(file, []byte("content"), 0o644))
		before := fileInfoFromHandler(t, file)
		require.NotNil(t, before.ChangedAt)

		changeUntilLaterCtime(t, file, *before.ChangedAt, func() error { return os.Chmod(file, 0o600) })
		after := fileInfoFromHandler(t, file)

		requireStatIdentity(t, file, after)
		require.True(t, after.ChangedAt.After(*before.ChangedAt))
		require.True(t, after.ModifiedAt.Equal(before.ModifiedAt), "chmod leaves modified_at")
		require.Equal(t, *before.Inode, *after.Inode)
	})

	t.Run("rewrite with the modification time restored", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file.txt")
		require.NoError(t, os.WriteFile(file, []byte("content"), 0o644))
		before := fileInfoFromHandler(t, file)
		require.NotNil(t, before.ChangedAt)

		changeUntilLaterCtime(t, file, *before.ChangedAt, func() error {
			if err := os.WriteFile(file, []byte("CONTENT"), 0o644); err != nil {
				return err
			}
			return os.Chtimes(file, before.ModifiedAt, before.ModifiedAt)
		})
		after := fileInfoFromHandler(t, file)

		requireStatIdentity(t, file, after)
		require.True(t, after.ChangedAt.After(*before.ChangedAt))
		require.Equal(t, before.Size, after.Size)
		require.True(t, after.ModifiedAt.Equal(before.ModifiedAt))
		require.Equal(t, *before.Inode, *after.Inode)
	})
}
