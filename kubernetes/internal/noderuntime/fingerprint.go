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

package noderuntime

import (
	"fmt"
	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"regexp"
	"sort"
	"strings"
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func ValidateFingerprint(fingerprint *sandboxv1alpha1.RuntimeFingerprint, runtimeClass string) error {
	if fingerprint == nil {
		return fmt.Errorf("node runtime fingerprint is missing")
	}
	if runtimeClass == "" || fingerprint.RuntimeClassName != runtimeClass {
		return fmt.Errorf("node runtime fingerprint does not match source runtime class %q", runtimeClass)
	}
	var missing []string
	for name, value := range map[string]string{
		"runtimeHandler":      fingerprint.RuntimeHandler,
		"runtimeType":         fingerprint.RuntimeType,
		"runtimePath":         fingerprint.RuntimePath,
		"runtimeConfigPath":   fingerprint.RuntimeConfigPath,
		"runtimeSnapshotter":  fingerprint.RuntimeSnapshotter,
		"runtimeSandboxer":    fingerprint.RuntimeSandboxer,
		"containerdNamespace": fingerprint.ContainerdNamespace,
	} {
		if strings.TrimSpace(value) == "" || strings.EqualFold(strings.TrimSpace(value), "unknown") {
			missing = append(missing, name)
		}
	}
	for name, value := range map[string]string{"kataCommit": fingerprint.KataCommit, "containerdVersion": fingerprint.ContainerdVersion, "firecrackerVersion": fingerprint.FirecrackerVersion} {
		if strings.TrimSpace(value) == "" || strings.EqualFold(strings.TrimSpace(value), "unknown") {
			missing = append(missing, name)
		}
	}
	for name, value := range map[string]string{"kataPatchSetDigest": fingerprint.KataPatchSetDigest, "guestKernelDigest": fingerprint.GuestKernelDigest, "guestRootfsDigest": fingerprint.GuestRootfsDigest, "kataAgentDigest": fingerprint.KataAgentDigest, "runtimeConfigDigest": fingerprint.RuntimeConfigDigest, "cpuFeatureSet": fingerprint.CPUFeatureSet} {
		if !digestPattern.MatchString(value) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("node runtime fingerprint missing or invalid: %s", strings.Join(missing, ", "))
	}
	return nil
}
