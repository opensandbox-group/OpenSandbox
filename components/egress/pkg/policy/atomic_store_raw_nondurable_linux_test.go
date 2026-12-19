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

package policy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAtomicPolicyFileSaveRawNonDurable exercises the replayable-candidate
// surface: identical namespace effect and three-state classification as
// SaveRaw (byte-exact publish, atomic replace, full temp cleanup), with the
// durability barriers left out — which is not directly observable in-process,
// so the assertions pin the observable contract the replay invariant relies on.
func TestAtomicPolicyFileSaveRawNonDurable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s-1.json")
	s, err := NewAtomicPolicyFile(path)
	require.NoError(t, err)

	first := []byte(`{"v":1,"incarnation":"rt-1","revision":1,"vault":{}}` + "\n")
	state, err := s.SaveRawNonDurable(first)
	require.NoError(t, err)
	require.Equal(t, FileCommitted, state)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(first), string(got))
	require.Equal(t, 0o600, fileMode(t, path), "a new file is 0600")
	assertNoAtomicTemps(t, dir)

	// A second non-durable save replaces atomically like SaveRaw.
	second := []byte(`{"v":1,"incarnation":"rt-1","revision":2,"vault":{}}` + "\n")
	state, err = s.SaveRawNonDurable(second)
	require.NoError(t, err)
	require.Equal(t, FileCommitted, state)
	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(second), string(got))
	assertNoAtomicTemps(t, dir)

	// Existing mode/ownership are preserved on replacement, like SaveRaw.
	require.NoError(t, os.Chmod(path, 0o640))
	third := []byte(`{"v":1,"incarnation":"rt-1","revision":3,"vault":{}}` + "\n")
	state, err = s.SaveRawNonDurable(third)
	require.NoError(t, err)
	require.Equal(t, FileCommitted, state)
	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(third), string(got))
	require.Equal(t, 0o640, fileMode(t, path), "replacement copies the existing mode")
	assertNoAtomicTemps(t, dir)

	// The durable path still works after non-durable publishes.
	fourth := []byte(`{"v":1,"incarnation":"rt-1","revision":4,"vault":{}}` + "\n")
	state, err = s.SaveRaw(fourth)
	require.NoError(t, err)
	require.Equal(t, FileCommitted, state)
	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(fourth), string(got))
	assertNoAtomicTemps(t, dir)
}

func TestAtomicPolicyFileDeleteNonDurableSkipsDirectorySync(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s-del.json")
	ops := defaultAtomicFileOps()
	dirSyncs := 0
	realSyncDir := ops.syncDir
	ops.syncDir = func(f *os.File) error {
		dirSyncs++
		return realSyncDir(f)
	}
	s, err := newAtomicPolicyFileWithPreflight(path, ops, true)
	require.NoError(t, err)
	require.Equal(t, 1, dirSyncs, "initial directory preflight runs once")

	state, err := s.SaveRawNonDurable([]byte(`{"defaultAction":"deny"}` + "\n"))
	require.NoError(t, err)
	require.Equal(t, FileCommitted, state)
	require.Equal(t, 1, dirSyncs, "SaveRawNonDurable skips dir.Sync")

	state, err = s.DeleteNonDurable()
	require.NoError(t, err)
	require.Equal(t, FileCommitted, state)
	require.Equal(t, 1, dirSyncs, "DeleteNonDurable unlinks without dir.Sync")
	_, err = os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist)

	state, err = s.DeleteNonDurable()
	require.NoError(t, err)
	require.Equal(t, FileUnchanged, state)
	require.Equal(t, 1, dirSyncs)
}

func TestAtomicPolicyFileNewAtomicBundleFileDoesNotLeakGlobalDirMaps(t *testing.T) {
	bundleDir := filepath.Join(t.TempDir(), "ephemeral-bundle")
	require.NoError(t, os.MkdirAll(bundleDir, 0o700))
	dirFD, err := os.Open(bundleDir)
	require.NoError(t, err)
	id, ok := readPolicyDirSyncIdentity(bundleDir, int(dirFD.Fd()))
	require.NoError(t, dirFD.Close())
	require.True(t, ok)

	target := filepath.Join(bundleDir, "vault.json")
	bundle, err := NewAtomicBundleFile(target)
	require.NoError(t, err)
	state, err := bundle.SaveRaw([]byte(`{"v":1}` + "\n"))
	require.NoError(t, err)
	require.Equal(t, FileCommitted, state)
	state, err = bundle.Delete()
	require.NoError(t, err)
	require.Equal(t, FileCommitted, state)

	_, cachedPreflight := syncedPolicyDirs.Load(id)
	_, cachedGroup := dirSyncGroups.Load(id)
	require.False(t, cachedPreflight, "ephemeral bundle directory must not stay in syncedPolicyDirs")
	require.False(t, cachedGroup, "ephemeral bundle directory must not stay in dirSyncGroups")
}

func TestDeleteAtomicBundleIfPresentValidatesParentWithoutPreflightSync(t *testing.T) {
	bundleDir := filepath.Join(t.TempDir(), "bundle-dir")
	require.NoError(t, os.MkdirAll(bundleDir, 0o700))
	dirFD, err := os.Open(bundleDir)
	require.NoError(t, err)
	id, ok := readPolicyDirSyncIdentity(bundleDir, int(dirFD.Fd()))
	require.NoError(t, dirFD.Close())
	require.True(t, ok)

	ops := defaultAtomicFileOps()
	dirSyncs := 0
	realSyncDir := ops.syncDir
	ops.syncDir = func(f *os.File) error {
		dirSyncs++
		return realSyncDir(f)
	}

	target := filepath.Join(bundleDir, "absent.json")
	state, err := deleteAtomicBundleIfPresent(target, ops)
	require.NoError(t, err)
	require.Equal(t, FileUnchanged, state)
	require.Zero(t, dirSyncs, "absent bundle target must not trigger dir.Sync")
	_, cachedPreflight := syncedPolicyDirs.Load(id)
	require.False(t, cachedPreflight)

	require.NoError(t, os.WriteFile(target, []byte(`{"v":1}`+"\n"), 0o600))
	state, err = deleteAtomicBundleIfPresent(target, ops)
	require.NoError(t, err)
	require.Equal(t, FileCommitted, state)
	require.Equal(t, 1, dirSyncs, "removing an existing stale bundle must fsync parent directory")
	_, err = os.Lstat(target)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Missing or untrusted parent directories must fail closed instead of silently succeeding.
	_, err = DeleteAtomicBundleIfPresent(filepath.Join(bundleDir, "missing-subdir", "absent.json"))
	require.Error(t, err)

	untrustedDir := filepath.Join(t.TempDir(), "untrusted")
	require.NoError(t, os.MkdirAll(untrustedDir, 0o700))
	require.NoError(t, os.Chmod(untrustedDir, 0o777))
	_, err = DeleteAtomicBundleIfPresent(filepath.Join(untrustedDir, "absent.json"))
	require.Error(t, err)
}
