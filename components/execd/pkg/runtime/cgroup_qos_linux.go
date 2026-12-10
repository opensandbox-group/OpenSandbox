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
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/execd/pkg/cgroupfs"
	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/resources"
)

const (
	CgroupProbeArg = "--cgroup-probe"
	CgroupWaitArg  = "--cgroup-wait"

	cgroupSystemDirName     = "opensandbox-system"
	cgroupWorkloadDirName   = "opensandbox-workload"
	cgroupExternalDirName   = "opensandbox-external"
	cgroupMaxValue          = "max"
	cgroupSystemCPUWeight   = 1000
	cgroupWorkloadCPUWeight = 100
	cgroupMinMemoryReserve  = 32 * 1024 * 1024  // 32 MiB
	cgroupMaxMemoryReserve  = 128 * 1024 * 1024 // 128 MiB
	cgroupDefaultPIDReserve = 128
	cgroupCPUPeriodUSec     = 100000
)

// Test-overridable OS seams.
var (
	cgroupQoSDefaultMount    = "/sys/fs/cgroup"
	cgroupQoSProcCgroup      = "/proc/self/cgroup"
	cgroupQoSProcMountinfo   = "/proc/self/mountinfo"
	cgroupQoSProcFilesystems = "/proc/filesystems"
	cgroupQoSProcMeminfo     = "/proc/meminfo"
	cgroupQoSScanV2Mount     = func() (string, error) {
		return cgroupfs.ScanMounts(func(_, fstype string, _ []string) bool {
			return fstype == "cgroup2"
		})
	}
	cgroupQoSMount = func(target string) error {
		return unix.Mount("none", target, "cgroup2", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
	}
	cgroupQoSProbeCloneIntoCgroup = probeCloneIntoCgroup
	cgroupQoSSelfExe              = os.Executable
	cgroupQoSNumCPU               = runtime.NumCPU
	cgroupQoSSelfPID              = os.Getpid
)

type cgroupQoSState struct {
	mu                sync.Mutex
	enabled           atomic.Bool
	entrypoint        string
	workloadDir       string
	workloadProcsPath string
	workloadFD        int
	useProcsFallback  atomic.Bool
	layerState        atomic.Pointer[LayerState]
}

var cgroupQoS = cgroupQoSState{workloadFD: -1}

// RunCgroupWaitHelper implements the pre-exec stop/ack barrier for the
// cgroup.procs fallback path: it blocks on the inherited ack pipe until the
// parent moves this PID into opensandbox-workload, then execs the target.
// If an exec-error pipe fd (>= 3) is provided, it is marked FD_CLOEXEC so a
// successful exec signals EOF to the parent while an exec failure reports the
// 4-byte native-endian errno synchronously.
func RunCgroupWaitHelper(args []string) error {
	if len(args) < 4 || args[2] != "--" {
		return fmt.Errorf("invalid %s arguments", CgroupWaitArg)
	}
	ackFD, err := strconv.Atoi(args[0])
	if err != nil || ackFD < 3 {
		return fmt.Errorf("invalid ack fd %q", args[0])
	}
	errFD, err := strconv.Atoi(args[1])
	if err != nil || (errFD != -1 && errFD < 3) {
		return fmt.Errorf("invalid exec-error fd %q", args[1])
	}
	if errFD >= 3 {
		_, _ = unix.FcntlInt(uintptr(errFD), unix.F_SETFD, unix.FD_CLOEXEC)
	}
	var buf [1]byte
	for {
		n, readErr := unix.Read(ackFD, buf[:])
		if errors.Is(readErr, unix.EINTR) {
			continue
		}
		_ = unix.Close(ackFD)
		if readErr != nil {
			reportCgroupExecError(errFD, readErr)
			return fmt.Errorf("cgroup wait barrier read failed: %w", readErr)
		}
		if n == 0 {
			reportCgroupExecError(errFD, syscall.EPIPE)
			return errors.New("cgroup wait barrier closed before ack")
		}
		break
	}
	targetArgs := args[3:]
	targetPath, err := exec.LookPath(targetArgs[0])
	if err != nil {
		targetPath = targetArgs[0]
	}
	execErr := syscall.Exec(targetPath, targetArgs, os.Environ())
	if reportCgroupExecError(errFD, execErr) {
		os.Exit(127)
	}
	return execErr
}

func reportCgroupExecError(errFD int, err error) bool {
	if errFD < 3 {
		return false
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) || errno == 0 || errno > math.MaxUint32 {
		errno = syscall.ENOENT
	}
	var raw [4]byte
	binary.NativeEndian.PutUint32(raw[:], uint32(errno))
	_, writeErr := unix.Write(errFD, raw[:])
	_ = unix.Close(errFD)
	return writeErr == nil
}

// InitCgroupQoS initializes OSEP-0031 Phase 2 cgroup v2 isolation.
// Invalid static config returns an error; missing kernel/mount/controller
// prerequisites degrade fail-open and are reported via ReportHardening.
func InitCgroupQoS(cfg isolation.Config, initMode bool, clone3Compat bool) error {
	if err := cfg.QoS.Validate(); err != nil {
		return err
	}
	cgroupQoS.reset()

	cc := cfg.QoS.Cgroup
	if !cc.Enabled {
		cgroupQoS.setState(LayerState{
			State:   layerStateDisabled,
			Message: "cgroup v2 QoS isolation is not enabled ([qos.cgroup] enabled = false)",
		})
		return nil
	}

	cgroupQoS.mu.Lock()
	cgroupQoS.entrypoint = cfg.QoS.Entrypoint
	cgroupQoS.mu.Unlock()

	mount, autoMounted, err := ensureCgroupV2Mount(cc.AutoMount)
	if err != nil {
		log.Warn("qos.cgroup: unavailable (continuing without cgroup isolation): %v", err)
		cgroupQoS.setState(LayerState{State: "unsupported", Message: err.Error()})
		return nil
	}

	baseRel, baseDir, mountinfo, err := resolveBaseCgroupV2Dir(mount)
	if err != nil {
		log.Warn("qos.cgroup: base cgroup unavailable (continuing without cgroup isolation): %v", err)
		cgroupQoS.setState(LayerState{State: "unsupported", Message: err.Error()})
		return nil
	}

	systemDir := filepath.Join(baseDir, cgroupSystemDirName)
	workloadDir := filepath.Join(baseDir, cgroupWorkloadDirName)
	externalDir := ""
	if !initMode {
		externalDir = filepath.Join(baseDir, cgroupExternalDirName)
	}

	// Satisfy cgroup v2's no-internal-process rule for both root and delegated
	// non-root bases: move execd into opensandbox-system (and pre-existing
	// external processes into opensandbox-external when init mode is off)
	// before enabling controllers in <base>/cgroup.subtree_control.
	if err := os.MkdirAll(systemDir, 0o755); err != nil {
		msg := fmt.Sprintf("cannot create %s: %v", systemDir, err)
		log.Warn("qos.cgroup: %s (continuing without cgroup isolation)", msg)
		cgroupQoS.setState(LayerState{State: "unsupported", Message: msg})
		return nil
	}
	if externalDir != "" {
		if err := os.MkdirAll(externalDir, 0o755); err != nil {
			msg := fmt.Sprintf("cannot create %s: %v", externalDir, err)
			log.Warn("qos.cgroup: %s (continuing without cgroup isolation)", msg)
			cgroupQoS.setState(LayerState{State: "degraded", Message: msg})
			return nil
		}
	}
	resources.SetQoSCPUThrottlingBaseDir(baseDir)

	if err := moveExistingBaseProcs(baseDir, systemDir, externalDir); err != nil {
		msg := fmt.Sprintf("cannot move execd into %s: %v", systemDir, err)
		log.Warn("qos.cgroup: %s (continuing without cgroup isolation)", msg)
		cgroupQoS.setState(LayerState{State: "degraded", Message: msg})
		return nil
	}

	activeCtrls, warnings := enableSubtreeControllers(baseDir, []string{"cpu", "memory", "pids"}, os.WriteFile)

	if err := os.MkdirAll(workloadDir, 0o755); err != nil {
		msg := fmt.Sprintf("cannot create %s: %v", workloadDir, err)
		log.Warn("qos.cgroup: %s (continuing without cgroup isolation)", msg)
		cgroupQoS.setState(LayerState{State: "degraded", Message: msg})
		return nil
	}

	cpuActive := slices.Contains(activeCtrls, "cpu")
	memoryActive := slices.Contains(activeCtrls, "memory")
	var budgetPaths cgroupBudgetPaths
	if memoryActive || (cpuActive && cc.WorkloadCPUMaxPercent > 0) {
		budgetPaths = visibleCgroupBudgetPaths(mountinfo, mount, baseDir)
	}
	if cpuActive {
		warnings = append(warnings, applyCPULimits(budgetPaths, systemDir, workloadDir, cc)...)
	}
	if memoryActive {
		warnings = append(warnings, applyMemoryLimits(budgetPaths, systemDir, workloadDir, cc)...)
	}
	if slices.Contains(activeCtrls, "pids") {
		warnings = append(warnings, applyPIDsLimits(baseDir, workloadDir, cc)...)
	}
	cgroupfs.SetSandboxV2Scope(cgroupfs.SandboxV2Scope{
		Mount:                      mount,
		BaseRelPath:                baseRel,
		BaseDir:                    baseDir,
		SystemDir:                  systemDir,
		WorkloadDir:                workloadDir,
		ExternalDir:                externalDir,
		WorkloadCPUQuotaConfigured: cc.WorkloadCPUMaxPercent > 0,
	})

	fd, fdErr := unix.Open(workloadDir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if fdErr != nil {
		warnings = append(warnings, fmt.Sprintf("open workload dir fd: %v (using pre-exec cgroup.procs fallback)", fdErr))
		fd = -1
	}

	useFallback := clone3Compat || fd < 0
	if clone3Compat {
		warnings = append(warnings, "clone3compat active (using pre-exec cgroup.procs fallback)")
	} else if fd >= 0 {
		if probeErr := cgroupQoSProbeCloneIntoCgroup(fd); probeErr != nil {
			useFallback = true
			warnings = append(warnings, fmt.Sprintf("CLONE_INTO_CGROUP unavailable (%v); using pre-exec cgroup.procs fallback", probeErr))
		}
	}

	cgroupQoS.mu.Lock()
	cgroupQoS.workloadDir = workloadDir
	cgroupQoS.workloadProcsPath = filepath.Join(workloadDir, "cgroup.procs")
	cgroupQoS.workloadFD = fd
	cgroupQoS.mu.Unlock()
	cgroupQoS.useProcsFallback.Store(useFallback)
	cgroupQoS.enabled.Store(true)

	state := "active"
	if len(activeCtrls) == 0 || len(warnings) > 0 {
		state = "degraded"
	}
	var parts []string
	parts = append(parts, fmt.Sprintf("controllers=%v", activeCtrls))
	if autoMounted {
		parts = append(parts, "auto_mounted=true")
	}
	if externalDir != "" {
		parts = append(parts, "external_leaf="+cgroupExternalDirName)
	}
	if len(warnings) > 0 {
		parts = append(parts, strings.Join(warnings, "; "))
	}
	msg := "cgroup v2 QoS " + state + " (" + strings.Join(parts, ", ") + ")"
	if state == "active" {
		log.Info("qos.cgroup: %s", msg)
	} else {
		log.Warn("qos.cgroup: %s", msg)
	}
	cgroupQoS.setState(LayerState{State: state, Message: msg})
	return nil
}

func probeCloneIntoCgroup(workloadFD int) error {
	selfExe, err := cgroupQoSSelfExe()
	if err != nil {
		return err
	}
	cmd := exec.Command(selfExe, CgroupProbeArg)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		UseCgroupFD: true,
		CgroupFD:    workloadFD,
	}
	err = cmd.Run()
	if err != nil && (errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EPERM)) {
		return err
	}
	return nil
}

