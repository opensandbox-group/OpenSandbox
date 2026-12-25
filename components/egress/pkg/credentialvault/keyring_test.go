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

package credentialvault

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testKeyBytes(seed byte) []byte {
	return bytes.Repeat([]byte{seed}, VaultKeyBytes)
}

func writeKeyringJSON(t *testing.T, path, activeKid string, keys map[string][]byte) {
	t.Helper()
	encoded := make(map[string]string, len(keys))
	for k, v := range keys {
		encoded[k] = base64.StdEncoding.EncodeToString(v)
	}
	raw, err := json.Marshal(map[string]any{
		"activeKid": activeKid,
		"keys":      encoded,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
}

func TestParseKeyringValidAndFormats(t *testing.T) {
	k1 := testKeyBytes(0x11)
	k2 := testKeyBytes(0x22)
	// Supports both padded (StdEncoding) and unpadded (RawStdEncoding) base64.
	raw := fmt.Sprintf(`{"activeKid":"kek-2026.12_a","keys":{"kek-2026.12_a":%q,"kek-2026-09":%q}}`,
		base64.StdEncoding.EncodeToString(k1),
		base64.RawStdEncoding.EncodeToString(k2),
	)
	kr, err := ParseKeyring([]byte(raw))
	require.NoError(t, err)
	assert.Equal(t, "kek-2026.12_a", kr.ActiveKid())
	assert.Equal(t, []string{"kek-2026-09", "kek-2026.12_a"}, kr.KeyIDs())

	kid, active := kr.ActiveKey()
	assert.Equal(t, "kek-2026.12_a", kid)
	assert.Equal(t, k1, active[:])

	got2, ok := kr.Key("kek-2026-09")
	require.True(t, ok)
	assert.Equal(t, k2, got2[:])

	_, ok = kr.Key("missing")
	assert.False(t, ok)
}

func TestParseKeyringRejects(t *testing.T) {
	k32 := base64.StdEncoding.EncodeToString(testKeyBytes(0x33))
	k16 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x33}, 16))
	tooLongKid := strings.Repeat("a", 65)

	tooMany := make(map[string]string, MaxVaultKeyringKeys+1)
	for i := 0; i <= MaxVaultKeyringKeys; i++ {
		tooMany[fmt.Sprintf("k-%02d", i)] = k32
	}
	tooManyRaw, err := json.Marshal(map[string]any{"activeKid": "k-00", "keys": tooMany})
	require.NoError(t, err)

	cases := map[string]string{
		"empty":                "",
		"not json":             "{bad",
		"trailing json":        fmt.Sprintf(`{"activeKid":"k1","keys":{"k1":%q}}{}`, k32),
		"unknown field":        fmt.Sprintf(`{"activeKid":"k1","keys":{"k1":%q},"extra":1}`, k32),
		"empty keys":           `{"activeKid":"k1","keys":{}}`,
		"too many keys":        string(tooManyRaw),
		"missing activeKid":    fmt.Sprintf(`{"activeKid":"k2","keys":{"k1":%q}}`, k32),
		"invalid kid chars":    fmt.Sprintf(`{"activeKid":"bad/kid","keys":{"bad/kid":%q}}`, k32),
		"kid too long":         fmt.Sprintf(`{"activeKid":%q,"keys":{%q:%q}}`, tooLongKid, tooLongKid, k32),
		"wrong key length 16B": fmt.Sprintf(`{"activeKid":"k1","keys":{"k1":%q}}`, k16),
		"invalid base64":       `{"activeKid":"k1","keys":{"k1":"!!!not-base64!!!"}}`,
		"empty key value":      `{"activeKid":"k1","keys":{"k1":""}}`,
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseKeyring([]byte(input))
			assert.Error(t, err)
		})
	}
}

