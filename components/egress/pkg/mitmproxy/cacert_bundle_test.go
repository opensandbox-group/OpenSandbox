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
	"encoding/asn1"
	"encoding/base64"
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
	var fields []asn1.RawValue
	_, err = asn1.Unmarshal(certificate.Raw, &fields)
	require.NoError(t, err)
	extra, err := asn1.Marshal(append(fields, asn1.NullRawValue))
	require.NoError(t, err)
	extraPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: extra})
	for _, test := range []struct {
		name string
		data []byte
	}{
		{name: "unclosed-prefix", data: append([]byte("-----BEGIN CERTIFICATE-----\nDO-NOT-EXPORT\n"), ca.certPEM...)},
		{name: "invalid-first-block", data: append([]byte("-----BEGIN CERTIFICATE-----\nDO-NOT-EXPORT\n-----END CERTIFICATE-----\n"), ca.certPEM...)},
		{name: "PEM-headers", data: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Headers: map[string]string{"Comment": "DO-NOT-EXPORT"}, Bytes: certificate.Raw})},
		{name: "extra-DER-field-in-second-certificate", data: bytes.Join([][]byte{ca.certPEM, extraPEM}, nil)},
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

func TestExportRootCARejectsTrailingTBSCertificateField(t *testing.T) {
	ca := generateTestCA(t, "private-ca")
	certificate, err := parseCertificatePEM(ca.certPEM)
	require.NoError(t, err)
	var outer, tbs []asn1.RawValue
	_, err = asn1.Unmarshal(certificate.Raw, &outer)
	require.NoError(t, err)
	_, err = asn1.Unmarshal(certificate.RawTBSCertificate, &tbs)
	require.NoError(t, err)
	outer[0].FullBytes, err = asn1.Marshal(append(tbs, asn1.NullRawValue))
	require.NoError(t, err)
	der, err := asn1.Marshal(outer)
	require.NoError(t, err)
	invalid := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	confDir, exportDir := t.TempDir(), t.TempDir()
	dst := filepath.Join(exportDir, mitmCACertName)
	require.NoError(t, os.WriteFile(dst, ca.certPEM, 0o600))
	before, err := os.Stat(dst)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), bytes.Join([][]byte{ca.certPEM, invalid}, nil), 0o600))
	var installs int
	err = exportRootCA(confDir, "", exportDir, ca.certPEM, func([]byte) error {
		installs++
		return nil
	})
	require.Zero(t, installs, "an invalid certificate must prevent installation of the entire bundle")
	require.ErrorContains(t, err, "TBSCertificate sequence")
	require.Equal(t, ca.certPEM, readCAFixture(t, dst))
	after, err := os.Stat(dst)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "the previous export must not be replaced")
}

func TestExportRootCAEmitsCanonicalDERBundle(t *testing.T) {
	first := generateTestCA(t, "first-public-ca")
	second := generateTestCA(t, "second-public-ca")
	canonical := append(append([]byte(nil), first.certPEM...), second.certPEM...)
	input := append([]byte("\r\n\t"), bytes.ReplaceAll(canonical, []byte("\n"), []byte("\r\n"))...)
	input = append(input, []byte(" \t\r\n")...)
	for _, source := range [][]byte{canonical, input} {
		confDir, exportDir := t.TempDir(), filepath.Join(t.TempDir(), "shared")
		require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), source, 0o600))
		var installed []byte
		require.NoError(t, exportRootCA(confDir, "", exportDir, first.certPEM, func(cert []byte) error {
			installed = cert
			return nil
		}))
		require.Equal(t, canonical, readCAFixture(t, filepath.Join(exportDir, mitmCACertName)), "export the full validated chain in its original order")
		require.Equal(t, canonical, installed)
	}
}

func TestExportRootCABundleSizeLimits(t *testing.T) {
	const LIMIT = 64 << 10 // The documented bound on both input and canonical output.
	cert := generateTestCA(t, "size-limit").certPEM
	atLimit := append(bytes.Repeat([]byte(" "), LIMIT-len(cert)), cert...)

	// Unwrapped base64 fits more certificates on disk than canonical PEM can publish.
	parsed, err := parseCertificatePEM(cert)
	require.NoError(t, err)
	compact := []byte("-----BEGIN CERTIFICATE-----\n" + base64.StdEncoding.EncodeToString(parsed.Raw) + "\n-----END CERTIFICATE-----\n")
	expandsOverLimit := bytes.Repeat(compact, LIMIT/len(cert)+1)
	require.LessOrEqual(t, len(expandsOverLimit), LIMIT)

	for _, tc := range []struct {
		name    string
		input   []byte
		wantErr string
	}{
		{"input-at-limit", atLimit, ""},
		{"input-over-limit", append(atLimit, '\n'), "certificate size is invalid"},
		{"canonical-over-limit", expandsOverLimit, "canonical public CA bundle exceeds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			confDir, exportDir := t.TempDir(), t.TempDir()
			dst := filepath.Join(exportDir, mitmCACertName)
			previous := []byte("previous public export")
			require.NoError(t, os.WriteFile(dst, previous, 0600))
			require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), tc.input, 0600))
			var installed []byte
			err := exportRootCA(confDir, "", exportDir, cert, func(snapshot []byte) error {
				if tc.wantErr != "" {
					t.Fatal("oversized bundle reached trust installation")
				}
				installed = snapshot
				return nil
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Equal(t, previous, readCAFixture(t, dst))
				return
			}
			require.NoError(t, err)
			require.Equal(t, cert, installed)
			require.Equal(t, cert, readCAFixture(t, dst))
		})
	}
}
