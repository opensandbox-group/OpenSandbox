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

	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/log"
)

const (
	mitmCACertName = "mitmproxy-ca-cert.pem"
	pollInterval   = 200 * time.Millisecond
	waitCACert     = 20 * time.Second
	maxCACertBytes = 64 << 10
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
	if size > maxCACertBytes {
		return nil, fmt.Errorf("canonical public CA bundle exceeds %d bytes", maxCACertBytes)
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

const mitmCARefreshMarker = ".refresh-required"
const mitmCAUpdateLockFile = ".opensandbox-mitmproxy-ca.lock"

func installMitmCAInSystemTrust(cert []byte) error {
	if _, err := exec.LookPath("update-ca-certificates"); err != nil {
		return fmt.Errorf("update-ca-certificates not found (install ca-certificates in the egress image): %w", err)
	}
	if err := updateMitmCATrust(cert, "/usr/local/share/ca-certificates", "/etc/ssl/certs/ca-certificates.crt", "update-ca-certificates"); err != nil {
		return err
	}
	log.Infof("[mitmproxy] egress container: mitm CA added to system trust (update-ca-certificates)")
	return nil
}

// Keep every source/index update pending until the updater succeeds. A marker
// left by an earlier attempt forces recovery; recording this attempt does not.
func updateMitmCATrust(canonical []byte, localTrustDir, bundlePath, updater string, args ...string) error {
	lockPath := filepath.Join(filepath.Dir(bundlePath), mitmCAUpdateLockFile)
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open CA update lock: %w", err)
	}
	// Close only: LOCK_UN would also unlock an orphan updater sharing this description.
	// Never unlink the stable lock file; another worker must open the same inode.
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return fmt.Errorf("acquire CA update lock: %w", err)
	}
	fresh, err := installMitmCAFiles(canonical, localTrustDir)
	if err != nil {
		return err
	}
	if err := runCAUpdater(updater, bundlePath, fresh, lock, args...); err != nil {
		return err
	}
	marker := filepath.Join(localTrustDir, "opensandbox-mitmproxy", mitmCARefreshMarker)
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear CA update completion marker: %w", err)
	}
	return nil
}

// Ordinary updates must not clear an existing CApath while the proxy is live.
// bundlePath must match the updater target; extra arguments isolate its
// store/configuration/hooks in integration tests without parsing external flags.
func runCAUpdater(tool, bundlePath string, fresh bool, lock *os.File, args ...string) error {
	// Bookworm appends to this fixed temporary file. SIGKILL bypasses its EXIT trap.
	// Remove the orphan itself (including a symlink), never the published CAfile.
	if err := os.Remove(bundlePath + ".new"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("prepare empty CA temporary bundle: %w", err)
	}
	if fresh {
		freshArgs := make([]string, len(args)+1)
		freshArgs[0] = "--fresh"
		copy(freshArgs[1:], args)
		args = freshArgs
	}
	cmd := exec.Command(tool, args...)
	// FD 3 retains the lock through worker death and any still-running updater children.
	cmd.ExtraFiles = []*os.File{lock}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("update-ca-certificates: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// canonical contains only PEM emitted from validated certificate DER above.
// Separate .crt files are required for OpenSSL's default CApath hash index.
// It records the current attempt before source mutation and returns whether
// an earlier incomplete attempt or a source removal requires fresh rebuilding.
func installMitmCAFiles(canonical []byte, localTrustDir string) (bool, error) {
	const begin = "-----BEGIN CERTIFICATE-----\n"
	const end = "-----END CERTIFICATE-----\n"
	const prefix = "opensandbox-mitmproxy-ca-"
	var storage [1][]byte
	certificates := storage[:0]
	for remaining := canonical; len(remaining) > 0; {
		if !bytes.HasPrefix(remaining, []byte(begin)) {
			return false, fmt.Errorf("system trust input is not a canonical certificate bundle")
		}
		last := bytes.Index(remaining, []byte(end))
		if last < 0 {
			return false, fmt.Errorf("system trust certificate is unterminated")
		}
		blockEnd := last + len(end)
		certificates = append(certificates, remaining[:blockEnd])
		remaining = remaining[blockEnd:]
	}
	if len(certificates) == 0 {
		return false, fmt.Errorf("system trust certificate bundle is empty")
	}
	ownedDir := filepath.Join(localTrustDir, "opensandbox-mitmproxy")
	if err := os.MkdirAll(ownedDir, 0o755); err != nil {
		return false, fmt.Errorf("mkdir %s: %w", ownedDir, err)
	}
	marker := filepath.Join(ownedDir, mitmCARefreshMarker)
	_, markerErr := os.Lstat(marker)
	needsFresh := markerErr == nil
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return false, markerErr
	}
	if !needsFresh {
		if err := os.WriteFile(marker, nil, 0644); err != nil {
			return false, fmt.Errorf("record unfinished CA update: %w", err)
		}
	}
	wanted := make(map[string]struct{}, len(certificates))
	for _, cert := range certificates {
		digest := sha256.Sum256(cert)
		name := fmt.Sprintf("%s%x.crt", prefix, digest)
		if _, exists := wanted[name]; exists {
			continue
		}
		if err := writeCAFile(filepath.Join(ownedDir, name), cert); err != nil {
			return false, fmt.Errorf("write system trust certificate: %w", err)
		}
		wanted[name] = struct{}{}
	}
	entries, err := os.ReadDir(ownedDir)
	if err != nil {
		return false, err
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
			needsFresh = true
			if err := os.Remove(filepath.Join(ownedDir, name)); err != nil {
				return false, fmt.Errorf("remove obsolete owned CA certificate: %w", err)
			}
		}
	}
	// Remove the previous single-file representation, not unrelated CA files.
	legacy := filepath.Join(localTrustDir, "opensandbox-mitmproxy-ca.crt")
	if _, err := os.Lstat(legacy); err == nil {
		needsFresh = true
		if err := os.Remove(legacy); err != nil {
			return false, fmt.Errorf("remove legacy owned CA certificate: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return needsFresh, nil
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
