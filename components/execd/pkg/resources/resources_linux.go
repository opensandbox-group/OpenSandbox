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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/execd/pkg/cgroupfs"
	"github.com/alibaba/opensandbox/execd/pkg/log"
)

// Test-overridable input paths.
var (
	procSelfCgroupFile  = "/proc/self/cgroup"
	procSelfMountinfo   = "/proc/self/mountinfo"
	cgroupV2Dir         = "/sys/fs/cgroup"
	cgroupV1MemoryDir   = "/sys/fs/cgroup/memory"
	cgroupV1CPUAcctDirs = []string{"/sys/fs/cgroup/cpu,cpuacct", "/sys/fs/cgroup/cpuacct"}
	cgroupV1QuotaDirs   = []string{"/sys/fs/cgroup/cpu,cpuacct", "/sys/fs/cgroup/cpu"}
)

// errNoLimitedCgroup: no visible cgroup carries a configured resource limit,
// so the cgroup cannot describe a sandbox resource boundary.
var errNoLimitedCgroup = errors.New("no sandbox cgroup with configured resource limits")

var preQoSBaseDir atomic.Value

// SetPreQoSBaseDir records the v2 base before QoS moves execd into a child.
func SetPreQoSBaseDir(dir string) {
	preQoSBaseDir.Store(dir)
}

// newBackend prefers the sandbox cgroup and falls back to the host view:
// without a configured limit the cgroup does not represent the sandbox
// boundary, and in a microVM guest the host view is the sandbox. The
// fallback is logged: a wrongly selected host view reports host-wide
// numbers, which is exactly what this package exists to avoid.
func newBackend() backend {
	b, err := newCgroupBackend()
	if err == nil {
		return b
	}
	log.Warn("resources: sandbox cgroup usage unavailable, using host /proc stats: %v", err)
	if b.baseCPUStatPath != "" || b.workloadDir != "" || b.pressureDir != "" {
		return &cgroupBackend{
			baseCPUStatPath: b.baseCPUStatPath,
			workloadDir:     b.workloadDir,
			baseV1:          b.baseV1,
			pressureDir:     b.pressureDir,
		}
	}
	return hostBackend{}
}

func newCgroupBackend() (*cgroupBackend, error) {
	scope, scoped := cgroupfs.GetSandboxV2Scope()
	baseDir := scope.BaseDir
	if scoped && baseDir == "" {
		baseDir = filepath.Join(scope.Mount, filepath.FromSlash(scope.BaseRelPath))
	}
	data, err := os.ReadFile(procSelfCgroupFile)
	entries := cgroupfs.ParseEntries(data)
	mountinfo, _ := os.ReadFile(procSelfMountinfo)
	cpuRel := cgroupfs.V1RelPath(entries, "cpu")
	cpuDir := cgroupV1CPUDir(mountinfo, cpuRel)
	unifiedRel := cgroupfs.UnifiedRelPath(entries)
	b := &cgroupBackend{}
	var v2Mount string
	if unifiedRel != "" {
		v2Mount, _ = cgroupV2Mount()
	}
	if scoped {
		b = newCgroupV2BackendAtDir(baseDir)
		if scope.WorkloadCPUQuotaConfigured {
			b.workloadDir = scope.WorkloadDir
		}
		if err = b.validate(); err == nil {
			log.Info("resources: reading sandbox stats from cgroup v2 %s", scope.BaseRelPath)
		}
	} else if err == nil {
		b, err = selectUsageBackend(entries, mountinfo, cpuDir, v2Mount)
	}

	// The CPU controller's hierarchy and the original QoS base determine
	// throttling attribution independently of where CPU and memory usage come from.
	savedBaseDir, _ := preQoSBaseDir.Load().(string)
	switch {
	case cpuRel != "":
		if cpuDir != "" {
			b.baseCPUStatPath = filepath.Join(cpuDir, "cpu.stat")
			b.baseV1 = true
		}
	case scoped:
		b.baseCPUStatPath = filepath.Join(baseDir, "cpu.stat")
	case savedBaseDir != "":
		b.baseCPUStatPath = filepath.Join(savedBaseDir, "cpu.stat")
	case v2Mount != "":
		b.baseCPUStatPath = filepath.Join(cgroupfs.Dir(mountinfo, v2Mount, unifiedRel), "cpu.stat")
	}
	pressureMount, pressureBase := v2Mount, savedBaseDir
	if scoped {
		pressureMount, pressureBase = scope.Mount, baseDir
	}
	if pressureMount != "" && pressureBase == "" && unifiedRel == "/" {
		pressureBase = cgroupfs.Dir(mountinfo, pressureMount, unifiedRel)
	}
	if len(entries) == 1 && (unifiedRel == "/" || filepath.IsLocal(strings.TrimPrefix(unifiedRel, "/"))) {
		b.pressureDir = sandboxPressureDir(mountinfo, pressureMount, pressureBase)
	}
	return b, err
}

