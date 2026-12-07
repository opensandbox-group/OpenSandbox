//go:build unix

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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type tarRecord struct {
	Name     string
	Typeflag byte
	Body     string
	Linkname string
	Mode     int64
}

func decodeTarGz(t *testing.T, archive []byte) []tarRecord {
	t.Helper()
	gzr, err := gzip.NewReader(bytes.NewReader(archive))
	require.NoError(t, err)
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	var records []tarRecord
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		records = append(records, tarRecord{
			Name:     hdr.Name,
			Typeflag: hdr.Typeflag,
			Body:     string(body),
			Linkname: hdr.Linkname,
			Mode:     hdr.Mode,
		})
	}
	return records
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func TestDiffAndCommit_MergedViewMutationsAndSymlinks(t *testing.T) {
	lower := realTempDir(t)
	upper := realTempDir(t)

	// Populate initial lower state.
	require.NoError(t, os.WriteFile(filepath.Join(lower, "keep.txt"), []byte("keep"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(lower, "delete_me.txt"), []byte("gone"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(lower, "replaced_dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(lower, "replaced_dir", "old.txt"), []byte("old"), 0o644))

	mv := NewMergedView(lower, upper, WorkspaceOverlay, uint32(os.Getuid()), uint32(os.Getgid()))
	require.NoError(t, mv.WriteFile(filepath.Join(lower, "added.txt"), []byte("hello"), 0o755))
	require.NoError(t, mv.Remove(filepath.Join(lower, "delete_me.txt")))
	require.NoError(t, mv.RemoveAll(filepath.Join(lower, "replaced_dir")))
	require.NoError(t, mv.MkdirAll(filepath.Join(lower, "replaced_dir"), 0o755))
	require.NoError(t, mv.WriteFile(filepath.Join(lower, "replaced_dir", "new.txt"), []byte("fresh"), 0o640))

	// Add an in-repo relative symlink and a setuid file in upper to verify
	// symlinks are preserved as links and setuid/setgid bits are stripped.
	require.NoError(t, os.Symlink("added.txt", filepath.Join(upper, "bin_link")))
	setuidPath := filepath.Join(upper, "setuid_tool")
	require.NoError(t, os.WriteFile(setuidPath, []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Chmod(setuidPath, 0o755|os.ModeSetuid|os.ModeSetgid))

	plan, err := PrepareUpperDiff(upper, 0, ArtifactFilter{})
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, plan.WriteTarGz(context.Background(), &buf))
	records := decodeTarGz(t, buf.Bytes())

	var names []string
	byName := make(map[string]tarRecord, len(records))
	for _, rec := range records {
		names = append(names, rec.Name)
		byName[rec.Name] = rec
	}

	assert.Equal(t, []string{
		".wh.delete_me.txt",
		"added.txt",
		"bin_link",
		"replaced_dir/",
		"replaced_dir/.wh..wh..opq",
		"replaced_dir/new.txt",
		"setuid_tool",
	}, names)

	assert.Equal(t, byte(tar.TypeSymlink), byName["bin_link"].Typeflag)
	assert.Equal(t, "added.txt", byName["bin_link"].Linkname)
	assert.Equal(t, int64(0o755), byName["setuid_tool"].Mode)

	stats, err := CommitUpper(upper, lower, ArtifactFilter{})
	require.NoError(t, err)
	assert.Equal(t, 5, stats.FilesWritten)   // added.txt, bin_link, replaced_dir, replaced_dir/new.txt, setuid_tool
	assert.Equal(t, 2, stats.EntriesDeleted) // delete_me.txt, replaced_dir

	_, err = os.Lstat(filepath.Join(lower, "delete_me.txt"))
	assert.True(t, os.IsNotExist(err))

	_, err = os.Lstat(filepath.Join(lower, "replaced_dir", "old.txt"))
	assert.True(t, os.IsNotExist(err))

	newContent, err := os.ReadFile(filepath.Join(lower, "replaced_dir", "new.txt"))
	require.NoError(t, err)
	assert.Equal(t, "fresh", string(newContent))

	linkDest, err := os.Readlink(filepath.Join(lower, "bin_link"))
	require.NoError(t, err)
	assert.Equal(t, "added.txt", linkDest)

	setuidInfo, err := os.Lstat(filepath.Join(lower, "setuid_tool"))
	require.NoError(t, err)
	assert.Zero(t, setuidInfo.Mode()&(os.ModeSetuid|os.ModeSetgid), "setuid/setgid bits must be stripped on commit")
}

func TestDiffAndCommit_InternalArtifactFiltering(t *testing.T) {
	lower := t.TempDir()
	upper := t.TempDir()

	// Internal staging + background-run files that must never leak.
	require.NoError(t, os.WriteFile(filepath.Join(upper, ".osb-staging-1234"), []byte("tmp"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(upper, ".execd-upload-5678"), []byte("tmp"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(upper, ".probe-abcd"), []byte("0"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(upper, ".execd", "background-runs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upper, ".execd", "background-runs", "run-1.log"), []byte("internal"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "run-fallback.log"), []byte("fallback"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "run-fallback.code"), []byte("0"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "user.txt"), []byte("real"), 0o644))
	// Unrelated .log file must NOT be filtered.
	require.NoError(t, os.WriteFile(filepath.Join(upper, "app.log"), []byte("keep-log"), 0o644))

	filter := ArtifactFilter{
		ExcludeBackgroundRunDir: true,
		BackgroundRunIDs: map[string]struct{}{
			"run-fallback": {},
		},
	}

	plan, err := PrepareUpperDiff(upper, 0, filter)
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, plan.WriteTarGz(context.Background(), &buf))
	records := decodeTarGz(t, buf.Bytes())
	var names []string
	for _, r := range records {
		names = append(names, r.Name)
	}
	assert.Equal(t, []string{"app.log", "user.txt"}, names)

	stats, err := CommitUpper(upper, lower, filter)
	require.NoError(t, err)
	assert.Equal(t, 2, stats.FilesWritten)
	_, err = os.Lstat(filepath.Join(lower, ".execd"))
	assert.True(t, os.IsNotExist(err), "internal-only .execd must not be materialized in lower")
}

func TestCommitUpper_SymlinkEscapePrevention(t *testing.T) {
	outside := t.TempDir()
	outsideVictim := filepath.Join(outside, "victim.txt")
	require.NoError(t, os.WriteFile(outsideVictim, []byte("untouched"), 0o644))
	outsideDir := filepath.Join(outside, "dir")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "keep.txt"), []byte("host-secret"), 0o644))

	lower := t.TempDir()
	upper := t.TempDir()

	// Lower contains traps:
	// 1. lower/dir_trap -> outsideDir (upper has real directory dir_trap/inside.txt)
	// 2. lower/file_trap -> outsideVictim (upper overwrites file_trap with regular file)
	// 3. lower/del_trap -> outsideDir (upper deletes del_trap via whiteout)
	require.NoError(t, os.Symlink(outsideDir, filepath.Join(lower, "dir_trap")))
	require.NoError(t, os.Symlink(outsideVictim, filepath.Join(lower, "file_trap")))
	require.NoError(t, os.Symlink(outsideDir, filepath.Join(lower, "del_trap")))

	require.NoError(t, os.MkdirAll(filepath.Join(upper, "dir_trap"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "dir_trap", "inside.txt"), []byte("confined"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "file_trap"), []byte("replaced-link"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(upper, ".wh.del_trap"), nil, 0o600))
	// Upper also contains a dangling escape symlink.
	require.NoError(t, os.Symlink("../../outside/victim.txt", filepath.Join(upper, "upper_escape")))

	_, err := CommitUpper(upper, lower, ArtifactFilter{})
	require.NoError(t, err)

	// Host outside files MUST remain completely untouched.
	victimData, err := os.ReadFile(outsideVictim)
	require.NoError(t, err)
	assert.Equal(t, "untouched", string(victimData))

	outsideKeep, err := os.ReadFile(filepath.Join(outsideDir, "keep.txt"))
	require.NoError(t, err)
	assert.Equal(t, "host-secret", string(outsideKeep))
	_, err = os.Lstat(filepath.Join(outsideDir, "inside.txt"))
	assert.True(t, os.IsNotExist(err), "commit must never traverse lower symlink into outsideDir")

	// Lower traps were replaced/removed in-place without dereferencing.
	dirTrapInfo, err := os.Lstat(filepath.Join(lower, "dir_trap"))
	require.NoError(t, err)
	assert.True(t, dirTrapInfo.IsDir())

	fileTrapInfo, err := os.Lstat(filepath.Join(lower, "file_trap"))
	require.NoError(t, err)
	assert.True(t, fileTrapInfo.Mode().IsRegular())

	_, err = os.Lstat(filepath.Join(lower, "del_trap"))
	assert.True(t, os.IsNotExist(err))

	escapeLink, err := os.Readlink(filepath.Join(lower, "upper_escape"))
	require.NoError(t, err)
	assert.Equal(t, "../../outside/victim.txt", escapeLink)
}

func TestCommitUpper_ReadOnlyLowerDirAndProtectedSubtree(t *testing.T) {
	lower := t.TempDir()
	upper := t.TempDir()

	roDir := filepath.Join(lower, "ro_sub")
	require.NoError(t, os.MkdirAll(roDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(roDir, "old.txt"), []byte("old"), 0o644))
	require.NoError(t, os.Chmod(roDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

	// Existing directory whose mode is tightened in upper (0755 -> 0700) while adding a child.
	chmodDir := filepath.Join(lower, "chmod_dir")
	require.NoError(t, os.MkdirAll(chmodDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(chmodDir, "existing.txt"), []byte("base"), 0o644))

	// Simulated protected host upper_root under lower (as when overlay path == "/").
	protectedFile := filepath.Join(lower, "var", "lib", "execd", "isolation", "state.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(protectedFile), 0o755))
	require.NoError(t, os.WriteFile(protectedFile, []byte("{}"), 0o600))

	require.NoError(t, os.MkdirAll(filepath.Join(upper, "ro_sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "ro_sub", "added.txt"), []byte("ok"), 0o644))
	require.NoError(t, os.Chmod(filepath.Join(upper, "ro_sub"), 0o555))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(upper, "ro_sub"), 0o755) })

	require.NoError(t, os.MkdirAll(filepath.Join(upper, "chmod_dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "chmod_dir", "secret.txt"), []byte("s"), 0o600))
	require.NoError(t, os.Chmod(filepath.Join(upper, "chmod_dir"), 0o700))

	// Root opaque marker + whiteout + restrictive mode targeting protected ancestor must be ignored.
	require.NoError(t, os.WriteFile(filepath.Join(upper, opaqueWhiteoutMarker), nil, 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(upper, "var", "lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "var", "lib", ".wh.execd"), nil, 0o600))
	require.NoError(t, os.Chmod(filepath.Join(upper, "var", "lib"), 0o700))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(upper, "var", "lib"), 0o755) })

	filter := ArtifactFilter{
		ProtectedRelPrefixes: []string{"var/lib/execd/isolation"},
	}
	_, err := CommitUpper(upper, lower, filter)
	require.NoError(t, err)

	added, err := os.ReadFile(filepath.Join(roDir, "added.txt"))
	require.NoError(t, err)
	assert.Equal(t, "ok", string(added))
	roInfo, err := os.Lstat(roDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o555), roInfo.Mode().Perm())

	chmodInfo, err := os.Lstat(chmodDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), chmodInfo.Mode().Perm())

	// Protected ancestor keeps lower 0755 permissions and protected file remains intact.
	varLibInfo, err := os.Lstat(filepath.Join(lower, "var", "lib"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), varLibInfo.Mode().Perm())

	// PrepareUpperDiff omits empty protected ancestors (var/lib) and normalizes
	// non-empty protected ancestor headers (var/) to 0755 root:root.
	require.NoError(t, os.Chmod(filepath.Join(upper, "var"), 0o700))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(upper, "var"), 0o755) })
	emptyDiffPlan, err := PrepareUpperDiff(upper, 0, filter)
	require.NoError(t, err)
	var diffOut bytes.Buffer
	require.NoError(t, emptyDiffPlan.WriteTarGz(context.Background(), &diffOut))
	for _, rec := range decodeTarGz(t, diffOut.Bytes()) {
		assert.NotEqual(t, "var/", rec.Name, "empty protected ancestor must not be exported")
		assert.NotEqual(t, "var/lib/", rec.Name, "empty protected ancestor must not be exported")
	}

	require.NoError(t, os.MkdirAll(filepath.Join(upper, "var", "www"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "var", "www", "index.html"), []byte("hi"), 0o644))
	nonEmptyPlan, err := PrepareUpperDiff(upper, 0, filter)
	require.NoError(t, err)
	diffOut.Reset()
	require.NoError(t, nonEmptyPlan.WriteTarGz(context.Background(), &diffOut))
	var varHeader *tarRecord
	for _, rec := range decodeTarGz(t, diffOut.Bytes()) {
		if rec.Name == "var/" {
			recCopy := rec
			varHeader = &recCopy
		}
		assert.NotEqual(t, "var/lib/", rec.Name)
	}
	require.NotNil(t, varHeader)
	assert.Equal(t, int64(0o755), varHeader.Mode)

	// Ordinary MergedView upload into an existing 0700 lower directory must NOT
	// widen lower directory permissions to 0755 on commit.
	privLower := realTempDir(t)
	privUpper := realTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(privLower, "secret_dir"), 0o700))
	require.NoError(t, os.Chmod(filepath.Join(privLower, "secret_dir"), 0o700))
	mvPriv := NewMergedView(privLower, privUpper, WorkspaceOverlay, uint32(os.Getuid()), uint32(os.Getgid()))
	require.NoError(t, mvPriv.WriteFile(filepath.Join(privLower, "secret_dir", "token.txt"), []byte("tok"), 0o600))
	_, err = CommitUpper(privUpper, privLower, ArtifactFilter{})
	require.NoError(t, err)
	secretDirInfo, err := os.Lstat(filepath.Join(privLower, "secret_dir"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), secretDirInfo.Mode().Perm())

	stateBytes, err := os.ReadFile(protectedFile)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(stateBytes))

	// Mode-0000 workdir child is cleaned safely by ClearDirContents.
	work := t.TempDir()
	unreadableChild := filepath.Join(work, "work")
	require.NoError(t, os.MkdirAll(filepath.Join(unreadableChild, "nested"), 0o755))
	require.NoError(t, os.Chmod(unreadableChild, 0o000))
	require.NoError(t, ClearDirContents(work))
	entries, err := os.ReadDir(work)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestSubmountAncestryAndOpenDescendantDirNoFollow(t *testing.T) {
	outside := realTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "deep"), 0o755))

	// 1. ValidateCommitSource rejects symlink, whiteout, or opaque replacement along a/deep.
	upperSymlink := realTempDir(t)
	require.NoError(t, os.Symlink(outside, filepath.Join(upperSymlink, "a")))
	require.Error(t, ValidateCommitSource(upperSymlink, ArtifactFilter{}, "a/deep"))

	upperWhiteout := realTempDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(upperWhiteout, ".wh.a"), nil, 0o600))
	require.Error(t, ValidateCommitSource(upperWhiteout, ArtifactFilter{}, "a/deep"))

	upperOpaque := realTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(upperOpaque, "a"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upperOpaque, "a", opaqueWhiteoutMarker), nil, 0o600))
	require.Error(t, ValidateCommitSource(upperOpaque, ArtifactFilter{}, "a/deep"))

	// Benign sibling file under a/ is allowed when a/ remains a non-opaque real directory.
	upperBenign := realTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(upperBenign, "a"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(upperBenign, "a", "sibling.txt"), []byte("ok"), 0o644))
	require.NoError(t, ValidateCommitSource(upperBenign, ArtifactFilter{}, "a/deep"))

	// 2. OpenDescendantDirNoFollow refuses to traverse an intermediate symlink inside ancestor.
	anc := realTempDir(t)
	require.NoError(t, os.Symlink(outside, filepath.Join(anc, "a")))
	fd, err := OpenDescendantDirNoFollow(anc, filepath.Join(anc, "a", "deep"))
	assert.Error(t, err)
	assert.Equal(t, -1, fd)
}

