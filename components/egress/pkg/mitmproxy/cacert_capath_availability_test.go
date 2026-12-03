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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type caPathTestStore struct {
	local, certs, system, config, bundlePath, updater, openssl string
	args                                                       []string
}

func newCApathTestStore(t *testing.T) *caPathTestStore {
	t.Helper()
	updater := os.Getenv("OPENSANDBOX_TEST_DEBIAN_CA_UPDATER")
	if updater == "" {
		t.Skip("set OPENSANDBOX_TEST_DEBIAN_CA_UPDATER to run isolated Debian/OpenSSL integration")
	}
	openssl, err := exec.LookPath("openssl")
	require.NoError(t, err)
	root := t.TempDir()
	local, certs, system := filepath.Join(root, "local"), filepath.Join(root, "certs"), filepath.Join(root, "system")
	for _, path := range []string{local, certs, system} {
		require.NoError(t, os.Mkdir(path, 0755))
	}
	config := filepath.Join(root, "ca-certificates.conf")
	require.NoError(t, os.WriteFile(config, []byte("# Nonempty: do not force fresh for an empty config.\n"), 0600))
	return &caPathTestStore{local: local, certs: certs, system: system, config: config, bundlePath: filepath.Join(certs, "ca-certificates.crt"), updater: updater, openssl: openssl, args: []string{"--certsconf", config, "--certsdir", system, "--localcertsdir", local, "--etccertsdir", certs, "--certbundle", "ca-certificates.crt", "--hooksdir", filepath.Join(root, "no-hooks")}}
}

func (s *caPathTestStore) sources() caTrustSources {
	return caTrustSources{localDir: s.local, systemDir: s.system, configPath: s.config}
}

func (s *caPathTestStore) verify(t *testing.T, path string) {
	t.Helper()
	s.assertLeafTrust(t, path, true)
}

func (s *caPathTestStore) rejectLeaf(t *testing.T, path string) {
	t.Helper()
	s.assertLeafTrust(t, path, false)
}

func (s *caPathTestStore) assertLeafTrust(t *testing.T, path string, trusted bool) {
	t.Helper()
	stores := [...]struct{ option, path, disable string }{
		{"-CApath", s.certs, "-no-CAfile"}, {"-CAfile", s.bundlePath, "-no-CApath"},
	}
	for _, store := range stores {
		out, err := exec.Command(s.openssl, "verify", "-purpose", "sslserver", "-no-CAstore", store.disable, store.option, store.path, path).CombinedOutput()
		if trusted {
			require.NoError(t, err, "%s: %s", store.option, out)
		} else {
			var verifyErr *exec.ExitError
			require.ErrorAs(t, err, &verifyErr, "removed issuer is still trusted by %s: %s", store.option, out)
			require.Contains(t, string(out), "unable to get local issuer certificate", "%s: %s", store.option, out)
		}
	}
}

func caPathTestLeaf(t *testing.T, certificate, key []byte) string {
	t.Helper()
	parent, err := parseCertificatePEM(certificate)
	require.NoError(t, err)
	block, _ := pem.Decode(key)
	parentKey, err := x509.ParseECPrivateKey(block.Bytes)
	require.NoError(t, err)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "capath-consumer.example"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, AuthorityKeyId: parent.SubjectKeyId}
	der, err := x509.CreateCertificate(rand.Reader, leaf, parent, &leafKey.PublicKey, parentKey)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "leaf.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	return path
}

