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

//go:build windows

package controller

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGetFileInfoReportsFileIdentity(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("content"), 0o644))
	original, err := GetFileInfo(file)
	require.NoError(t, err)
	require.NotNil(t, original.Inode)
	require.NotNil(t, original.Device)

	// A hard link is the same file, as os.SameFile says.
	link := filepath.Join(dir, "link.txt")
	require.NoError(t, os.Link(file, link))
	linked, err := GetFileInfo(link)
	require.NoError(t, err)
	require.NotNil(t, linked.Inode)
	require.Equal(t, *original.Inode, *linked.Inode)
	require.Equal(t, *original.Device, *linked.Device)

	// A file renamed over the path is another file; the link keeps the first.
	replacement := filepath.Join(dir, "replacement.txt")
	require.NoError(t, os.WriteFile(replacement, []byte("content"), 0o644))
	require.NoError(t, os.Rename(replacement, file))
	replaced, err := GetFileInfo(file)
	require.NoError(t, err)
	require.NotNil(t, replaced.Inode)
	require.NotEqual(t, *original.Inode, *replaced.Inode)
	require.Equal(t, *original.Device, *replaced.Device)
}

func TestGetFileInfoChangedAtFollowsAttributes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("content"), 0o644))
	before, err := GetFileInfo(file)
	require.NoError(t, err)
	if before.ChangedAt == nil {
		t.Skip("the file system keeps no change time")
	}

	// os.Chmod sets or clears the read-only attribute, a metadata change.
	readOnly := true
	after := before
	require.Eventually(t, func() bool {
		mode := os.FileMode(0o644)
		if readOnly {
			mode = 0o444
		}
		readOnly = !readOnly
		if os.Chmod(file, mode) != nil {
			return false
		}
		after, err = GetFileInfo(file)
		return err == nil && after.ChangedAt != nil && !after.ChangedAt.Equal(*before.ChangedAt)
	}, 3*time.Second, time.Millisecond)
	require.NoError(t, os.Chmod(file, 0o644))

	require.True(t, after.ChangedAt.After(*before.ChangedAt))
	require.True(t, after.ModifiedAt.Equal(before.ModifiedAt), "an attribute change leaves modified_at")
	require.Equal(t, *before.Inode, *after.Inode)
}