func TestPrepareUpperDiff_MaxBytesLimit(t *testing.T) {
	upper := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(upper, "big.bin"), bytes.Repeat([]byte("a"), 128), 0o644))

	_, err := PrepareUpperDiff(upper, 64, ArtifactFilter{})
	require.ErrorIs(t, err, ErrDiffLimitExceeded)
	assert.True(t, errors.Is(err, ErrDiffLimitExceeded))

	plan, err := PrepareUpperDiff(upper, 128, ArtifactFilter{})
	require.NoError(t, err)
	assert.Equal(t, int64(128), plan.TotalBytes)
}

func TestDiffAndCommit_UnprivilegedMode0000DirectoriesAndFiles(t *testing.T) {
	lower := realTempDir(t)
	upper := realTempDir(t)

	emptyZeroUpper := filepath.Join(upper, "empty_zero")
	popZeroUpper := filepath.Join(upper, "populated_zero")
	require.NoError(t, os.MkdirAll(emptyZeroUpper, 0o755))
	require.NoError(t, os.MkdirAll(popZeroUpper, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(popZeroUpper, "file.txt"), []byte("inside-0000"), 0o644))
	zeroFileUpper := filepath.Join(popZeroUpper, "zero_file.bin")
	require.NoError(t, os.WriteFile(zeroFileUpper, []byte("unreadable-file"), 0o644))
	require.NoError(t, os.Chmod(zeroFileUpper, 0o000))
	require.NoError(t, os.Chmod(emptyZeroUpper, 0o000))
	require.NoError(t, os.Chmod(popZeroUpper, 0o000))

	t.Cleanup(func() {
		_ = os.Chmod(emptyZeroUpper, 0o755)
		_ = os.Chmod(popZeroUpper, 0o755)
		_ = os.Chmod(zeroFileUpper, 0o644)
		_ = os.Chmod(filepath.Join(lower, "empty_zero"), 0o755)
		_ = os.Chmod(filepath.Join(lower, "populated_zero"), 0o755)
		_ = os.Chmod(filepath.Join(lower, "populated_zero", "zero_file.bin"), 0o644)
	})

	plan, err := PrepareUpperDiff(upper, 0, ArtifactFilter{})
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, plan.WriteTarGz(context.Background(), &buf))
	records := decodeTarGz(t, buf.Bytes())
	byName := make(map[string]tarRecord, len(records))
	for _, rec := range records {
		byName[rec.Name] = rec
	}

	require.Contains(t, byName, "empty_zero/")
	assert.Equal(t, int64(0), byName["empty_zero/"].Mode)
	require.Contains(t, byName, "populated_zero/")
	assert.Equal(t, int64(0), byName["populated_zero/"].Mode)
	require.Contains(t, byName, "populated_zero/file.txt")
	assert.Equal(t, "inside-0000", byName["populated_zero/file.txt"].Body)
	require.Contains(t, byName, "populated_zero/zero_file.bin")
	assert.Equal(t, int64(0), byName["populated_zero/zero_file.bin"].Mode)
	assert.Equal(t, "unreadable-file", byName["populated_zero/zero_file.bin"].Body)

	// Upper mode-0000 permissions must remain restored on disk after diff scan and stream.
	emptyUpperInfo, err := os.Lstat(emptyZeroUpper)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), emptyUpperInfo.Mode().Perm())
	popUpperInfo, err := os.Lstat(popZeroUpper)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), popUpperInfo.Mode().Perm())

	// Commit must populate children before applying final mode 0000 in post-order,
	// AND a second idempotent commit into an already-0000 lower directory must also succeed.
	_, err = CommitUpper(upper, lower, ArtifactFilter{})
	require.NoError(t, err)
	_, err = CommitUpper(upper, lower, ArtifactFilter{})
	require.NoError(t, err)

	emptyLowerInfo, err := os.Lstat(filepath.Join(lower, "empty_zero"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), emptyLowerInfo.Mode().Perm())
	popLowerInfo, err := os.Lstat(filepath.Join(lower, "populated_zero"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), popLowerInfo.Mode().Perm())

	// Unlock temporarily to verify committed child contents and mode-0000 file inside lower.
	require.NoError(t, os.Chmod(filepath.Join(lower, "populated_zero"), 0o755))
	gotText, err := os.ReadFile(filepath.Join(lower, "populated_zero", "file.txt"))
	require.NoError(t, err)
	assert.Equal(t, "inside-0000", string(gotText))
	zeroLowerInfo, err := os.Lstat(filepath.Join(lower, "populated_zero", "zero_file.bin"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), zeroLowerInfo.Mode().Perm())
}

