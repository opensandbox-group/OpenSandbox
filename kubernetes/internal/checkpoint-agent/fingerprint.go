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
	"fmt"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/noderuntime"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func (a *Agent) runtimeFingerprint(ctx context.Context, pod *corev1.Pod, sandboxID string) (*sandboxv1alpha1.RuntimeFingerprint, error) {
	var fingerprint *sandboxv1alpha1.RuntimeFingerprint
	var err error
	if a.RuntimeFingerprint != nil {
		fingerprint, err = a.RuntimeFingerprint(ctx, pod)
	} else {
		fingerprint, err = collectRuntimeFingerprint(ctx, pod)
	}
	if err != nil {
		return nil, err
	}
	if a.RuntimeFingerprint == nil {
		resolver, err := dialCRISandboxResolver(ctx, a.containerdSocket())
		if err != nil {
			return nil, err
		}
		defer resolver.Close()
		if err := validateCRIRuntimeBinding(ctx, resolver.client, pod, sandboxID, a.containerdNamespace(), fingerprint); err != nil {
			return nil, err
		}
	}
	if err := validateRuntimeFingerprint(fingerprint, derefString(pod.Spec.RuntimeClassName)); err != nil {
		return nil, err
	}
	return fingerprint, nil
}

func validateRuntimeFingerprint(fingerprint *sandboxv1alpha1.RuntimeFingerprint, runtimeClass string) error {
	return noderuntime.ValidateFingerprint(fingerprint, runtimeClass)
}

