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
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLinuxKernelWhiteoutAndOpaqueXattrs(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root for mknod 0/0 and trusted.overlay.opaque xattr")
	}

	lower := t.TempDir()
	upper := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(lower, "victim.txt"), []byte("lower"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(lower, "user_opq"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(lower, "user_opq", "stale1.txt"), []byte("s1"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(lower, "trusted_opq"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(lower, "trusted_opq", "stale2.txt"), []byte("s2"), 0o644))

	// 1. Kernel 0/0 char-device whiteout + duplicate .wh.victim.txt marker.
	require.NoError(t, unix.Mknod(filepath.Join(upper, "victim.txt"), unix.S_IFCHR|0o600, 0))
	require.NoError(t, os.WriteFile(filepath.Join(upper, ".wh.victim.txt"), nil, 0o600))

	// 2. user.overlay.opaque = "y"
	userOpqDir := filepath.Join(upper, "user_opq")
	require.NoError(t, os.MkdirAll(userOpqDir, 0o755))
	require.NoError(t, unix.Lsetxattr(userOpqDir, "user.overlay.opaque", []byte("y"), 0))
	require.NoError(t, os.WriteFile(filepath.Join(userOpqDir, "fresh1.txt"), []byte("f1"), 0o644))

	// 3. trusted.overlay.opaque = "y"
	trustedOpqDir := filepath.Join(upper, "trusted_opq")
	require.NoError(t, os.MkdirAll(trustedOpqDir, 0o755))
	require.NoError(t, unix.Lsetxattr(trustedOpqDir, "trusted.overlay.opaque", []byte("y"), 0))
	require.NoError(t, os.WriteFile(filepath.Join(trustedOpqDir, "fresh2.txt"), []byte("f2"), 0o644))

	// 4. Forged user.overlay.opaque="y" on upper root itself must NOT wipe lower root.
	_ = unix.Lsetxattr(upper, "user.overlay.opaque", []byte("y"), 0)
	require.NoError(t, os.WriteFile(filepath.Join(lower, "untouched_root.txt"), []byte("safe"), 0o644))

	plan, err := PrepareUpperDiff(upper, 0, ArtifactFilter{})
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, plan.WriteTarGz(context.Background(), &buf))
	records := decodeTarGz(t, buf.Bytes())

	var names []string
	for _, r := range records {
		names = append(names, r.Name)
	}
	assert.Equal(t, []string{
		".wh.victim.txt",
		"trusted_opq/",
		"trusted_opq/.wh..wh..opq",
		"trusted_opq/fresh2.txt",
		"user_opq/",
		"user_opq/.wh..wh..opq",
		"user_opq/fresh1.txt",
	}, names)

	stats, err := CommitUpper(upper, lower, ArtifactFilter{})
	require.NoError(t, err)
	assert.Equal(t, 4, stats.FilesWritten)   // trusted_opq, fresh2.txt, user_opq, fresh1.txt
	assert.Equal(t, 3, stats.EntriesDeleted) // victim.txt, trusted_opq, user_opq

	_, err = os.Lstat(filepath.Join(lower, "victim.txt"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Lstat(filepath.Join(lower, "user_opq", "stale1.txt"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Lstat(filepath.Join(lower, "trusted_opq", "stale2.txt"))
	assert.True(t, os.IsNotExist(err))

	untouched, err := os.ReadFile(filepath.Join(lower, "untouched_root.txt"))
	require.NoError(t, err)
	assert.Equal(t, "safe", string(untouched))

	// Forged non-0/0 character device (1/3 = /dev/null) must be rejected.
	badUpper := t.TempDir()
	require.NoError(t, unix.Mknod(filepath.Join(badUpper, "devnull"), unix.S_IFCHR|0o666, int(unix.Mkdev(1, 3))))
	_, err = PrepareUpperDiff(badUpper, 0, ArtifactFilter{})
	require.Error(t, err)
	require.Error(t, ValidateCommitSource(badUpper, ArtifactFilter{}))
}
