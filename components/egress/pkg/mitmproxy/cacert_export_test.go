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
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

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

func TestExportRootCAInstallsOnlyPrivateSource(t *testing.T) {
	root := t.TempDir()
	confDir := filepath.Join(root, "private")
	exportDir := filepath.Join(root, "shared")
	src := filepath.Join(confDir, mitmCACertName)
	dst := filepath.Join(exportDir, mitmCACertName)
	cert := generateTestCA(t, "sidecar-ca").certPEM
	require.NoError(t, os.Mkdir(confDir, 0o700))
	require.NoError(t, os.WriteFile(src, cert, 0o600))

	var installedCA []byte
	require.NoError(t, exportRootCA(confDir, "", exportDir, cert, func(snapshot []byte) error {
		_, err := os.Lstat(dst)
		require.ErrorIs(t, err, os.ErrNotExist, "the legitimate CA must stay private until trust is installed")
		if err := os.WriteFile(dst, []byte("workload replacement CA"), 0o644); err != nil {
			return err
		}
		installedCA = snapshot
		return nil
	}))
	require.Equal(t, cert, installedCA, "shared export changes must not affect upstream trust")
}

func TestExportRootCARejectsSharedTrustSource(t *testing.T) {
	signer := generateTestCA(t, "shared-source-signer").certPEM
	for _, alias := range []string{"direct", "symlink"} {
		t.Run(alias, func(t *testing.T) {
			root := t.TempDir()
			exportDir := filepath.Join(root, "shared")
			require.NoError(t, os.Mkdir(exportDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(exportDir, mitmCACertName), []byte("CA fixture"), 0o644))

			confDir := exportDir
			if alias == "symlink" {
				confDir = filepath.Join(root, "configured")
				require.NoError(t, os.Symlink(exportDir, confDir))
			}
			var installed bool
			err := exportRootCA(confDir, "", exportDir, signer, func([]byte) error {
				installed = true
				return nil
			})
			require.ErrorContains(t, err, "shared CA source")
			require.False(t, installed, "an invalid source must not reach the trust installer")
		})
	}
}

func TestExportRootCARejectsSharedSelectionOfPrivateSource(t *testing.T) {
	signer := generateTestCA(t, "shared-selector-signer").certPEM
	for _, alias := range []string{"shared-file", "shared-directory-alias", "shared-parent-escape", "shared-directory-chain"} {
		t.Run(alias, func(t *testing.T) {
			root := t.TempDir()
			privateDir := filepath.Join(root, "private")
			exportDir := filepath.Join(root, "shared")
			require.NoError(t, os.Mkdir(privateDir, 0o700))
			require.NoError(t, os.Mkdir(exportDir, 0o755))
			privateSource := filepath.Join(privateDir, mitmCACertName)
			require.NoError(t, os.WriteFile(privateSource, []byte("private CA fixture"), 0o600))

			confDir := filepath.Join(exportDir, "source")
			if alias == "shared-parent-escape" || alias == "shared-directory-chain" {
				require.NoError(t, os.Symlink(privateDir, confDir))
				if alias == "shared-directory-chain" {
					configured := filepath.Join(root, "configured")
					require.NoError(t, os.Symlink(confDir, configured))
					confDir = configured
				}
			} else {
				require.NoError(t, os.Mkdir(confDir, 0o755))
				require.NoError(t, os.Symlink(privateSource, filepath.Join(confDir, mitmCACertName)))
				if alias == "shared-directory-alias" {
					configured := filepath.Join(root, "configured")
					require.NoError(t, os.Symlink(confDir, configured))
					confDir = configured
				}
			}

			var installed bool
			err := exportRootCA(confDir, "", exportDir, signer, func([]byte) error {
				installed = true
				return nil
			})
			require.ErrorContains(t, err, "shared CA source")
			require.False(t, installed, "a shared selector must not reach the trust installer")
			_, err = os.Lstat(filepath.Join(exportDir, mitmCACertName))
			require.ErrorIs(t, err, os.ErrNotExist, "a rejected source must not be exported")
		})
	}
}