func sandboxPressureDir(mountinfo []byte, mount, base string) string {
	// This covers the Docker private mount where the original sandbox base
	// is the namespace root, including after execd moves to its QoS child.
	if mount == "" || base != mount || !cgroupfs.IsCgroup2NamespaceRoot(mountinfo, mount) {
		return ""
	}
	var stat unix.Statfs_t
	// cgroup.type exists only in non-root cgroups of the real hierarchy.
	if unix.Statfs(base, &stat) != nil || stat.Type != unix.CGROUP2_SUPER_MAGIC ||
		!fileExists(filepath.Join(base, "cgroup.type")) {
		return ""
	}
	return base
}

func selectUsageBackend(entries []cgroupfs.Entry, mountinfo []byte, cpuDir, v2Mount string) (*cgroupBackend, error) {
	if rel := cgroupfs.V2RelPath(entries); rel != "" && v2Mount != "" {
		v2 := newCgroupV2BackendAtDir(filepath.Join(v2Mount, filepath.FromSlash(rel)))
		if v2.validate() == nil {
			log.Info("resources: reading sandbox stats from cgroup v2 %s", rel)
			return v2, nil
		}
	}
	memRel := cgroupfs.V1RelPath(entries, "memory")
	cpuacctRel := cgroupfs.V1RelPath(entries, "cpuacct")
	v1 := newCgroupV1Backend(mountinfo, memRel, cpuDir, cpuacctRel)
	if v1.validate() == nil {
		log.Info("resources: reading sandbox stats from cgroup v1 (memory=%q cpu=%q cpuacct=%q)",
			memRel, cpuDir, cpuacctRel)
		return v1, nil
	}
	return v1, errNoLimitedCgroup
}

// cgroupBackend reads the sandbox's own cgroup interface files: the sandbox
// subtree's real CPU time, CPU quota, and memory usage/limit. CPU and
// memory degrade independently: whichever resource has no readable cgroup
// view falls back to the host numbers.
type cgroupBackend struct {
	usagePath    string  // cumulative CPU time file; empty when unavailable
	usageNS      bool    // usagePath counts nanoseconds (cgroup v1)
	quotaCores   float64 // >0 when a CPU quota is configured
	memUsedPath  string  // empty when unavailable
	memStatPath  string  // memory.stat, for the working-set computation
	memLimitPath string  // empty when no limit file is available
	memV1        bool    // memLimitPath uses the v1 huge-value encoding

	baseCPUStatPath string
	workloadDir     string
	baseV1          bool
	pressureDir     string
}

func (b *cgroupBackend) pressure() Pressure {
	if b.pressureDir == "" {
		return Pressure{}
	}
	return Pressure{
		CPUSomeAvg10: readPressureAvg10(b.pressureDir, "cpu.pressure", "some"),
		MemFullAvg10: readPressureAvg10(b.pressureDir, "memory.pressure", "full"),
		IOFullAvg10:  readPressureAvg10(b.pressureDir, "io.pressure", "full"),
	}
}

func readPressureAvg10(dir, file, stall string) *float64 {
	data, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return nil
	}
	return parsePressureAvg10(data, stall)
}

func newCgroupV2BackendAtDir(dir string) *cgroupBackend {
	b := &cgroupBackend{}

	// CPU side: cpu.stat is the usage source, cpu.max carries the quota.
	usagePath := filepath.Join(dir, "cpu.stat")
	if fileExists(usagePath) {
		if quotaData, err := os.ReadFile(filepath.Join(dir, "cpu.max")); err == nil {
			if quota, period, limited, ok := parseCPUMax(quotaData); ok {
				b.usagePath = usagePath
				if limited {
					b.quotaCores = quotaCores(quota, period)
				}
			}
		}
	}

	// Memory side: memory.stat backs the working-set computation.
	memUsedPath := filepath.Join(dir, "memory.current")
	memLimitPath := filepath.Join(dir, "memory.max")
	if fileExists(memUsedPath) && fileExists(memLimitPath) {
		b.memUsedPath, b.memLimitPath = memUsedPath, memLimitPath
		if statPath := filepath.Join(dir, "memory.stat"); fileExists(statPath) {
			b.memStatPath = statPath
		}
	}

	return b
}

