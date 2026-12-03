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
	"crypto/x509"
	"encoding/pem"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInstallMitmCAFilesUsesOneCertificatePerFile(t *testing.T) {
	first := generateTestCA(t, "same-subject-ca")
	second := generateTestCA(t, "same-subject-ca")
	bundle := append(append([]byte(nil), first.certPEM...), second.certPEM...)
	root := t.TempDir()
	unrelated := filepath.Join(root, "operator-managed.crt")
	require.NoError(t, os.WriteFile(unrelated, []byte("leave this operator file unchanged"), 0o644))
	backup := filepath.Join(root, "opensandbox-mitmproxy", "opensandbox-mitmproxy-ca-backup.crt")
	require.NoError(t, os.MkdirAll(filepath.Dir(backup), 0o755))
	require.NoError(t, os.WriteFile(backup, []byte("leave this backup unchanged"), 0o644))
	legacy := filepath.Join(root, "opensandbox-mitmproxy-ca.crt")
	require.NoError(t, os.WriteFile(legacy, second.certPEM, 0o644))

	installed := func() map[string]bool {
		t.Helper()
		found := map[string]bool{}
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || path == unrelated || path == backup || !strings.HasSuffix(path, ".crt") {
				return nil
			}
			contents, err := os.ReadFile(path)
			require.NoError(t, err)
			block, rest := pem.Decode(contents)
			require.NotNil(t, block)
			require.Equal(t, "CERTIFICATE", block.Type)
			require.Empty(t, block.Headers)
			require.Empty(t, bytes.TrimSpace(rest), "CApath input files must each contain exactly one certificate")
			cert, err := x509.ParseCertificate(block.Bytes)
			require.NoError(t, err)
			found[certFingerprint(cert)] = true
			return nil
		})
		require.NoError(t, err)
		return found
	}

	_, installErr := installMitmCAFiles(bundle, caTrustSources{localDir: root})
	require.NoError(t, installErr)
	require.Equal(t, map[string]bool{first.fingerprint(t): true, second.fingerprint(t): true}, installed())
	_, err := os.Lstat(legacy)
	require.ErrorIs(t, err, os.ErrNotExist)

	_, installErr = installMitmCAFiles(first.certPEM, caTrustSources{localDir: root})
	require.NoError(t, installErr)
	require.Equal(t, map[string]bool{first.fingerprint(t): true}, installed(), "removed bundle certificates must not remain trusted")
	contents, err := os.ReadFile(unrelated)
	require.NoError(t, err)
	require.Equal(t, "leave this operator file unchanged", string(contents))
	backupContents, err := os.ReadFile(backup)
	require.NoError(t, err)
	require.Equal(t, "leave this backup unchanged", string(backupContents))
}

func TestInstallMitmCAFilesRejectsSymlinkedManagedDirectory(t *testing.T) {
	root, operator := t.TempDir(), t.TempDir()
	cert := generateTestCA(t, "operator-ca").certPEM
	source := filepath.Join(operator, MITM_CA_FILE_PREFIX+strings.Repeat("a", 64)+".crt")
	require.NoError(t, os.WriteFile(source, cert, 0644))
	require.NoError(t, os.Symlink(operator, filepath.Join(root, "opensandbox-mitmproxy")))
	_, err := installMitmCAFiles(cert, caTrustSources{localDir: root})
	require.ErrorContains(t, err, "must be a real directory")
	contents, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, cert, contents)
}
