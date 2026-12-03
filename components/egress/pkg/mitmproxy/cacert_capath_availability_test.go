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
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type caPathTestStore struct {
	local, certs, bundlePath, updater, openssl string
	args                                       []string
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
	return &caPathTestStore{local: local, certs: certs, bundlePath: filepath.Join(certs, "ca-certificates.crt"), updater: updater, openssl: openssl, args: []string{"--certsconf", config, "--certsdir", system, "--localcertsdir", local, "--etccertsdir", certs, "--certbundle", "ca-certificates.crt", "--hooksdir", filepath.Join(root, "no-hooks")}}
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
		out, err := exec.Command(s.openssl, "verify", "-no-CAstore", store.disable, store.option, store.path, path).CombinedOutput()
		if trusted {
			require.NoError(t, err, "%s: %s", store.option, out)
		} else {
			require.Error(t, err, "removed issuer is still trusted by %s: %s", store.option, out)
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
			require.NoError(t, updateMitmCATrust(first.certPEM, s.local, s.bundlePath, s.updater, s.args...))
			leaf := caPathTestLeaf(t, operator.certPEM, operator.keyPEM)
			s.verify(t, leaf)
			started, release := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "release")
			t.Setenv("OPENSANDBOX_CA_TEST_STARTED", started)
			t.Setenv("OPENSANDBOX_CA_TEST_RELEASE", release)
			interceptCApathRehash(t, s, "  : > \"$OPENSANDBOX_CA_TEST_STARTED\"\n  while [ ! -e \"$OPENSANDBOX_CA_TEST_RELEASE\" ]; do sleep 0.01; done")
			bundle := first.certPEM
			if change == "addition" {
				bundle = append(append([]byte(nil), bundle...), second.certPEM...)
			}
			done := make(chan struct{})
			var updateErr error
			go func() {
				updateErr = updateMitmCATrust(bundle, s.local, s.bundlePath, s.updater, s.args...)
				close(done)
			}()
			defer func() {
				_ = os.WriteFile(release, nil, 0600)
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Error("updater did not stop after releasing rehash")
				}
			}()
			timer, tick := time.NewTimer(10*time.Second), time.NewTicker(10*time.Millisecond)
			defer timer.Stop()
			defer tick.Stop()
		wait:
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				select {
				case <-done:
					break wait
				case <-timer.C:
					t.Fatal("updater neither completed nor reached rehash")
				case <-tick.C:
				}
			}
			// During rehash, an existing operator's issuer must still be findable.
			// An unchanged incremental update may finish without needing rehash.
			s.verify(t, leaf)
			require.NoError(t, os.WriteFile(release, nil, 0600))
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("updater did not finish")
			}
			require.NoError(t, updateErr)
			s.verify(t, leaf)
		})
	}
}

func TestMitmCApathRecoversInterruptedDeletionRefresh(t *testing.T) {
	s := newCApathTestStore(t)
	removed, retained, operator := generateTestCA(t, "removed-refresh"), generateTestCA(t, "retained-refresh"), generateTestCA(t, "operator-refresh")
	operatorPath := filepath.Join(s.local, "operator.crt")
	require.NoError(t, os.WriteFile(operatorPath, operator.certPEM, 0644))
	bundle := append(append([]byte(nil), removed.certPEM...), retained.certPEM...)
	require.NoError(t, updateMitmCATrust(bundle, s.local, s.bundlePath, s.updater, s.args...))
	operatorLeaf := caPathTestLeaf(t, operator.certPEM, operator.keyPEM)
	retainedLeaf := caPathTestLeaf(t, retained.certPEM, retained.keyPEM)
	removedLeaf := caPathTestLeaf(t, removed.certPEM, removed.keyPEM)
	s.verify(t, removedLeaf)
	s.verify(t, operatorLeaf)
	s.verify(t, retainedLeaf)
	originalPath := os.Getenv("PATH")
	interceptCApathRehash(t, s, "  echo forced-rehash-failure >&2\n  exit 19")
	require.Error(t, updateMitmCATrust(retained.certPEM, s.local, s.bundlePath, s.updater, s.args...))
	_, err := exec.Command(s.openssl, "verify", "-no-CAfile", "-no-CAstore", "-CApath", s.certs, operatorLeaf).CombinedOutput()
	require.Error(t, err, "the injected interruption must leave an actual missing CApath index")
	t.Setenv("PATH", originalPath)
	// The desired source set is now unchanged; pending recovery must still rehash.
	require.NoError(t, updateMitmCATrust(retained.certPEM, s.local, s.bundlePath, s.updater, s.args...))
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
				require.NoError(t, updateMitmCATrust(existing.certPEM, s.local, s.bundlePath, s.updater, s.args...))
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
			require.ErrorContains(t, updateMitmCATrust(bundle, s.local, s.bundlePath, s.updater, s.args...), "forced-addition-rehash-failure")
			// The first attempt must remain incremental despite its new pending marker.
			s.verify(t, operatorLeaf)
			if existingLeaf != "" {
				s.verify(t, existingLeaf)
			}
			_, err := exec.Command(s.openssl, "verify", "-no-CAfile", "-no-CAstore", "-CApath", s.certs, newLeaf).CombinedOutput()
			require.Error(t, err, "the interruption must leave the new issuer genuinely absent from CApath")
			t.Setenv("PATH", originalPath)
			require.NoError(t, updateMitmCATrust(bundle, s.local, s.bundlePath, s.updater, s.args...))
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
	require.NoError(t, updateMitmCATrust(removed.certPEM, s.local, s.bundlePath, s.updater, s.args...))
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
	err = updateMitmCATrust(both, s.local, s.bundlePath, s.updater, s.args...)
	require.ErrorContains(t, err, "signal: killed", "the updater itself must be SIGKILLed, not normally exit through its cleanup trap")
	orphan, err := os.ReadFile(s.bundlePath + ".new")
	require.NoError(t, err, "hard termination must leave the updater's actual temporary bundle")
	require.True(t, bytes.Contains(orphan, removed.certPEM), "the real orphan must contain the issuer removed by the next update")
	t.Setenv("PATH", originalPath)
	require.NoError(t, updateMitmCATrust(retained.certPEM, s.local, s.bundlePath, s.updater, s.args...))
	s.verify(t, retainedLeaf)
	s.verify(t, operatorLeaf)
	s.rejectLeaf(t, removedLeaf)
	after, err := os.ReadFile(operatorPath)
	require.NoError(t, err)
	require.Equal(t, operator.certPEM, after)
}
