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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestSetSysProcAttr_AppliesPlatformAttributes verifies that the platform
// helper attaches a non-nil SysProcAttr to the command. On Unix this carries
// Setpgid/Pgid; on Windows it carries the process-group creation flag.
func TestSetSysProcAttr_AppliesPlatformAttributes(t *testing.T) {
	cmd := &exec.Cmd{}
	setSysProcAttr(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("setSysProcAttr must attach a non-nil SysProcAttr")
	}
}

// TestSignalProcess_InvalidTargetDoesNotSignalCaller guards the catch-all
// targets: kill(0, sig) signals the caller's own process group and kill(-1,
// sig) every signalable process on the host, so sendSignal must never forward
// either to the OS. If the guard regresses on Unix this test process is
// killed outright, which fails the whole run — that is the regression signal.
func TestSignalProcess_InvalidTargetDoesNotSignalCaller(t *testing.T) {
	for _, pid := range []int{0, -1} {
		for _, force := range []bool{false, true} {
			if err := sendSignal(pid, force); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("sendSignal(%d, force=%v) on an invalid target should be nil or ESRCH, got: %v", pid, force, err)
			}
		}
	}
	if !isProcessRunning(os.Getpid()) {
		t.Fatal("sendSignal on an invalid target signalled the test process itself")
	}
}

// TestSignalProcess_AlreadyExitedTargetIsTolerated verifies that signalling a
// process that has already exited is tolerated like Unix ESRCH instead of
// surfacing a platform error. On Windows this must not depend on taskkill's
// error text, which is localized (e.g. a Chinese system reports
// "错误: 没有找到进程", which contains no "not found").
func TestSignalProcess_AlreadyExitedTargetIsTolerated(t *testing.T) {
	var exited *exec.Cmd
	if runtime.GOOS == "windows" {
		exited = exec.Command("cmd", "/c", "exit 0")
	} else {
		sh, err := exec.LookPath(resolveHostShell())
		if err != nil {
			t.Skipf("host shell not executable: %v", err)
		}
		exited = exec.Command(sh, "-c", "exit 0")
	}
	if err := exited.Start(); err != nil {
		t.Fatalf("start short-lived child: %v", err)
	}
	pid := exited.Process.Pid
	if err := exited.Wait(); err != nil {
		t.Fatalf("wait short-lived child: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	for _, force := range []bool{false, true} {
		if err := sendSignal(pid, force); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("sendSignal(%d, force=%v) to an already-exited pid should be nil or ESRCH, got: %v", pid, force, err)
		}
	}
	if isProcessRunning(pid) {
		t.Errorf("pid %d should not report running after the child exited", pid)
	}
}

// TestSignalProcess_TerminatesProcessTree verifies that the platform helper
// really tears down a parent with a running child:
//   - Unix: production Stop signals the negative PGID, so the shim and its
//     background child must share a process group (setSysProcAttr) and a
//     group signal must reach both.
//   - Windows: sendSignal maps to taskkill /T /F, whose tree walk only
//     covers native Windows parent/child links. An MSYS sh shim's children
//     are re-parented under the MSYS runtime and are NOT covered — that
//     limitation is documented on setSysProcAttr and deliberately not
//     asserted here; the test proves the guarantee that does hold for a
//     native tree.
func TestSignalProcess_TerminatesProcessTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		testSignalProcessTerminatesWindowsTree(t)
	} else {
		testSignalProcessTerminatesUnixGroup(t)
	}
}

func testSignalProcessTerminatesUnixGroup(t *testing.T) {
	sh, err := exec.LookPath(resolveHostShell())
	if err != nil {
		t.Skipf("host shell not executable: %v", err)
	}

	dir := t.TempDir()
	childPidFile := filepath.Join(dir, "child.pid")

	// Shim-like parent with a background child, mirroring the generated
	// shim script. shellEscapePath quotes the path for the shell.
	script := fmt.Sprintf(
		"sleep 30 & echo $! > %s; wait",
		shellEscapePath(childPidFile),
	)
	shim := exec.Command(sh, "-c", script)
	setSysProcAttr(shim) // same helper production uses: new process group
	if err := shim.Start(); err != nil {
		t.Fatalf("start shim: %v", err)
	}
	pid := shim.Process.Pid
	// Force-kill the whole group on every exit path so a failed assertion
	// can never orphan the background sleep.
	defer func() { _ = sendSignal(-pid, true) }()
	go shim.Wait()

	var childPid int
	if !waitUntil(5*time.Second, func() bool {
		data, err := os.ReadFile(childPidFile)
		if err != nil {
			return false
		}
		childPid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && childPid > 0
	}) {
		t.Fatalf("shim never reported its child pid; child likely failed to launch")
	}
	if !isProcessRunning(pid) {
		t.Fatalf("shim pid %d exited before signal was sent", pid)
	}
	if !isProcessRunning(childPid) {
		t.Fatalf("child pid %d is not running before signal was sent", childPid)
	}

	// Exercise the negative-PGID path used by processExecutor.Stop.
	if err := sendSignal(-pid, false); err != nil && !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("sendSignal(-pid) failed: %v", err)
	}

	if !waitUntil(5*time.Second, func() bool {
		return !isProcessRunning(pid) && !isProcessRunning(childPid)
	}) {
		t.Fatalf("group signal left the tree alive: shim=%v child=%v",
			isProcessRunning(pid), isProcessRunning(childPid))
	}
}

