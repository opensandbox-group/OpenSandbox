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
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

const (
	mitmCACertName = "mitmproxy-ca-cert.pem"
	pollInterval   = 200 * time.Millisecond
	waitCACert     = 20 * time.Second
	// MAX_CA_CERT_BYTES bounds private input and canonical public output.
	MAX_CA_CERT_BYTES = 64 << 10
)

// candidateCACertPaths: mitm may place mitmproxy-ca-cert.pem in confdir, .mitmproxy under confdir, or home.
func candidateCACertPaths(confDirEnv, home string) []string {
	confDirEnv = strings.TrimSpace(confDirEnv)
	var out []string
	if confDirEnv != "" {
		out = append(out,
			filepath.Join(confDirEnv, mitmCACertName),
			filepath.Join(confDirEnv, ".mitmproxy", mitmCACertName),
		)
	}
	out = append(out, filepath.Join(home, ".mitmproxy", mitmCACertName))
	return out
}

// PurgeStaleExportedCA must run before sidecar bootstrap can install a previous generation's CA; Fast Sandbox uses a pinned template CA instead.
func PurgeStaleExportedCA() {
	if !constants.IsTruthy(os.Getenv(constants.EnvMitmproxyTransparent)) {
		return
	}
	purgeStaleExportedCAFrom(constants.OpenSandboxRootDir)
}

func purgeStaleExportedCAFrom(rootDir string) {
	path := filepath.Join(rootDir, mitmCACertName)
	err := os.Remove(path)
	switch {
	case err == nil:
		log.Warnf("[mitmproxy] removed stale exported CA at %s (previous egress generation left it behind; see upstream issue #1370)", path)
	case os.IsNotExist(err):
	default:
		// A later publication can overwrite it, but bootstrap may read it first.
		log.Warnf("[mitmproxy] failed to remove stale exported CA at %s: %v", path, err)
	}
}

func SyncRootCA(confDirEnv, home string) error {
	return exportRootCA(confDirEnv, home, constants.OpenSandboxRootDir, installMitmCAInSystemTrust)
}

func exportRootCA(confDirEnv, home, rootDir string, installTrust func([]byte) error) error {
	deadline := time.Now().Add(waitCACert)
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", rootDir, err)
	}
	exportPath, err := filepath.Abs(rootDir)
	if err != nil {
		return fmt.Errorf("resolve shared CA export path: %w", err)
	}
	exportRoot, err := filepath.EvalSymlinks(exportPath)
	if err != nil {
		return fmt.Errorf("resolve shared CA export directory: %w", err)
	}
	cert, err := readPrivateCACert(candidateCACertPaths(confDirEnv, home), exportRoot, deadline, (*os.Root).Open)
	if err != nil {
		return err
	}
	certificates, err := parsePublicCertificateBundle(cert)
	if err != nil {
		return fmt.Errorf("parse private CA public certificate: %w", err)
	}
	canonical, err := canonicalCertificateBundle(certificates)
	if err != nil {
		return err
	}
	if err := installTrust(canonical); err != nil {
		return fmt.Errorf("install mitm CA into system trust store: %w", err)
	}
	dst := filepath.Join(rootDir, mitmCACertName)
	if err := writeCAFile(dst, canonical); err != nil {
		return fmt.Errorf("publish mitm CA to %s: %w", dst, err)
	}
	return nil
}

func parsePublicCertificateBundle(certPEM []byte) ([]*x509.Certificate, error) {
	const BEGIN = "-----BEGIN CERTIFICATE-----"
	const END = "-----END CERTIFICATE-----"
	certificates := make([]*x509.Certificate, 0, 1)
	for remaining := bytes.TrimSpace(certPEM); len(remaining) > 0; {
		if !bytes.HasPrefix(remaining, []byte(BEGIN)) {
			return nil, fmt.Errorf("CA bundle must contain only public certificates")
		}
		last := bytes.Index(remaining, []byte(END))
		if last < 0 {
			return nil, fmt.Errorf("unterminated public CA certificate")
		}
		blockEnd := last + len(END)
		// Preserve the original footer line boundary before pem.Decode sees
		// the isolated block as EOF.
		trailer := remaining[blockEnd:]
		if newline := bytes.IndexByte(trailer, '\n'); newline >= 0 {
			trailer = trailer[:newline]
		}
		if len(bytes.Trim(trailer, " \t\r")) != 0 {
			return nil, fmt.Errorf("public CA certificate footer must end its line")
		}
		encoded := remaining[:blockEnd]
		// pem.Decode searches ahead on malformed input. Do not let it skip a
		// broken first block and accept a later certificate instead.
		if bytes.Contains(encoded[len(BEGIN):], []byte("-----BEGIN")) {
			return nil, fmt.Errorf("nested or skipped public CA certificate content")
		}
		block, rest := pem.Decode(encoded)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
			return nil, fmt.Errorf("invalid public CA certificate block or PEM headers")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse public CA certificate: %w", err)
		}
		if !certificateSequenceExhausted(cert) {
			return nil, fmt.Errorf("invalid public CA certificate: expected exactly three fields in the Certificate sequence")
		}
		if !tbsCertificateSequenceExhausted(cert) {
			return nil, fmt.Errorf("invalid public CA certificate: unexpected fields in the TBSCertificate sequence")
		}
		certificates = append(certificates, cert)
		remaining = bytes.TrimSpace(remaining[blockEnd:])
	}
	if len(certificates) == 0 {
		return nil, fmt.Errorf("public CA certificate bundle is empty")
	}
	return certificates, nil
}