func TestExportRootCASnapshotSurvivesPrivateRotation(t *testing.T) {
	root := t.TempDir()
	confDir := filepath.Join(root, "private")
	exportDir := filepath.Join(root, "shared")
	require.NoError(t, os.Mkdir(confDir, 0o700))
	src := filepath.Join(confDir, mitmCACertName)
	before := generateTestCA(t, "original-ca").certPEM
	after := generateTestCA(t, "rotated-ca").certPEM
	require.NoError(t, os.WriteFile(src, before, 0o600))

	var installedCA []byte
	require.NoError(t, exportRootCA(confDir, "", exportDir, before, func(snapshot []byte) error {
		next := filepath.Join(confDir, "next-ca.pem")
		if err := os.WriteFile(next, after, 0o600); err != nil {
			return err
		}
		if err := os.Rename(next, src); err != nil {
			return err
		}
		installedCA = snapshot
		return nil
	}))
	exported, err := os.ReadFile(filepath.Join(exportDir, mitmCACertName))
	require.NoError(t, err)
	require.Equal(t, before, exported)
	require.Equal(t, before, installedCA, "rotation must not change the captured trust input")
	current, err := os.ReadFile(src)
	require.NoError(t, err)
	require.Equal(t, after, current, "the private CA was atomically rotated during installation")
}

func TestExportRootCAAllowsPrivateProjectedCertificate(t *testing.T) {
	root := t.TempDir()
	confDir := filepath.Join(root, "private")
	exportDir := filepath.Join(root, "shared")
	versionDir := filepath.Join(confDir, "..20261201")
	require.NoError(t, os.MkdirAll(versionDir, 0o700))
	cert := generateTestCA(t, "projected-ca").certPEM
	require.NoError(t, os.WriteFile(filepath.Join(versionDir, mitmCACertName), cert, 0o600))
	require.NoError(t, os.Symlink(filepath.Base(versionDir), filepath.Join(confDir, "..data")))
	require.NoError(t, os.Symlink(filepath.Join("..data", mitmCACertName), filepath.Join(confDir, mitmCACertName)))

	var installedCA []byte
	require.NoError(t, exportRootCA(confDir, "", exportDir, cert, func(snapshot []byte) error {
		installedCA = snapshot
		return nil
	}))
	exported, err := os.ReadFile(filepath.Join(exportDir, mitmCACertName))
	require.NoError(t, err)
	require.Equal(t, cert, exported)
	require.Equal(t, cert, installedCA)
}

func TestExportRootCAHandlesAncestorDirectoryAliases(t *testing.T) {
	cert := generateTestCA(t, "ancestor-alias-ca").certPEM
	for _, aliasKind := range []string{"absolute", "relative", "chained"} {
		for _, selection := range []string{"private", "shared"} {
			t.Run(aliasKind+"/"+selection, func(t *testing.T) {
				root := t.TempDir()
				privateDir := filepath.Join(root, "private")
				exportDir := filepath.Join(root, "shared")
				require.NoError(t, os.Mkdir(privateDir, 0o700))
				require.NoError(t, os.Mkdir(exportDir, 0o755))
				privateSource := filepath.Join(privateDir, mitmCACertName)
				require.NoError(t, os.WriteFile(privateSource, cert, 0o600))
				alias := filepath.Join(root, "alias")
				target := root
				switch aliasKind {
				case "relative":
					target = "."
				case "chained":
					target = filepath.Join(root, "alias-next")
					require.NoError(t, os.Symlink(root, target))
				}
				require.NoError(t, os.Symlink(target, alias))
				confDir := filepath.Join(alias, "private")
				if selection == "shared" {
					selector := filepath.Join(exportDir, "source")
					require.NoError(t, os.Mkdir(selector, 0o755))
					require.NoError(t, os.Symlink(privateSource, filepath.Join(selector, mitmCACertName)))
					confDir = filepath.Join(alias, "shared", "source")
				}

				var installedCA []byte
				err := exportRootCA(confDir, "", exportDir, cert, func(snapshot []byte) error {
					installedCA = snapshot
					return nil
				})
				dst := filepath.Join(exportDir, mitmCACertName)
				if selection == "shared" {
					require.ErrorContains(t, err, "shared CA source")
					require.Nil(t, installedCA, "a shared selector must not install trust")
					_, err := os.Lstat(dst)
					require.ErrorIs(t, err, os.ErrNotExist, "a rejected source must not be exported")
					return
				}
				require.NoError(t, err)
				exported, err := os.ReadFile(dst)
				require.NoError(t, err)
				require.Equal(t, cert, exported)
				require.Equal(t, cert, installedCA)
			})
		}
	}
}

