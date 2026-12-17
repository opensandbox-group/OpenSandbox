//go:build linux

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

package resources

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/cgroupfs"
)

// overridePaths points the discovery inputs at a fake cgroup tree and
// restores the originals after the test.
func overridePaths(t *testing.T, selfCgroup string, v2Dir, v1MemoryDir string, v1CPUAcctDirs, v1QuotaDirs []string) {
	t.Helper()
	origCgroup := procSelfCgroupFile
	origV2 := cgroupV2Dir
	origV1Mem := cgroupV1MemoryDir
	origV1Acct, origV1Quota := cgroupV1CPUAcctDirs, cgroupV1QuotaDirs
	cgroupFile := filepath.Join(t.TempDir(), "self-cgroup")
	if err := os.WriteFile(cgroupFile, []byte(selfCgroup), 0o644); err != nil {
		t.Fatal(err)
	}
	procSelfCgroupFile = cgroupFile
	cgroupV2Dir, cgroupV1MemoryDir = v2Dir, v1MemoryDir
	cgroupV1CPUAcctDirs, cgroupV1QuotaDirs = v1CPUAcctDirs, v1QuotaDirs
	t.Cleanup(func() {
		procSelfCgroupFile = origCgroup
		cgroupV2Dir, cgroupV1MemoryDir = origV2, origV1Mem
		cgroupV1CPUAcctDirs, cgroupV1QuotaDirs = origV1Acct, origV1Quota
	})
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNewCgroupBackendV2(t *testing.T) {
	root := t.TempDir()
	sandbox := filepath.Join(root, "sandbox")
	writeFile(t, filepath.Join(root, "cgroup.controllers"), "")
	writeFile(t, filepath.Join(sandbox, "cpu.stat"), "usage_usec 1000000\nuser_usec 10\nsystem_usec 10\n")
	writeFile(t, filepath.Join(sandbox, "cpu.max"), "100000 100000\n")
	writeFile(t, filepath.Join(sandbox, "memory.current"), "52428800\n")
	writeFile(t, filepath.Join(sandbox, "memory.max"), "209715200\n")
	writeFile(t, filepath.Join(sandbox, "memory.stat"), "anon 8388608\nfile 44040192\ninactive_file 4194304\n")
	overridePaths(t, "0::/sandbox\n", root, "", nil, nil)

	backend, err := newCgroupBackend()
	if err != nil {
		t.Fatalf("newCgroupBackend: %v", err)
	}
	if got := backend.cpuCount(); got != 1 {
		t.Fatalf("cpuCount = %v, want 1 (quota 100000/100000)", got)
	}
	// Working set: raw usage minus reclaimable file cache (kubelet-style).
	stats, err := backend.memoryStats()
	if err != nil {
		t.Fatalf("memoryStats: %v", err)
	}
	if want := int64(52428800 - 4194304); stats.UsedBytes != want || stats.TotalBytes != 209715200 {
		t.Fatalf("memoryStats = %+v, want used=%d total=209715200", stats, want)
	}

	// 0.05 core-seconds in 100ms on a one-core quota uses about 50%.
	waiting, results := startCPUWindow(t.Context(), backend, 100*time.Millisecond)
	awaitSampleEvent(t, waiting)
	writeFile(t, filepath.Join(sandbox, "cpu.stat"), "usage_usec 1050000\nnr_throttled 12\nthrottled_usec 897\n")
	result := awaitSampleEvent(t, results)
	require.NoError(t, result.err)
	require.InDelta(t, 50, result.percent, 25)
	require.Equal(t, cpuStatThrottling{new(uint64(12)), new(uint64(897))}, result.throttling.base)
}

func TestNewCgroupBackendV2UnlimitedFallsBackToHost(t *testing.T) {
	root := t.TempDir()
	sandbox := filepath.Join(root, "sandbox")
	writeFile(t, filepath.Join(root, "cgroup.controllers"), "")
	writeFile(t, filepath.Join(sandbox, "cpu.stat"), "usage_usec 1000000\n")
	writeFile(t, filepath.Join(sandbox, "cpu.max"), "max 100000\n")
	writeFile(t, filepath.Join(sandbox, "memory.current"), "52428800\n")
	writeFile(t, filepath.Join(sandbox, "memory.max"), "max\n")
	overridePaths(t, "0::/sandbox\n", root, "", nil, nil)

	if _, err := newCgroupBackend(); err != errNoLimitedCgroup {
		t.Fatalf("newCgroupBackend err = %v, want %v", err, errNoLimitedCgroup)
	}
	source := newBackend().(*cgroupBackend)
	require.Empty(t, source.usagePath)
	require.Empty(t, source.memUsedPath)
}

func TestWorkloadThrottlingWithHostUsage(t *testing.T) {
	base := t.TempDir()
	workload := filepath.Join(base, "workload")
	overridePaths(t, "0::/\n", base, "", nil, nil)
	writeFile(t, filepath.Join(base, "cpu.stat"), "usage_usec 100\n")
	writeFile(t, filepath.Join(base, "memory.max"), "max\n")
	writeFile(t, filepath.Join(base, "memory.current"), "123\n")
	writeFile(t, filepath.Join(workload, "cpu.stat"), "nr_throttled 0\nthrottled_usec 7\n")
	quota := filepath.Join(workload, "cpu.max")
	writeFile(t, quota, "50000 100000\n")
	scope := cgroupfs.SandboxV2Scope{
		BaseRelPath: "/", BaseDir: base, WorkloadDir: workload, WorkloadCPUQuotaConfigured: true,
	}
	cgroupfs.SetSandboxV2Scope(scope)
	t.Cleanup(cgroupfs.ResetSandboxV2Scope)

	source := newBackend().(*cgroupBackend)
	require.Empty(t, source.usagePath)
	require.Empty(t, source.memUsedPath)
	_, got, err := source.sampleCPU(t.Context(), time.Millisecond)
	require.NoError(t, err)
	require.Empty(t, got.base)
	require.Equal(t, cpuStatThrottling{new(uint64(0)), new(uint64(7))}, got.workload)

	for _, value := range []string{"max 100000", "50000 malformed", "0 100000"} {
		writeFile(t, quota, value)
		_, got, err := source.sampleCPU(t.Context(), time.Millisecond)
		require.NoError(t, err)
		require.Empty(t, got.workload)
	}
	require.NoError(t, os.Remove(quota))
	_, got, err = source.sampleCPU(t.Context(), time.Millisecond)
	require.NoError(t, err)
	require.Empty(t, got.workload)

	writeFile(t, quota, "50000 100000\n")
	scope.WorkloadCPUQuotaConfigured = false
	cgroupfs.SetSandboxV2Scope(scope)
	_, got, err = newBackend().sampleCPU(t.Context(), time.Millisecond)
	require.NoError(t, err)
	require.Empty(t, got.workload)
}

func TestPartialQoSSavesBaseForThrottling(t *testing.T) {
	mount := t.TempDir()
	base := filepath.Join(mount, "sandbox")
	system := filepath.Join(base, "opensandbox-system")
	writeFile(t, filepath.Join(mount, "cgroup.controllers"), "cpu memory\n")
	writeFile(t, filepath.Join(base, "cpu.stat"), "nr_throttled 12\nthrottled_usec 897\n")
	writeFile(t, filepath.Join(system, "cpu.stat"), "usage_usec 100\nnr_throttled 0\n")
	writeFile(t, filepath.Join(system, "cpu.max"), "50000 100000\n")
	writeFile(t, filepath.Join(system, "memory.current"), "256\n")
	writeFile(t, filepath.Join(system, "memory.max"), "4096\n")
	overridePaths(t, "0::/sandbox/opensandbox-system\n", mount, "", nil, nil)
	SetPreQoSBaseDir(base)
	t.Cleanup(func() { SetPreQoSBaseDir("") })

	source, err := newCgroupBackend()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(system, "cpu.stat"), source.usagePath)
	stats, err := source.memoryStats()
	require.NoError(t, err)
	require.Equal(t, MemoryUsage{UsedBytes: 256, TotalBytes: 4096}, stats)

	_, counters, err := source.sampleCPU(t.Context(), time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, cpuStatThrottling{new(uint64(12)), new(uint64(897))}, counters.base)
	require.Empty(t, counters.workload)
}

