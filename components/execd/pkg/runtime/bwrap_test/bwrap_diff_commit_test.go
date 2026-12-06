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

//go:build linux && bwrap

package bwrap_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
)

func extractTarEntryNames(t *testing.T, archive []byte) []string {
	t.Helper()
	gzr, err := gzip.NewReader(bytes.NewReader(archive))
	require.NoError(t, err)
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	return names
}

func TestBwrapKernelOverlay_DiffCommitWhiteoutsOpaqueAndResetUpper(t *testing.T) {
	r := newRunnerWithConfig(t, isolation.Config{
		UpperRoot:       t.TempDir(),
		UpperMaxBytes:   1 << 30,
		DiffMaxBytes:    1 << 20,
		AllowedWritable: []string{"/tmp"},
	})
	t.Cleanup(func() { _ = r.Close() })

	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "keep.txt"), []byte("original"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "remove_me.txt"), []byte("bye"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "opaque_dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "opaque_dir", "stale.txt"), []byte("stale"), 0o644))

	// Plant a lower symlink trap pointing outside ws to verify Commit confines writes.
	outside := t.TempDir()
	outsideSecret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(outsideSecret, []byte("do-not-touch"), 0o644))
	require.NoError(t, os.Symlink(outsideSecret, filepath.Join(ws, "trap_link")))

	id, err := r.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		Profile:       "strict",
		WorkspacePath: ws,
		WorkspaceMode: "overlay",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.DeleteIsolatedSession(id) })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Mutate inside real bwrap + kernel overlayfs:
	// - delete remove_me.txt -> kernel 0/0 char-device whiteout
	// - rm -rf opaque_dir && mkdir opaque_dir -> kernel overlay.opaque xattr
	// - create symlink & overwrite trap_link
	// - export SHELL_VAR=before_reset
	cmd := `set -e
export SHELL_VAR=before_reset
rm -f "` + ws + `/remove_me.txt"
rm -rf "` + ws + `/opaque_dir"
mkdir -p "` + ws + `/opaque_dir"
printf 'fresh' > "` + ws + `/opaque_dir/fresh.txt"
printf 'created' > "` + ws + `/new.txt"
ln -s new.txt "` + ws + `/rel_link"
rm -f "` + ws + `/trap_link"
printf 'safe-local' > "` + ws + `/trap_link"
`
	require.NoError(t, r.RunInIsolatedSession(ctx, id, cmd, nil, nil))

	// Lower workspace must still be untouched before commit!
	_, err = os.Stat(filepath.Join(ws, "remove_me.txt"))
	require.NoError(t, err, "lower file must still exist prior to commit")

	// Export diff and verify kernel 0/0 whiteout + opaque dir are normalized to OCI tar markers!
	var diffBuf bytes.Buffer
	require.NoError(t, r.DiffUpper(id, &diffBuf))
	names := extractTarEntryNames(t, diffBuf.Bytes())
	assert.Contains(t, names, ".wh.remove_me.txt")
	assert.Contains(t, names, "opaque_dir/")
	assert.Contains(t, names, "opaque_dir/.wh..wh..opq")
	assert.Contains(t, names, "opaque_dir/fresh.txt")
	assert.Contains(t, names, "new.txt")
	assert.Contains(t, names, "rel_link")

	// Background run conflict check (409) + artifact exclusion after completion.
	runID, _, err := r.RunInIsolatedSessionBackground(id, "sleep 0.4 && echo bg_done", nil)
	require.NoError(t, err)

	_, err = r.CommitIsolatedSession(id, runtime.IsolatedCommitOptions{})
	require.ErrorIs(t, err, runtime.ErrSessionBusy)

	require.Eventually(t, func() bool {
		snap, snapErr := r.GetIsolatedBackgroundRun(id, runID)
		return snapErr == nil && !snap.Running
	}, 10*time.Second, 100*time.Millisecond)

	// Commit with reset_upper_after=true while bwrap is live!
	// Verifies no EBUSY on mounted workdir and no ESTALE on subsequent run!
	res, err := r.CommitIsolatedSession(id, runtime.IsolatedCommitOptions{
		ResetUpperAfter: true,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{ws}, res.CommittedPaths)
	assert.True(t, res.UpperReset)

	// Verify lower state & symlink confinement.
	_, err = os.Lstat(filepath.Join(ws, "remove_me.txt"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Lstat(filepath.Join(ws, "opaque_dir", "stale.txt"))
	assert.True(t, os.IsNotExist(err))
	freshData, err := os.ReadFile(filepath.Join(ws, "opaque_dir", "fresh.txt"))
	require.NoError(t, err)
	assert.Equal(t, "fresh", string(freshData))
	_, err = os.Lstat(filepath.Join(ws, ".execd"))
	assert.True(t, os.IsNotExist(err), ".execd/background-runs must not leak into lower")

	secretAfter, err := os.ReadFile(outsideSecret)
	require.NoError(t, err)
	assert.Equal(t, "do-not-touch", string(secretAfter))
	trapInfo, err := os.Lstat(filepath.Join(ws, "trap_link"))
	require.NoError(t, err)
	assert.True(t, trapInfo.Mode().IsRegular())

	// Diff after reset_upper_after=true is empty.
	diffBuf.Reset()
	require.NoError(t, r.DiffUpper(id, &diffBuf))
	assert.Empty(t, extractTarEntryNames(t, diffBuf.Bytes()))

	// Subsequent Run executes cleanly on the restarted bwrap generation without ESTALE,
	// sees committed files, has reset shell variables, and writes into the fresh upper!
	var lines []string
	verifyCmd := `set -e
cat "` + ws + `/opaque_dir/fresh.txt"
echo ""
echo "var=${SHELL_VAR:-unset}"
printf 'v2' > "` + ws + `/after_reset.txt"
`
	require.NoError(t, r.RunInIsolatedSession(ctx, id, verifyCmd, nil, func(line string) {
		lines = append(lines, line)
	}))
	joined := bytes.NewBuffer(nil)
	for _, l := range lines {
		joined.WriteString(l + "\n")
	}
	assert.Contains(t, joined.String(), "fresh")
	assert.Contains(t, joined.String(), "var=unset")

	// Second diff sees only after_reset.txt!
	diffBuf.Reset()
	require.NoError(t, r.DiffUpper(id, &diffBuf))
	assert.Equal(t, []string{"after_reset.txt"}, extractTarEntryNames(t, diffBuf.Bytes()))
}

func TestBwrapKernelOverlay_MultiOverlayOrderAndDiffMaxBytes413(t *testing.T) {
	r := newRunnerWithConfig(t, isolation.Config{
		UpperRoot:       t.TempDir(),
		UpperMaxBytes:   1 << 30,
		DiffMaxBytes:    32,
		AllowedWritable: []string{"/tmp"},
	})
	t.Cleanup(func() { _ = r.Close() })

	wsBase := t.TempDir()
	wsNested := filepath.Join(wsBase, "sub")
	require.NoError(t, os.MkdirAll(wsNested, 0o755))

	id, err := r.CreateIsolatedSession(&runtime.IsolatedSessionOptions{
		Profile: "strict",
		Overlays: []runtime.IsolatedOverlayOptions{
			{Path: wsNested, Mode: "overlay"},
			{Path: wsBase, Mode: "overlay"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.DeleteIsolatedSession(id) })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmd := `set -e
printf 'base-ok' > "` + wsBase + `/base.txt"
printf 'nested-ok' > "` + wsNested + `/nested.txt"
`
	require.NoError(t, r.RunInIsolatedSession(ctx, id, cmd, nil, nil))

	// Ambiguous diff without path fails with ErrInvalidDiffTarget.
	var buf bytes.Buffer
	require.ErrorIs(t, r.DiffUpper(id, &buf), runtime.ErrInvalidDiffTarget)

	// Path-selected diff succeeds while under 32 bytes.
	streamFn, release, err := r.PrepareIsolatedSessionDiff(id, wsNested)
	require.NoError(t, err)
	require.NoError(t, streamFn(ctx, &buf))
	release()
	assert.Equal(t, []string{"nested.txt"}, extractTarEntryNames(t, buf.Bytes()))

	// Commit in reverse request order still applies shallow-to-deep (wsBase before wsNested).
	res, err := r.CommitIsolatedSession(id, runtime.IsolatedCommitOptions{
		Paths: []string{wsNested, wsBase},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{wsBase, wsNested}, res.CommittedPaths)

	// Writing >32 bytes triggers ErrDiffLimitExceeded (413).
	require.NoError(t, r.RunInIsolatedSession(ctx, id, `head -c 64 /dev/zero > "`+wsBase+`/big.bin"`, nil, nil))
	_, _, err = r.PrepareIsolatedSessionDiff(id, wsBase)
	require.ErrorIs(t, err, isolation.ErrDiffLimitExceeded)
}
