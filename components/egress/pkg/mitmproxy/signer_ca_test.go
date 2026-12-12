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
	"context"
	"crypto/x509"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSignerCAReportRejectsInvalidFrames(t *testing.T) {
	for _, test := range []struct {
		name string
		size uint32
		body string
	}{
		{name: "empty", size: 0},
		{name: "oversized", size: MAX_CA_CERT_BYTES + 1},
		{name: "truncated", size: 5, body: "ab"},
		{name: "trailing", size: 2, body: "abc"},
	} {
		t.Run(test.name, func(t *testing.T) {
			report, writer, err := newSignerCAReport()
			require.NoError(t, err)
			t.Cleanup(report.close)
			t.Cleanup(func() { _ = writer.Close() })
			report.start()
			var header [4]byte
			binary.BigEndian.PutUint32(header[:], test.size)
			_, _ = writer.Write(header[:])
			_, _ = writer.Write([]byte(test.body))
			require.NoError(t, writer.Close())
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			cert, err := (&Running{signerCA: report}).SignerCA(ctx)
			require.Error(t, err)
			require.Nil(t, cert)
		})
	}
}

func TestSignerCAReportCancellationUnblocksReader(t *testing.T) {
	report, writer, err := newSignerCAReport()
	require.NoError(t, err)
	t.Cleanup(report.close)
	t.Cleanup(func() { _ = writer.Close() })
	report.start()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	cert, err := (&Running{signerCA: report}).SignerCA(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, cert)
	select {
	case <-report.ready:
	case <-time.After(time.Second):
		t.Fatal("cancelled signer handoff left its pipe reader blocked")
	}
}

func TestLoadedSignerReportCannotAuthorizeRotatedDiskCA(t *testing.T) {
	loaded := generateTestCA(t, "actual-child-ca")
	replacement := generateTestCA(t, "new-disk-ca")
	report, writer, err := newSignerCAReport()
	require.NoError(t, err)
	t.Cleanup(report.close)
	t.Cleanup(func() { _ = writer.Close() })
	report.start()
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(loaded.certPEM)))
	_, err = writer.Write(header[:])
	require.NoError(t, err)
	_, err = writer.Write(loaded.certPEM)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	signer, err := (&Running{signerCA: report}).SignerCA(ctx)
	require.NoError(t, err)
	confDir := t.TempDir()
	exportDir := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.WriteFile(filepath.Join(confDir, mitmCACertName), replacement.certPEM, 0o600))
	err = exportRootCA(confDir, "", exportDir, signer, func([]byte) error {
		t.Fatal("a newly selected disk CA must not replace the actual child signer")
		return nil
	})
	require.ErrorContains(t, err, "does not match running mitmproxy signer")
	_, err = os.Lstat(filepath.Join(exportDir, mitmCACertName))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestSignerCAReportIsRevalidatedAfterExpiry(t *testing.T) {
	start := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	ca := generateTestCAWith(t, "expiring-report", func(cert *x509.Certificate) {
		cert.NotBefore = start
		cert.NotAfter = start.Add(time.Hour)
	})
	report, writer, err := newSignerCAReport()
	require.NoError(t, err)
	t.Cleanup(report.close)
	t.Cleanup(func() { _ = writer.Close() })
	report.start()
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(ca.certPEM)))
	_, err = writer.Write(header[:])
	require.NoError(t, err)
	_, err = writer.Write(ca.certPEM)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	running := &Running{signerCA: report}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	checkTime := start.Add(time.Minute)
	clock := func() time.Time { return checkTime }
	current, err := running.signerCAAt(ctx, clock)
	require.NoError(t, err)
	cert, err := parseCertificatePEM(current)
	require.NoError(t, err)
	require.Equal(t, "expiring-report", cert.Subject.CommonName)

	checkTime = start.Add(time.Hour + time.Second)
	current, err = running.signerCAAt(ctx, clock)
	require.ErrorContains(t, err, "expired")
	require.Nil(t, current, "identical cached bytes must not bypass current validity checks")
}