func newCgroupV1Backend(mountinfo []byte, memRel, cpuDir, cpuacctRel string) *cgroupBackend {
	b := &cgroupBackend{}

	if memRel != "" {
		if dir, err := cgroupV1MountDir([]string{cgroupV1MemoryDir}, "memory"); err == nil {
			memDir := cgroupfs.Dir(mountinfo, dir, memRel)
			usedPath := filepath.Join(memDir, "memory.usage_in_bytes")
			limitPath := filepath.Join(memDir, "memory.limit_in_bytes")
			if fileExists(usedPath) && fileExists(limitPath) {
				b.memUsedPath, b.memLimitPath, b.memV1 = usedPath, limitPath, true
				if statPath := filepath.Join(memDir, "memory.stat"); fileExists(statPath) {
					b.memStatPath = statPath
				}
			}
		}
	}

	// The quota and accounting controllers can be mounted separately.
	if cpuacctRel != "" {
		if dir, err := cgroupV1MountDir(cgroupV1CPUAcctDirs, "cpuacct"); err == nil {
			usagePath := filepath.Join(cgroupfs.Dir(mountinfo, dir, cpuacctRel), "cpuacct.usage")
			if fileExists(usagePath) {
				b.usagePath, b.usageNS = usagePath, true
				if cpuDir != "" {
					b.quotaCores = v1QuotaCores(cpuDir)
				}
			}
		}
	}
	return b
}

// validate requires at least one readable resource side and at least one
// real limit. Without any limit the cgroup does not bound the sandbox: it
// cannot distinguish a constrained container from an unconstrained VM
// guest, so the caller should use the host view instead.
func (b *cgroupBackend) validate() error {
	if b.usagePath == "" && b.memUsedPath == "" {
		return errNoLimitedCgroup
	}
	if !b.hasAnyLimit() {
		return errNoLimitedCgroup
	}
	return nil
}

// hasAnyLimit reports whether a real CPU quota or memory limit is
// configured.
func (b *cgroupBackend) hasAnyLimit() bool {
	if b.quotaCores > 0 {
		return true
	}
	if b.memLimitPath == "" {
		return false
	}
	data, err := os.ReadFile(b.memLimitPath)
	if err != nil {
		return false
	}
	if b.memV1 {
		_, limited, _ := parseV1MemoryLimit(data)
		return limited
	}
	_, limited, _ := parseMemoryMax(data)
	return limited
}

func (b *cgroupBackend) sampleCPU(ctx context.Context, interval time.Duration) (float64, cpuThrottlingReadings, error) {
	percent, base, err := b.cpuWindow(ctx, interval)
	if ctx.Err() != nil {
		return 0, cpuThrottlingReadings{}, ctx.Err()
	}
	if base == nil && b.baseCPUStatPath != "" {
		base = new(cpuStatThrottling)
		readThrottling(b.baseCPUStatPath, base, b.baseV1)
	}
	readings := cpuThrottlingReadings{baseV1: b.baseV1}
	if base != nil {
		readings.base = *base
	}
	if b.workloadDir != "" {
		data, err := os.ReadFile(filepath.Join(b.workloadDir, "cpu.max"))
		if err == nil {
			if _, _, limited, ok := parseCPUMax(data); ok && limited {
				readThrottling(filepath.Join(b.workloadDir, "cpu.stat"), &readings.workload, false)
			}
		}
	}
	return percent, readings, err
}

func readThrottling(path string, counters *cpuStatThrottling, v1 bool) {
	if data, err := os.ReadFile(path); err == nil {
		parseCPUStat(data, counters, v1)
	}
}

// cpuWindow returns a non-nil base result when the trailing usage read has
// already attempted to collect the same cpu.stat, even if that read failed.
func (b *cgroupBackend) cpuWindow(ctx context.Context, interval time.Duration) (float64, *cpuStatThrottling, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	if b.usagePath == "" {
		percent, err := hostBackend{}.cpuPercent(ctx, interval)
		return percent, nil, err
	}
	start := time.Now()
	prev, err := b.cpuUSec(nil)
	if err != nil {
		percent, err := hostBackend{}.cpuPercent(ctx, interval)
		return percent, nil, err
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case <-timer.C:
	}
	var base *cpuStatThrottling
	if b.usagePath == b.baseCPUStatPath {
		base = new(cpuStatThrottling)
	}
	cur, err := b.cpuUSec(base)
	if err != nil {
		// Cgroup and host counters have different baselines, so fallback
		// needs a fresh host window.
		percent, err := hostBackend{}.cpuPercent(ctx, interval)
		return percent, base, err
	}
	return cpuDeltaPercent(prev, cur, time.Since(start), b.cpuCount()), base, nil
}

func (b *cgroupBackend) cpuCount() float64 {
	if b.quotaCores > 0 {
		return b.quotaCores
	}
	return float64(runtime.GOMAXPROCS(-1))
}

