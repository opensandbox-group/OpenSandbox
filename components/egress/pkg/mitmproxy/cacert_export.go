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

func waitMitmCACertPath(confDirEnv, home string) (string, error) {
	cands := candidateCACertPaths(confDirEnv, home)
	deadline := time.Now().Add(waitCACert)
	for time.Now().Before(deadline) {
		for _, p := range cands {
			st, err := os.Stat(p)
			if err == nil && !st.IsDir() && st.Size() > 0 {
				return p, nil
			}
		}
		time.Sleep(pollInterval)
	}
	return "", fmt.Errorf("mitmproxy CA not found after %v (tried: %v)", waitCACert, cands)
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
	src, err := waitMitmCACertPath(confDirEnv, home)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", rootDir, err)
	}
	sourcePath, err := filepath.Abs(src)
	if err != nil {
		return fmt.Errorf("resolve mitm CA source path: %w", err)
	}
	exportPath, err := filepath.Abs(rootDir)
	if err != nil {
		return fmt.Errorf("resolve shared CA export path: %w", err)
	}
	exportRoot, err := filepath.EvalSymlinks(exportPath)
	if err != nil {
		return fmt.Errorf("resolve shared CA export directory: %w", err)
	}
	if err := rejectSharedCAPath(sourcePath, exportRoot, 0); err != nil {
		return err
	}
	src, err = filepath.EvalSymlinks(sourcePath)
	if err != nil {
		return fmt.Errorf("resolve mitm CA source: %w", err)
	}
	rel, err := filepath.Rel(exportRoot, src)
	if err != nil {
		return fmt.Errorf("compare mitm CA source with shared export directory: %w", err)
	}
	if filepath.IsLocal(rel) {
		return fmt.Errorf("refusing to install shared CA source into system trust")
	}

	// Capture once so rotation cannot split the client export and upstream trust.
	cert, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read mitm CA source: %w", err)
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

// Check every selecting directory and symlink hop before resolving the final file.
// EvalSymlinks alone loses shared selectors that point back to a private target.
func rejectSharedCAPath(path, exportRoot string, links int) error {
	if links > 255 {
		return fmt.Errorf("too many mitm CA source symlinks")
	}
	for {
		rel, err := filepath.Rel(exportRoot, path)
		if err != nil {
			return fmt.Errorf("compare mitm CA source with shared export directory: %w", err)
		}
		if filepath.IsLocal(rel) {
			return fmt.Errorf("refusing to install shared CA source into system trust")
		}
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect mitm CA source path: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("read mitm CA source symlink: %w", err)
			}
			if !filepath.IsAbs(target) {
				parent, _ := filepath.Split(path)
				target = parent + target
			}
			if err := rejectSharedCAPath(target, exportRoot, links+1); err != nil {
				return err
			}
		}
		// Split, unlike Dir, preserves ".." until each selecting prefix is checked.
		parent, _ := filepath.Split(path)
		if len(parent) > len(filepath.VolumeName(parent))+1 {
			parent = parent[:len(parent)-1]
		}
		if parent == path {
			return nil
		}
		path = parent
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
