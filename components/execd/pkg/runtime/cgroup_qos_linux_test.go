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

func TestInitCgroupQoS_PreservesBaseWhenWorkloadCreationFails(t *testing.T) {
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

	scope, ok := cgroupfs.GetSandboxV2Scope()
	require.True(t, ok)
	require.Equal(t, baseDir, scope.BaseDir)
	require.Empty(t, scope.WorkloadDir)
	require.False(t, scope.WorkloadCPUQuotaConfigured)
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
