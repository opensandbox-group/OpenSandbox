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

package runtime

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/cgroupfs"
	"github.com/alibaba/opensandbox/execd/pkg/isolation"
)

func setupFakeCgroupV2Env(t *testing.T, controllers string) (baseDir string) {
	t.Helper()
	tmp := t.TempDir()
	baseDir = filepath.Join(tmp, "cgroup")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "cgroup.controllers"), []byte(controllers+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "cgroup.subtree_control"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "pids.max"), []byte("1024\n"), 0o644))

	procCgroup := filepath.Join(tmp, "proc_cgroup")
	require.NoError(t, os.WriteFile(procCgroup, []byte("0::/\n"), 0o644))
	procMountinfo := filepath.Join(tmp, "proc_mountinfo")
	require.NoError(t, os.WriteFile(procMountinfo, nil, 0o644))
	procFilesystems := filepath.Join(tmp, "proc_filesystems")
	require.NoError(t, os.WriteFile(procFilesystems, []byte("nodev\tcgroup2\n"), 0o644))
	procMeminfo := filepath.Join(tmp, "proc_meminfo")
	require.NoError(t, os.WriteFile(procMeminfo, []byte("MemTotal:       1048576 kB\n"), 0o644))

	origDefaultMount := cgroupQoSDefaultMount
	origProcCgroup := cgroupQoSProcCgroup
	origProcMountinfo := cgroupQoSProcMountinfo
	origProcFilesystems := cgroupQoSProcFilesystems
	origProcMeminfo := cgroupQoSProcMeminfo
	origScan := cgroupQoSScanV2Mount
	origMount := cgroupQoSMount
	origProbe := cgroupQoSProbeCloneIntoCgroup
	origNumCPU := cgroupQoSNumCPU
	origSelfPID := cgroupQoSSelfPID

	cgroupQoSDefaultMount = baseDir
	cgroupQoSProcCgroup = procCgroup
	cgroupQoSProcMountinfo = procMountinfo
	cgroupQoSProcFilesystems = procFilesystems
	cgroupQoSProcMeminfo = procMeminfo
	cgroupQoSScanV2Mount = func() (string, error) { return baseDir, nil }
	cgroupQoSMount = func(string) error { return nil }
	cgroupQoSProbeCloneIntoCgroup = func(int) error { return nil }
	cgroupQoSNumCPU = func() int { return 2 }
	cgroupQoSSelfPID = func() int { return 4242 }

	t.Cleanup(func() {
		cgroupQoS.reset()
		cgroupQoSDefaultMount = origDefaultMount
		cgroupQoSProcCgroup = origProcCgroup
		cgroupQoSProcMountinfo = origProcMountinfo
		cgroupQoSProcFilesystems = origProcFilesystems
		cgroupQoSProcMeminfo = origProcMeminfo
		cgroupQoSScanV2Mount = origScan
		cgroupQoSMount = origMount
		cgroupQoSProbeCloneIntoCgroup = origProbe
		cgroupQoSNumCPU = origNumCPU
		cgroupQoSSelfPID = origSelfPID
	})
	return baseDir
}