func TestReadPrivateCACertHandlesProjectedVersionRemoval(t *testing.T) {
	for _, destination := range []string{"private", "shared"} {
		t.Run(destination, func(t *testing.T) {
			root := t.TempDir()
			confDir := filepath.Join(root, "private")
			exportDir := filepath.Join(root, "shared")
			oldDir := filepath.Join(confDir, "..old")
			nextDir := filepath.Join(confDir, "..new")
			if destination == "shared" {
				nextDir = filepath.Join(exportDir, "next")
			}
			require.NoError(t, os.MkdirAll(oldDir, 0o700))
			require.NoError(t, os.MkdirAll(nextDir, 0o700))
			require.NoError(t, os.MkdirAll(exportDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(oldDir, mitmCACertName), []byte("old CA fixture"), 0o600))
			nextCA := []byte("new projected CA fixture")
			require.NoError(t, os.WriteFile(filepath.Join(nextDir, mitmCACertName), nextCA, 0o600))
			dataLink := filepath.Join(confDir, "..data")
			require.NoError(t, os.Symlink(filepath.Base(oldDir), dataLink))
			source := filepath.Join(confDir, mitmCACertName)
			require.NoError(t, os.Symlink(filepath.Join("..data", mitmCACertName), source))

			reads := 0
			sawMissingVersion := false
			cert, err := readPrivateCACert([]string{source}, exportDir, time.Now().Add(2*time.Second), func(parent *os.Root, name string) (*os.File, error) {
				reads++
				if reads == 1 {
					nextLink := filepath.Join(confDir, "..data-next")
					require.NoError(t, os.Symlink(nextDir, nextLink))
					require.NoError(t, os.Rename(nextLink, dataLink))
					require.NoError(t, os.RemoveAll(oldDir))
				}
				file, err := parent.Open(name)
				sawMissingVersion = sawMissingVersion || errors.Is(err, os.ErrNotExist)
				return file, err
			})
			require.True(t, sawMissingVersion, "the resolved old version must disappear before it can be opened")
			if destination == "shared" {
				require.ErrorContains(t, err, "shared CA source")
				require.Nil(t, cert)
				require.Equal(t, 1, reads, "the replacement selector must be checked before another read")
				return
			}
			require.NoError(t, err)
			require.Equal(t, nextCA, cert)
			stable, err := os.ReadFile(source)
			require.NoError(t, err)
			require.Equal(t, nextCA, stable)
		})
	}
}

func TestReadPrivateCACertDoesNotRetryPermanentReadError(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, mitmCACertName)
	require.NoError(t, os.WriteFile(source, []byte("private CA fixture"), 0o600))
	reads := 0
	cert, err := readPrivateCACert([]string{source}, filepath.Join(root, "shared"), time.Now().Add(time.Second), func(*os.Root, string) (*os.File, error) {
		reads++
		return nil, os.ErrPermission
	})
	require.ErrorIs(t, err, os.ErrPermission)
	require.Nil(t, cert)
	require.Equal(t, 1, reads)
}

func TestReadPrivateCACertPreservesExpiredDeadline(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, mitmCACertName)
	require.NoError(t, os.WriteFile(source, []byte("private CA fixture"), 0o600))
	cert, err := readPrivateCACert([]string{source}, filepath.Join(root, "shared"), time.Now().Add(-time.Second), func(*os.Root, string) (*os.File, error) {
		t.Fatal("an expired startup budget must not be restarted")
		return nil, os.ErrPermission
	})
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Nil(t, cert)
}