func interceptCApathRehash(t *testing.T, s *caPathTestStore, body string) {
	t.Helper()
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nif [ \"$1\" = rehash ]; then\n" + body + "\nfi\nexec \"$OPENSANDBOX_CA_TEST_OPENSSL\" \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "openssl"), []byte(wrapper), 0755))
	t.Setenv("OPENSANDBOX_CA_TEST_OPENSSL", s.openssl)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestMitmCApathKeepsOperatorTrustDuringOrdinaryUpdates(t *testing.T) {
	for _, change := range []string{"unchanged", "addition"} {
		t.Run(change, func(t *testing.T) {
			s := newCApathTestStore(t)
			first, second, operator := generateTestCA(t, "ordinary-first"), generateTestCA(t, "ordinary-second"), generateTestCA(t, "ordinary-operator")
			require.NoError(t, os.WriteFile(filepath.Join(s.local, "operator.crt"), operator.certPEM, 0644))
			require.NoError(t, updateMitmCATrust(first.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
			leaf := caPathTestLeaf(t, operator.certPEM, operator.keyPEM)
			s.verify(t, leaf)
			t.Setenv("OPENSANDBOX_CA_TEST_LEAF", leaf)
			t.Setenv("OPENSANDBOX_CA_TEST_BUNDLE", s.bundlePath)
			// Verify at the actual rehash boundary, before delegating to OpenSSL.
			interceptCApathRehash(t, s, `  set -e
  "$OPENSANDBOX_CA_TEST_OPENSSL" verify -purpose sslserver -no-CAstore -no-CAfile -CApath "${OPENSANDBOX_CA_TEST_BUNDLE%/*}" "$OPENSANDBOX_CA_TEST_LEAF"
  "$OPENSANDBOX_CA_TEST_OPENSSL" verify -purpose sslserver -no-CAstore -no-CApath -CAfile "$OPENSANDBOX_CA_TEST_BUNDLE" "$OPENSANDBOX_CA_TEST_LEAF"
  : > "$OPENSANDBOX_CA_TEST_LEAF.rehashed"`)
			bundle := first.certPEM
			if change == "addition" {
				bundle = append(append([]byte(nil), bundle...), second.certPEM...)
			}
			require.NoError(t, updateMitmCATrust(bundle, s.sources(), s.bundlePath, s.updater, s.args...))
			s.verify(t, leaf)
			if change == "addition" {
				require.FileExists(t, leaf+".rehashed", "addition must reach rehash")
				s.verify(t, caPathTestLeaf(t, second.certPEM, second.keyPEM))
			}
		})
	}
}

func TestMitmCApathPreservesConflictingSourceName(t *testing.T) {
	for _, location := range []string{"local", "nested-owned-local", "managed-alias", "system-managed-alias", "symlinked-local", "directory-loop", "system", "system-unindexed", "system-no-extension", "system-symlink-parent", "system-literal-backslash"} {
		t.Run(location, func(t *testing.T) {
			s := newCApathTestStore(t)
			ca, operator := generateTestCA(t, "managed-source"), generateTestCA(t, "conflicting-operator")
			digest := sha256.Sum256(ca.certPEM)
			name := fmt.Sprintf("%s%x.crt", MITM_CA_FILE_PREFIX, digest)
			fallback := fmt.Sprintf("%s%x.crt", MITM_CA_FILE_PREFIX, sha256.Sum256(digest[:]))
			dir, configName := s.local, name
			switch location {
			case "nested-owned-local":
				dir = filepath.Join(s.local, "opensandbox-mitmproxy", "operator")
				require.NoError(t, os.MkdirAll(dir, 0755))
				require.NoError(t, os.Symlink(filepath.Dir(dir), filepath.Join(s.local, "managed-view")))
			case "managed-alias", "system-managed-alias":
				if location == "system-managed-alias" {
					dir = s.system
					configName = "operator.crt\nmanaged-view/" + name
				}
				name = "operator.crt"
				require.NoError(t, os.Symlink(filepath.Join(s.local, "opensandbox-mitmproxy"), filepath.Join(dir, "managed-view")))
			case "symlinked-local":
				dir = t.TempDir()
				require.NoError(t, os.Symlink(dir, filepath.Join(s.local, "operator")))
			case "directory-loop":
				require.NoError(t, os.Symlink(".", filepath.Join(dir, "archive")))
				require.NoError(t, os.Symlink("self", filepath.Join(dir, "self")))
				require.NoError(t, os.Symlink(filepath.Join(name, "child"), filepath.Join(dir, "stale.crt")))
				require.NoError(t, os.Symlink(strings.Repeat("x", 256), filepath.Join(dir, "long-target.crt")))
			case "system", "system-unindexed", "system-no-extension":
				dir = s.system
				if location == "system-no-extension" {
					name = strings.TrimSuffix(name, ".crt")
					configName = name
				}
			case "system-symlink-parent":
				external := t.TempDir()
				dir = filepath.Join(external, "local", "opensandbox-mitmproxy")
				subdir := filepath.Join(external, "x", "y")
				require.NoError(t, os.MkdirAll(dir, 0755))
				require.NoError(t, os.MkdirAll(subdir, 0755))
				require.NoError(t, os.Symlink(subdir, filepath.Join(s.system, "link")))
				configName = "link/../../local/opensandbox-mitmproxy/" + name
			case "system-literal-backslash":
				dir = filepath.Join(s.system, "operator\\")
				require.NoError(t, os.Mkdir(dir, 0755))
				// Each Bookworm reader registers the same operator CA under a different candidate name.
				require.NoError(t, os.WriteFile(filepath.Join(s.system, fallback), operator.certPEM, 0644))
				configName = "operator\\/" + name + "\n\\" + fallback
			}
			if strings.HasPrefix(location, "system") {
				require.NoError(t, os.WriteFile(s.config, []byte(configName+"\n"), 0600))
			}
			path := filepath.Join(dir, name)
			require.NoError(t, os.WriteFile(path, operator.certPEM, 0644))
			operatorLeaves := []string{caPathTestLeaf(t, operator.certPEM, operator.keyPEM)}
			if location == "local" {
				extra := generateTestCA(t, "second-conflicting-operator")
				require.NoError(t, os.WriteFile(filepath.Join(dir, fallback), extra.certPEM, 0644))
				operatorLeaves = append(operatorLeaves, caPathTestLeaf(t, extra.certPEM, extra.keyPEM))
			}
			out, err := exec.Command(s.updater, s.args...).CombinedOutput()
			require.NoError(t, err, "%s", out)
			for _, leaf := range operatorLeaves {
				s.verify(t, leaf)
			}
			if location == "system-unindexed" {
				require.NoError(t, os.Remove(filepath.Join(s.certs, strings.TrimSuffix(name, ".crt")+".pem")))
			}
			confDir, exportDir := t.TempDir(), t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), ca.certPEM, 0600))
			probe := filepath.Join(t.TempDir(), "updater")
			t.Setenv("OPENSANDBOX_CA_TEST_UPDATER", s.updater)
			require.NoError(t, os.WriteFile(probe, []byte("#!/bin/sh\nset -e\nprintf '%s\\n' \"$*\" >> \"$0.args\"\nexec \"$OPENSANDBOX_CA_TEST_UPDATER\" \"$@\"\n"), 0755))
			install := func(cert []byte) error {
				return updateMitmCATrust(cert, s.sources(), s.bundlePath, probe, s.args...)
			}
			leaves := append(operatorLeaves, caPathTestLeaf(t, ca.certPEM, ca.keyPEM))
			var observed [3]string
			for round := range observed {
				require.NoError(t, exportRootCA(confDir, "", exportDir, install))
				paths, err := filepath.Glob(filepath.Join(s.local, "opensandbox-mitmproxy", "*.crt"))
				require.NoError(t, err)
				require.Len(t, paths, 1)
				observed[round] = paths[0]
				published, err := os.ReadFile(filepath.Join(exportDir, mitmCACertName))
				require.NoError(t, err)
				require.Equal(t, ca.certPEM, published)
				for _, leaf := range leaves {
					s.verify(t, leaf)
				}
			}
			require.Equal(t, observed[0], observed[1], "second update renamed the managed source")
			require.Equal(t, observed[1], observed[2], "third update renamed the managed source")
			if location == "system-literal-backslash" {
				require.NotContains(t, []string{name, fallback}, filepath.Base(observed[0]), "reserve the source name used by either reader")
			}
			args, err := os.ReadFile(probe + ".args")
			require.NoError(t, err)
			require.Equal(t, strings.Repeat(strings.Join(s.args, " ")+"\n", 3), string(args), "three real updater calls, none with --fresh")
			contents, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, operator.certPEM, contents)
		})
	}
}

