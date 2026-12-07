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
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Crypto/source tests compose both phases; controller tests cover when Publish
// is allowed relative to the externally visible redirect setup.
func exportRootCA(confDir, home, rootDir string, signer []byte, install func([]byte) error) error {
	prepared, err := prepareRootCA(confDir, home, rootDir, signer, install)
	if err != nil {
		return err
	}
	defer func() { _ = prepared.Close() }()
	return prepared.Publish()
}

func TestCandidateCACertPaths(t *testing.T) {
	h := "/var/lib/mitmproxy"
	got := candidateCACertPaths("", h)
	require.Equal(t, []string{filepath.Join(h, ".mitmproxy", mitmCACertName)}, got)

	got = candidateCACertPaths("/custom", h)
	require.Equal(t, []string{
		filepath.Join("/custom", mitmCACertName),
		filepath.Join("/custom", ".mitmproxy", mitmCACertName),
		filepath.Join(h, ".mitmproxy", mitmCACertName),
	}, got)
}

func TestPurgeStaleExportedCAFrom_RemovesExistingFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, mitmCACertName)
	require.NoError(t, os.WriteFile(path, []byte("stale-ca"), 0o644))

	purgeStaleExportedCAFrom(root)

	_, err := os.Stat(path)
	require.True(t, os.IsNotExist(err), "expected file to be removed, got err=%v", err)
}

func TestPurgeStaleExportedCAFrom_NoFileIsNoOp(t *testing.T) {
	root := t.TempDir()
	// No file present; must not panic and must not create anything.
	purgeStaleExportedCAFrom(root)

	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestPurgeStaleExportedCAFrom_LeavesUnrelatedFiles(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, mitmCACertName)
	require.NoError(t, os.WriteFile(stale, []byte("stale-ca"), 0o644))

	// A sibling file that must survive (e.g. the agent's merged bundle).
	other := filepath.Join(root, "merged-ca-certificates.pem")
	require.NoError(t, os.WriteFile(other, []byte("merged"), 0o644))

	purgeStaleExportedCAFrom(root)

	_, err := os.Stat(stale)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(other)
	require.NoError(t, err)
}

func TestExportRootCARejectsDifferentRunningSigner(t *testing.T) {
	confDir := t.TempDir()
	exportDir := filepath.Join(t.TempDir(), "shared")
	running := generateTestCA(t, "loaded-by-proxy")
	replacement := generateTestCA(t, "rotated-on-disk")
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), replacement.certPEM, 0o600))
	err := exportRootCA(confDir, "", exportDir, running.certPEM, func([]byte) error {
		t.Fatal("a different signer must not install trust")
		return nil
	})
	require.ErrorContains(t, err, "does not match running mitmproxy signer")
	_, err = os.Lstat(filepath.Join(exportDir, mitmCACertName))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestExportRootCARejectsPrivateKeyInSignerReport(t *testing.T) {
	confDir := t.TempDir()
	exportDir := filepath.Join(t.TempDir(), "shared")
	ca := generateTestCA(t, "reported-ca")
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), ca.certPEM, 0o600))
	err := exportRootCA(confDir, "", exportDir, combineCAPEM(ca.certPEM, ca.keyPEM), func([]byte) error {
		t.Fatal("a private key must never reach trust installation")
		return nil
	})
	require.ErrorContains(t, err, "only public certificates")
	_, err = os.Lstat(filepath.Join(exportDir, mitmCACertName))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestExportRootCAClassicSignerKeyUsage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		usage  x509.KeyUsage
		reject bool
	}{
		{name: "omitted"},
		{name: "forbids-signing", usage: x509.KeyUsageDigitalSignature, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signer := generateTestCAWith(t, "custom-classic-ca", func(cert *x509.Certificate) {
				cert.KeyUsage = tc.usage
			})
			confDir, exportDir := t.TempDir(), t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), signer.certPEM, 0o600))
			var installed []byte
			err := exportRootCA(confDir, "", exportDir, signer.certPEM, func(snapshot []byte) error {
				installed = snapshot
				return nil
			})
			dst := filepath.Join(exportDir, mitmCACertName)
			if tc.reject {
				require.ErrorContains(t, err, "keyCertSign")
				require.Nil(t, installed, "an explicitly disallowed signer must not reach the installer")
				require.NoFileExists(t, dst)
				return
			}
			require.NoError(t, err, "an omitted Key Usage extension does not forbid signing")
			require.Equal(t, signer.certPEM, installed)
			require.Equal(t, signer.certPEM, readCAFixture(t, dst))
		})
	}
}

func TestPrepareRootCARequiresExplicitPublication(t *testing.T) {
	confDir := t.TempDir()
	exportDir := filepath.Join(t.TempDir(), "shared")
	signer := generateTestCA(t, "prepared-ca")
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), signer.certPEM, 0o600))
	dst := filepath.Join(exportDir, mitmCACertName)
	trusted := false
	prepared, err := prepareRootCA(confDir, "", exportDir, signer.certPEM, func(cert []byte) error {
		require.Equal(t, signer.certPEM, cert)
		_, err := os.Lstat(dst)
		require.ErrorIs(t, err, os.ErrNotExist)
		trusted = true
		return nil
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	require.True(t, trusted)
	_, err = os.Lstat(dst)
	require.ErrorIs(t, err, os.ErrNotExist, "successful private preparation must not release bootstrap")
	require.NoError(t, prepared.Publish())
	published, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, signer.certPEM, published)
}

func TestPrepareRootCATrustFailureLeavesCAInvisible(t *testing.T) {
	confDir := t.TempDir()
	exportDir := filepath.Join(t.TempDir(), "shared")
	signer := generateTestCA(t, "failed-trust-ca")
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), signer.certPEM, 0o600))
	prepared, err := prepareRootCA(confDir, "", exportDir, signer.certPEM, func([]byte) error {
		return os.ErrPermission
	})
	require.ErrorIs(t, err, os.ErrPermission)
	require.Nil(t, prepared)
	_, err = os.Lstat(filepath.Join(exportDir, mitmCACertName))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestPreparedRootCAAbandonRemovesStagedFile(t *testing.T) {
	confDir, exportDir := t.TempDir(), t.TempDir()
	signer := generateTestCA(t, "abandoned-ca")
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), signer.certPEM, 0o600))
	prepared, err := prepareRootCA(confDir, "", exportDir, signer.certPEM, func([]byte) error { return nil })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	staged, err := os.ReadDir(exportDir)
	require.NoError(t, err)
	require.Len(t, staged, 1)
	require.NotEqual(t, mitmCACertName, staged[0].Name())
	require.NoError(t, prepared.Close())
	require.NoError(t, prepared.Close(), "abandonment cleanup must be idempotent")
	remaining, err := os.ReadDir(exportDir)
	require.NoError(t, err)
	require.Empty(t, remaining, "abandonment must neither publish nor leave a staged CA")
}