func (s *cgroupQoSState) reset() {
	s.enabled.Store(false)
	s.useProcsFallback.Store(false)
	s.mu.Lock()
	if s.workloadFD >= 0 {
		_ = unix.Close(s.workloadFD)
		s.workloadFD = -1
	}
	s.entrypoint = ""
	s.workloadDir = ""
	s.workloadProcsPath = ""
	s.mu.Unlock()
	cgroupfs.ResetSandboxV2Scope()
	resources.SetQoSCPUThrottlingBaseDir("")
}

func (s *cgroupQoSState) setState(st LayerState) {
	s.layerState.Store(&st)
}

func (s *cgroupQoSState) isHighEntrypoint() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entrypoint == "high"
}

func (s *cgroupQoSState) preparePlacement(cmd *exec.Cmd, skip bool) (appliedFD bool, needFallback bool) {
	if skip || !s.enabled.Load() {
		return false, false
	}
	if s.useProcsFallback.Load() {
		return false, true
	}
	s.mu.Lock()
	fd := s.workloadFD
	s.mu.Unlock()
	if fd < 0 {
		return false, true
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = fd
	return true, false
}

func (s *cgroupQoSState) startWithPlacement(cmd *exec.Cmd, startFn func() error, skip bool) (*os.File, *os.File, error) {
	_, needFallback := s.preparePlacement(cmd, skip)
	if !needFallback {
		return nil, nil, startFn()
	}
	return s.startWithPreExecBarrier(cmd, startFn)
}

func (s *cgroupQoSState) startWithPreExecBarrier(cmd *exec.Cmd, startFn func() error) (*os.File, *os.File, error) {
	selfExe, exeErr := cgroupQoSSelfExe()
	ackR, ackW, pipeErr := os.Pipe()
	errR, errW, errPipeErr := os.Pipe()
	if exeErr != nil || pipeErr != nil || errPipeErr != nil {
		closeFiles(ackR, ackW, errR, errW)
		err := startFn()
		if err == nil && cmd.Process != nil {
			s.movePIDToWorkload(cmd.Process.Pid)
		}
		return nil, nil, err
	}
	defer ackW.Close()

	origPath := cmd.Path
	origArgs := cmd.Args
	if len(origArgs) == 0 {
		origArgs = []string{origPath}
	} else {
		origArgs = append([]string{origPath}, origArgs[1:]...)
	}

	ackFD := 3 + len(cmd.ExtraFiles)
	errFD := ackFD + 1
	cmd.ExtraFiles = append(cmd.ExtraFiles, ackR, errW)
	cmd.Path = selfExe
	cmd.Args = append([]string{selfExe, CgroupWaitArg, strconv.Itoa(ackFD), strconv.Itoa(errFD), "--"}, origArgs...)

	err := startFn()
	_ = ackR.Close()
	if err != nil {
		closeFiles(errR, errW)
		return nil, nil, err
	}
	if cmd.Process != nil {
		s.movePIDToWorkload(cmd.Process.Pid)
	}
	_, _ = ackW.Write([]byte{1})
	return errR, errW, nil
}

func closeFiles(files ...*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

func (s *cgroupQoSState) movePIDToWorkload(pid int) {
	s.mu.Lock()
	procsPath := s.workloadProcsPath
	s.mu.Unlock()
	if procsPath == "" || pid <= 0 {
		return
	}
	if err := os.WriteFile(procsPath, []byte(strconv.Itoa(pid)), 0o600); err != nil {
		log.Warn("qos.cgroup: move pid %d to %s failed: %v", pid, procsPath, err)
	}
}

func ensureCgroupV2Mount(autoMount bool) (mount string, autoMounted bool, err error) {
	if m, scanErr := cgroupQoSScanV2Mount(); scanErr == nil && m != "" {
		return m, false, nil
	}
	if !autoMount {
		return "", false, errors.New("cgroup v2 is not mounted and auto_mount is disabled")
	}
	fsData, err := os.ReadFile(cgroupQoSProcFilesystems)
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", cgroupQoSProcFilesystems, err)
	}
	if !filesystemsHas(fsData, "cgroup2") {
		return "", false, errors.New("kernel does not advertise cgroup2 in /proc/filesystems")
	}
	if err := os.MkdirAll(cgroupQoSDefaultMount, 0o755); err != nil {
		return "", false, fmt.Errorf("mkdir %s: %w", cgroupQoSDefaultMount, err)
	}
	if err := cgroupQoSMount(cgroupQoSDefaultMount); err != nil {
		return "", false, fmt.Errorf("mount cgroup2 at %s: %w", cgroupQoSDefaultMount, err)
	}
	return cgroupQoSDefaultMount, true, nil
}

func filesystemsHas(data []byte, target string) bool {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[len(fields)-1] == target {
			return true
		}
	}
	return false
}