func TestKeyringWatcherStartupFailClosed(t *testing.T) {
	_, err := NewKeyringWatcher("")
	assert.Error(t, err)

	_, err = NewKeyringWatcher(filepath.Join(t.TempDir(), "does-not-exist.json"))
	assert.Error(t, err)

	badPath := filepath.Join(t.TempDir(), "bad.json")
	require.NoError(t, os.WriteFile(badPath, []byte(`{"activeKid":"k1","keys":{}}`), 0o600))
	_, err = NewKeyringWatcher(badPath)
	assert.Error(t, err)
}

func TestKeyringWatcherAtomicSymlinkRotationAndMalformedPreservation(t *testing.T) {
	mountDir := t.TempDir()
	k1 := testKeyBytes(0x01)
	k2 := testKeyBytes(0x02)

	swapDataDir := func(name string, writeContent func(path string)) {
		t.Helper()
		verDir := filepath.Join(mountDir, name)
		require.NoError(t, os.MkdirAll(verDir, 0o700))
		writeContent(filepath.Join(verDir, "keyring.json"))

		tmpLink := filepath.Join(mountDir, "..data_tmp")
		_ = os.Remove(tmpLink)
		require.NoError(t, os.Symlink(name, tmpLink))
		require.NoError(t, os.Rename(tmpLink, filepath.Join(mountDir, "..data")))
	}

	// Simulate Kubernetes Secret projected volume layout:
	// keyring.json -> ..data/keyring.json
	// ..data       -> ..v1/
	swapDataDir("..v1", func(path string) {
		writeKeyringJSON(t, path, "k1", map[string][]byte{"k1": k1})
	})
	keyringPath := filepath.Join(mountDir, "keyring.json")
	require.NoError(t, os.Symlink(filepath.Join("..data", "keyring.json"), keyringPath))

	watcher, err := NewKeyringWatcher(keyringPath)
	require.NoError(t, err)
	assert.Equal(t, "k1", watcher.Current().ActiveKid())
	assert.Equal(t, []string{"k1"}, watcher.Current().KeyIDs())
	assert.Empty(t, watcher.ReloadError())

	// Step 1 of rotation: pre-distribute k2 while activeKid stays k1.
	swapDataDir("..v2", func(path string) {
		writeKeyringJSON(t, path, "k1", map[string][]byte{"k1": k1, "k2": k2})
	})
	assert.Equal(t, "k1", watcher.Current().ActiveKid())
	assert.Equal(t, []string{"k1", "k2"}, watcher.Current().KeyIDs())
	assert.Empty(t, watcher.ReloadError())

	// Step 2 of rotation: flip activeKid to k2 while keeping k1 for decrypt.
	swapDataDir("..v3", func(path string) {
		writeKeyringJSON(t, path, "k2", map[string][]byte{"k1": k1, "k2": k2})
	})
	assert.Equal(t, "k2", watcher.Current().ActiveKid())
	assert.Equal(t, []string{"k1", "k2"}, watcher.Current().KeyIDs())
	_, ok := watcher.Current().Key("k1")
	assert.True(t, ok)

	// Malformed live update: last-known-good keyring stays active and ReloadError is surfaced.
	swapDataDir("..v4-bad", func(path string) {
		require.NoError(t, os.WriteFile(path, []byte(`{"activeKid":"k2","keys":`), 0o600))
	})
	krSnap, errSnap := watcher.Snapshot()
	assert.Equal(t, "k2", krSnap.ActiveKid(), "last-known-good keyring must remain active")
	assert.Equal(t, []string{"k1", "k2"}, krSnap.KeyIDs())
	assert.NotEmpty(t, errSnap)
	assert.Equal(t, errSnap, watcher.CachedReloadError())

	// Subsequent Snapshot/RefreshIfChanged calls on an unchanged malformed file
	// skip re-parsing and keep serving the cached error cleanly.
	krSnap2, errSnap2 := watcher.Snapshot()
	assert.Equal(t, krSnap, krSnap2)
	assert.Equal(t, errSnap, errSnap2)

	// Recovery + Step 3 (retire k1): ReloadError clears and k1 is retired.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watcher.Start(ctx, 20*time.Millisecond)

	swapDataDir("..v5-retire", func(path string) {
		writeKeyringJSON(t, path, "k2", map[string][]byte{"k2": k2})
	})
	require.Eventually(t, func() bool {
		return watcher.CachedReloadError() == "" && len(watcher.Current().KeyIDs()) == 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "k2", watcher.Current().ActiveKid())
	_, ok = watcher.Current().Key("k1")
	assert.False(t, ok)
}

func TestKeyringWatcherOnActiveKeyChangeHook(t *testing.T) {
	mountDir := t.TempDir()
	k1 := testKeyBytes(0x11)
	k2 := testKeyBytes(0x22)
	swap := func(name, active string, keys map[string][]byte) {
		t.Helper()
		verDir := filepath.Join(mountDir, name)
		require.NoError(t, os.MkdirAll(verDir, 0o700))
		writeKeyringJSON(t, filepath.Join(verDir, "keyring.json"), active, keys)
		tmpLink := filepath.Join(mountDir, "..data_tmp")
		_ = os.Remove(tmpLink)
		require.NoError(t, os.Symlink(name, tmpLink))
		require.NoError(t, os.Rename(tmpLink, filepath.Join(mountDir, "..data")))
	}
	swap("..v1", "k1", map[string][]byte{"k1": k1})
	keyringPath := filepath.Join(mountDir, "keyring.json")
	require.NoError(t, os.Symlink(filepath.Join("..data", "keyring.json"), keyringPath))

	watcher, err := NewKeyringWatcher(keyringPath)
	require.NoError(t, err)

	var seen []string
	watcher.SetOnActiveKeyChange(func(kr *Keyring) {
		seen = append(seen, kr.ActiveKid())
	})

	// Step 1 (pre-distribute k2): activeKid unchanged -> hook does not fire.
	swap("..v2", "k1", map[string][]byte{"k1": k1, "k2": k2})
	watcher.RefreshIfChanged()
	assert.Empty(t, seen)

	// Step 2 (activate k2): activeKid changed -> hook fires once with k2.
	swap("..v3", "k2", map[string][]byte{"k1": k1, "k2": k2})
	watcher.RefreshIfChanged()
	assert.Equal(t, []string{"k2"}, seen)

	// Step 3 (retire k1): activeKid still k2 -> hook does not fire again.
	swap("..v4", "k2", map[string][]byte{"k2": k2})
	watcher.RefreshIfChanged()
	assert.Equal(t, []string{"k2"}, seen)
}

func TestKeyringWatcherTransientReadErrorRetriesWithoutSigChange(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 0000 permission checks")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "keyring.json")
	k1 := testKeyBytes(0x41)
	k2 := testKeyBytes(0x42)

	writeKeyringJSON(t, path, "k1", map[string][]byte{"k1": k1})
	watcher, err := NewKeyringWatcher(path)
	require.NoError(t, err)
	assert.Equal(t, "k1", watcher.Current().ActiveKid())

	// Write a new version and temporarily make it unreadable (EACCES).
	writeKeyringJSON(t, path, "k2", map[string][]byte{"k1": k1, "k2": k2})
	require.NoError(t, os.Chmod(path, 0o000))
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	watcher.RefreshIfChanged()
	assert.Equal(t, "k1", watcher.Current().ActiveKid(), "last-known-good keyring must remain active on transient I/O error")
	assert.NotEmpty(t, watcher.CachedReloadError())

	// Restore permissions without altering mtime, size, or inode; the next
	// RefreshIfChanged must retry automatically instead of caching the failed sig.
	require.NoError(t, os.Chmod(path, 0o600))
	watcher.RefreshIfChanged()
	assert.Empty(t, watcher.CachedReloadError())
	assert.Equal(t, "k2", watcher.Current().ActiveKid())
}
