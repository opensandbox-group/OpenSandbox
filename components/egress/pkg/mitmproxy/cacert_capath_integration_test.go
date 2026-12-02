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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Opt-in only: supply a trusted Debian updater. Every output/configuration
// directory is redirected to t.TempDir; the host trust store and hooks are unused.
func TestMitmCApathSurvivesDeletionOnlySameSubjectUpdate(t *testing.T) {
	updater := os.Getenv("OPENSANDBOX_TEST_DEBIAN_CA_UPDATER")
	if updater == "" {
		t.Skip("set OPENSANDBOX_TEST_DEBIAN_CA_UPDATER to run isolated Debian/OpenSSL integration")
	}
	openssl, err := exec.LookPath("openssl")
	require.NoError(t, err)
	root := t.TempDir()
	local := filepath.Join(root, "local")
	certs := filepath.Join(root, "certs")
	system := filepath.Join(root, "system")
	for _, path := range []string{local, certs, system} {
		require.NoError(t, os.Mkdir(path, 0o755))
	}
	config := filepath.Join(root, "ca-certificates.conf")
	require.NoError(t, os.WriteFile(config, []byte("# Nonempty; do not rely on the updater's empty-config fresh fallback.\n"), 0o600))
	args := []string{"--certsconf", config, "--certsdir", system, "--localcertsdir", local,
		"--etccertsdir", certs, "--hooksdir", filepath.Join(root, "no-hooks")}
	first := generateTestCA(t, "hash-continuity-review")
	second := generateTestCA(t, "hash-continuity-review")
	operator := generateTestCA(t, "operator-certificate-review")
	operatorPath := filepath.Join(local, "operator-managed.crt")
	require.NoError(t, os.WriteFile(operatorPath, operator.certPEM, 0o644))
	bundle := append(append([]byte(nil), first.certPEM...), second.certPEM...)
	require.NoError(t, installMitmCAFiles(bundle, local))
	require.NoError(t, runCAUpdater(updater, args...))

	hashCommand := exec.Command(openssl, "x509", "-subject_hash", "-noout")
	hashCommand.Stdin = bytes.NewReader(first.certPEM)
	hashOutput, err := hashCommand.Output()
	require.NoError(t, err)
	zero := filepath.Join(certs, strings.TrimSpace(string(hashOutput))+".0")
	removedPath, err := filepath.EvalSymlinks(zero)
	require.NoError(t, err)
	removed, err := os.ReadFile(removedPath)
	require.NoError(t, err)
	retained := first
	if bytes.Equal(removed, first.certPEM) {
		retained = second
	} else {
		require.Equal(t, second.certPEM, removed)
	}
	parent, err := parseCertificatePEM(retained.certPEM)
	require.NoError(t, err)
	keyBlock, _ := pem.Decode(retained.keyPEM)
	parentKey, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	require.NoError(t, err)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "capath-consumer.example"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		AuthorityKeyId: parent.SubjectKeyId,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, parent, &leafKey.PublicKey, parentKey)
	require.NoError(t, err)
	retainedPath := filepath.Join(root, "retained-leaf.pem")
	require.NoError(t, os.WriteFile(retainedPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600))
	verify := func(path string) {
		t.Helper()
		out, err := exec.Command(openssl, "verify", "-no-CAfile", "-no-CAstore", "-CApath", certs, path).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	verify(retainedPath)
	verify(operatorPath)

	// Remove whichever actual certificate occupied hash.0, not an assumed order.
	require.NoError(t, installMitmCAFiles(retained.certPEM, local))
	require.NoError(t, runCAUpdater(updater, args...))
	verify(retainedPath)
	verify(operatorPath)
	operatorAfter, err := os.ReadFile(operatorPath)
	require.NoError(t, err)
	require.Equal(t, operator.certPEM, operatorAfter)
	_, err = os.Stat(zero)
	require.NoError(t, err, "retained subject hash indices must restart at zero")
}