func TestInitCgroupQoS_HappyPath(t *testing.T) {
	baseDir := setupFakeCgroupV2Env(t, "cpu memory pids")

	cfg := isolation.DefaultConfig()
	cfg.QoS.Entrypoint = "high"
	cfg.QoS.Cgroup.Enabled = true
	cfg.QoS.Cgroup.WorkloadCPUMaxPercent = 80

	require.NoError(t, InitCgroupQoS(cfg, true, false))
	require.True(t, cgroupQoS.enabled.Load())
	assert.True(t, cgroupQoS.isHighEntrypoint())

	sysDir := filepath.Join(baseDir, cgroupSystemDirName)
	wkDir := filepath.Join(baseDir, cgroupWorkloadDirName)

	readFile := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		require.NoError(t, err)
		return string(b)
	}

	assert.Equal(t, "4242", readFile(filepath.Join(sysDir, "cgroup.procs")))
	assert.Equal(t, "1000", readFile(filepath.Join(sysDir, "cpu.weight")))
	assert.Equal(t, "100", readFile(filepath.Join(wkDir, "cpu.weight")))
	assert.Equal(t, "160000 100000", readFile(filepath.Join(wkDir, "cpu.max")))
	assert.Equal(t, "67108864", readFile(filepath.Join(sysDir, "memory.low")))
	assert.Equal(t, "939524096", readFile(filepath.Join(wkDir, "memory.max")))
	assert.Equal(t, "896", readFile(filepath.Join(wkDir, "pids.max")))

	scope, ok := cgroupfs.GetSandboxV2Scope()
	require.True(t, ok)
	assert.Equal(t, baseDir, scope.Mount)
	assert.Equal(t, baseDir, scope.BaseDir)
	assert.Equal(t, "/", scope.BaseRelPath)
	assert.Equal(t, sysDir, scope.SystemDir)
	assert.Equal(t, wkDir, scope.WorkloadDir)
	assert.Empty(t, scope.ExternalDir)

	cmd := exec.Command("/bin/true")
	appliedFD, fallback := cgroupQoS.preparePlacement(cmd, false)
	assert.True(t, appliedFD)
	assert.False(t, fallback)
	require.NotNil(t, cmd.SysProcAttr)
	assert.True(t, cmd.SysProcAttr.UseCgroupFD)
	assert.GreaterOrEqual(t, cmd.SysProcAttr.CgroupFD, 0)

	skippedCmd := exec.Command("/bin/true")
	appliedFD, fallback = cgroupQoS.preparePlacement(skippedCmd, true)
	assert.False(t, appliedFD)
	assert.False(t, fallback)
	assert.Nil(t, skippedCmd.SysProcAttr)
}

func TestInitCgroupQoS_DoesNotRegisterScopeWhenWorkloadCreationFails(t *testing.T) {
	baseDir := setupFakeCgroupV2Env(t, "cpu memory pids")
	workloadDir := filepath.Join(baseDir, cgroupWorkloadDirName)
	require.NoError(t, os.WriteFile(workloadDir, nil, 0o644))

	cfg := isolation.DefaultConfig()
	cfg.QoS.Cgroup.Enabled = true
	cfg.QoS.Cgroup.WorkloadCPUMaxPercent = 50
	require.NoError(t, InitCgroupQoS(cfg, true, false))
	require.False(t, cgroupQoS.enabled.Load())
	require.Equal(t, "degraded", cgroupQoS.layerState.Load().State)
	moved, err := os.ReadFile(filepath.Join(baseDir, cgroupSystemDirName, "cgroup.procs"))
	require.NoError(t, err)
	require.Equal(t, "4242", string(moved))

	_, registered := cgroupfs.GetSandboxV2Scope()
	require.False(t, registered)
}

func TestInitCgroupQoS_AutoMount(t *testing.T) {
	baseDir := setupFakeCgroupV2Env(t, "cpu memory pids")
	cgroupQoSScanV2Mount = func() (string, error) { return "", errors.New("not mounted") }
	var mountedTarget string
	cgroupQoSMount = func(target string) error {
		mountedTarget = target
		return nil
	}

	cfg := isolation.DefaultConfig()
	cfg.QoS.Cgroup.Enabled = true
	cfg.QoS.Cgroup.AutoMount = true

	require.NoError(t, InitCgroupQoS(cfg, true, false))
	assert.Equal(t, baseDir, mountedTarget)
	assert.True(t, cgroupQoS.enabled.Load())
	st := cgroupQoS.layerState.Load()
	require.NotNil(t, st)
	assert.Equal(t, "active", st.State)
	assert.Contains(t, st.Message, "auto_mounted=true")
}

func TestInitCgroupQoS_ProbeRejectsEINVALAndExternalLeaf(t *testing.T) {
	baseDir := setupFakeCgroupV2Env(t, "cpu memory pids")
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "cgroup.procs"), []byte("1\n4242\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "pids.max"), []byte("max\n"), 0o644))
	cgroupQoSProbeCloneIntoCgroup = func(int) error { return syscall.EINVAL }

	cfg := isolation.DefaultConfig()
	cfg.QoS.Cgroup.Enabled = true

	// initMode = false -> pre-existing PID 1 goes to opensandbox-external, not opensandbox-system
	require.NoError(t, InitCgroupQoS(cfg, false, false))
	assert.True(t, cgroupQoS.enabled.Load())
	assert.True(t, cgroupQoS.useProcsFallback.Load())

	extProcs, err := os.ReadFile(filepath.Join(baseDir, cgroupExternalDirName, "cgroup.procs"))
	require.NoError(t, err)
	assert.Equal(t, "1", string(extProcs))

	scope, ok := cgroupfs.GetSandboxV2Scope()
	require.True(t, ok)
	assert.Equal(t, filepath.Join(baseDir, cgroupExternalDirName), scope.ExternalDir)

	st := cgroupQoS.layerState.Load()
	require.NotNil(t, st)
	assert.Equal(t, "degraded", st.State)
	assert.Contains(t, st.Message, "CLONE_INTO_CGROUP unavailable")
	assert.Contains(t, st.Message, "pids: base pids.max is unbounded")
	assert.Contains(t, st.Message, "external_leaf=opensandbox-external")
}

