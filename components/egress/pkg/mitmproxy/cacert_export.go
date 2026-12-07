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
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	// MAX_CA_CERT_BYTES bounds private input, signer reports and canonical public output.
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

// PreparedRootCA owns an unpublished staged public bundle with installed trust.
// The caller must Close it after either publication or abandonment.
type PreparedRootCA struct {
	tmpPath string
	signer  *x509.Certificate
	dst     string
}

// PrepareRootCA validates the running signer's private source and installs trust
// without releasing workload bootstrap through the shared CA file.
func PrepareRootCA(ctx context.Context, confDirEnv, home string, signerCA []byte) (*PreparedRootCA, error) {
	return prepareRootCA(confDirEnv, home, constants.OpenSandboxRootDir, signerCA, func(cert []byte) error {
		return installMitmCAInSystemTrust(ctx, cert)
	})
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
	if err := validateCACertificateAt(prepared.signer, time.Now(), false); err != nil {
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
	if err := validateCACertificateAt(cert, now, false); err != nil {
		return nil, err
	}
	return cert, nil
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

// MITM_CA_REFRESH_MARKER records an unfinished managed trust update.
const MITM_CA_REFRESH_MARKER = ".refresh-required"

// MITM_CA_UPDATE_LOCK_FILE names the persistent update coordination inode.
const MITM_CA_UPDATE_LOCK_FILE = ".opensandbox-mitmproxy-ca.lock"

// MITM_CA_FILE_PREFIX identifies content-addressed managed certificate sources.
const MITM_CA_FILE_PREFIX = "opensandbox-mitmproxy-ca-"

var managedCAStem = regexp.MustCompile(`^` + MITM_CA_FILE_PREFIX + `[0-9a-f]{64}$`)

// Source locations used to reserve names even when the CApath index is missing.
type caTrustSources struct {
	localDir, systemDir, configPath string
}

func installMitmCAInSystemTrust(ctx context.Context, cert []byte) error {
	if _, err := exec.LookPath("update-ca-certificates"); err != nil {
		return fmt.Errorf("update-ca-certificates not found (install ca-certificates in the egress image): %w", err)
	}
	sources := caTrustSources{localDir: "/usr/local/share/ca-certificates", systemDir: "/usr/share/ca-certificates", configPath: "/etc/ca-certificates.conf"}
	if err := updateMitmCATrust(ctx, cert, sources, "/etc/ssl/certs/ca-certificates.crt", "update-ca-certificates"); err != nil {
		return err
	}
	log.Infof("[mitmproxy] egress container: mitm CA added to system trust (update-ca-certificates)")
	return nil
}

func lockCAUpdate(ctx context.Context, lock *os.File) error {
	var retry *time.Ticker
	for {
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
			return ctx.Err() // Cancellation may have raced with acquisition; no source has changed.
		} else if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		if retry == nil {
			retry = time.NewTicker(pollInterval)
			defer retry.Stop()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-retry.C:
		}
	}
}

// Keep every source/index update pending until the updater succeeds. A marker
// left by an earlier attempt forces recovery; recording this attempt does not.
func updateMitmCATrust(ctx context.Context, canonical []byte, sources caTrustSources, bundlePath, updater string, args ...string) error {
	lockPath := filepath.Join(filepath.Dir(bundlePath), MITM_CA_UPDATE_LOCK_FILE)
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open CA update lock: %w", err)
	}
	// Close only: LOCK_UN would also unlock an orphan updater sharing this description.
	// Never unlink the stable lock file; another worker must open the same inode.
	defer func() {
		if err := lock.Close(); err != nil {
			log.Warnf("[mitmproxy] close CA update lock: %v", err)
		}
	}()
	if err := lockCAUpdate(ctx, lock); err != nil {
		return fmt.Errorf("acquire CA update lock: %w", err)
	}
	fresh, err := installMitmCAFiles(canonical, sources)
	if err != nil {
		return err
	}
	if err := runCAUpdater(updater, bundlePath, fresh, lock, args...); err != nil {
		return err
	}
	marker := filepath.Join(sources.localDir, "opensandbox-mitmproxy", MITM_CA_REFRESH_MARKER)
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear CA update completion marker: %w", err)
	}
	return nil
}