func TestReadPrivateCACertKeepsValidatedDirectoryAcrossRename(t *testing.T) {
	root := t.TempDir()
	privateDir := filepath.Join(root, "private")
	sharedDir := filepath.Join(root, "shared")
	require.NoError(t, os.Mkdir(privateDir, 0o700))
	require.NoError(t, os.Mkdir(sharedDir, 0o755))
	privateCA := []byte("validated private CA")
	sharedCA := []byte("untrusted replacement CA")
	source := filepath.Join(privateDir, mitmCACertName)
	require.NoError(t, os.WriteFile(source, privateCA, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sharedDir, mitmCACertName), sharedCA, 0o644))

	cert, err := readPrivateCACert([]string{source}, sharedDir, time.Now().Add(time.Second), func(parent *os.Root, name string) (*os.File, error) {
		require.NoError(t, os.Rename(privateDir, filepath.Join(root, "original-private")))
		require.NoError(t, os.Symlink(sharedDir, privateDir))
		return parent.Open(name)
	})
	require.NoError(t, err)
	require.Equal(t, privateCA, cert, "read the validated directory, not its replacement pathname")
	current, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, sharedCA, current, "the original pathname now selects shared storage")
}

func TestReadPrivateCACertRejectsLeafReplacementDuringOpen(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, mitmCACertName)
	require.NoError(t, os.WriteFile(source, []byte("validated CA"), 0o600))
	cert, err := readPrivateCACert([]string{source}, filepath.Join(root, "shared"), time.Now().Add(time.Second), func(parent *os.Root, name string) (*os.File, error) {
		require.NoError(t, os.Rename(source, source+".old"))
		require.NoError(t, os.WriteFile(source, []byte("replacement CA"), 0o600))
		return parent.Open(name)
	})
	require.ErrorContains(t, err, "changed during open")
	require.Nil(t, cert)
}

func TestReadPrivateCACertRetainsOpenedVersionAfterRemoval(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, mitmCACertName)
	original := []byte("opened original CA")
	replacement := []byte("new pathname CA")
	require.NoError(t, os.WriteFile(source, original, 0o600))
	cert, err := readPrivateCACert([]string{source}, filepath.Join(root, "shared"), time.Now().Add(time.Second), func(parent *os.Root, name string) (*os.File, error) {
		file, err := parent.Open(name)
		require.NoError(t, err)
		require.NoError(t, os.Remove(source))
		require.NoError(t, os.WriteFile(source, replacement, 0o600))
		return file, nil
	})
	require.NoError(t, err)
	require.Equal(t, original, cert)
	current, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, replacement, current)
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

func TestExportRootCAPreservesPublicCertificateChain(t *testing.T) {
	confDir := t.TempDir()
	exportDir := filepath.Join(t.TempDir(), "shared")
	signer := generateTestCA(t, "signing-ca")
	chainCA := generateTestCA(t, "public-chain-ca")
	bundle := append(append([]byte(nil), signer.certPEM...), chainCA.certPEM...)
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), bundle, 0o600))
	var installed []byte
	require.NoError(t, exportRootCA(confDir, "", exportDir, signer.certPEM, func(cert []byte) error {
		installed = cert
		return nil
	}))
	exported, err := os.ReadFile(filepath.Join(exportDir, mitmCACertName))
	require.NoError(t, err)
	require.Equal(t, bundle, exported, "matching signer validation must not drop public chain certificates")
	require.Equal(t, bundle, installed)
}

func TestExportRootCARejectsPrivateKeyInPublicSource(t *testing.T) {
	confDir := t.TempDir()
	exportDir := filepath.Join(t.TempDir(), "shared")
	signer := generateTestCA(t, "source-ca")
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), combineCAPEM(signer.certPEM, signer.keyPEM), 0o600))
	err := exportRootCA(confDir, "", exportDir, signer.certPEM, func([]byte) error {
		t.Fatal("private-key material must not be exported or installed")
		return nil
	})
	require.ErrorContains(t, err, "only public certificates")
	_, err = os.Lstat(filepath.Join(exportDir, mitmCACertName))
	require.ErrorIs(t, err, os.ErrNotExist)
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
