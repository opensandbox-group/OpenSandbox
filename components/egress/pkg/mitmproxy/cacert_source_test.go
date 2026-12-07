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
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
)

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
	require.Equal(t, before, readCAFixture(t, filepath.Join(exportDir, mitmCACertName)))
	require.Equal(t, before, installedCA, "rotation must not change the captured trust input")
	require.Equal(t, after, readCAFixture(t, src), "the private CA was atomically rotated during installation")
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
	require.Equal(t, cert, readCAFixture(t, filepath.Join(exportDir, mitmCACertName)))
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
				require.Equal(t, cert, readCAFixture(t, dst))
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

			openAttempts := 0
			sawMissingVersion := false
			cert, err := readPrivateCACert([]string{source}, exportDir, time.Now().Add(2*time.Second), func(parent *os.Root, name string) (*os.File, error) {
				openAttempts++
				if openAttempts == 1 {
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
				require.Equal(t, 1, openAttempts, "the replacement selector must be checked before another open")
				return
			}
			require.NoError(t, err)
			require.Equal(t, nextCA, cert)
			require.Equal(t, nextCA, readCAFixture(t, source))
		})
	}
}

func TestReadPrivateCACertDoesNotRetryPermanentReadError(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, mitmCACertName)
	require.NoError(t, os.WriteFile(source, []byte("private CA fixture"), 0o600))
	openAttempts := 0
	cert, err := readPrivateCACert([]string{source}, filepath.Join(root, "shared"), time.Now().Add(time.Second), func(*os.Root, string) (*os.File, error) {
		openAttempts++
		return nil, os.ErrPermission
	})
	require.ErrorIs(t, err, os.ErrPermission)
	require.Nil(t, cert)
	require.Equal(t, 1, openAttempts)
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
	require.Equal(t, sharedCA, readCAFixture(t, source), "the original pathname now selects shared storage")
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
	require.Equal(t, replacement, readCAFixture(t, source))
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

func TestExportRootCAFallsBackOnlyForMissingSource(t *testing.T) {
	confDir, home, exportDir := t.TempDir(), t.TempDir(), t.TempDir()
	homeDir := filepath.Join(home, ".mitmproxy")
	cert := generateTestCA(t, "home-fallback").certPEM
	require.NoError(t, os.Mkdir(homeDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, mitmCACertName), cert, 0600))

	optionalDir := filepath.Join(confDir, ".mitmproxy")
	require.NoError(t, os.WriteFile(optionalDir, nil, 0600))
	err := exportRootCA(confDir, home, exportDir, cert, func([]byte) error {
		t.Fatal("a non-directory source component must not fall back to the valid home CA")
		return nil
	})
	require.ErrorIs(t, err, syscall.ENOTDIR)
	_, err = os.Lstat(filepath.Join(exportDir, mitmCACertName))
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, os.Remove(optionalDir))
	var installed []byte
	require.NoError(t, exportRootCA(confDir, home, exportDir, cert, func(snapshot []byte) error {
		installed = snapshot
		return nil
	}))
	require.Equal(t, cert, installed)
	require.Equal(t, cert, readCAFixture(t, filepath.Join(exportDir, mitmCACertName)))
}

func TestExportRootCARequiresReadablePrivateAncestors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires a non-root process to exercise directory permissions")
	}
	ancestor, home, exportDir := t.TempDir(), t.TempDir(), t.TempDir()
	confDir, homeDir := filepath.Join(ancestor, ".mitmproxy"), filepath.Join(home, ".mitmproxy")
	src, dst := filepath.Join(confDir, mitmCACertName), filepath.Join(exportDir, mitmCACertName)
	cert := generateTestCA(t, "preferred").certPEM
	previous := generateTestCA(t, "fallback").certPEM
	require.NoError(t, os.Mkdir(confDir, 0o700))
	require.NoError(t, os.Mkdir(homeDir, 0o700))
	require.NoError(t, os.WriteFile(src, cert, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, mitmCACertName), previous, 0o600))
	require.NoError(t, os.WriteFile(dst, previous, 0o644))
	t.Cleanup(func() { require.NoError(t, os.Chmod(ancestor, 0o700)) })

	require.NoError(t, os.Chmod(ancestor, 0o100))
	require.Equal(t, cert, readCAFixture(t, src), "search permission still permits reading the known filename")
	err := exportRootCA(confDir, home, exportDir, cert, func([]byte) error {
		t.Fatal("an unreadable ancestor must stop trust installation even with a valid fallback")
		return nil
	})
	require.ErrorIs(t, err, os.ErrPermission)
	require.Equal(t, previous, readCAFixture(t, dst))

	// Grant only the owner read access; neither the file nor any other identity's permissions change.
	require.NoError(t, os.Chmod(ancestor, 0o500))
	var installed []byte
	require.NoError(t, exportRootCA(confDir, home, exportDir, cert, func(snapshot []byte) error {
		installed = snapshot
		return nil
	}))
	require.Equal(t, cert, installed)
	require.Equal(t, cert, readCAFixture(t, dst))
}

func TestExportRootCATrustFailureLeavesCAInvisible(t *testing.T) {
	confDir, exportDir := t.TempDir(), t.TempDir()
	cert := generateTestCA(t, "failed-trust-ca").certPEM
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), cert, 0o600))
	err := exportRootCA(confDir, "", exportDir, cert, func([]byte) error { return os.ErrPermission })
	require.ErrorIs(t, err, os.ErrPermission)
	require.NoFileExists(t, filepath.Join(exportDir, mitmCACertName))
}

func TestReadPrivateCACertRejectsSameDirectoryIdentity(t *testing.T) {
	shared := t.TempDir()
	exportAlias := filepath.Join(t.TempDir(), "export-alias")
	require.NoError(t, os.Symlink(shared, exportAlias))
	source := filepath.Join(shared, mitmCACertName)
	cert := generateTestCA(t, "directory-identity-source").certPEM
	require.NoError(t, os.WriteFile(source, cert, 0600))
	// The lexical export pathname differs, but the opened directory is identical.
	_, err := readPrivateCACert([]string{source}, exportAlias, time.Now().Add(time.Second), (*os.Root).Open)
	require.ErrorContains(t, err, "matching directory identity")
}

func TestReadCACertSnapshotPreservesReadErrors(t *testing.T) {
	tailErr := errors.New("tail I/O failure")
	for _, tc := range []struct {
		name        string
		reader      io.Reader
		wantErr     error
		wantMessage string
	}{
		{"complete", strings.NewReader("CA"), nil, ""},
		{"grew", strings.NewReader("CAA"), nil, "changed while reading"},
		{"short", strings.NewReader("C"), io.ErrUnexpectedEOF, ""},
		{"tail-error", io.MultiReader(strings.NewReader("CA"), iotest.ErrReader(tailErr)), tailErr, ""},
		{"removed-version", io.MultiReader(strings.NewReader("CA"), iotest.ErrReader(os.ErrNotExist)), os.ErrNotExist, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cert, err := readCACertSnapshot(tc.reader, 2)
			if tc.wantMessage != "" {
				require.ErrorContains(t, err, tc.wantMessage)
			} else if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, []byte("CA"), cert)
				return
			}
			require.Nil(t, cert)
		})
	}
}