func TestPressureReadingsRecoverIndependently(t *testing.T) {
	base := t.TempDir()
	source := &cgroupBackend{pressureDir: base}
	writeFile(t, filepath.Join(base, "cpu.pressure"), "some avg10=0.00\nfull avg10=9.00\n")
	writeFile(t, filepath.Join(base, "io.pressure"), "full avg10=101.00\n")
	require.Equal(t, Pressure{CPUSomeAvg10: new(0.0)}, source.pressure())

	writeFile(t, filepath.Join(base, "memory.pressure"), "some avg10=5.00\nfull avg10=4.00\n")
	writeFile(t, filepath.Join(base, "io.pressure"), "full avg10=3.50\n")
	require.Equal(t, Pressure{CPUSomeAvg10: new(0.0), MemFullAvg10: new(4.0), IOFullAvg10: new(3.5)}, source.pressure())
}

func TestPressureRejectsNonCgroupFilesystem(t *testing.T) {
	base := t.TempDir()
	writeFile(t, filepath.Join(base, "cgroup.type"), "domain\n")
	mountinfo := fmt.Appendf(nil, "11 10 0:12 / %s ro - cgroup2 cgroup rw\n", base)
	require.Empty(t, sandboxPressureDir(mountinfo, base, base))
}

func TestPressureRejectsHierarchyRoot(t *testing.T) {
	mountinfo, err := os.ReadFile(procSelfMountinfo)
	require.NoError(t, err)
	mount := cgroupV2Dir
	if !cgroupfs.IsCgroup2NamespaceRoot(mountinfo, mount) || fileExists(filepath.Join(mount, "cgroup.type")) {
		t.Skip("requires the host cgroup v2 mount")
	}
	require.Empty(t, sandboxPressureDir(mountinfo, mount, mount))
}

