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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Opt in with a trusted Debian updater; every store/config/hook path is private.
func TestMitmCApathSurvivesDeletionOnlySameSubjectUpdate(t *testing.T) {
	s := newCApathTestStore(t)
	first, second, operator := generateTestCA(t, "hash-continuity-review"), generateTestCA(t, "hash-continuity-review"), generateTestCA(t, "operator-certificate-review")
	operatorPath := filepath.Join(s.local, "operator-managed.crt")
	require.NoError(t, os.WriteFile(operatorPath, operator.certPEM, 0644))
	operatorLeaf := caPathTestLeaf(t, operator.certPEM, operator.keyPEM)
	bundle := append(append([]byte(nil), first.certPEM...), second.certPEM...)
	require.NoError(t, updateMitmCATrust(bundle, s.sources(), s.bundlePath, s.updater, s.args...))
	hash := exec.Command(s.openssl, "x509", "-subject_hash", "-noout")
	hash.Stdin = bytes.NewReader(first.certPEM)
	output, err := hash.Output()
	require.NoError(t, err)
	zero := filepath.Join(s.certs, strings.TrimSpace(string(output))+".0")
	removedPath, err := filepath.EvalSymlinks(zero)
	require.NoError(t, err)
	removed, err := os.ReadFile(removedPath)
	require.NoError(t, err)
	retained := first
	revoked := second
	if bytes.Equal(removed, first.certPEM) {
		retained = second
		revoked = first
	} else {
		require.Equal(t, second.certPEM, removed)
	}
	leaf := caPathTestLeaf(t, retained.certPEM, retained.keyPEM)
	revokedLeaf := caPathTestLeaf(t, revoked.certPEM, revoked.keyPEM)
	s.verify(t, revokedLeaf)
	s.verify(t, leaf)
	s.verify(t, operatorLeaf)
	// Remove whichever certificate actually occupied hash.0, not an assumed order.
	require.NoError(t, updateMitmCATrust(retained.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
	s.rejectLeaf(t, revokedLeaf)
	s.verify(t, leaf)
	s.verify(t, operatorLeaf)
	after, err := os.ReadFile(operatorPath)
	require.NoError(t, err)
	require.Equal(t, operator.certPEM, after)
	_, err = os.Stat(zero)
	require.NoError(t, err, "retained subject hash indices must restart at zero")
}