func TestCommitUpper_MidMergeFailurePreservesUpperAndRetriesIdempotently(t *testing.T) {
	lower := realTempDir(t)
	upper := realTempDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(upper, "01_first.txt"), []byte("first"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(upper, "02_second.txt"), []byte("second"), 0o644))

	CommitFaultHookForTesting = func(entryName string) error {
		if entryName == "02_second.txt" {
			return syscall.ENOSPC
		}
		return nil
	}
	t.Cleanup(func() { CommitFaultHookForTesting = nil })

	_, err := CommitUpper(upper, lower, ArtifactFilter{})
	require.ErrorIs(t, err, syscall.ENOSPC)

	// Earlier entry landed, failed entry left no partial file, and upper stays intact for retry.
	firstBytes, err := os.ReadFile(filepath.Join(lower, "01_first.txt"))
	require.NoError(t, err)
	assert.Equal(t, "first", string(firstBytes))
	_, err = os.Lstat(filepath.Join(lower, "02_second.txt"))
	assert.True(t, os.IsNotExist(err))

	CommitFaultHookForTesting = nil
	stats, err := CommitUpper(upper, lower, ArtifactFilter{})
	require.NoError(t, err)
	assert.Equal(t, 2, stats.FilesWritten)

	secondBytes, err := os.ReadFile(filepath.Join(lower, "02_second.txt"))
	require.NoError(t, err)
	assert.Equal(t, "second", string(secondBytes))
}