func collectRuntimeFingerprint(ctx context.Context, pod *corev1.Pod) (*sandboxv1alpha1.RuntimeFingerprint, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	result := &sandboxv1alpha1.RuntimeFingerprint{
		RuntimeClassName:    derefString(pod.Spec.RuntimeClassName),
		RuntimeHandler:      os.Getenv("RUNTIME_HANDLER"),
		RuntimeType:         os.Getenv("RUNTIME_TYPE"),
		RuntimePath:         os.Getenv("KATA_SHIM_PATH"),
		RuntimeConfigPath:   os.Getenv("RUNTIME_CONFIG_PATH"),
		RuntimeSnapshotter:  os.Getenv("RUNTIME_SNAPSHOTTER"),
		RuntimeSandboxer:    os.Getenv("RUNTIME_SANDBOXER"),
		ContainerdNamespace: os.Getenv("CONTAINERD_NAMESPACE"),
		ContainerdVersion:   os.Getenv("CONTAINERD_VERSION"),
	}
	if result.ContainerdVersion == "" {
		result.ContainerdVersion = "unknown"
	}
	if result.RuntimeConfigPath == "" {
		result.RuntimeConfigPath = os.Getenv("KATA_RUNTIME_CONFIG_PATH")
	}
	result.KataCommit = os.Getenv("KATA_COMMIT")
	result.KataPatchSetDigest = os.Getenv("KATA_PATCH_SET_DIGEST")
	result.FirecrackerVersion = os.Getenv("FIRECRACKER_VERSION")
	result.GuestKernelDigest = os.Getenv("GUEST_KERNEL_DIGEST")
	result.GuestRootfsDigest = os.Getenv("GUEST_ROOTFS_DIGEST")
	result.KataAgentDigest = os.Getenv("KATA_AGENT_DIGEST")
	result.RuntimeConfigDigest = os.Getenv("RUNTIME_CONFIG_DIGEST")
	result.CPUFeatureSet = os.Getenv("CPU_FEATURE_SET")
	if result.KataCommit == "" {
		result.KataCommit = kataCommit(ctx, os.Getenv("KATA_RUNTIME_BIN"))
	}
	if result.FirecrackerVersion == "" {
		result.FirecrackerVersion = firecrackerVersion(ctx, os.Getenv("FIRECRACKER_BIN"))
	}
	if result.GuestKernelDigest == "" {
		if path := os.Getenv("GUEST_KERNEL_PATH"); path != "" {
			var err error
			result.GuestKernelDigest, err = fileDigest(ctx, path)
			if err != nil {
				return nil, fmt.Errorf("guest kernel fingerprint: %w", err)
			}
		}
	}
	if result.GuestRootfsDigest == "" {
		if path := os.Getenv("GUEST_ROOTFS_PATH"); path != "" {
			var err error
			result.GuestRootfsDigest, err = fileDigest(ctx, path)
			if err != nil {
				return nil, fmt.Errorf("guest rootfs fingerprint: %w", err)
			}
		}
	}
	if result.RuntimeConfigDigest == "" {
		if path := result.RuntimeConfigPath; path != "" {
			digest, err := fileDigest(ctx, path)
			if err != nil {
				return nil, fmt.Errorf("runtime config fingerprint: %w", err)
			}
			result.RuntimeConfigDigest = digest
		}
	}
	if result.KataAgentDigest == "" {
		if path := os.Getenv("KATA_AGENT_PATH"); path != "" {
			var err error
			result.KataAgentDigest, err = fileDigest(ctx, path)
			if err != nil {
				return nil, fmt.Errorf("guest agent fingerprint: %w", err)
			}
		}
	}
	if result.KataPatchSetDigest == "" {
		if path := os.Getenv("KATA_PATCH_SET_PATH"); path != "" {
			var err error
			result.KataPatchSetDigest, err = fileDigest(ctx, path)
			if err != nil {
				return nil, fmt.Errorf("Kata build patch-set fingerprint: %w", err)
			}
		}
	}
	if result.CPUFeatureSet == "" {
		if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			result.CPUFeatureSet, err = cpuFingerprint(data)
			if err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func commandOutput(ctx context.Context, path string, args ...string) string {
	if path == "" {
		return ""
	}
	commandCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(commandCtx, path, args...).CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func kataCommit(ctx context.Context, path string) string {
	for _, line := range strings.Split(commandOutput(ctx, path, "--version"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "commit") {
			if parts := strings.SplitN(line, ":", 2); len(parts) == 2 {
				return strings.TrimSpace(parts[1])
			}
		}
	}
	return ""
}

func firecrackerVersion(ctx context.Context, path string) string {
	for _, line := range strings.Split(commandOutput(ctx, path, "--version"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Firecracker ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Firecracker "))
		}
	}
	return ""
}

func fileDigest(ctx context.Context, path string) (string, error) {
	if err := contextError(ctx); err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("runtime fingerprint input must be a regular file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, &contextReader{ctx: ctx, reader: file}); err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", hash.Sum(nil)), nil
}

// cpuFingerprint hashes stable CPU identity and feature fields only. Dynamic
// fields such as cpu MHz, bogomips, processor number and APIC IDs are excluded.
func cpuFingerprint(data []byte) (string, error) {
	identities := map[string]bool{}
	for _, processor := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n\n") {
		fields := map[string]string{}
		for _, line := range strings.Split(processor, "\n") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) != 2 {
				continue
			}
			key, value := strings.TrimSpace(parts[0]), strings.Join(strings.Fields(parts[1]), " ")
			switch key {
			case "vendor_id", "cpu family", "model", "stepping", "CPU implementer", "CPU architecture", "CPU variant", "CPU part", "CPU revision":
				fields[key] = value
			case "flags", "Features":
				flags := strings.Fields(value)
				sort.Strings(flags)
				fields["features"] = strings.Join(flags, " ")
			}
		}
		if fields["features"] == "" {
			continue
		}
		keys := make([]string, 0, len(fields))
		for key := range fields {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var canonical strings.Builder
		for _, key := range keys {
			fmt.Fprintf(&canonical, "%s=%s\n", key, fields[key])
		}
		identities[canonical.String()] = true
	}
	if len(identities) != 1 {
		return "", fmt.Errorf("expected one homogeneous CPU feature identity; got %d", len(identities))
	}
	for identity := range identities {
		hash := sha256.Sum256([]byte(identity))
		return fmt.Sprintf("sha256:%x", hash[:]), nil
	}
	return "", fmt.Errorf("CPU features are unavailable")
}