func TestInitCgroupQoS_AncestorBudgets(t *testing.T) {
	type limits struct{ cpu, memory string }
	const unreadable = "<directory>"
	tests := []struct {
		name                      string
		base, parent, root        limits
		submounts, selfBinds      []string
		noMountinfo, noMeminfo    bool
		reserve                   int64
		wantCPU, wantMax, wantLow string
		warning                   string
	}{
		{
			name: "unlimited base",
			base: limits{"max 100000", "max"}, parent: limits{"50000 50000", "268435456"},
			root:    limits{"200000 100000", "536870912"},
			wantCPU: "50000 100000", wantMax: "234881024", wantLow: "16777216",
		},
		{
			name: "loose ancestors preserve the CPU and memory fallbacks",
			base: limits{"max 100000", "max"}, parent: limits{"800000 100000", "2147483648"},
			wantCPU: "100000 100000", wantMax: "939524096", wantLow: "67108864",
		},
		{
			name: "looser base and different ancestor periods",
			base: limits{"125000 50000", "1073741824"}, parent: limits{"50000 100000", "268435456"},
			root:    limits{"30000 50000", "536870912"},
			wantCPU: "25000 100000", wantMax: "234881024", wantLow: "16777216",
		},
		{
			name: "tighter base",
			base: limits{"25000 100000", "134217728"}, parent: limits{"50000 50000", "268435456"},
			wantCPU: "12500 100000", wantMax: "100663296", wantLow: "16777216",
		},
		{
			name: "mount root with explicit reserve and rounded CPU quota",
			base: limits{"invalid", "-1"}, parent: limits{unreadable, ""},
			root: limits{"20000 30000", "268435456"}, reserve: 64 * 1024 * 1024,
			wantCPU: "33333 100000", wantMax: "201326592", wantLow: "33554432",
		},
		{
			name:    "minimum CPU quota",
			parent:  limits{"1000 100000", "268435456"},
			wantCPU: "1000 100000", wantMax: "234881024", wantLow: "16777216",
		},
		{
			name: "missing mountinfo uses base only", noMountinfo: true,
			base: limits{"200000 100000", "536870912"}, parent: limits{"50000 50000", "268435456"},
			wantCPU: "100000 100000", wantMax: "469762048", wantLow: "33554432",
		},
		{
			name: "directory submount uses base only", submounts: []string{"parent"},
			base: limits{"200000 100000", "536870912"}, parent: limits{"50000 50000", "268435456"},
			wantCPU: "100000 100000", wantMax: "469762048", wantLow: "33554432",
		},
		{
			name:      "single file bind mounts leave other controls visible",
			submounts: []string{"parent/base/cpu.max", "parent/memory.max"},
			base:      limits{"1000 100000", "max"}, parent: limits{"50000 100000", "1"},
			root:    limits{"100000 100000", "536870912"},
			wantCPU: "25000 100000", wantMax: "469762048", wantLow: "33554432",
		},
		{
			name:      "read-only base controls mounted onto themselves remain usable",
			selfBinds: []string{"parent/base/cpu.max", "parent/base/memory.max"},
			base:      limits{"100000 100000", "268435456"},
			wantCPU:   "50000 100000", wantMax: "234881024", wantLow: "16777216",
		},
		{
			name: "no finite limits",
			base: limits{"max 100000", "max"}, parent: limits{"100000 0", unreadable},
			root:    limits{"-1 50000", "invalid"},
			wantCPU: "100000 100000", wantMax: "939524096", wantLow: "67108864",
		},
		{
			name: "memory fallback unavailable", noMeminfo: true,
			wantCPU: "100000 100000", warning: "unable to determine total memory",
		},
		{
			name: "ancestor supplies memory when the fallback is unavailable", noMeminfo: true,
			parent:  limits{"", "268435456"},
			wantCPU: "100000 100000", wantMax: "234881024", wantLow: "16777216",
		},
		{
			name: "ancestor cannot fit the reserve but the original cap still fits",
			base: limits{"", "max"}, parent: limits{"", "536870912"}, reserve: 900 * 1024 * 1024,
			wantCPU: "100000 100000", wantMax: "130023424", wantLow: "471859200",
			warning: "ancestor memory reserve unavailable",
		},
		{
			name: "zero memory is a finite hard limit",
			base: limits{"", "536870912"}, parent: limits{"", "0"},
			wantCPU: "100000 100000", warning: "total (0) <= reserve (33554432)",
		},
		{
			name: "total equals reserve", parent: limits{"", "33554432"},
			wantCPU: "100000 100000", warning: "total (33554432) <= reserve (33554432)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mount := setupFakeCgroupV2Env(t, "cpu memory pids")
			parent := filepath.Join(mount, "parent")
			base := filepath.Join(parent, "base")
			require.NoError(t, os.MkdirAll(base, 0o755))

			write := func(path, value string) {
				t.Helper()
				switch value {
				case "":
				case unreadable:
					require.NoError(t, os.Mkdir(path, 0o755))
				default:
					require.NoError(t, os.WriteFile(path, []byte(value+"\n"), 0o644))
				}
			}
			write(filepath.Join(base, "cgroup.controllers"), "cpu memory pids")
			write(filepath.Join(base, "cgroup.subtree_control"), " ")
			write(filepath.Join(base, "pids.max"), "256")
			write(cgroupQoSProcCgroup, "0::/delegated/parent/base")
			mountinfo := fmt.Sprintf("17 10 0:15 /delegated %s rw - cgroup2 cgroup rw", mount)
			for i, submount := range tt.submounts {
				mountinfo += fmt.Sprintf("\n%d 17 0:15 /other %s rw - cgroup2 cgroup rw", 18+i, filepath.Join(mount, submount))
			}
			for i, submount := range tt.selfBinds {
				mountinfo += fmt.Sprintf("\n%d 17 0:15 /delegated/%s %s ro - cgroup2 cgroup rw", 18+len(tt.submounts)+i, submount, filepath.Join(mount, submount))
			}
			write(cgroupQoSProcMountinfo, mountinfo)
			if tt.noMountinfo {
				require.NoError(t, os.Remove(cgroupQoSProcMountinfo))
				write(cgroupQoSProcCgroup, "0::/parent/base")
			}
			if tt.noMeminfo {
				require.NoError(t, os.Remove(cgroupQoSProcMeminfo))
			}
			for dir, values := range map[string]limits{base: tt.base, parent: tt.parent, mount: tt.root} {
				write(filepath.Join(dir, "cpu.max"), values.cpu)
				write(filepath.Join(dir, "memory.max"), values.memory)
			}
			write(filepath.Join(mount, "..", "cpu.max"), "1000 100000")
			write(filepath.Join(mount, "..", "memory.max"), "1")

			cfg := isolation.DefaultConfig()
			cfg.QoS.Cgroup.Enabled = true
			cfg.QoS.Cgroup.WorkloadCPUMaxPercent = 50
			cfg.QoS.Cgroup.MemoryReserveBytes = tt.reserve
			require.NoError(t, InitCgroupQoS(cfg, true, false))
			require.True(t, cgroupQoS.enabled.Load())

			assertLimit := func(leaf, control, want string) {
				t.Helper()
				path := filepath.Join(base, leaf, control)
				if want == "" {
					assert.NoFileExists(t, path)
					return
				}
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, want, string(data), control)
			}
			assertLimit(cgroupWorkloadDirName, "cpu.max", tt.wantCPU)
			assertLimit(cgroupWorkloadDirName, "memory.max", tt.wantMax)
			assertLimit(cgroupSystemDirName, "memory.low", tt.wantLow)
			if tt.warning != "" {
				assert.Contains(t, cgroupQoS.layerState.Load().Message, tt.warning)
			}
		})
	}
}

