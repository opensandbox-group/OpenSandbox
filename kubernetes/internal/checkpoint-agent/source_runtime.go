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

package checkpointagent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	criapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// The verbose sandbox info retains the runtime options selected at creation.
// Status's runtime inventory alone describes only the current deployment.
func validateSourceRuntimeConfiguration(ctx context.Context, sandbox *criapi.PodSandboxStatusResponse, pod *corev1.Pod, fp *sandboxv1alpha1.RuntimeFingerprint) error {
	var source struct {
		RuntimeType    string `json:"runtimeType"`
		Snapshotter    string `json:"snapshotter"`
		RuntimeOptions struct {
			ConfigPath string `json:"config_path"`
		} `json:"runtimeOptions"`
	}
	if err := json.Unmarshal([]byte(sandbox.GetInfo()["info"]), &source); err != nil {
		return fmt.Errorf("source CRI runtime evidence is missing or invalid: %w", err)
	}
	if source.RuntimeType != fp.RuntimeType || source.Snapshotter != fp.RuntimeSnapshotter || source.RuntimeOptions.ConfigPath != fp.RuntimeConfigPath {
		return fmt.Errorf("source CRI runtime options differ from the loaded handler")
	}
	created := sandbox.GetStatus().GetCreatedAt()
	if created <= 0 {
		return fmt.Errorf("source CRI sandbox creation time is missing")
	}
	cutoff := time.Unix(0, created)
	for key := range pod.Annotations {
		if strings.HasPrefix(key, "io.katacontainers.config.") {
			return fmt.Errorf("Pod Kata configuration overrides are not supported by the strict checkpoint profile")
		}
	}
	_, err := os.ReadDir(filepath.Join(filepath.Dir(fp.RuntimeConfigPath), "config.d"))
	if err == nil {
		return fmt.Errorf("Kata config.d drop-ins are not supported by the strict checkpoint profile")
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("inspect Kata config.d: %w", err)
	}
	if digest, err := sourceFileDigest(ctx, fp.RuntimeConfigPath, cutoff); err != nil || digest != fp.RuntimeConfigDigest {
		return fmt.Errorf("source Kata configuration is not unchanged since sandbox creation: %v", err)
	}
	stateRoot := os.Getenv("KATA_STATE_DIR")
	if stateRoot == "" {
		stateRoot = "/run/vc/sbs"
	}
	id := sandbox.GetStatus().GetId()
	if !artifactKeyPattern.MatchString(id) || !filepath.IsAbs(stateRoot) {
		return fmt.Errorf("invalid source Kata state identity or root")
	}
	path := filepath.Join(stateRoot, id, "persist.json")
	if err := rejectSourceSymlinks(path); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("read source Kata state: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4*1024*1024 {
		return fmt.Errorf("invalid source Kata state file")
	}
	var state struct {
		SandboxContainer string
		Config           struct {
			HypervisorType   string
			HypervisorConfig struct {
				KernelPath, ImagePath, HypervisorPath, JailerPath   string
				InitrdPath, SharedFS, VsockFSDaemon, VirtioFSDaemon *string
				BootFromTemplate, BootToBeTemplate                  *bool
			}
		}
	}
	decoder := json.NewDecoder(&contextReader{ctx: ctx, reader: io.LimitReader(file, 4*1024*1024+1)})
	if err := decoder.Decode(&state); err != nil {
		return fmt.Errorf("decode source Kata state: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("source Kata state has trailing data")
	}
	hv := state.Config.HypervisorConfig
	if state.SandboxContainer != id || state.Config.HypervisorType != "firecracker" || !filepath.IsAbs(hv.HypervisorPath) || !filepath.IsAbs(hv.JailerPath) {
		return fmt.Errorf("source Kata state does not match the claimed Firecracker sandbox")
	}
	if hv.InitrdPath == nil || hv.SharedFS == nil || hv.VsockFSDaemon == nil || hv.VirtioFSDaemon == nil || hv.BootFromTemplate == nil || hv.BootToBeTemplate == nil {
		return fmt.Errorf("source Kata checkpoint profile evidence is incomplete")
	}
	if *hv.SharedFS != "" || *hv.VsockFSDaemon != "" || *hv.VirtioFSDaemon != "" || *hv.InitrdPath != "" || *hv.BootFromTemplate || *hv.BootToBeTemplate {
		return fmt.Errorf("source Kata state is outside the no-share image checkpoint profile")
	}
	for _, asset := range []struct{ path, digest string }{{hv.KernelPath, fp.GuestKernelDigest}, {hv.ImagePath, fp.GuestRootfsDigest}} {
		if digest, err := sourceFileDigest(ctx, asset.path, cutoff); err != nil || digest != asset.digest {
			return fmt.Errorf("source Kata kernel/image evidence differs from fingerprint: %v", err)
		}
	}
	return nil
}

func rejectSourceSymlinks(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("source evidence path must be absolute")
	}
	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("source evidence path must not contain symlinks")
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	return nil
}

// Configuration and boot assets must predate the source VM. Hash an open file
// and recheck its inode/timestamps to reject replacement during measurement.
func sourceFileDigest(ctx context.Context, path string, created time.Time) (string, error) {
	if err := rejectSourceSymlinks(path); err != nil {
		return "", err
	}
	root := os.Getenv("KATA_EVIDENCE_ROOT")
	if root == "" {
		root = "/opt/kata"
	}
	relative, err := filepath.Rel(root, path)
	if !filepath.IsAbs(root) || err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("source evidence path is outside the trusted Kata mount root")
	}
	// A release can rename an entire directory without changing child-file
	// timestamps. Bind every ancestor within the trusted host mount as well.
	type directoryIdentity struct {
		path string
		info os.FileInfo
	}
	var directories []directoryIdentity
	for current := filepath.Dir(filepath.Clean(path)); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fmt.Errorf("source evidence parent is not a directory")
		}
		if err := validateSourceFileTime(info, created); err != nil {
			return "", err
		}
		directories = append(directories, directoryIdentity{current, info})
		if current == filepath.Clean(root) {
			break
		}
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() {
		return "", fmt.Errorf("source evidence must be a regular file")
	}
	if err := validateSourceFileTime(before, created); err != nil {
		return "", err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, &contextReader{ctx: ctx, reader: file}); err != nil {
		return "", err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return "", fmt.Errorf("source evidence file changed while measuring")
	}
	if err := validateSourceFileTime(after, created); err != nil {
		return "", err
	}
	if err := rejectSourceSymlinks(path); err != nil {
		return "", err
	}
	for _, directory := range directories {
		info, err := os.Lstat(directory.path)
		if err != nil {
			return "", err
		}
		if !info.IsDir() || !os.SameFile(directory.info, info) || !directory.info.ModTime().Equal(info.ModTime()) {
			return "", fmt.Errorf("source evidence directory changed while measuring")
		}
		if err := validateSourceFileTime(info, created); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("sha256:%x", hash.Sum(nil)), nil
}