func testSignalProcessTerminatesWindowsTree(t *testing.T) {
	// Build a native Windows parent/child tree; taskkill /T only walks
	// native parent links, and the MSYS sh shim has none (its children are
	// re-parented under the MSYS runtime), so sh cannot be used here.
	powershell, err := exec.LookPath("powershell")
	if err != nil {
		t.Skipf("powershell not available to build a native process tree: %v", err)
	}
	if _, err := exec.LookPath("ping"); err != nil {
		t.Skipf("ping not available to build a native process tree: %v", err)
	}

	childPidFile := filepath.Join(t.TempDir(), "child.pid")
	os.Remove(childPidFile)
	script := fmt.Sprintf(
		`$p = Start-Process -FilePath 'ping' -ArgumentList '-n','60','127.0.0.1' -WindowStyle Hidden -PassThru; $p.Id | Set-Content -Path '%s'; Start-Sleep -Seconds 60`,
		childPidFile,
	)
	parent := exec.Command(powershell, "-NoProfile", "-Command", script)
	setSysProcAttr(parent) // same helper production uses
	if err := parent.Start(); err != nil {
		t.Fatalf("start parent: %v", err)
	}
	parentPid := parent.Process.Pid
	var childPid int
	// Kill both ends of the tree on every exit path so no ping leaks.
	defer func() {
		_ = sendSignal(parentPid, true)
		if childPid > 0 {
			_ = sendSignal(childPid, true)
		}
	}()
	go parent.Wait()

	if !waitUntil(10*time.Second, func() bool {
		data, err := os.ReadFile(childPidFile)
		if err != nil {
			return false
		}
		childPid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && childPid > 0
	}) {
		t.Fatalf("native child never reported its pid; tree setup failed")
	}
	// Let the child settle before asserting the precondition.
	time.Sleep(300 * time.Millisecond)
	if !isProcessRunning(parentPid) {
		t.Fatalf("parent pid %d exited before signal was sent", parentPid)
	}
	if !isProcessRunning(childPid) {
		t.Fatalf("child pid %d is not running before signal was sent", childPid)
	}

	if err := sendSignal(parentPid, false); err != nil {
		t.Fatalf("sendSignal: %v", err)
	}

	if !waitUntil(10*time.Second, func() bool {
		return !isProcessRunning(parentPid) && !isProcessRunning(childPid)
	}) {
		t.Fatalf("sendSignal left the native tree alive: parent=%v child=%v",
			isProcessRunning(parentPid), isProcessRunning(childPid))
	}
}

func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return cond()
}

// TestResolveHostShell_ReturnsUsableShell verifies the host shell resolution:
// the returned path must be executable on this platform so host-mode tasks
// can run the shim script.
func TestResolveHostShell_ReturnsUsableShell(t *testing.T) {
	sh := resolveHostShell()
	if sh == "" {
		t.Fatal("resolveHostShell must not return an empty path")
	}
	if _, err := exec.LookPath(sh); err != nil {
		t.Skipf("POSIX host shell is not installed: %v", err)
	}
}

// TestOpenLogFile_WritableByChildShell verifies the log file opened by
// openLogFile can actually be written to by a child shell process using the
// inherited handle. On Windows, MSYS sh cannot write through handles opened
// with O_APPEND (append-mode semantic maps to FILE_APPEND_DATA and the shell
// fails with exit 1), so the platform helper must pick flags the child can
// use; Unix keeps O_APPEND for multi-start log accumulation.
func TestOpenLogFile_WritableByChildShell(t *testing.T) {
	sh, err := exec.LookPath(resolveHostShell())
	if err != nil {
		t.Skipf("host shell not executable: %v", err)
	}

	f, err := openLogFile(filepath.Join(t.TempDir(), "log.txt"))
	if err != nil {
		t.Fatalf("openLogFile failed: %v", err)
	}
	defer f.Close()

	cmd := exec.Command(sh, "-c", "echo probe-line")
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Run(); err != nil {
		t.Fatalf("child shell could not write through log handle: %v", err)
	}

	f.Sync()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(f.Name()), "log.txt"))
	if err != nil {
		t.Fatalf("failed to read back log: %v", err)
	}
	if !strings.Contains(string(data), "probe-line") {
		t.Errorf("expected probe-line in log, got %q", data)
	}
}

// TestIsProcessRunning_LiveVsReaped verifies liveness probing: a running
// child reports true, and a completed child reports false. Signal(0) is not
// supported on Windows, so the probe must use a platform-appropriate check.
func TestIsProcessRunning_LiveVsReaped(t *testing.T) {
	sh, err := exec.LookPath(resolveHostShell())
	if err != nil {
		t.Skipf("host shell not executable: %v", err)
	}

	live := exec.Command(sh, "-c", "sleep 5")
	if err := live.Start(); err != nil {
		t.Fatalf("start live child: %v", err)
	}
	defer live.Process.Kill()
	go live.Wait()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if isProcessRunning(live.Process.Pid) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !isProcessRunning(live.Process.Pid) {
		t.Errorf("live pid %d should report running", live.Process.Pid)
	}

	dead := exec.Command(sh, "-c", "exit 0")
	if err := dead.Start(); err != nil {
		t.Fatalf("start dead child: %v", err)
	}
	if err := dead.Wait(); err != nil {
		t.Fatalf("wait dead child: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if isProcessRunning(dead.Process.Pid) {
		t.Errorf("reaped pid %d should report not running", dead.Process.Pid)
	}
}