func resolveBaseCgroupV2Dir(mount string) (rel string, dir string, mountinfo []byte, err error) {
	data, err := os.ReadFile(cgroupQoSProcCgroup)
	if err != nil {
		return "", "", nil, fmt.Errorf("read %s: %w", cgroupQoSProcCgroup, err)
	}
	entries := cgroupfs.ParseEntries(data)
	rel = cgroupfs.V2RelPath(entries)
	if rel == "" {
		return "", "", nil, errors.New("no pure cgroup v2 hierarchy in /proc/self/cgroup")
	}
	mountinfo, _ = os.ReadFile(cgroupQoSProcMountinfo)
	dir = cgroupfs.Dir(mountinfo, mount, rel)
	if _, err := os.Stat(filepath.Join(dir, "cgroup.controllers")); err != nil {
		return "", "", nil, fmt.Errorf("cgroup v2 base %s not accessible: %w", dir, err)
	}
	return rel, dir, mountinfo, nil
}

func moveExistingBaseProcs(baseDir, systemDir, externalDir string) error {
	systemProcs := filepath.Join(systemDir, "cgroup.procs")
	selfPID := strconv.Itoa(cgroupQoSSelfPID())
	// In delegated non-root cgroups (e.g. Docker --cgroupns=private), cgroup v2's
	// no-internal-process rule rejects subtree_control writes with EBUSY if any
	// startup process remains in <base>. When EXECD_INIT is off, move other
	// pre-existing processes (such as the external bootstrap ENTRYPOINT) into a
	// neutral external leaf rather than opensandbox-system.
	otherTargetDir := systemDir
	if externalDir != "" {
		otherTargetDir = externalDir
	}
	otherProcs := filepath.Join(otherTargetDir, "cgroup.procs")
	selfInBase := false
	if data, err := os.ReadFile(filepath.Join(baseDir, "cgroup.procs")); err == nil {
		for _, field := range strings.Fields(string(data)) {
			if field == selfPID {
				selfInBase = true
				continue
			}
			if err := os.WriteFile(otherProcs, []byte(field), 0o600); err != nil {
				log.Warn("qos.cgroup: move existing pid %s to %s failed: %v", field, otherTargetDir, err)
			}
		}
	}
	// Absence from the base is not proof of system-group membership on
	// restart. Skip the write only when execd is already in the system leaf.
	if !selfInBase {
		if data, err := os.ReadFile(systemProcs); err == nil && slices.Contains(strings.Fields(string(data)), selfPID) {
			return nil
		}
	}
	return os.WriteFile(systemProcs, []byte(selfPID), 0o600)
}