// ParseCertificate checks the three fields in RFC 5280 §4.1, but cert.Raw can
// include unread bytes after signatureValue inside the outer SEQUENCE.
func certificateSequenceExhausted(cert *x509.Certificate) bool {
	var field asn1.RawValue
	_, err := asn1.Unmarshal(cert.Raw, &field)
	remaining := field.Bytes
	for i := 0; i < 3 && err == nil; i++ {
		remaining, err = asn1.Unmarshal(remaining, &field)
	}
	return err == nil && len(remaining) == 0
}

// ParseCertificate already validates the required fields. Check that only the
// version-appropriate optional fields remain after subjectPublicKeyInfo.
func tbsCertificateSequenceExhausted(cert *x509.Certificate) bool {
	var field asn1.RawValue
	if _, err := asn1.Unmarshal(cert.RawTBSCertificate, &field); err != nil {
		return false
	}
	remaining := field.Bytes
	// Skip serialNumber through subjectPublicKeyInfo and the optional [0] EXPLICIT version.
	fieldCount := 6
	if len(remaining) > 0 && remaining[0] == 0xa0 {
		fieldCount++
	}
	for range fieldCount {
		var err error
		if remaining, err = asn1.Unmarshal(remaining, &field); err != nil {
			return false
		}
	}

	// Unique IDs ([1], [2]) are allowed in v2 and v3; extensions ([3])
	// are allowed only in v3. Each may occur at most once, in tag order.
	lastTag := 0
	for len(remaining) > 0 {
		var err error
		remaining, err = asn1.Unmarshal(remaining, &field)
		if err != nil || cert.Version == 1 || field.Class != asn1.ClassContextSpecific ||
			field.Tag <= lastTag || field.Tag > cert.Version || field.IsCompound != (field.Tag == 3) {
			return false
		}
		lastTag = field.Tag
	}
	return true
}

func canonicalCertificateBundle(certificates []*x509.Certificate) ([]byte, error) {
	size := 0
	for _, cert := range certificates {
		encoded := base64.StdEncoding.EncodedLen(len(cert.Raw))
		size += len("-----BEGIN CERTIFICATE-----\n") + encoded + (encoded+63)/64 + len("-----END CERTIFICATE-----\n")
	}
	if size > MAX_CA_CERT_BYTES {
		return nil, fmt.Errorf("canonical public CA bundle exceeds %d bytes", MAX_CA_CERT_BYTES)
	}
	var output bytes.Buffer
	output.Grow(size)
	for _, cert := range certificates {
		if err := pem.Encode(&output, &pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}); err != nil {
			return nil, err
		}
	}
	return output.Bytes(), nil
}

func installMitmCAInSystemTrust(cert []byte) error {
	if _, err := exec.LookPath("update-ca-certificates"); err != nil {
		return fmt.Errorf("update-ca-certificates not found (install ca-certificates in the egress image): %w", err)
	}
	dir := "/usr/local/share/ca-certificates"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	systemDst := filepath.Join(dir, "opensandbox-mitmproxy-ca.crt")
	if err := writeCAFile(systemDst, cert); err != nil {
		return fmt.Errorf("write CA to %s: %w", systemDst, err)
	}
	out, err := exec.Command("update-ca-certificates").CombinedOutput()
	if err != nil {
		return fmt.Errorf("update-ca-certificates: %w: %s", err, strings.TrimSpace(string(out)))
	}
	log.Infof("[mitmproxy] egress container: mitm CA added to system trust (update-ca-certificates)")
	return nil
}

func writeCAFile(dst string, cert []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+mitmCACertName+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmp.Write(cert); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}
