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

//go:build windows

// Copyright 2026 Alibaba Group Holding Ltd.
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
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"

	"k8s.io/klog/v2"
)

// openLogFile opens a task log file for the child process. Windows drops
// O_APPEND: MSYS sh fails (exit 1) writing through handles whose append
// semantic maps to FILE_APPEND_DATA, and the executor owns the file anyway
// (one shim per task run), so truncating semantics are safe here.
func openLogFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
}

// isProcessRunning probes liveness via OpenProcess. os.Process.Signal is not
// supported on Windows ("not supported by windows" for signal 0), and
// OpenProcess succeeding does not prove the process is alive (Windows reuses
// handles for zombie slots), so follow it with GetExitCodeProcess and treat
// STILL_ACTIVE as running.
func isProcessRunning(pid int) bool {
	const processQueryLimitedInformation = 0x1000
	handle, _, _ := procOpenProc.Call(uintptr(processQueryLimitedInformation), 0, uintptr(pid))
	if handle == 0 {
		return false
	}
	defer procCloseProc.Call(handle)

	var exitCode uint32
	procGetExitCode := modkernel32.NewProc("GetExitCodeProcess")
	if rc, _, _ := procGetExitCode.Call(handle, uintptr(unsafe.Pointer(&exitCode))); rc == 0 {
		return false
	}
	const stillActive = 259 // STILL_ACTIVE
	return exitCode == stillActive
}

// resolveHostShell returns a POSIX-compatible shell for host-mode shim
// scripts. The generated shim uses POSIX functions (trap, background jobs,
// and wait), so cmd.exe is not a valid fallback. Windows deployments must
// provide sh through Git Bash, MSYS2, or WSL; exec.Start reports a clear
// executable-not-found error when it is absent.
func resolveHostShell() string {
	if sh, err := exec.LookPath("sh"); err == nil {
		return sh
	}
	return "sh"
}

// setSysProcAttr creates the child in a new Windows process group
// (CREATE_NEW_PROCESS_GROUP), so CTRL_BREAK events can target the group.
//
// Degradation note: Unix children spawned via /bin/sh share the shim's
// process group and are covered by a negative-PGID kill. Windows has no
// negative-PID group kill, so termination targets the recorded PID only.
func setSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
	}
}

var (
	modkernel32   = syscall.NewLazyDLL("kernel32.dll")
	procOpenProc  = modkernel32.NewProc("OpenProcess")
	procCloseProc = modkernel32.NewProc("CloseHandle")
)

// sendSignal terminates the process tree behind pid. The force flag maps to
// Unix SIGKILL; graceful termination maps to Unix SIGTERM, but Windows has no
// per-process SIGTERM and no way to run the shim's trap handler, so both
// paths must kill the recorded PID and its descendants — otherwise the
// shim's background children survive and keep holding task log handles.
// Missing or already-exited processes are tolerated like Unix ESRCH.
func sendSignal(pid int, force bool) error {
	if pid <= 0 {
		// Mirror Unix ESRCH tolerance for invalid targets; Unix callers pass
		// a negative PGID here which has no Windows equivalent. Never let a
		// degenerate pid reach taskkill, which would resolve 0 to its own
		// console/host process.
		return nil
	}
	if !force {
		klog.V(2).InfoS("Windows has no SIGTERM equivalent; terminating process tree", "pid", pid)
	}
	// taskkill /T walks and kills the whole descendant tree.
	out, err := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").CombinedOutput()
	if err != nil {
		// taskkill's "no such process" wording is localized (e.g. Chinese
		// systems print "错误: 没有找到进程"), so re-probe liveness instead of
		// string-matching its output; a gone process is tolerated like ESRCH.
		if !isProcessRunning(pid) {
			return nil
		}
		return fmt.Errorf("taskkill(pid=%d) failed: %w: %s", pid, err, out)
	}
	return nil
}