func enableSubtreeControllers(baseDir string, want []string, writeFile func(string, []byte, os.FileMode) error) (active []string, warnings []string) {
	data, err := os.ReadFile(filepath.Join(baseDir, "cgroup.controllers"))
	if err != nil {
		return nil, []string{fmt.Sprintf("read cgroup.controllers: %v", err)}
	}
	avail := strings.Fields(string(data))
	subtreePath := filepath.Join(baseDir, "cgroup.subtree_control")
	current := make(map[string]bool)
	if enabled, readErr := os.ReadFile(subtreePath); readErr == nil {
		for _, ctrl := range strings.Fields(string(enabled)) {
			current[ctrl] = true
		}
	}

	var available, missing []string
	for _, ctrl := range want {
		if !slices.Contains(avail, ctrl) {
			warnings = append(warnings, fmt.Sprintf("controller %q unavailable", ctrl))
			continue
		}
		available = append(available, ctrl)
		if !current[ctrl] {
			missing = append(missing, ctrl)
		}
	}
	if len(missing) == 0 {
		return available, warnings
	}

	// A single write takes the global cgroup_mutex once instead of once per
	// controller; controllers already enabled are omitted to keep that write a
	// true no-op when the parent already delegated them.
	ops := make([]string, 0, len(missing))
	for _, ctrl := range missing {
		ops = append(ops, "+"+ctrl)
	}
	batch := strings.Join(ops, " ")
	writeErr := writeFile(subtreePath, []byte(batch), 0o600)
	if writeErr == nil {
		return available, warnings
	}
	// Permission/read-only/invalid-path failures cannot succeed per controller
	// either, so report the batch once instead of repeating the same failed
	// write for every controller.
	if isTerminalSubtreeWriteError(writeErr) {
		warnings = append(warnings, fmt.Sprintf("enable %s failed: %v", batch, writeErr))
		return enabledSubtreeControllers(available, current), warnings
	}

	// The kernel rejects a batch atomically when any operation is invalid.
	// Fall back to individual writes so one rejected controller does not
	// prevent the others from being enabled.
	for _, ctrl := range missing {
		if writeErr := writeFile(subtreePath, []byte("+"+ctrl), 0o600); writeErr != nil {
			warnings = append(warnings, fmt.Sprintf("enable +%s failed: %v", ctrl, writeErr))
			continue
		}
		current[ctrl] = true
	}
	return enabledSubtreeControllers(available, current), warnings
}