func TestInitCgroupQoS_AdaptiveSmallMemoryReserve(t *testing.T) {
	baseDir := setupFakeCgroupV2Env(t, "memory")
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "memory.max"), []byte("268435456\n"), 0o644))

	cfg := isolation.DefaultConfig()
	cfg.QoS.Cgroup.Enabled = true
	require.NoError(t, InitCgroupQoS(cfg, true, false))

	sysLow, err := os.ReadFile(filepath.Join(baseDir, cgroupSystemDirName, "memory.low"))
	require.NoError(t, err)
	assert.Equal(t, "16777216", string(sysLow)) // 16 MiB

	wkMax, err := os.ReadFile(filepath.Join(baseDir, cgroupWorkloadDirName, "memory.max"))
	require.NoError(t, err)
	assert.Equal(t, "234881024", string(wkMax)) // 224 MiB
}

func TestEnableSubtreeControllersBatchesReadOnlyWrite(t *testing.T) {
	baseDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o600))
	subtreePath := filepath.Join(baseDir, "cgroup.subtree_control")
	require.NoError(t, os.WriteFile(subtreePath, nil, 0o600))
	var writes []string
	writeFile := func(path string, data []byte, _ os.FileMode) error {
		assert.Equal(t, subtreePath, path)
		writes = append(writes, string(data))
		return &os.PathError{Op: "write", Path: path, Err: syscall.EROFS}
	}

	active, warnings := enableSubtreeControllers(baseDir, []string{"cpu", "memory", "pids"}, writeFile)

	assert.Equal(t, []string{"+cpu +memory +pids"}, writes)
	assert.Empty(t, active)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "+cpu +memory +pids")
}