func TestPressureSourceInPrivateCgroupV2(t *testing.T) {
	mount := cgroupV2Dir
	mountinfo, err := os.ReadFile(procSelfMountinfo)
	require.NoError(t, err)
	selfCgroup, err := os.ReadFile(procSelfCgroupFile)
	require.NoError(t, err)
	if string(selfCgroup) != "0::/\n" || !cgroupfs.IsCgroup2NamespaceRoot(mountinfo, mount) ||
		!fileExists(filepath.Join(mount, "cgroup.type")) {
		t.Skip("requires a private cgroup v2 container")
	}

	require.Equal(t, mount, newBackend().(*cgroupBackend).pressureDir)
	overridePaths(t, "0::/opensandbox-system\n", mount, "", nil, nil)
	source, _ := newCgroupBackend()
	require.Empty(t, source.pressureDir, "without a recorded QoS base")

	SetPreQoSBaseDir(mount)
	t.Cleanup(func() { SetPreQoSBaseDir("") })
	source, _ = newCgroupBackend()
	require.Equal(t, mount, source.pressureDir, "after partial QoS initialization")

	cgroupfs.SetSandboxV2Scope(cgroupfs.SandboxV2Scope{Mount: mount, BaseDir: mount, BaseRelPath: "/"})
	t.Cleanup(cgroupfs.ResetSandboxV2Scope)
	SetPreQoSBaseDir(filepath.Join(mount, "wrong"))
	source, _ = newCgroupBackend()
	require.Equal(t, mount, source.pressureDir, "registered scope wins")

	overridePaths(t, "1:cpu:/\n0::/\n", mount, "", nil, nil)
	source, _ = newCgroupBackend()
	require.Empty(t, source.pressureDir, "hybrid hierarchy")
}

func TestNewCgroupBackendV1(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "memory", "sandbox", "memory.usage_in_bytes"), "104857600\n")
	writeFile(t, filepath.Join(root, "memory", "sandbox", "memory.limit_in_bytes"), "2147483648\n")
	writeFile(t, filepath.Join(root, "cpu,cpuacct", "sandbox", "cpuacct.usage"), "50000000\n")
	writeFile(t, filepath.Join(root, "cpu,cpuacct", "sandbox", "cpu.cfs_quota_us"), "200000\n")
	writeFile(t, filepath.Join(root, "cpu,cpuacct", "sandbox", "cpu.cfs_period_us"), "100000\n")
	overridePaths(t, "12:memory:/sandbox\n3:cpu,cpuacct:/sandbox\n",
		"", filepath.Join(root, "memory"),
		[]string{filepath.Join(root, "cpu,cpuacct")}, []string{filepath.Join(root, "cpu,cpuacct")})

	backend, err := newCgroupBackend()
	if err != nil {
		t.Fatalf("newCgroupBackend: %v", err)
	}
	if got := backend.cpuCount(); got != 2 {
		t.Fatalf("cpuCount = %v, want 2 (quota 200000/100000)", got)
	}
	stats, err := backend.memoryStats()
	if err != nil {
		t.Fatalf("memoryStats: %v", err)
	}
	if stats.UsedBytes != 104857600 || stats.TotalBytes != 2147483648 {
		t.Fatalf("memoryStats = %+v, want used=104857600 total=2147483648", stats)
	}
	uSec, err := backend.cpuUSec(nil)
	if err != nil {
		t.Fatalf("cpuUSec: %v", err)
	}
	if uSec != 50000 { // 50000000 ns -> 50000 µs
		t.Fatalf("cpuUSec = %d, want 50000", uSec)
	}
	// The same delta uses about 25% of this two-core quota.
	assertCPUWindow(t, backend, backend.usagePath, "100000000\n", 25)
}

