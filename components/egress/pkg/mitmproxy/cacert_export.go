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
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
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

// PreparedRootCA owns an unpublished staged public bundle with installed trust.
// The caller must Close it after either publication or abandonment.
type PreparedRootCA struct {
	tmpPath string
	signer  *x509.Certificate
	dst     string
}

// PrepareRootCA validates the running signer's private source and installs trust
// without releasing workload bootstrap through the shared CA file.
func PrepareRootCA(confDirEnv, home string, signerCA []byte) (*PreparedRootCA, error) {
	return prepareRootCA(confDirEnv, home, constants.OpenSandboxRootDir, signerCA, installMitmCAInSystemTrust)
}

func prepareRootCA(confDirEnv, home, rootDir string, signerCA []byte, installTrust func([]byte) error) (*PreparedRootCA, error) {
	deadline := time.Now().Add(waitCACert)
	signer, err := parseSignerCertificate(signerCA)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", rootDir, err)
	}
	exportPath, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve shared CA export path: %w", err)
	}
	exportRoot, err := filepath.EvalSymlinks(exportPath)
	if err != nil {
		return nil, fmt.Errorf("resolve shared CA export directory: %w", err)
	}
	cert, err := readPrivateCACert(candidateCACertPaths(confDirEnv, home), exportRoot, deadline, (*os.Root).Open)
	if err != nil {
		return nil, err
	}
	certificates, err := parsePublicCertificateBundle(cert)
	if err != nil {
		return nil, fmt.Errorf("parse private CA public certificate: %w", err)
	}
	if !bytes.Equal(certificates[0].Raw, signer.Raw) {
		return nil, fmt.Errorf("private CA does not match running mitmproxy signer")
	}
	canonical, err := canonicalCertificateBundle(certificates)
	if err != nil {
		return nil, err
	}
	if err := installTrust(canonical); err != nil {
		return nil, fmt.Errorf("install mitm CA into system trust store: %w", err)
	}
	dst := filepath.Join(rootDir, mitmCACertName)
	tmpPath, err := stageCAFile(dst, canonical)
	if err != nil {
		return nil, fmt.Errorf("stage mitm CA for %s: %w", dst, err)
	}
	return &PreparedRootCA{tmpPath: tmpPath, signer: signer, dst: dst}, nil
}

// Publish commits only the final rename, so the caller can serialize it with
// child registration and exit recording. Certificate validity is rechecked.
func (prepared *PreparedRootCA) Publish() error {
	if prepared == nil || prepared.signer == nil || prepared.dst == "" || prepared.tmpPath == "" {
		return fmt.Errorf("mitm CA publication was not prepared")
	}
	if err := validateCACertificate(prepared.signer); err != nil {
		return err
	}
	if err := os.Rename(prepared.tmpPath, prepared.dst); err != nil {
		return fmt.Errorf("publish mitm CA to %s: %w", prepared.dst, err)
	}
	prepared.tmpPath = ""
	return nil
}