func TestDiffAndCommit_UnprivilegedMode0000UpperRoot(t *testing.T) {
	lower := realTempDir(t)
	upper := realTempDir(t)

	require.NoError(t, os.WriteFile(filepath.Join(lower, "keep.txt"), []byte("keep"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(lower, "stale.txt"), []byte("stale"), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(upper, "added.txt"), []byte("from-0000-root"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(upper, ".wh.stale.txt"), nil, 0o600))
	require.NoError(t, os.Symlink("added.txt", filepath.Join(upper, "root_link")))
	subZero := filepath.Join(upper, "sub_zero")
	require.NoError(t, os.MkdirAll(subZero, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(subZero, "nested.txt"), []byte("nested"), 0o644))
	require.NoError(t, os.Chmod(subZero, 0o000))
	require.NoError(t, os.Chmod(upper, 0o000))

	t.Cleanup(func() {
		_ = os.Chmod(upper, 0o755)
		_ = os.Chmod(subZero, 0o755)
		_ = os.Chmod(filepath.Join(lower, "sub_zero"), 0o755)
	})

	// Directly exercise openUnreadableDirRootVerified so root-UID CI runners also
	// cover the pinned O_PATH / AT_SYMLINK_NOFOLLOW unlock-and-restore path, and
	// verify symlink roots are rejected without mutating target permissions.
	rootFD, rootSt, restoreRoot, err := openUnreadableDirRootVerified(upper)
	require.NoError(t, err)
	assert.Equal(t, uint32(0), uint32(rootSt.Mode)&0o777)
	restoreRoot()
	require.NoError(t, unix.Close(rootFD))

	upperInfo, err := os.Lstat(upper)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), upperInfo.Mode().Perm())

	symParent := realTempDir(t)
	symTarget := filepath.Join(symParent, "real_dir")
	require.NoError(t, os.MkdirAll(symTarget, 0o755))
	require.NoError(t, os.Chmod(symTarget, 0o500))
	t.Cleanup(func() { _ = os.Chmod(symTarget, 0o755) })
	symRoot := filepath.Join(symParent, "link_root")
	require.NoError(t, os.Symlink(symTarget, symRoot))
	badFD, _, _, symErr := openUnreadableDirRootVerified(symRoot)
	require.Error(t, symErr)
	assert.Equal(t, -1, badFD)
	symTargetInfo, err := os.Lstat(symTarget)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o500), symTargetInfo.Mode().Perm())

	// PrepareUpperDiff + WriteTarGz must succeed on a mode-0000 upper root and
	// leave the root's 0000 permissions restored afterward.
	plan, err := PrepareUpperDiff(upper, 0, ArtifactFilter{})
	require.NoError(t, err)
	upperInfo, err = os.Lstat(upper)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), upperInfo.Mode().Perm())

	var buf bytes.Buffer
	require.NoError(t, plan.WriteTarGz(context.Background(), &buf))
	upperInfo, err = os.Lstat(upper)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), upperInfo.Mode().Perm())

	records := decodeTarGz(t, buf.Bytes())
	var gotNames []string
	for _, rec := range records {
		gotNames = append(gotNames, rec.Name)
	}
	assert.Equal(t, []string{
		".wh.stale.txt",
		"added.txt",
		"root_link",
		"sub_zero/",
		"sub_zero/nested.txt",
	}, gotNames)

	// ValidateCommitSource and CommitUpper must also succeed and preserve 0000 on upper.
	require.NoError(t, ValidateCommitSource(upper, ArtifactFilter{}, "untouched_submount"))
	upperInfo, err = os.Lstat(upper)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), upperInfo.Mode().Perm())

	stats, err := CommitUpper(upper, lower, ArtifactFilter{})
	require.NoError(t, err)
	assert.Equal(t, 4, stats.FilesWritten)
	assert.Equal(t, 1, stats.EntriesDeleted)

	upperInfo, err = os.Lstat(upper)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), upperInfo.Mode().Perm())

	addedBytes, err := os.ReadFile(filepath.Join(lower, "added.txt"))
	require.NoError(t, err)
	assert.Equal(t, "from-0000-root", string(addedBytes))
	_, err = os.Lstat(filepath.Join(lower, "stale.txt"))
	assert.True(t, os.IsNotExist(err))
	linkDest, err := os.Readlink(filepath.Join(lower, "root_link"))
	require.NoError(t, err)
	assert.Equal(t, "added.txt", linkDest)

	// ClearDirContents (used by reset_upper_after) must also handle a mode-0000 upper root.
	require.NoError(t, ClearDirContents(upper))
	upperInfo, err = os.Lstat(upper)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), upperInfo.Mode().Perm())
	require.NoError(t, os.Chmod(upper, 0o755))
	remaining, err := os.ReadDir(upper)
	require.NoError(t, err)
	assert.Empty(t, remaining)
}