func TestNewCgroupBackendV1MountRootedAtContainerCgroup(t *testing.T) {
	// Docker on cgroup v1 without a cgroup namespace: /proc/self/cgroup
	// reports /docker/<id>, but each controller mount is already rooted at
	// that subtree, so the interface files sit directly under the mount.
	root := t.TempDir()
	memDir := filepath.Join(root, "memory")
	cpuDir := filepath.Join(root, "cpu,cpuacct")
	writeFile(t, filepath.Join(memDir, "memory.usage_in_bytes"), "104857600\n")
	writeFile(t, filepath.Join(memDir, "memory.limit_in_bytes"), "1073741824\n")
	writeFile(t, filepath.Join(cpuDir, "cpuacct.usage"), "50000000\n")
	writeFile(t, filepath.Join(cpuDir, "cpu.cfs_quota_us"), "100000\n")
	writeFile(t, filepath.Join(cpuDir, "cpu.cfs_period_us"), "100000\n")
	overridePaths(t, "11:memory:/docker/abc\n4:cpu,cpuacct:/docker/abc\n",
		"", memDir, []string{cpuDir}, []string{cpuDir})
	mountinfo := filepath.Join(t.TempDir(), "mountinfo")
	writeFile(t, mountinfo,
		"687 683 0:33 /docker/abc "+cpuDir+" ro,nosuid,nodev,noexec,relatime master:8 - cgroup cgroup rw,cpu,cpuacct\n"+
			"694 683 0:32 /docker/abc "+memDir+" ro,nosuid,nodev,noexec,relatime master:15 - cgroup cgroup rw,memory\n")
	origMountinfo := procSelfMountinfo
	procSelfMountinfo = mountinfo
	t.Cleanup(func() { procSelfMountinfo = origMountinfo })

	backend, err := newCgroupBackend()
	if err != nil {
		t.Fatalf("newCgroupBackend: %v", err)
	}
	if got := backend.cpuCount(); got != 1 {
		t.Fatalf("cpuCount = %v, want 1 (quota 100000/100000)", got)
	}
	stats, err := backend.memoryStats()
	if err != nil {
		t.Fatalf("memoryStats: %v", err)
	}
	if stats.UsedBytes != 104857600 || stats.TotalBytes != 1073741824 {
		t.Fatalf("memoryStats = %+v, want used=104857600 total=1073741824", stats)
	}
	if want := filepath.Join(cpuDir, "cpuacct.usage"); backend.usagePath != want {
		t.Fatalf("usagePath = %q, want %q", backend.usagePath, want)
	}
}