func enabledSubtreeControllers(available []string, enabled map[string]bool) []string {
	var active []string
	for _, ctrl := range available {
		if enabled[ctrl] {
			active = append(active, ctrl)
		}
	}
	return active
}

func isTerminalSubtreeWriteError(err error) bool {
	return errors.Is(err, os.ErrPermission) ||
		errors.Is(err, unix.EROFS) ||
		errors.Is(err, unix.EISDIR) ||
		errors.Is(err, unix.ENOTDIR)
}

type cgroupBudgetPaths struct {
	dirs    []string
	covered func(string, bool) bool
}

func visibleCgroupBudgetPaths(mountinfo []byte, mount, baseDir string) cgroupBudgetPaths {
	dirs := []string{baseDir}
	covered := cgroupfs.SubmountCoverage(mountinfo, mount)
	if covered == nil || covered(baseDir, false) {
		return cgroupBudgetPaths{dirs: dirs}
	}
	mount = filepath.Clean(mount)
	for dir := baseDir; dir != mount; {
		parent := filepath.Dir(dir)
		if parent == dir {
			return cgroupBudgetPaths{dirs: dirs[:1]}
		}
		dirs = append(dirs, parent)
		dir = parent
	}
	return cgroupBudgetPaths{dirs: dirs, covered: covered}
}