func TestMitmCApathAllowsSameCertificateName(t *testing.T) {
	for _, format := range []string{"ordinary", "padded", "legacy-label", "trusted-alias", "utf8-bom"} {
		t.Run(format, func(t *testing.T) {
			s := newCApathTestStore(t)
			ca := generateTestCA(t, "shared-source-name")
			name := fmt.Sprintf("%s%x.crt", MITM_CA_FILE_PREFIX, sha256.Sum256(ca.certPEM))
			operator := append([]byte("# operator certificate\n"), ca.certPEM...)
			switch format {
			case "padded":
				operator = append(operator, bytes.Repeat([]byte("\n"), MAX_CA_CERT_BYTES+1)...)
			case "legacy-label":
				operator = bytes.ReplaceAll(operator, []byte(" CERTIFICATE-----"), []byte(" X509 CERTIFICATE-----"))
			case "utf8-bom":
				operator = append([]byte{0xef, 0xbb, 0xbf}, ca.certPEM...)
			case "trusted-alias":
				alias := exec.Command(s.openssl, "x509", "-setalias", "operator-alias", "-trustout")
				alias.Stdin = bytes.NewReader(ca.certPEM)
				var err error
				operator, err = alias.Output()
				require.NoError(t, err)
			}
			operatorDir := filepath.Join(s.local, "zz-operator")
			require.NoError(t, os.Mkdir(operatorDir, 0755))
			operatorPath := filepath.Join(operatorDir, name)
			require.NoError(t, os.WriteFile(operatorPath, operator, 0644))
			require.NoError(t, updateMitmCATrust(ca.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
			require.NoFileExists(t, filepath.Join(s.local, "opensandbox-mitmproxy", name), "the operator already owns this basename")
			target, err := filepath.EvalSymlinks(filepath.Join(s.certs, strings.TrimSuffix(name, ".crt")+".pem"))
			require.NoError(t, err)
			require.Equal(t, operatorPath, target)
			s.verify(t, caPathTestLeaf(t, ca.certPEM, ca.keyPEM))
		})
	}
}

func TestMitmCApathIgnoresDisabledSystemSourceName(t *testing.T) {
	s := newCApathTestStore(t)
	ca, disabled := generateTestCA(t, "active-source"), generateTestCA(t, "disabled-source")
	name := fmt.Sprintf("%s%x.crt", MITM_CA_FILE_PREFIX, sha256.Sum256(ca.certPEM))
	require.NoError(t, os.WriteFile(filepath.Join(s.system, name), disabled.certPEM, 0644))
	require.NoError(t, os.WriteFile(s.config, []byte("!"+name+"\n"), 0600))
	require.NoError(t, updateMitmCATrust(ca.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
	s.verify(t, caPathTestLeaf(t, ca.certPEM, ca.keyPEM))
	s.rejectLeaf(t, caPathTestLeaf(t, disabled.certPEM, disabled.keyPEM))
}

func TestMitmCApathRecoversInterruptedDeletionRefresh(t *testing.T) {
	s := newCApathTestStore(t)
	removed, retained, operator := generateTestCA(t, "removed-refresh"), generateTestCA(t, "retained-refresh"), generateTestCA(t, "operator-refresh")
	operatorPath := filepath.Join(s.local, "operator.crt")
	require.NoError(t, os.WriteFile(operatorPath, operator.certPEM, 0644))
	bundle := append(append([]byte(nil), removed.certPEM...), retained.certPEM...)
	require.NoError(t, updateMitmCATrust(bundle, s.sources(), s.bundlePath, s.updater, s.args...))
	operatorLeaf := caPathTestLeaf(t, operator.certPEM, operator.keyPEM)
	retainedLeaf := caPathTestLeaf(t, retained.certPEM, retained.keyPEM)
	removedLeaf := caPathTestLeaf(t, removed.certPEM, removed.keyPEM)
	s.verify(t, removedLeaf)
	s.verify(t, operatorLeaf)
	s.verify(t, retainedLeaf)
	originalPath := os.Getenv("PATH")
	interceptCApathRehash(t, s, "  echo forced-rehash-failure >&2\n  exit 19")
	require.ErrorContains(t, updateMitmCATrust(retained.certPEM, s.sources(), s.bundlePath, s.updater, s.args...), "forced-rehash-failure")
	out, err := exec.Command(s.openssl, "verify", "-no-CAfile", "-no-CAstore", "-CApath", s.certs, operatorLeaf).CombinedOutput()
	var verifyErr *exec.ExitError
	require.ErrorAs(t, err, &verifyErr, "%s", out)
	require.Contains(t, string(out), "unable to get local issuer certificate")
	t.Setenv("PATH", originalPath)
	// The desired source set is now unchanged; pending recovery must still rehash.
	require.NoError(t, updateMitmCATrust(retained.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
	s.verify(t, operatorLeaf)
	s.verify(t, retainedLeaf)
	s.rejectLeaf(t, removedLeaf)
	after, err := os.ReadFile(operatorPath)
	require.NoError(t, err)
	require.Equal(t, operator.certPEM, after)
}

func TestMitmCApathRecoversInterruptedAddition(t *testing.T) {
	for _, stage := range []string{"first-install", "addition"} {
		t.Run(stage, func(t *testing.T) {
			s := newCApathTestStore(t)
			added, operator := generateTestCA(t, "new-addition"), generateTestCA(t, "operator-addition")
			operatorPath := filepath.Join(s.local, "operator.crt")
			require.NoError(t, os.WriteFile(operatorPath, operator.certPEM, 0644))
			var bundle []byte
			var existingLeaf string
			if stage == "addition" {
				existing := generateTestCA(t, "existing-addition")
				require.NoError(t, updateMitmCATrust(existing.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
				bundle = append(bundle, existing.certPEM...)
				existingLeaf = caPathTestLeaf(t, existing.certPEM, existing.keyPEM)
			} else {
				out, err := exec.Command(s.updater, s.args...).CombinedOutput()
				require.NoError(t, err, "%s", out)
			}
			operatorLeaf := caPathTestLeaf(t, operator.certPEM, operator.keyPEM)
			newLeaf := caPathTestLeaf(t, added.certPEM, added.keyPEM)
			s.verify(t, operatorLeaf)
			bundle = append(bundle, added.certPEM...)
			originalPath := os.Getenv("PATH")
			interceptCApathRehash(t, s, "  echo forced-addition-rehash-failure >&2\n  exit 19")
			require.ErrorContains(t, updateMitmCATrust(bundle, s.sources(), s.bundlePath, s.updater, s.args...), "forced-addition-rehash-failure")
			// The first attempt must remain incremental despite its new pending marker.
			s.verify(t, operatorLeaf)
			if existingLeaf != "" {
				s.verify(t, existingLeaf)
			}
			out, err := exec.Command(s.openssl, "verify", "-no-CAfile", "-no-CAstore", "-CApath", s.certs, newLeaf).CombinedOutput()
			var verifyErr *exec.ExitError
			require.ErrorAs(t, err, &verifyErr, "%s", out)
			require.Contains(t, string(out), "unable to get local issuer certificate")
			t.Setenv("PATH", originalPath)
			require.NoError(t, updateMitmCATrust(bundle, s.sources(), s.bundlePath, s.updater, s.args...))
			s.verify(t, newLeaf)
			s.verify(t, operatorLeaf)
			if existingLeaf != "" {
				s.verify(t, existingLeaf)
			}
			after, err := os.ReadFile(operatorPath)
			require.NoError(t, err)
			require.Equal(t, operator.certPEM, after)
		})
	}
}

func TestMitmCApathAndBundleDiscardKilledUpdaterState(t *testing.T) {
	s := newCApathTestStore(t)
	python, err := exec.LookPath("python3")
	require.NoError(t, err)
	removed, retained, operator := generateTestCA(t, "killed-removed"), generateTestCA(t, "killed-retained"), generateTestCA(t, "killed-operator")
	operatorPath := filepath.Join(s.local, "operator.crt")
	require.NoError(t, os.WriteFile(operatorPath, operator.certPEM, 0644))
	require.NoError(t, updateMitmCATrust(removed.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
	removedLeaf := caPathTestLeaf(t, removed.certPEM, removed.keyPEM)
	retainedLeaf := caPathTestLeaf(t, retained.certPEM, retained.keyPEM)
	operatorLeaf := caPathTestLeaf(t, operator.certPEM, operator.keyPEM)
	s.verify(t, removedLeaf)
	s.verify(t, operatorLeaf)
	originalPath := os.Getenv("PATH")
	t.Setenv("OPENSANDBOX_CA_TEST_PYTHON", python)
	t.Setenv("OPENSANDBOX_CA_TEST_UPDATER", s.updater)
	t.Setenv("OPENSANDBOX_CA_TEST_KILL_CODE", "import os,signal; from pathlib import Path; p=os.getppid(); assert p>1; argv=(Path('/proc')/str(p)/'cmdline').read_bytes().split(bytes([0])); assert os.fsencode(os.environ['OPENSANDBOX_CA_TEST_UPDATER']) in argv; os.kill(p,signal.SIGKILL)")
	interceptCApathRehash(t, s, "  echo forced-updater-hard-kill >&2\n  exec \"$OPENSANDBOX_CA_TEST_PYTHON\" -c \"$OPENSANDBOX_CA_TEST_KILL_CODE\"")
	both := append(append([]byte(nil), removed.certPEM...), retained.certPEM...)
	err = updateMitmCATrust(both, s.sources(), s.bundlePath, s.updater, s.args...)
	require.ErrorContains(t, err, "signal: killed", "the updater itself must be SIGKILLed, not normally exit through its cleanup trap")
	orphan, err := os.ReadFile(s.bundlePath + ".new")
	require.NoError(t, err, "hard termination must leave the updater's actual temporary bundle")
	require.True(t, bytes.Contains(orphan, removed.certPEM), "the real orphan must contain the issuer removed by the next update")
	t.Setenv("PATH", originalPath)
	require.NoError(t, updateMitmCATrust(retained.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
	s.verify(t, retainedLeaf)
	s.verify(t, operatorLeaf)
	s.rejectLeaf(t, removedLeaf)
	after, err := os.ReadFile(operatorPath)
	require.NoError(t, err)
	require.Equal(t, operator.certPEM, after)
}