func TestNewCgroupBackendV1SplitCPUMounts(t *testing.T) {
	// Some v1 hosts mount cpu and cpuacct as separate hierarchies; the
	// accounting file and the quota files must be discovered independently.
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "cpu", "sandbox", "cpu.cfs_quota_us"), "200000\n")
	writeFile(t, filepath.Join(root, "cpu", "sandbox", "cpu.cfs_period_us"), "100000\n")
	writeFile(t, filepath.Join(root, "cpuacct", "sandbox", "cpuacct.usage"), "50000000\n")
	writeFile(t, filepath.Join(root, "memory", "sandbox", "memory.usage_in_bytes"), "104857600\n")
	writeFile(t, filepath.Join(root, "memory", "sandbox", "memory.limit_in_bytes"), "2147483648\n")
	overridePaths(t, "3:cpu:/sandbox\n4:cpuacct:/sandbox\n12:memory:/sandbox\n",
		"", filepath.Join(root, "memory"),
		[]string{filepath.Join(root, "cpuacct")}, []string{filepath.Join(root, "cpu")})

	backend, err := newCgroupBackend()
	if err != nil {
		t.Fatalf("newCgroupBackend: %v", err)
	}
	if got := backend.cpuCount(); got != 2 {
		t.Fatalf("cpuCount = %v, want 2 (quota read from the cpu mount)", got)
	}
	uSec, err := backend.cpuUSec(nil)
	if err != nil {
		t.Fatalf("cpuUSec: %v", err)
	}
	if uSec != 50000 { // 50000000 ns -> 50000 µs, read from the cpuacct mount
		t.Fatalf("cpuUSec = %d, want 50000", uSec)
	}
	stat := filepath.Join(root, "cpu", "sandbox", "cpu.stat")
	writeFile(t, stat, "nr_throttled 60\nthrottled_time 2999\n")
	writeFile(t, filepath.Join(root, "cpuacct", "sandbox", "cpu.stat"), "nr_throttled 9999\n")
	var baselines throttlingBaseline
	_, first, err := backend.sampleCPU(t.Context(), time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, CPUThrottling{CPUNrThrottled: new(int64(0)), CPUThrottledUsec: new(int64(0))}, baselines.update(first))

	writeFile(t, stat, "nr_throttled 64\nthrottled_time 5000\n")
	_, next, err := backend.sampleCPU(t.Context(), time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, CPUThrottling{CPUNrThrottled: new(int64(4)), CPUThrottledUsec: new(int64(2))}, baselines.update(next))

	writeFile(t, stat, "nr_throttled 65\nthrottled_time 4999\n")
	_, rollback, err := backend.sampleCPU(t.Context(), time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, CPUThrottling{CPUNrThrottled: new(int64(5))}, baselines.update(rollback))
}

func TestNewCgroupBackendV1UnlimitedFallsBackToHost(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "memory", "sandbox", "memory.usage_in_bytes"), "104857600\n")
	writeFile(t, filepath.Join(root, "memory", "sandbox", "memory.limit_in_bytes"), "9223372036854771712\n")
	writeFile(t, filepath.Join(root, "cpu,cpuacct", "sandbox", "cpuacct.usage"), "50000000\n")
	writeFile(t, filepath.Join(root, "cpu,cpuacct", "sandbox", "cpu.cfs_quota_us"), "-1\n")
	writeFile(t, filepath.Join(root, "cpu,cpuacct", "sandbox", "cpu.cfs_period_us"), "100000\n")
	overridePaths(t, "12:memory:/sandbox\n3:cpu,cpuacct:/sandbox\n",
		"", filepath.Join(root, "memory"),
		[]string{filepath.Join(root, "cpu,cpuacct")}, []string{filepath.Join(root, "cpu,cpuacct")})

	if _, err := newCgroupBackend(); err != errNoLimitedCgroup {
		t.Fatalf("newCgroupBackend err = %v, want %v", err, errNoLimitedCgroup)
	}
	source := newBackend().(*cgroupBackend)
	require.Empty(t, source.usagePath)
	require.Empty(t, source.memUsedPath)
}

func TestNewCgroupBackendV2WithoutMemoryStatKeepsRawUsage(t *testing.T) {
	root := t.TempDir()
	sandbox := filepath.Join(root, "sandbox")
	writeFile(t, filepath.Join(root, "cgroup.controllers"), "")
	writeFile(t, filepath.Join(sandbox, "cpu.stat"), "usage_usec 1000000\n")
	writeFile(t, filepath.Join(sandbox, "cpu.max"), "max 100000\n")
	writeFile(t, filepath.Join(sandbox, "memory.current"), "52428800\n")
	writeFile(t, filepath.Join(sandbox, "memory.max"), "209715200\n")
	overridePaths(t, "0::/sandbox\n", root, "", nil, nil)

	backend, err := newCgroupBackend()
	if err != nil {
		t.Fatalf("newCgroupBackend: %v", err)
	}
	stats, err := backend.memoryStats()
	if err != nil {
		t.Fatalf("memoryStats: %v", err)
	}
	if stats.UsedBytes != 52428800 {
		t.Fatalf("memoryStats.UsedBytes = %d, want raw 52428800", stats.UsedBytes)
	}
}

