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
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExportRootCARejectsSkippedOrHeaderContent(t *testing.T) {
	ca := generateTestCA(t, "strict-source-ca")
	certificate, err := parseCertificatePEM(ca.certPEM)
	require.NoError(t, err)
	for _, test := range []struct {
		name string
		data []byte
	}{
		{name: "unclosed-prefix", data: append([]byte("-----BEGIN CERTIFICATE-----\nDO-NOT-EXPORT\n"), ca.certPEM...)},
		{name: "invalid-first-block", data: append([]byte("-----BEGIN CERTIFICATE-----\nDO-NOT-EXPORT\n-----END CERTIFICATE-----\n"), ca.certPEM...)},
		{name: "PEM-headers", data: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Headers: map[string]string{"Comment": "DO-NOT-EXPORT"}, Bytes: certificate.Raw})},
		{name: "same-line-boundaries", data: append(append([]byte(nil), bytes.TrimSpace(ca.certPEM)...), ca.certPEM...)},
	} {
		t.Run(test.name, func(t *testing.T) {
			confDir := t.TempDir()
			exportDir := filepath.Join(t.TempDir(), "shared")
			require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), test.data, 0o600))
			err := exportRootCA(confDir, "", exportDir, ca.certPEM, func([]byte) error {
				t.Fatal("unvalidated content must not reach trust installation")
				return nil
			})
			require.Error(t, err)
			_, err = os.Lstat(filepath.Join(exportDir, mitmCACertName))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestExportRootCAEmitsCanonicalDERBundle(t *testing.T) {
	first := generateTestCA(t, "first-public-ca")
	second := generateTestCA(t, "second-public-ca")
	canonical := append(append([]byte(nil), first.certPEM...), second.certPEM...)
	input := append([]byte("\r\n\t"), bytes.ReplaceAll(canonical, []byte("\n"), []byte("\r\n"))...)
	input = append(input, []byte(" \t\r\n")...)
	confDir := t.TempDir()
	exportDir := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), input, 0o600))
	var installed []byte
	require.NoError(t, exportRootCA(confDir, "", exportDir, first.certPEM, func(cert []byte) error {
		installed = cert
		return nil
	}))
	exported, err := os.ReadFile(filepath.Join(exportDir, mitmCACertName))
	require.NoError(t, err)
	require.Equal(t, canonical, exported, "only re-encoded validated DER, in original certificate order, is public")
	require.Equal(t, canonical, installed)
}