func assertNoStagingArtifacts(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), stagingPrefix, "unexpected leftover staging entry %q", entry.Name())
	}
}

func TestCommitUpper_TypeChangingFileAndSymlinkStageBeforeRemovingDirectory(t *testing.T) {
	lower := realTempDir(t)
	upper := realTempDir(t)

	// Populate two lower directories that upper replaces with a regular file and a symlink.
	dirToFile := filepath.Join(lower, "01_dir_to_file")
	dirToSymlink := filepath.Join(lower, "02_dir_to_symlink")
	require.NoError(t, os.MkdirAll(filepath.Join(dirToFile, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dirToFile, "nested", "keep.txt"), []byte("preserve-dir-1"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dirToSymlink, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dirToSymlink, "nested", "keep.txt"), []byte("preserve-dir-2"), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(upper, "01_dir_to_file"), []byte("replacement-regular"), 0o640))
	require.NoError(t, os.Symlink("01_dir_to_file", filepath.Join(upper, "02_dir_to_symlink")))
	t.Cleanup(func() { CommitFaultHookForTesting = nil })

	// 1. Fail while staging the regular file: lower/01_dir_to_file must stay intact!
	CommitFaultHookForTesting = func(entryName string) error {
		if entryName == "01_dir_to_file" {
			return syscall.ENOSPC
		}
		return nil
	}
	_, err := CommitUpper(upper, lower, ArtifactFilter{})
	require.ErrorIs(t, err, syscall.ENOSPC)

	keep1, err := os.ReadFile(filepath.Join(dirToFile, "nested", "keep.txt"))
	require.NoError(t, err)
	assert.Equal(t, "preserve-dir-1", string(keep1))
	assertNoStagingArtifacts(t, lower)

	// 2. Let regular file succeed, fail while staging the symlink: lower/02_dir_to_symlink must stay intact!
	CommitFaultHookForTesting = func(entryName string) error {
		if entryName == "02_dir_to_symlink" {
			return syscall.ENOSPC
		}
		return nil
	}
	_, err = CommitUpper(upper, lower, ArtifactFilter{})
	require.ErrorIs(t, err, syscall.ENOSPC)

	file1Bytes, err := os.ReadFile(dirToFile)
	require.NoError(t, err)
	assert.Equal(t, "replacement-regular", string(file1Bytes))
	keep2, err := os.ReadFile(filepath.Join(dirToSymlink, "nested", "keep.txt"))
	require.NoError(t, err)
	assert.Equal(t, "preserve-dir-2", string(keep2))
	assertNoStagingArtifacts(t, lower)

	// 3. Clear fault and retry commit idempotently: symlink now atomically replaces lower/02_dir_to_symlink.
	CommitFaultHookForTesting = nil
	stats, err := CommitUpper(upper, lower, ArtifactFilter{})
	require.NoError(t, err)
	assert.Equal(t, 2, stats.FilesWritten)
	assert.Equal(t, 1, stats.EntriesDeleted)

	linkTarget, err := os.Readlink(dirToSymlink)
	require.NoError(t, err)
	assert.Equal(t, "01_dir_to_file", linkTarget)
	assertNoStagingArtifacts(t, lower)

	// 4. Directly verify backup-rename rollback when installing tmpName onto targetName fails.
	rbDir := realTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(rbDir, "target_dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(rbDir, "target_dir", "important.txt"), []byte("intact"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(rbDir, ".osb-staging-manual"), []byte("staged"), 0o600))

	rbFD, err := openRealDirRoot(rbDir)
	require.NoError(t, err)
	defer func() { _ = unix.Close(rbFD) }()

	var rbStats CommitStats
	committed, err := replaceDirectoryViaBackupAt(
		rbFD,
		".osb-staging-manual",
		"target_dir",
		&rbStats,
		func(olddirfd int, oldpath string, newdirfd int, newpath string) error {
			if oldpath == ".osb-staging-manual" && newpath == "target_dir" {
				return unix.EIO
			}
			return unix.Renameat(olddirfd, oldpath, newdirfd, newpath)
		},
	)
	require.ErrorIs(t, err, unix.EIO)
	assert.False(t, committed)
	assert.Zero(t, rbStats.FilesWritten)
	assert.Zero(t, rbStats.EntriesDeleted)

	restoredBytes, err := os.ReadFile(filepath.Join(rbDir, "target_dir", "important.txt"))
	require.NoError(t, err)
	assert.Equal(t, "intact", string(restoredBytes))
}