func TestHybridCgroupV2MemoryAndV1Throttling(t *testing.T) {
	root := t.TempDir()
	v2 := filepath.Join(root, "v2")
	cpu := filepath.Join(root, "cpu")
	writeFile(t, filepath.Join(v2, "cgroup.controllers"), "memory\n")
	writeFile(t, filepath.Join(v2, "sandbox", "cpu.stat"), "usage_usec 100\n")
	writeFile(t, filepath.Join(v2, "sandbox", "memory.current"), "256\n")
	writeFile(t, filepath.Join(v2, "sandbox", "memory.max"), "4096\n")
	writeFile(t, filepath.Join(cpu, "sandbox", "cpu.stat"), "nr_throttled 12\nthrottled_time 5000\n")
	overridePaths(t, "0::/sandbox\n3:cpu:/sandbox\n", v2, "", nil, []string{cpu})

	assertCounters := func(t *testing.T) {
		t.Helper()
		source := newBackend()
		memory, err := source.memoryStats()
		require.NoError(t, err)
		require.Equal(t, MemoryUsage{UsedBytes: 256, TotalBytes: 4096}, memory)

		_, got, err := source.sampleCPU(t.Context(), time.Millisecond)
		require.NoError(t, err)
		require.True(t, got.baseV1)
		require.Equal(t, cpuStatThrottling{new(uint64(12)), new(uint64(5000))}, got.base)
		require.Empty(t, got.workload)
	}
	t.Run("without QoS", assertCounters)
	t.Run("with QoS", func(t *testing.T) {
		base := filepath.Join(v2, "sandbox")
		cgroupfs.SetSandboxV2Scope(cgroupfs.SandboxV2Scope{
			BaseRelPath: "/sandbox", BaseDir: base, WorkloadDir: filepath.Join(base, "workload"),
		})
		t.Cleanup(cgroupfs.ResetSandboxV2Scope)
		assertCounters(t)
	})
}

func TestHybridCgroupV1MemoryAndV2Throttling(t *testing.T) {
	root := t.TempDir()
	v2 := filepath.Join(root, "unified")
	memory := filepath.Join(root, "memory")
	writeFile(t, filepath.Join(v2, "cgroup.controllers"), "cpu\n")
	writeFile(t, filepath.Join(v2, "cpu.stat"), "usage_usec 100\nnr_throttled 0\nthrottled_usec 570\n")
	writeFile(t, filepath.Join(v2, "cpu.max"), "50000 100000\n")
	writeFile(t, filepath.Join(memory, "sandbox", "memory.usage_in_bytes"), "256\n")
	writeFile(t, filepath.Join(memory, "sandbox", "memory.limit_in_bytes"), "4096\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeFile(t, mountinfo, "29 23 0:26 /sandbox "+v2+" rw - cgroup2 cgroup rw\n")
	originalMountinfo := procSelfMountinfo
	procSelfMountinfo = mountinfo
	t.Cleanup(func() { procSelfMountinfo = originalMountinfo })
	overridePaths(t, "0::/sandbox\n3:memory:/sandbox\n", v2, memory, nil, nil)

	source, err := newCgroupBackend()
	require.NoError(t, err)
	require.Empty(t, source.usagePath)
	require.Zero(t, source.quotaCores)
	stats, err := source.memoryStats()
	require.NoError(t, err)
	require.Equal(t, MemoryUsage{UsedBytes: 256, TotalBytes: 4096}, stats)

	_, got, err := source.sampleCPU(t.Context(), time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, cpuStatThrottling{new(uint64(0)), new(uint64(570))}, got.base)
	require.False(t, got.baseV1)
	require.Empty(t, got.workload)
}

func TestV1MemoryOnlyBackendDegradesCPUToHost(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "memory", "sandbox", "memory.usage_in_bytes"), "104857600\n")
	writeFile(t, filepath.Join(root, "memory", "sandbox", "memory.stat"), "total_inactive_file 1048576\n")
	writeFile(t, filepath.Join(root, "memory", "sandbox", "memory.limit_in_bytes"), "2147483648\n")
	// The cpu/cpuacct hierarchy is not visible: the backend becomes
	// memory-only instead of failing construction.
	missing := filepath.Join(root, "missing-cpu")
	overridePaths(t, "12:memory:/sandbox\n",
		"", filepath.Join(root, "memory"), []string{missing}, []string{missing})

	backend, err := newCgroupBackend()
	if err != nil {
		t.Fatalf("newCgroupBackend: %v", err)
	}
	stats, err := backend.memoryStats()
	if err != nil {
		t.Fatalf("memoryStats: %v", err)
	}
	if want := int64(104857600 - 1048576); stats.UsedBytes != want {
		t.Fatalf("memoryStats.UsedBytes = %d, want working set %d", stats.UsedBytes, want)
	}
	percent, _, err := backend.sampleCPU(t.Context(), 10*time.Millisecond)
	if err != nil {
		t.Fatalf("cpuPercent should degrade to the host view, got error: %v", err)
	}
	if percent < 0 {
		t.Fatalf("cpuPercent = %v, want >= 0", percent)
	}
}

