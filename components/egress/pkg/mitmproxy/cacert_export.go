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

// Share one startup deadline across discovery, resolution and projected-volume churn.
func readPrivateCACert(candidates []string, exportRoot string, deadline time.Time, readFile func(string) ([]byte, error)) ([]byte, error) {
	lastErr := os.ErrNotExist
	for time.Now().Before(deadline) {
		for _, candidate := range candidates {
			info, err := os.Stat(candidate)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					lastErr = err
					continue
				}
				return nil, fmt.Errorf("stat mitm CA source: %w", err)
			}
			if info.IsDir() || info.Size() == 0 {
				continue
			}
			resolved, err := resolvePrivateCAPath(candidate, exportRoot)
			if err == nil {
				cert, readErr := readFile(resolved)
				if readErr == nil {
					return cert, nil
				}
				err = fmt.Errorf("read mitm CA source: %w", readErr)
			}
			if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			lastErr = err
			break
		}
		time.Sleep(min(pollInterval, time.Until(deadline)))
	}
	return nil, fmt.Errorf("mitmproxy CA not readable before startup deadline (tried: %v): %w", candidates, lastErr)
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

func SyncRootCA(confDirEnv, home string) error {
	return exportRootCA(confDirEnv, home, constants.OpenSandboxRootDir, installMitmCAInSystemTrust)
}

// exportRootCA is the sidecar-only CA export path. Upstream TLS trust must
// consume the private source, never the workload-facing export.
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
	// A successful read captures one snapshot for export and upstream trust.
	cert, err := readPrivateCACert(candidateCACertPaths(confDirEnv, home), exportRoot, deadline, os.ReadFile)
	if err != nil {
		return err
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

// Resolve in filesystem order, retaining the unvisited suffix across each link.
func resolvePrivateCAPath(path, exportRoot string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve mitm CA source path: %w", err)
	}
	rootEnd := len(filepath.VolumeName(path)) + 1
	resolved, remaining := path[:rootEnd], path[rootEnd:]
	links := 0
	for {
		for len(remaining) > 0 && os.IsPathSeparator(remaining[0]) {
			remaining = remaining[1:]
		}
		if remaining == "" {
			return resolved, nil
		}
		end := 0
		for end < len(remaining) && !os.IsPathSeparator(remaining[end]) {
			end++
		}
		component := remaining[:end]
		remaining = remaining[end:]
		switch component {
		case ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, component)
		rel, err := filepath.Rel(exportRoot, next)
		if err != nil {
			return "", fmt.Errorf("compare mitm CA source with shared export directory: %w", err)
		}
		if filepath.IsLocal(rel) {
			return "", fmt.Errorf("refusing to install shared CA source into system trust")
		}
		info, err := os.Lstat(next)
		if err != nil {
			return "", fmt.Errorf("inspect mitm CA source path: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			links++
			if links > 255 {
				return "", fmt.Errorf("too many mitm CA source symlinks")
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", fmt.Errorf("read mitm CA source symlink: %w", err)
			}
			if filepath.IsAbs(target) {
				rootEnd = len(filepath.VolumeName(target)) + 1
				resolved = target[:rootEnd]
				target = target[rootEnd:]
			} else if filepath.VolumeName(target) != "" {
				return "", fmt.Errorf("drive-relative mitm CA source symlink is unsupported")
			}
			remaining = target + remaining
			continue
		}
		if remaining != "" && !info.IsDir() {
			return "", fmt.Errorf("mitm CA source component is not a directory: %s", next)
		}
		resolved = next
	}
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
