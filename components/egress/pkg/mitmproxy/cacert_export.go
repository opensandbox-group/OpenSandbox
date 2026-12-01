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
		// SyncRootCA can overwrite it, but bootstrap may read the stale copy first.
		log.Warnf("[mitmproxy] failed to remove stale exported CA at %s: %v", path, err)
	}
}

func SyncRootCA(confDirEnv, home string, signerCA []byte) error {
	return exportRootCA(confDirEnv, home, constants.OpenSandboxRootDir, signerCA, installMitmCAInSystemTrust)
}

// exportRootCA is the sidecar-only CA export path. Upstream TLS trust must
// consume the private source, never the workload-facing export.
func exportRootCA(confDirEnv, home, rootDir string, signerCA []byte, installTrust func([]byte) error) error {
	deadline := time.Now().Add(waitCACert)
	signer, err := parseSignerCertificate(signerCA)
	if err != nil {
		return err
	}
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
	// Read one verified private descriptor; never reopen its pathname.
	cert, err := readPrivateCACert(candidateCACertPaths(confDirEnv, home), exportRoot, deadline, (*os.Root).Open)
	if err != nil {
		return err
	}
	privateCA, _, err := parsePublicCertificateBundle(cert)
	if err != nil {
		return fmt.Errorf("parse private CA public certificate: %w", err)
	}
	if !bytes.Equal(privateCA.Raw, signer.Raw) {
		return fmt.Errorf("private CA does not match running mitmproxy signer")
	}
	dst := filepath.Join(rootDir, mitmCACertName)
	if err := writeCAFile(dst, cert); err != nil {
		return fmt.Errorf("copy mitm CA to %s: %w", dst, err)
	}
	log.Infof("[mitmproxy] copied root CA to %s", dst)

	if err := installTrust(cert); err != nil {
		return fmt.Errorf("install mitm CA into system trust store: %w", err)
	}
	return nil
}

func parseSignerCertificate(certPEM []byte) (*x509.Certificate, error) {
	cert, count, err := parsePublicCertificateBundle(certPEM)
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, fmt.Errorf("mitmproxy signer CA report must contain exactly one certificate")
	}
	if err := validateCACertificate(cert); err != nil {
		return nil, err
	}
	return cert, nil
}

func parsePublicCertificateBundle(certPEM []byte) (*x509.Certificate, int, error) {
	var first *x509.Certificate
	count := 0
	for remaining := bytes.TrimSpace(certPEM); len(remaining) > 0; {
		if !bytes.HasPrefix(remaining, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, 0, fmt.Errorf("CA bundle must contain only public certificates")
		}
		block, rest := pem.Decode(remaining)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, 0, fmt.Errorf("invalid public CA certificate bundle")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, 0, fmt.Errorf("parse public CA certificate: %w", err)
		}
		if first == nil {
			first = cert
		}
		count++
		remaining = bytes.TrimSpace(rest)
	}
	if first == nil {
		return nil, 0, fmt.Errorf("public CA certificate bundle is empty")
	}
	return first, count, nil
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
		return fmt.Errorf("copy CA to %s: %w", systemDst, err)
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