func (paths cgroupBudgetPaths) readLimit(dir, control string) []byte {
	path := filepath.Join(dir, control)
	if paths.covered != nil && paths.covered(path, true) {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

func applyCPULimits(paths cgroupBudgetPaths, systemDir, workloadDir string, cfg isolation.CgroupQoSConfig) []string {
	var warnings []string
	if err := os.WriteFile(filepath.Join(systemDir, "cpu.weight"), []byte(strconv.Itoa(cgroupSystemCPUWeight)), 0o600); err != nil {
		warnings = append(warnings, fmt.Sprintf("system cpu.weight: %v", err))
	}
	if err := os.WriteFile(filepath.Join(workloadDir, "cpu.weight"), []byte(strconv.Itoa(cgroupWorkloadCPUWeight)), 0o600); err != nil {
		warnings = append(warnings, fmt.Sprintf("workload cpu.weight: %v", err))
	}
	if cfg.WorkloadCPUMaxPercent > 0 {
		cores := effectiveCPUCores(paths)
		quota := int64(math.Round(cores * float64(cfg.WorkloadCPUMaxPercent) / 100.0 * cgroupCPUPeriodUSec))
		if quota < 1000 {
			quota = 1000
		}
		val := fmt.Sprintf("%d %d", quota, cgroupCPUPeriodUSec)
		if err := os.WriteFile(filepath.Join(workloadDir, "cpu.max"), []byte(val), 0o600); err != nil {
			warnings = append(warnings, fmt.Sprintf("workload cpu.max: %v", err))
		}
	}
	return warnings
}

func effectiveCPUCores(paths cgroupBudgetPaths) float64 {
	cores := paths.cpuLimit(paths.dirs[0])
	if cores == 0 {
		cores = float64(max(cgroupQoSNumCPU(), 1))
	}
	for _, dir := range paths.dirs[1:] {
		if limit := paths.cpuLimit(dir); limit > 0 {
			cores = min(cores, limit)
		}
	}
	return cores
}

func (paths cgroupBudgetPaths) cpuLimit(dir string) float64 {
	fields := strings.Fields(string(paths.readLimit(dir, "cpu.max")))
	if len(fields) != 2 || fields[0] == cgroupMaxValue {
		return 0
	}
	quota, qErr := strconv.ParseInt(fields[0], 10, 64)
	period, pErr := strconv.ParseInt(fields[1], 10, 64)
	if qErr != nil || pErr != nil || quota <= 0 || period <= 0 {
		return 0
	}
	return float64(quota) / float64(period)
}

func applyMemoryLimits(paths cgroupBudgetPaths, systemDir, workloadDir string, cfg isolation.CgroupQoSConfig) []string {
	baseTotal, ok := paths.memoryLimit(paths.dirs[0])
	if !ok {
		baseTotal, ok = hostMemoryBytes()
	}
	total := baseTotal
	for _, dir := range paths.dirs[1:] {
		if limit, found := paths.memoryLimit(dir); found && (!ok || limit < total) {
			total, ok = limit, true
		}
	}
	if !ok {
		return []string{"workload memory.max skipped: unable to determine total memory"}
	}
	var warnings []string
	reserve := memoryReserve(total, cfg.MemoryReserveBytes)
	workloadMax := total - reserve
	if total <= reserve {
		detail := fmt.Sprintf("total (%d) <= reserve (%d)", total, reserve)
		baseReserve := memoryReserve(baseTotal, cfg.MemoryReserveBytes)
		workloadMax = baseTotal - baseReserve
		if workloadMax <= 0 || workloadMax >= total {
			return []string{"workload memory.max skipped: " + detail}
		}
		warnings = append(warnings, "ancestor memory reserve unavailable: "+detail+"; keeping the original workload cap")
		reserve = baseReserve
	}
	if systemLow := reserve / 2; systemLow > 0 {
		if err := os.WriteFile(filepath.Join(systemDir, "memory.low"), []byte(strconv.FormatInt(systemLow, 10)), 0o600); err != nil {
			warnings = append(warnings, fmt.Sprintf("system memory.low: %v", err))
		}
	}
	if err := os.WriteFile(filepath.Join(workloadDir, "memory.max"), []byte(strconv.FormatInt(workloadMax, 10)), 0o600); err != nil {
		warnings = append(warnings, fmt.Sprintf("workload memory.max: %v", err))
	}
	return warnings
}

func memoryReserve(total, configured int64) int64 {
	if configured > 0 {
		return configured
	}
	return min(max(total/8, cgroupMinMemoryReserve), cgroupMaxMemoryReserve)
}

func (paths cgroupBudgetPaths) memoryLimit(dir string) (int64, bool) {
	limit, err := strconv.ParseInt(strings.TrimSpace(string(paths.readLimit(dir, "memory.max"))), 10, 64)
	return limit, err == nil && limit >= 0
}

func hostMemoryBytes() (int64, bool) {
	data, err := os.ReadFile(cgroupQoSProcMeminfo)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, parseErr := strconv.ParseInt(fields[1], 10, 64); parseErr == nil && kb > 0 {
					return kb * 1024, true
				}
			}
		}
	}
	return 0, false
}

