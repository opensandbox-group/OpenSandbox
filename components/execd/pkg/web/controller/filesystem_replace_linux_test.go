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
	"errors"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func TestReplaceContentPartialWriteKeepsOriginal(t *testing.T) {
	// Isolate the process-wide file size limit and signal disposition.
	if os.Getenv("EXECD_TEST_REPLACE_FSIZE") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReplaceContentPartialWriteKeepsOriginal$")
		cmd.Env = append(os.Environ(), "EXECD_TEST_REPLACE_FSIZE=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "notes")
	const original = "the original text"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o640))
	payload, err := json.Marshal(map[string]model.ReplaceFileContentItem{
		path: {Old: "original", New: strings.Repeat("replacement", 8)},
	})
	require.NoError(t, err)
	ctrl, rec := newFilesystemController(t, http.MethodPost, "/files/replace", payload)
	signal.Ignore(syscall.SIGXFSZ)
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 32, Max: 32}))

	ctrl.ReplaceContent()

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, string(got))
	requireNoUploadStaging(t, dir)
}

func TestWriteReplacementPreservesAccessACL(t *testing.T) {
	// Linux POSIX ACL xattr v2: u::rw-,u:1000:r--,g::---,m::r--,o::---.
	acl := []byte{
		2, 0, 0, 0,
		1, 0, 6, 0, 0xff, 0xff, 0xff, 0xff,
		2, 0, 4, 0, 0xe8, 0x03, 0, 0,
		4, 0, 0, 0, 0xff, 0xff, 0xff, 0xff,
		16, 0, 4, 0, 0xff, 0xff, 0xff, 0xff,
		32, 0, 0, 0, 0xff, 0xff, 0xff, 0xff,
	}
	const access = "system.posix_acl_access"
	for _, tc := range []struct {
		name      string
		inherited bool
	}{
		{"existing access ACL", false},
		{"no access ACL despite parent default", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "notes")
			require.NoError(t, os.WriteFile(target, []byte("old"), 0o640))

			path, attr := target, access
			if tc.inherited {
				// Only the staging file should inherit the new directory default.
				path, attr = dir, "system.posix_acl_default"
			}
			err := unix.Setxattr(path, attr, acl, 0)
			if errors.Is(err, unix.ENOTSUP) {
				t.Skip("filesystem does not support POSIX ACLs")
			}
			require.NoError(t, err)
			before, err := os.Stat(target)
			require.NoError(t, err)

			_, err = replaceFileContent(target, "old", "new")
			require.NoError(t, err)

			got, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, "new", string(got))
			after, err := os.Stat(target)
			require.NoError(t, err)
			require.False(t, os.SameFile(before, after))
			require.Equal(t, before.Mode(), after.Mode())
			buf := make([]byte, len(acl))
			n, err := unix.Getxattr(target, access, buf)
			if tc.inherited {
				require.ErrorIs(t, err, unix.ENODATA)
			} else {
				require.NoError(t, err)
				require.Equal(t, acl, buf[:n])
			}
			requireNoUploadStaging(t, dir)
		})
	}
}

func TestStagedReplacementACLReadErrorKeepsOriginal(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "notes")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))
	source, err := os.Open(target)
	require.NoError(t, err)
	info, err := source.Stat()
	require.NoError(t, err)
	require.NoError(t, source.Close()) // Force the ACL read to fail.
	tmp, err := createUploadTemp(dir, 0o600)
	require.NoError(t, err)

	err = commitStagedFile(tmp, target, info, strings.NewReader("new"), source)

	require.ErrorIs(t, err, unix.EBADF)
	require.False(t, replacementNeedsInPlace(err))
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "old", string(got))
	requireNoUploadStaging(t, dir)
}