// Close removes an abandoned staged file. It is a no-op after publication.
func (prepared *PreparedRootCA) Close() error {
	if prepared == nil || prepared.tmpPath == "" {
		return nil
	}
	if err := os.Remove(prepared.tmpPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	prepared.tmpPath = ""
	return nil
}

func parseSignerCertificate(certPEM []byte) (*x509.Certificate, error) {
	return parseSignerCertificateAt(certPEM, time.Now())
}

func parseSignerCertificateAt(certPEM []byte, now time.Time) (*x509.Certificate, error) {
	certificates, err := parsePublicCertificateBundle(certPEM)
	if err != nil {
		return nil, err
	}
	if len(certificates) != 1 {
		return nil, fmt.Errorf("mitmproxy signer CA report must contain exactly one certificate")
	}
	cert := certificates[0]
	if err := validateCACertificateAt(cert, now); err != nil {
		return nil, err
	}
	return cert, nil
}

func parsePublicCertificateBundle(certPEM []byte) ([]*x509.Certificate, error) {
	const begin = "-----BEGIN CERTIFICATE-----"
	const end = "-----END CERTIFICATE-----"
	certificates := make([]*x509.Certificate, 0, 1)
	for remaining := bytes.TrimSpace(certPEM); len(remaining) > 0; {
		if !bytes.HasPrefix(remaining, []byte(begin)) {
			return nil, fmt.Errorf("CA bundle must contain only public certificates")
		}
		last := bytes.Index(remaining, []byte(end))
		if last < 0 {
			return nil, fmt.Errorf("unterminated public CA certificate")
		}
		blockEnd := last + len(end)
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
		if bytes.Contains(encoded[len(begin):], []byte("-----BEGIN")) {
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
		certificates = append(certificates, cert)
		remaining = bytes.TrimSpace(remaining[blockEnd:])
	}
	if len(certificates) == 0 {
		return nil, fmt.Errorf("public CA certificate bundle is empty")
	}
	return certificates, nil
}

func canonicalCertificateBundle(certificates []*x509.Certificate) ([]byte, error) {
	size := 0
	for _, cert := range certificates {
		encoded := base64.StdEncoding.EncodedLen(len(cert.Raw))
		size += len("-----BEGIN CERTIFICATE-----\n") + encoded + (encoded+63)/64 + len("-----END CERTIFICATE-----\n")
	}
	if size > maxSignerCABytes {
		return nil, fmt.Errorf("canonical public CA bundle exceeds %d bytes", maxSignerCABytes)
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
	if err := installMitmCAFiles(cert, "/usr/local/share/ca-certificates"); err != nil {
		return err
	}
	if err := runCAUpdater("update-ca-certificates"); err != nil {
		return err
	}
	log.Infof("[mitmproxy] egress container: mitm CA added to system trust (update-ca-certificates)")
	return nil
}

// --fresh rebuilds the derived index even for deletion-only local updates.
// Extra arguments let isolated integration tests redirect every store directory.
func runCAUpdater(tool string, args ...string) error {
	cmd := exec.Command(tool, "--fresh")
	cmd.Args = append(cmd.Args, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("update-ca-certificates: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// canonical contains only PEM emitted from validated certificate DER above.
// Separate .crt files are required for OpenSSL's default CApath hash index.
func installMitmCAFiles(canonical []byte, localTrustDir string) error {
	const begin = "-----BEGIN CERTIFICATE-----\n"
	const end = "-----END CERTIFICATE-----\n"
	const prefix = "opensandbox-mitmproxy-ca-"
	var storage [1][]byte
	certificates := storage[:0]
	for remaining := canonical; len(remaining) > 0; {
		if !bytes.HasPrefix(remaining, []byte(begin)) {
			return fmt.Errorf("system trust input is not a canonical certificate bundle")
		}
		last := bytes.Index(remaining, []byte(end))
		if last < 0 {
			return fmt.Errorf("system trust certificate is unterminated")
		}
		blockEnd := last + len(end)
		certificates = append(certificates, remaining[:blockEnd])
		remaining = remaining[blockEnd:]
	}
	if len(certificates) == 0 {
		return fmt.Errorf("system trust certificate bundle is empty")
	}
	ownedDir := filepath.Join(localTrustDir, "opensandbox-mitmproxy")
	if err := os.MkdirAll(ownedDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", ownedDir, err)
	}
	wanted := make(map[string]struct{}, len(certificates))
	for _, cert := range certificates {
		digest := sha256.Sum256(cert)
		name := fmt.Sprintf("%s%x.crt", prefix, digest)
		if _, exists := wanted[name]; exists {
			continue
		}
		if err := writeCAFile(filepath.Join(ownedDir, name), cert); err != nil {
			return fmt.Errorf("write system trust certificate: %w", err)
		}
		wanted[name] = struct{}{}
	}
	entries, err := os.ReadDir(ownedDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".crt") {
			continue
		}
		digest := name[len(prefix) : len(name)-len(".crt")]
		if len(digest) != sha256.Size*2 {
			continue
		}
		owned := true
		for _, digit := range digest {
			if !('0' <= digit && digit <= '9') && !('a' <= digit && digit <= 'f') {
				owned = false
				break
			}
		}
		if !owned {
			continue
		}
		if _, keep := wanted[name]; !keep {
			if err := os.Remove(filepath.Join(ownedDir, name)); err != nil {
				return fmt.Errorf("remove obsolete owned CA certificate: %w", err)
			}
		}
	}
	// Remove the previous single-file representation, not unrelated CA files.
	legacy := filepath.Join(localTrustDir, "opensandbox-mitmproxy-ca.crt")
	if err := os.Remove(legacy); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove legacy owned CA certificate: %w", err)
	}
	return nil
}

func writeCAFile(dst string, cert []byte) error {
	tmpPath, err := stageCAFile(dst, cert)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmpPath) }()
	return os.Rename(tmpPath, dst)
}

func stageCAFile(dst string, cert []byte) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+mitmCACertName+".tmp-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	staged := false
	defer func() {
		if !staged {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(cert); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	staged = true
	return tmpPath, nil
}