func applyPIDsLimits(baseDir, workloadDir string, cfg isolation.CgroupQoSConfig) []string {
	var warnings []string
	workloadPIDs := cfg.WorkloadPIDsMax
	if workloadPIDs == 0 {
		data, err := os.ReadFile(filepath.Join(baseDir, "pids.max"))
		if err != nil {
			return []string{fmt.Sprintf("pids: read base pids.max failed (%v), no workload PID limit set", err)}
		}
		s := strings.TrimSpace(string(data))
		if s == "" || s == cgroupMaxValue {
			return []string{"pids: base pids.max is unbounded, no workload PID limit set"}
		}
		if baseMax, parseErr := strconv.ParseInt(s, 10, 64); parseErr == nil && baseMax > cgroupDefaultPIDReserve {
			workloadPIDs = baseMax - cgroupDefaultPIDReserve
		} else {
			return []string{fmt.Sprintf("pids: base pids.max (%s) <= reserve (%d), no workload PID limit set", s, cgroupDefaultPIDReserve)}
		}
	}
	if workloadPIDs > 0 {
		if err := os.WriteFile(filepath.Join(workloadDir, "pids.max"), []byte(strconv.FormatInt(workloadPIDs, 10)), 0o600); err != nil {
			warnings = append(warnings, fmt.Sprintf("workload pids.max: %v", err))
		}
	}
	return warnings
}