func TestCgroupTeardownDegradesToHost(t *testing.T) {
	root := t.TempDir()
	sandbox := filepath.Join(root, "sandbox")
	writeFile(t, filepath.Join(root, "cgroup.controllers"), "")
	writeFile(t, filepath.Join(sandbox, "cpu.stat"), "usage_usec 1000000\n")
	writeFile(t, filepath.Join(sandbox, "cpu.max"), "100000 100000\n")
	writeFile(t, filepath.Join(sandbox, "memory.current"), "52428800\n")
	writeFile(t, filepath.Join(sandbox, "memory.max"), "209715200\n")
	overridePaths(t, "0::/sandbox\n", root, "", nil, nil)

	backend, err := newCgroupBackend()
	if err != nil {
		t.Fatalf("newCgroupBackend: %v", err)
	}

	const interval = 100 * time.Millisecond
	start := time.Now()
	waiting, results := startCPUWindow(t.Context(), backend, interval)
	awaitSampleEvent(t, waiting)
	require.NoError(t, os.Remove(filepath.Join(sandbox, "cpu.stat")))
	result := awaitSampleEvent(t, results)
	require.NoError(t, result.err)
	require.GreaterOrEqual(t, result.percent, 0.0)
	require.LessOrEqual(t, result.percent, 100.0)
	require.GreaterOrEqual(t, time.Since(start), 2*interval, "fallback needs its own full CPU window")
	require.NoError(t, os.Remove(filepath.Join(sandbox, "memory.current")))
	if _, err := backend.memoryStats(); err != nil {
		t.Fatalf("memoryStats after teardown = %v, want host fallback", err)
	}
}

func TestCgroupCPUWindowCanBeCancelled(t *testing.T) {
	root := t.TempDir()
	sandbox := filepath.Join(root, "sandbox")
	writeFile(t, filepath.Join(root, "cgroup.controllers"), "")
	writeFile(t, filepath.Join(sandbox, "cpu.stat"), "usage_usec 1000000\n")
	writeFile(t, filepath.Join(sandbox, "cpu.max"), "100000 100000\n")
	writeFile(t, filepath.Join(sandbox, "memory.current"), "1\n")
	writeFile(t, filepath.Join(sandbox, "memory.max"), "4096\n")
	overridePaths(t, "0::/sandbox\n", root, "", nil, nil)

	backend, err := newCgroupBackend()
	if err != nil {
		t.Fatalf("newCgroupBackend: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiting, results := startCPUWindow(ctx, backend, time.Minute)
	awaitSampleEvent(t, waiting)
	cancel()
	require.ErrorIs(t, awaitSampleEvent(t, results).err, context.Canceled)
}

func assertCPUWindow(t *testing.T, source backend, path, endUsage string, want float64) {
	t.Helper()
	waiting, results := startCPUWindow(t.Context(), source, 100*time.Millisecond)
	awaitSampleEvent(t, waiting)
	writeFile(t, path, endUsage)
	result := awaitSampleEvent(t, results)
	require.NoError(t, result.err)
	require.InDelta(t, want, result.percent, want/2)
}

type cpuWindowResult struct {
	percent    float64
	err        error
	throttling cpuThrottlingReadings
}

type cpuWindowContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *cpuWindowContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func startCPUWindow(ctx context.Context, source backend, interval time.Duration) (<-chan struct{}, <-chan cpuWindowResult) {
	window := &cpuWindowContext{Context: ctx, waiting: make(chan struct{})}
	results := make(chan cpuWindowResult, 1)
	go func() {
		percent, throttling, err := source.sampleCPU(window, interval)
		results <- cpuWindowResult{percent, err, throttling}
	}()
	return window.waiting, results
}