func (b *cgroupBackend) memoryStats() (MemoryUsage, error) {
	if b.memUsedPath == "" {
		return hostBackend{}.memoryStats()
	}
	data, err := os.ReadFile(b.memUsedPath)
	if err != nil {
		// Degrade to the host view instead of erroring: the cgroup view can
		// disappear while the sandbox is being torn down.
		return hostBackend{}.memoryStats()
	}
	used, ok := parseSingleInt(data)
	if !ok || used < 0 {
		return hostBackend{}.memoryStats()
	}
	used = b.workingSet(used)
	if b.memLimitPath != "" {
		if limitData, err := os.ReadFile(b.memLimitPath); err == nil {
			var limit int64
			var limited bool
			if b.memV1 {
				limit, limited, _ = parseV1MemoryLimit(limitData)
			} else {
				limit, limited, _ = parseMemoryMax(limitData)
			}
			if limited {
				return MemoryUsage{UsedBytes: used, TotalBytes: max(limit, 0)}, nil
			}
		}
	}
	// No configured limit: capacity is the host (or VM) total.
	host, err := hostBackend{}.memoryStats()
	if err != nil {
		return MemoryUsage{}, err
	}
	return MemoryUsage{UsedBytes: used, TotalBytes: host.TotalBytes}, nil
}

// workingSet subtracts reclaimable file cache from raw cgroup usage:
// memory.current charges page cache that the kernel reclaims before OOM, so
// an I/O-heavy sandbox (package installs, builds, clones) would otherwise
// read as memory pressure. v2 exposes inactive_file, v1 the hierarchical
// total_inactive_file — the same approximation kubelet uses for
// working-set. When the stat file is unreadable the raw usage is kept
// (conservative).
func (b *cgroupBackend) workingSet(used int64) int64 {
	if b.memStatPath == "" {
		return used
	}
	data, err := os.ReadFile(b.memStatPath)
	if err != nil {
		return used
	}
	field := "inactive_file"
	if b.memV1 {
		field = "total_inactive_file"
	}
	cache, ok := parseMemoryStatField(data, field)
	if !ok || cache <= 0 {
		return used
	}
	return max(used-cache, 0)
}

// cpuUSec reads the cumulative sandbox CPU time in microseconds.
func (b *cgroupBackend) cpuUSec(throttling *cpuStatThrottling) (uint64, error) {
	data, err := os.ReadFile(b.usagePath)
	if err != nil {
		return 0, err
	}
	var raw uint64
	var ok bool
	if b.usageNS {
		if raw, ok = parseSingleUint(data); !ok {
			return 0, fmt.Errorf("unparseable CPU usage file %s", b.usagePath)
		}
		raw /= 1000 // ns -> µs
		return raw, nil
	}
	if raw, ok = parseCPUStat(data, throttling, false); !ok {
		return 0, fmt.Errorf("unparseable CPU usage file %s", b.usagePath)
	}
	return raw, nil
}

func cgroupV1CPUDir(mountinfo []byte, rel string) string {
	if rel == "" {
		return ""
	}
	dir, err := cgroupV1MountDir(cgroupV1QuotaDirs, "cpu")
	if err != nil {
		return ""
	}
	return cgroupfs.Dir(mountinfo, dir, rel)
}

// v1QuotaCores reads the v1 CFS quota files of a cpu controller directory
// and returns the configured core count (0 when unlimited or unreadable).
func v1QuotaCores(cpuDir string) float64 {
	quotaData, err := os.ReadFile(filepath.Join(cpuDir, "cpu.cfs_quota_us"))
	if err != nil {
		return 0
	}
	periodData, err := os.ReadFile(filepath.Join(cpuDir, "cpu.cfs_period_us"))
	if err != nil {
		return 0
	}
	quota, limited, ok := parseV1QuotaUS(quotaData)
	if !ok || !limited {
		return 0
	}
	period, ok := parseSingleInt(periodData)
	if !ok || period <= 0 {
		return 0
	}
	return quotaCores(quota, period)
}

// cgroupV2Mount locates the cgroup v2 filesystem mount.
func cgroupV2Mount() (string, error) {
	if fileExists(filepath.Join(cgroupV2Dir, "cgroup.controllers")) {
		return cgroupV2Dir, nil
	}
	return cgroupfs.ScanMounts(func(_ string, fstype string, _ []string) bool {
		return fstype == "cgroup2"
	})
}

// cgroupV1MountDir locates a v1 controller hierarchy mount: the default
// directories first, then /proc/self/mounts by controller name.
func cgroupV1MountDir(defaultDirs []string, controllers ...string) (string, error) {
	for _, dir := range defaultDirs {
		if _, err := os.Stat(dir); err == nil {
			return dir, nil
		}
	}
	return cgroupfs.ScanMounts(func(_ string, fstype string, options []string) bool {
		if fstype != "cgroup" {
			return false
		}
		for _, controller := range controllers {
			if cgroupfs.OptionsHave(options, controller) {
				return true
			}
		}
		return false
	})
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