// Ordinary updates must not clear an existing CApath while the proxy is live.
// sources and bundlePath must match the updater targets; extra arguments isolate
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
func installMitmCAFiles(canonical []byte, sources caTrustSources) (bool, error) {
	localTrustDir := sources.localDir
	ownedDir := filepath.Join(localTrustDir, "opensandbox-mitmproxy")
	if err := os.MkdirAll(ownedDir, 0o755); err != nil {
		return false, fmt.Errorf("mkdir %s: %w", ownedDir, err)
	}
	owned, err := os.Lstat(ownedDir)
	if err != nil {
		return false, err
	}
	if !owned.IsDir() {
		return false, fmt.Errorf("managed CA source path must be a real directory: %s", ownedDir)
	}
	registered, err := registeredCANames(sources, owned, os.Stat)
	if err != nil {
		return false, err
	}
	const END = "-----END CERTIFICATE-----\n"
	wanted := make(map[string][]byte, 1)
	for remaining := canonical; len(remaining) > 0; {
		blockEnd := bytes.Index(remaining, []byte(END)) + len(END)
		cert := remaining[:blockEnd]
		digest := sha256.Sum256(cert)
		for {
			name := fmt.Sprintf("%s%x.crt", MITM_CA_FILE_PREFIX, digest)
			if _, used := registered[strings.TrimSuffix(name, ".crt")]; !used {
				wanted[name] = cert
				break
			}
			digest = sha256.Sum256(digest[:])
		}
		remaining = remaining[blockEnd:]
	}
	marker := filepath.Join(ownedDir, MITM_CA_REFRESH_MARKER)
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
	if err := os.Chmod(ownedDir, 0755); err != nil {
		return false, fmt.Errorf("make managed CA source directory traversable: %w", err)
	}
	for name, cert := range wanted {
		if err := writeCAFile(filepath.Join(ownedDir, name), cert); err != nil {
			return false, fmt.Errorf("write system trust certificate: %w", err)
		}
	}
	entries, err := os.ReadDir(ownedDir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		stem, crt := strings.CutSuffix(name, ".crt")
		if entry.IsDir() || !crt || !managedCAStem.MatchString(stem) {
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

// The updater flattens source basenames into CApath links, even across directories.
func registeredCANames(sources caTrustSources, owned os.FileInfo, statSource func(string) (os.FileInfo, error)) (map[string]struct{}, error) {
	names := make(map[string]struct{})
	missingEntry := func(err error) bool { return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) }
	var sourceVanished bool
	// A nil ancestor stack inspects one configured entry; a non-nil stack walks the local tree.
	var scan func(string, bool, []os.FileInfo) error
	scan = func(path string, resolve bool, parents []os.FileInfo) error {
		info, err := statSource(path)
		switch {
		case resolve && err != nil && len(parents) > 0 && missingEntry(err):
			if entry, e := os.Lstat(path); e != nil || entry.Mode()&os.ModeSymlink != 0 {
				return e // Skip a still-present broken link, not a missing listed entry.
			}
			return err // The listed link was replaced.
		case resolve && err != nil && (missingEntry(err) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENAMETOOLONG)):
			return nil // Unresolvable; not a certificate source.
		case err != nil:
			return err
		case info.Mode().IsRegular():
			dir, name := filepath.Split(path)
			stem, crt := strings.CutSuffix(name, ".crt")
			if !managedCAStem.MatchString(stem) || parents != nil && !crt {
				return nil
			}
			var parent os.FileInfo
			if len(parents) > 0 {
				parent = parents[len(parents)-1]
			} else if crt {
				parent, err = os.Stat(dir)
			}
			if err != nil || crt && os.SameFile(parent, owned) {
				return err
			}
			if resolve {
				target, err := filepath.EvalSymlinks(path)
				if err != nil {
					return err
				}
				if dir, leaf := filepath.Split(target); target != path && leaf == stem+".crt" {
					parent, err := os.Stat(dir)
					if err != nil || os.SameFile(parent, owned) {
						return err // A view of the same entry is not an independent registration.
					}
				}
			}
			names[stem] = struct{}{}
		case parents != nil && info.IsDir() && !slices.ContainsFunc(parents, func(parent os.FileInfo) bool { return os.SameFile(parent, info) }):
			entries, err := os.ReadDir(path)
			if err != nil {
				return err
			}
			parents = append(parents, info)
			for _, entry := range entries {
				if err := scan(filepath.Join(path, entry.Name()), entry.Type()&os.ModeSymlink != 0, parents); err != nil {
					sourceVanished = missingEntry(err)
					return err
				}
			}
		}
		return nil
	}
	collect := func() (map[string]struct{}, error) {
		if err := scan(sources.localDir, false, []os.FileInfo{}); err != nil {
			return nil, fmt.Errorf("enumerate local CA sources: %w", err)
		}
		if sources.configPath == "" {
			return names, nil
		}
		config, err := os.ReadFile(sources.configPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read CA source configuration: %w", err)
		}
		// Bookworm updaters use either read -r or read. Only escapes can change the names.
		for _, flags := range [][]string{{"-r"}, nil} {
			if flags == nil && bytes.IndexByte(config, '\\') < 0 {
				break
			}
			cmd := exec.Command("/bin/bash", "-o", "pipefail", "-c", `sed -e '/^$/d' -e '/^#/d' -e '/^!/d' | while read "${@:2}" crt; do
  printf '%s/%s\0' "$1" "$crt"
done`, "ca-sources", sources.systemDir)
			cmd.Args = append(cmd.Args, flags...)
			cmd.Stdin = bytes.NewReader(config)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				return nil, fmt.Errorf("enumerate configured CA sources: %w: %s", err, strings.TrimSpace(stderr.String()))
			}
			for len(out) > 0 {
				var path []byte
				path, out, _ = bytes.Cut(out, []byte{0})
				if err := scan(string(path), true, nil); err != nil {
					sourceVanished = missingEntry(err)
					return nil, fmt.Errorf("enumerate configured CA sources: %w", err)
				}
			}
		}
		return names, nil
	}
	if result, err := collect(); !sourceVanished {
		return result, err
	}
	clear(names) // Re-read both sources of names, not just the entry that disappeared.
	return collect()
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
