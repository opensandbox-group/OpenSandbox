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
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requireFileContent(t *testing.T, path, content string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "%s must be a regular file, is %s", path, info.Mode())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, string(data))
	return info
}

func requireLinkTo(t *testing.T, link, target string) {
	t.Helper()
	got, err := os.Readlink(link)
	require.NoError(t, err, "%s must still be a symlink", link)
	require.Equal(t, target, got)
}

// Every session view replaces a symlink in the final path component with the
// uploaded file, where WriteFileReader writes through it (binds, the confined
// /tmp) or refuses it (workspace overlays), and leaves where it led untouched.
func TestWriteFileReaderNoFollowReplacesFinalSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}

	t.Run("overlay workspace", func(t *testing.T) {
		router, base := newBindRouterFixture(t)
		ws, upper := filepath.Join(base, "ws"), filepath.Join(base, "upper-ws")
		require.NoError(t, os.WriteFile(filepath.Join(upper, "target.txt"), []byte("target"), 0o600))
		require.NoError(t, os.Symlink("target.txt", filepath.Join(upper, "link")))
		require.NoError(t, os.Symlink("target.txt", filepath.Join(upper, "kept")))

		_, err := router.WriteFileReaderNoFollow(filepath.Join(ws, "link"), strings.NewReader("uploaded"), 0o640)

		require.NoError(t, err)
		requireFileContent(t, filepath.Join(upper, "link"), "uploaded")
		requireFileContent(t, filepath.Join(upper, "target.txt"), "target")
		_, err = router.WriteFileReader(filepath.Join(ws, "kept"), strings.NewReader("uploaded"), 0o640)
		require.ErrorContains(t, err, "symlink target denied", "without the option the view still refuses the link")
		requireLinkTo(t, filepath.Join(upper, "kept"), "target.txt")
	})

	t.Run("overlay workspace refuses a parent symlink", func(t *testing.T) {
		router, base := newBindRouterFixture(t)
		ws, upper := filepath.Join(base, "ws"), filepath.Join(base, "upper-ws")
		require.NoError(t, os.Mkdir(filepath.Join(upper, "real"), 0o755))
		require.NoError(t, os.Symlink("real", filepath.Join(upper, "linked")))

		_, err := router.WriteFileReaderNoFollow(filepath.Join(ws, "linked", "file.txt"), strings.NewReader("uploaded"), 0o644)

		require.ErrorContains(t, err, "symlink target denied")
		_, err = os.Lstat(filepath.Join(upper, "real", "file.txt"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("bind", func(t *testing.T) {
		router, base := newBindRouterFixture(t)
		src := filepath.Join(base, "bind-rw")
		target := filepath.Join(src, "target.txt")
		require.NoError(t, os.WriteFile(target, []byte("target"), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(src, "link")))
		require.NoError(t, os.Symlink("missing.txt", filepath.Join(src, "dangling")))

		_, err := router.WriteFileReaderNoFollow("/data/link", strings.NewReader("uploaded"), 0o640)
		require.NoError(t, err)
		_, err = router.WriteFileReaderNoFollow("/data/dangling", strings.NewReader("uploaded"), 0o640)
		require.NoError(t, err)

		// Nothing is taken from where the link led: the file has the upload's mode.
		replaced := requireFileContent(t, filepath.Join(src, "link"), "uploaded")
		assert.Equal(t, os.FileMode(0o640), replaced.Mode().Perm())
		requireFileContent(t, target, "target")
		requireFileContent(t, filepath.Join(src, "dangling"), "uploaded")
		_, err = os.Lstat(filepath.Join(src, "missing.txt"))
		require.ErrorIs(t, err, os.ErrNotExist, "nothing may be created where the link led")
	})

	t.Run("confined tmp", func(t *testing.T) {
		view, root := newConfinedView(t)
		outside := filepath.Join(filepath.Dir(root), "confined-no-follow-outside.txt")
		require.NoError(t, os.WriteFile(outside, []byte("host"), 0o644))
		t.Cleanup(func() { _ = os.Remove(outside) })
		require.NoError(t, os.Symlink(outside, filepath.Join(root, "escape")))
		require.NoError(t, os.WriteFile(filepath.Join(root, "target.txt"), []byte("target"), 0o644))
		require.NoError(t, os.Symlink("target.txt", filepath.Join(root, "link")))

		for _, name := range []string{"escape", "link"} {
			_, err := view.WriteFileReaderNoFollow("/tmp/"+name, strings.NewReader("uploaded"), 0o644)
			require.NoError(t, err, name)
			requireFileContent(t, filepath.Join(root, name), "uploaded")
		}
		requireFileContent(t, outside, "host")
		requireFileContent(t, filepath.Join(root, "target.txt"), "target")
	})
}

// The in-place write a staged write otherwise falls back to when its directory
// is not writable opens the path by name, which would follow a link put there,
// so WriteFileReaderNoFollow fails instead.
func TestWriteFileReaderNoFollowNeverWritesInPlace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not model directory write permission this way")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "notes.md")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o666))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if probe, err := os.CreateTemp(dir, ".probe-"); err == nil {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
		t.Skip("directory stays writable for this process")
	}
	view := NewBindView(dir, false, uint32(os.Getuid()), uint32(os.Getgid()))

	_, err := view.WriteFileReaderNoFollow("notes.md", strings.NewReader("new"), 0o644)

	require.Error(t, err)
	requireFileContent(t, target, "old")
	_, err = view.WriteFileReader("notes.md", strings.NewReader("new"), 0o644)
	require.NoError(t, err, "without the option the in-place fallback stays")
	requireFileContent(t, target, "new")
}