func TestEnableSubtreeControllersSkipsAlreadyEnabledWrites(t *testing.T) {
	baseDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o600))
	subtreePath := filepath.Join(baseDir, "cgroup.subtree_control")
	require.NoError(t, os.WriteFile(subtreePath, []byte("cpu memory pids\n"), 0o600))
	var writes []string
	writeFile := func(_ string, data []byte, _ os.FileMode) error {
		writes = append(writes, string(data))
		return syscall.EROFS
	}

	active, warnings := enableSubtreeControllers(baseDir, []string{"cpu", "memory", "pids"}, writeFile)

	assert.Empty(t, writes)
	assert.Equal(t, []string{"cpu", "memory", "pids"}, active)
	assert.Empty(t, warnings)
}

func TestEnableSubtreeControllersFallsBackAfterRejectedBatch(t *testing.T) {
	baseDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o600))
	subtreePath := filepath.Join(baseDir, "cgroup.subtree_control")
	require.NoError(t, os.WriteFile(subtreePath, []byte("pids\n"), 0o600))
	var writes []string
	writeFile := func(path string, data []byte, _ os.FileMode) error {
		assert.Equal(t, subtreePath, path)
		writes = append(writes, string(data))
		if string(data) == "+cpu" {
			return nil
		}
		return syscall.EBUSY
	}

	active, warnings := enableSubtreeControllers(baseDir, []string{"cpu", "memory", "pids"}, writeFile)

	assert.Equal(t, []string{"+cpu +memory", "+cpu", "+memory"}, writes)
	assert.Equal(t, []string{"cpu", "pids"}, active)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "enable +memory failed")
}

func TestMoveExistingBaseProcsPreservesSystemMembership(t *testing.T) {
	origSelfPID := cgroupQoSSelfPID
	cgroupQoSSelfPID = func() int { return 4242 }
	t.Cleanup(func() { cgroupQoSSelfPID = origSelfPID })

	for _, tt := range []struct {
		name        string
		baseProcs   string
		systemProcs string
		want        string
	}{
		{name: "already in system group", systemProcs: "4242\n7\n", want: "4242\n7\n"},
		{name: "absent from base and system group", systemProcs: "14242\n", want: "4242"},
		{name: "still in base", baseProcs: "4242\n", want: "4242"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			baseDir := t.TempDir()
			systemDir := filepath.Join(baseDir, cgroupSystemDirName)
			require.NoError(t, os.MkdirAll(systemDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(baseDir, "cgroup.procs"), []byte(tt.baseProcs), 0o600))
			systemProcsPath := filepath.Join(systemDir, "cgroup.procs")
			require.NoError(t, os.WriteFile(systemProcsPath, []byte(tt.systemProcs), 0o600))

			require.NoError(t, moveExistingBaseProcs(baseDir, systemDir, ""))

			procs, err := os.ReadFile(systemProcsPath)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(procs))
		})
	}
}
