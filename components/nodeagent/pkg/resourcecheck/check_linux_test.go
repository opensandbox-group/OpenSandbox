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

//go:build linux

package resourcecheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/nodeagent/pkg/config"
)

func TestReadUintAndDiskReserveLinux(t *testing.T) {
	dir := t.TempDir()
	validFile := filepath.Join(dir, "uint")
	if err := os.WriteFile(validFile, []byte("2048\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readUint(validFile)
	if err != nil || got != 2048 {
		t.Fatalf("readUint() = %d, err = %v", got, err)
	}

	invalidFile := filepath.Join(dir, "invalid")
	if err := os.WriteFile(invalidFile, []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readUint(invalidFile); err == nil || !strings.Contains(err.Error(), invalidFile) {
		t.Fatalf("readUint(invalid) error = %v", err)
	}

	if err := checkDiskReserve(dir, 1); err != nil {
		t.Fatalf("checkDiskReserve(1) = %v", err)
	}
}

func TestValidateHostDockerHostCgroupNamespaceMemoryBudget(t *testing.T) {
	checkSubtreeMemoryBudget(t, hostNamespaceV2CgroupFiles())
}

func TestValidateHostSubtreePodMemoryBudget(t *testing.T) {
	checkSubtreeMemoryBudget(t, subtreeV2CgroupFiles())
}

func checkSubtreeMemoryBudget(t *testing.T, files map[string]string) {
	t.Helper()
	memoryLimit := func(hostCgroupRoot string) (uint64, bool, error) {
		prober := cgroupFixtureProber(t, files, nil)
		prober.hostCgroupRoot = hostCgroupRoot
		return prober.memoryLimit()
	}
	cfg := config.Config{
		StateDir:          t.TempDir(),
		SyscallCgroupRoot: defaultHostCgroupRoot,
		MemoryBudgetBytes: 256 << 20,
	}
	wantErr := "queue memory budget 268435456 exceeds 75% of cgroup memory limit 134217728"
	if err := validateHostWithCgroupMemoryLimit(cfg, memoryLimit); err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("validateHost with a 256 MiB budget = %v, want %q", err, wantErr)
	}

	cfg.MemoryBudgetBytes = 96 << 20
	if err := validateHostWithCgroupMemoryLimit(cfg, memoryLimit); err != nil {
		t.Fatalf("validateHost with a 96 MiB budget = %v", err)
	}
}
