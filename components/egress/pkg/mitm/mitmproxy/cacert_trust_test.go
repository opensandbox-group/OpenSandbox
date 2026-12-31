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

package mitmproxy

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInstallMitmCAFilesUsesOneCertificatePerFile(t *testing.T) {
	first, second := generateTestCA(t, "same-subject-ca").certPEM, generateTestCA(t, "same-subject-ca").certPEM
	root := t.TempDir()
	unrelated := filepath.Join(root, "operator-managed.crt")
	backup := filepath.Join(root, "opensandbox-mitmproxy", "opensandbox-mitmproxy-ca-backup.crt")
	legacy := filepath.Join(root, "opensandbox-mitmproxy-ca.crt")
	require.NoError(t, os.MkdirAll(filepath.Dir(backup), 0755))
	require.NoError(t, os.WriteFile(unrelated, []byte("operator source"), 0644))
	require.NoError(t, os.WriteFile(backup, []byte("operator backup"), 0644))
	require.NoError(t, os.WriteFile(legacy, second, 0644))
	install := func(certs ...[]byte) {
		t.Helper()
		_, err := installMitmCAFiles(bytes.Join(certs, nil), caTrustSources{localDir: root})
		require.NoError(t, err)
		var installed [][]byte
		require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() && path != unrelated && path != backup && strings.HasSuffix(path, ".crt") {
				installed = append(installed, readCAFixture(t, path))
			}
			return err
		}))
		require.ElementsMatch(t, certs, installed, "each managed file must contain exactly one canonical certificate")
	}
	install(first, second)
	_, err := os.Lstat(legacy)
	require.ErrorIs(t, err, os.ErrNotExist)
	install(first)
	require.Equal(t, []byte("operator source"), readCAFixture(t, unrelated))
	require.Equal(t, []byte("operator backup"), readCAFixture(t, backup))
}

func TestInstallMitmCAFilesRejectsSymlinkedManagedDirectory(t *testing.T) {
	root, operator := t.TempDir(), t.TempDir()
	cert := generateTestCA(t, "operator-ca").certPEM
	source := filepath.Join(operator, MITM_CA_FILE_PREFIX+strings.Repeat("a", 64)+".crt")
	require.NoError(t, os.WriteFile(source, cert, 0644))
	require.NoError(t, os.Symlink(operator, filepath.Join(root, "opensandbox-mitmproxy")))
	_, err := installMitmCAFiles(cert, caTrustSources{localDir: root})
	require.ErrorContains(t, err, "must be a real directory")
	require.Equal(t, cert, readCAFixture(t, source))
}

func readCAFixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func TestRegisteredCANamesRescansAfterRotation(t *testing.T) {
	s := caTrustSources{localDir: t.TempDir(), systemDir: t.TempDir(), configPath: filepath.Join(t.TempDir(), "sources.conf")}
	old, next := filepath.Join(s.localDir, "volume-a"), filepath.Join(s.localDir, "volume-b")
	stem := MITM_CA_FILE_PREFIX + strings.Repeat("a", 64)
	stale := MITM_CA_FILE_PREFIX + strings.Repeat("b", 64) + ".crt"
	live := MITM_CA_FILE_PREFIX + strings.Repeat("c", 64)
	file, link := filepath.Join(old, stem+".crt"), filepath.Join(s.systemDir, stem+".crt")
	require.NoError(t, os.Mkdir(old, 0755))
	require.NoError(t, os.WriteFile(file, generateTestCA(t, "operator").certPEM, 0644))
	require.NoError(t, os.Symlink(file, link))
	require.NoError(t, os.Symlink(file, filepath.Join(s.localDir, stale))) // Reserved before the rotating volume.
	require.NoError(t, os.Symlink(filepath.Join(next, stem+".crt"), filepath.Join(s.systemDir, live+".crt")))
	owned, err := os.Stat(t.TempDir())
	require.NoError(t, err)
	for _, losses := range [][]string{{old}, {file}, {link}, {old, next}, {link, next}, {link, filepath.Join(s.systemDir, live+".crt")}} {
		require.NoError(t, os.WriteFile(s.configPath, []byte(filepath.Base(link)+"\n"), 0644))
		from, to, pending := old, next, losses
		names, err := registeredCANames(s, owned, func(path string) (os.FileInfo, error) {
			info, err := os.Stat(path)
			if len(pending) != 0 && path == pending[0] {
				require.NoError(t, err)
				pending = pending[1:]
				require.NoError(t, os.Rename(from, to))
				from, to = to, from
				require.NoError(t, os.WriteFile(s.configPath, []byte(live+".crt\n"), 0644))
				if filepath.Dir(path) != s.systemDir {
					return os.Stat(path) // Local loss follows ReadDir; configured loss follows the successful Stat above.
				}
			}
			return info, err
		})
		require.Empty(t, pending, "each retirement must have been observed")
		if len(losses) == 1 {
			require.NoError(t, err)
			require.Equal(t, map[string]struct{}{stem: {}, live: {}}, names, "reserve the live name, not the retired one")
			require.NoError(t, os.Rename(next, old))
		} else {
			require.ErrorIs(t, err, os.ErrNotExist)
			require.Nil(t, names, "a third pass would have succeeded on the now stable layout")
		}
	}
}
