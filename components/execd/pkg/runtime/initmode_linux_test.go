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
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCheckProcessWaitSupport(t *testing.T) {
	type waitidCall struct{ idType, id, options int }
	for _, tc := range []struct {
		name string
		init bool
		want []waitidCall
	}{
		{"direct", false, []waitidCall{
			{unix.P_PID, os.Getpid(), unix.WEXITED | unix.WNOWAIT},
		}},
		{"init", true, []waitidCall{
			{unix.P_ALL, 0, unix.WEXITED | unix.WNOWAIT | unix.WNOHANG},
			{unix.P_PID, os.Getpid(), unix.WEXITED | unix.WNOHANG},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, CheckProcessWaitSupport(tc.init))
			var got []waitidCall
			waitid := func(idType, id int, _ *unix.Siginfo, options int, _ *unix.Rusage) error {
				got = append(got, waitidCall{idType, id, options})
				if idType == unix.P_ALL {
					return nil
				}
				return unix.ECHILD
			}
			calls := 0
			wait4 := func(pid int, _ *unix.WaitStatus, options int, _ *unix.Rusage) (int, error) {
				require.Equal(t, os.Getpid(), pid)
				require.Zero(t, options)
				calls++
				if calls == 1 {
					return -1, unix.EINTR
				}
				return -1, unix.ECHILD
			}
			require.NoError(t, checkProcessWaitSupport(tc.init, waitid, wait4))
			require.Equal(t, tc.want, got)
			require.Equal(t, 2, calls)
		})
	}
}

func TestCheckProcessWaitSupportUnavailable(t *testing.T) {
	for _, cause := range []error{unix.ENOSYS, unix.EPERM, unix.EACCES, unix.EINVAL} {
		waitid := func(int, int, *unix.Siginfo, int, *unix.Rusage) error {
			return cause
		}
		err := checkProcessWaitSupport(false, waitid, nil)
		require.ErrorIs(t, err, cause)
		require.ErrorContains(t, err, "execd requires waitid(WNOWAIT)")

		waitid = func(idType, _ int, _ *unix.Siginfo, _ int, _ *unix.Rusage) error {
			if idType == unix.P_ALL {
				return nil
			}
			return cause
		}
		err = checkProcessWaitSupport(true, waitid, unix.Wait4)
		require.ErrorIs(t, err, cause)
		require.ErrorContains(t, err, "execd requires waitid(P_PID) for init reaping")

		wait4 := func(int, *unix.WaitStatus, int, *unix.Rusage) (int, error) {
			return -1, cause
		}
		err = checkProcessWaitSupport(false, unix.Waitid, wait4)
		require.ErrorIs(t, err, cause)
		require.ErrorContains(t, err, "execd requires wait4")
	}
}

func startReaperForTest(t *testing.T) {
	t.Helper()
	if initReaper != nil {
		t.Fatal("init reaper already running")
	}
	initReaper = newReaper()
	initReaper.start()
	go initReaper.run()
	t.Cleanup(func() {
		initReaper.stop()
		initReaper = nil
	})
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("file %s did not appear within %s", path, timeout)
}

// exitStatusByPid observes a child's status with WNOWAIT without consuming it.
func exitStatusByPid(t *testing.T, pid int) (syscall.WaitStatus, bool) {
	t.Helper()
	var info siginfoWait
	_, _, errno := syscall.RawSyscall6(syscall.SYS_WAITID,
		uintptr(unix.P_PID), uintptr(pid),
		uintptr(unsafe.Pointer(&info)),
		uintptr(unix.WEXITED|unix.WNOHANG|unix.WNOWAIT),
		0, 0)
	if errno == syscall.ECHILD {
		return 0, false
	}
	if errno != 0 {
		t.Fatalf("waitid observe: %v", errno)
	}
	return info.waitStatus(), true
}

func TestManagedProcessExitStatus(t *testing.T) {
	startReaperForTest(t)

	cmd := exec.Command("sh", "-c", "exit 7")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd)
	if err != nil {
		t.Fatal(err)
	}
	err = mp.Wait()
	var exitCodeErr exitCoder
	if !errors.As(err, &exitCodeErr) || exitCodeErr.ExitCode() != 7 {
		t.Fatalf("Wait error = %v, want exit status 7", err)
	}
	if mp.ExitCode() != 7 {
		t.Fatalf("ExitCode = %d, want 7", mp.ExitCode())
	}
}

func TestManagedProcessExitZero(t *testing.T) {
	startReaperForTest(t)

	cmd := exec.Command("sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := mp.Wait(); err != nil {
		t.Fatalf("Wait error = %v, want nil", err)
	}
}

func TestManagedProcessKilledBySignal(t *testing.T) {
	startReaperForTest(t)

	cmd := exec.Command("sh", "-c", "kill -TERM $$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := mp.Wait(); err == nil {
		t.Fatal("Wait error = nil, want signal error")
	}
	if mp.ExitCode() != -1 {
		t.Fatalf("ExitCode = %d, want -1 for signalled process", mp.ExitCode())
	}
}

func TestManagedProcessDispatchIsPerPid(t *testing.T) {
	startReaperForTest(t)

	codes := []int{0, 1, 7, 42, 255}
	var mps []*managedProcess
	for _, code := range codes {
		cmd := exec.Command("sh", "-c", exitScript(code))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		mp, err := launchManaged(cmd)
		if err != nil {
			t.Fatal(err)
		}
		mps = append(mps, mp)
	}
	// Wait in reverse order: a cross-delivered status would surface here.
	for i := len(mps) - 1; i >= 0; i-- {
		mp := mps[i]
		if err := mp.Wait(); err != nil && i == 0 {
			t.Fatalf("child %d (exit 0): Wait error = %v", i, err)
		}
		if got := mp.ExitCode(); got != codes[i] {
			t.Fatalf("child %d exit code = %d, want %d", i, got, codes[i])
		}
	}
}

func exitScript(code int) string {
	return "exit " + strconv.Itoa(code)
}

func TestReaperReapsOrphan(t *testing.T) {
	startReaperForTest(t)

	cmd := exec.Command("sh", "-c", "exit 3")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := exitStatusByPid(t, pid); !ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("orphan pid %d was not reaped by the reaper", pid)
}

// TestReaperSweepBackstop verifies the sweep ticker drains children even when
// no SIGCHLD can reach the run loop (lost/coalesced signals, OSEP-0018 R-t).
// The Notify subscription stays registered (blocking the Go runtime's
// auto-reap), but the run loop is severed from the subscribed channel, so
// only the ticker can reap the exiting child.
func TestReaperSweepBackstop(t *testing.T) {
	oldInterval := reaperSweepInterval
	reaperSweepInterval = 50 * time.Millisecond

	r := newReaper()
	r.start()
	// Sever the run loop from the subscribed channel: the kernel keeps
	// signalling the (unread) original, so only the sweep ticker can drain.
	// signal.Stop must still target the original channel.
	subscribed := r.sigchld
	r.sigchld = make(chan os.Signal, 1)
	initReaper = r
	t.Cleanup(func() {
		initReaper.stop()
		signal.Stop(subscribed)
		initReaper = nil
		reaperSweepInterval = oldInterval
	})
	go r.run()

	cmd := exec.Command("sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := exitStatusByPid(t, pid); !ok {
			return // reaped by the sweep ticker
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("child pid %d was not reaped by the sweep backstop", pid)
}

func TestPreReapBarrierRunsBeforeWaitReturns(t *testing.T) {
	startReaperForTest(t)

	barrierRan := make(chan struct{})
	cmd := exec.Command("sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd, withPreReap(func() { close(barrierRan) }))
	if err != nil {
		t.Fatal(err)
	}
	if err := mp.Wait(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-barrierRan:
	default:
		t.Fatal("pre-reap barrier did not run before Wait returned")
	}
}

func TestInitExitCode(t *testing.T) {
	startReaperForTest(t)

	tests := []struct {
		script string
		want   int
	}{
		{"exit 7", 7},
		{"kill -TERM $$", 128 + 15},
		{"exit 0", 0},
	}
	for _, tt := range tests {
		cmd := exec.Command("sh", "-c", tt.script)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		mp, err := launchManaged(cmd)
		if err != nil {
			t.Fatal(err)
		}
		_ = mp.Wait()
		if got := initExitCode(mp); got != tt.want {
			t.Fatalf("initExitCode(%q) = %d, want %d", tt.script, got, tt.want)
		}
	}
}

func TestForwardSignalToWorkload(t *testing.T) {
	startReaperForTest(t)

	dir := t.TempDir()
	marker := filepath.Join(dir, "usr1")
	installed := filepath.Join(dir, "installed")
	cmd := exec.Command("sh", "-c", "trap 'touch \"$MARKER\"' USR1; touch \"$INSTALLED\"; while :; do sleep 0.05; done")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "MARKER="+marker, "INSTALLED="+installed)
	mp, err := launchManaged(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = killGroup(mp.pid(), syscall.SIGKILL)
		_ = mp.Wait()
	}()

	// Wait until the trap is installed; a signal sent earlier is dropped while
	// the shell initializes (dash blocks signals during startup).
	waitForFile(t, installed, 3*time.Second)
	if err := killGroup(mp.pid(), syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, marker, 3*time.Second)
}

func TestStopChildrenGraceThenKill(t *testing.T) {
	startReaperForTest(t)
	oldGrace := initShutdownGrace
	initShutdownGrace = 500 * time.Millisecond
	defer func() { initShutdownGrace = oldGrace }()

	dir := t.TempDir()
	termMarker := filepath.Join(dir, "term")
	termInstalled := filepath.Join(dir, "term-installed")
	termCmd := exec.Command("sh", "-c",
		"trap 'touch \"$MARKER\"; exit 0' TERM; touch \"$INSTALLED\"; while :; do sleep 0.05; done")
	termCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	termCmd.Env = append(os.Environ(), "MARKER="+termMarker, "INSTALLED="+termInstalled)
	termMp, err := launchManaged(termCmd)
	if err != nil {
		t.Fatal(err)
	}

	// This child ignores SIGTERM and must be SIGKILLed after the grace period.
	stubbornInstalled := filepath.Join(dir, "stubborn-installed")
	stubbornCmd := exec.Command("sh", "-c",
		"trap '' TERM; touch \"$INSTALLED\"; while :; do sleep 0.05; done")
	stubbornCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stubbornCmd.Env = append(os.Environ(), "INSTALLED="+stubbornInstalled)
	stubbornMp, err := launchManaged(stubbornCmd)
	if err != nil {
		t.Fatal(err)
	}

	waitForFile(t, termInstalled, 3*time.Second)
	waitForFile(t, stubbornInstalled, 3*time.Second)

	stopChildrenExcept(nil)

	waitForFile(t, termMarker, 2*time.Second)
	for _, mp := range []*managedProcess{termMp, stubbornMp} {
		select {
		case <-mp.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("child pid %d was not stopped", mp.pid())
		}
	}
	if ws := termMp.exitStatus(); !ws.Exited() || ws.ExitStatus() != 0 {
		t.Fatalf("term-trapping child status = %#v, want clean exit", ws)
	}
}

func TestInitModeReport(t *testing.T) {
	if mode, _ := InitModeReport(); mode != "none" {
		t.Fatalf("InitModeReport before init = %q, want none", mode)
	}
	startReaperForTest(t)
	if mode, shield := InitModeReport(); mode != "subreaper" || shield {
		t.Fatalf("InitModeReport after init = %q/%v, want subreaper/false (test is not PID 1)", mode, shield)
	}
}

func TestManagedProcessWithoutReaperUsesCmdWait(t *testing.T) {
	if initReaper != nil {
		t.Fatal("reaper unexpectedly running")
	}
	cmd := exec.Command("sh", "-c", "exit 4")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := mp.Wait(); err == nil {
		t.Fatal("Wait error = nil, want exit status 4")
	}
	if mp.ExitCode() != 4 {
		t.Fatalf("ExitCode = %d, want 4", mp.ExitCode())
	}
}

func TestRunManagedCommandWithReaper(t *testing.T) {
	startReaperForTest(t)
	cmd := exec.Command("sh", "-c", "exit 17")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	exitCode, err := RunManagedCommand(context.Background(), cmd, func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	})
	if err == nil {
		t.Fatal("RunManagedCommand error = nil, want exit status 17")
	}
	if exitCode != 17 {
		t.Fatalf("RunManagedCommand exit code = %d, want 17", exitCode)
	}
}

// launchTerminableEntry starts a workload that exits cleanly on SIGTERM, the
// way a well-behaved user entrypoint does.
func launchTerminableEntry(t *testing.T) *managedProcess {
	t.Helper()
	installed := filepath.Join(t.TempDir(), "installed")
	cmd := exec.Command("sh", "-c",
		"trap 'exit 0' TERM; touch \""+installed+"\"; while :; do sleep 0.05; done")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = killGroup(mp.pid(), syscall.SIGKILL)
		_ = mp.Wait()
	})
	waitForFile(t, installed, 3*time.Second)
	return mp
}

func shortenInitShutdownGrace(t *testing.T) {
	t.Helper()
	oldGrace := initShutdownGrace
	initShutdownGrace = 500 * time.Millisecond
	t.Cleanup(func() { initShutdownGrace = oldGrace })
}

func TestTerminateInitWaitsForTheTerminateHook(t *testing.T) {
	startReaperForTest(t)
	shortenInitShutdownGrace(t)
	entry := launchTerminableEntry(t)

	hookStarted := make(chan struct{})
	releaseHook := make(chan struct{})
	SetTerminateHook(func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			close(hookStarted)
			<-releaseHook
		}()
		return done
	})
	t.Cleanup(func() { SetTerminateHook(nil) })

	exitCode := make(chan int, 1)
	go terminateInit(entry, func(code int) { exitCode <- code })

	select {
	case <-hookStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("SIGTERM shutdown did not start the terminate hook")
	}
	select {
	case code := <-exitCode:
		t.Fatalf("terminateInit exited with %d before the hook finished", code)
	case <-time.After(300 * time.Millisecond):
	}
	close(releaseHook)
	select {
	case code := <-exitCode:
		if code != 0 {
			t.Fatalf("exit code = %d, want the entrypoint's 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("terminateInit did not exit after the hook finished")
	}
}

func TestTerminateInitHookProcessIsNotSweptWithTheOtherChildren(t *testing.T) {
	startReaperForTest(t)
	shortenInitShutdownGrace(t)

	// The hook outlives the grace that other children get, as a real flush might.
	marker := filepath.Join(t.TempDir(), "hook-ran")
	SetTerminateHook(func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			cmd := exec.Command("sh", "-c", "sleep 0.8; touch \""+marker+"\"")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			mp, err := launchManaged(cmd)
			if err != nil {
				return
			}
			_ = mp.Wait()
		}()
		return done
	})
	t.Cleanup(func() { SetTerminateHook(nil) })

	exitCode := make(chan int, 1)
	go terminateInit(launchTerminableEntry(t), func(code int) { exitCode <- code })

	select {
	case <-exitCode:
	case <-time.After(5 * time.Second):
		t.Fatal("terminateInit did not exit")
	}
	waitForFile(t, marker, 2*time.Second)
}

func TestTerminateInitWithoutAHookKeepsTheExitCode(t *testing.T) {
	startReaperForTest(t)
	shortenInitShutdownGrace(t)

	exitCode := make(chan int, 1)
	go terminateInit(launchTerminableEntry(t), func(code int) { exitCode <- code })

	select {
	case code := <-exitCode:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("terminateInit did not exit")
	}
}

func TestTerminateInitOwnsTheShutdownWhenTheEntrypointExits(t *testing.T) {
	startReaperForTest(t)
	shortenInitShutdownGrace(t)

	// A hook that needs longer than the entrypoint takes to exit on SIGTERM.
	marker := filepath.Join(t.TempDir(), "hook-ran")
	SetTerminateHook(func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			cmd := exec.Command("sh", "-c", "sleep 0.8; touch \""+marker+"\"")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			mp, err := launchManaged(cmd)
			if err != nil {
				return
			}
			_ = mp.Wait()
		}()
		return done
	})
	t.Cleanup(func() { SetTerminateHook(nil) })

	// The entrypoint's own exit path runs concurrently with the SIGTERM shutdown.
	entry := launchTerminableEntry(t)
	exitCodes := make(chan int, 2)
	var watchers sync.WaitGroup
	watchers.Add(2)
	go func() {
		defer watchers.Done()
		waitEntrypointExit(entry, func(code int) { exitCodes <- code })
	}()
	go func() {
		defer watchers.Done()
		terminateInit(entry, func(code int) { exitCodes <- code })
	}()

	select {
	case code := <-exitCodes:
		if code != 0 {
			t.Fatalf("exit code = %d, want the entrypoint's 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not exit")
	}
	waitForFile(t, marker, 2*time.Second)
	select {
	case code := <-exitCodes:
		t.Fatalf("shutdown exited a second time with %d", code)
	case <-time.After(200 * time.Millisecond):
	}
	// Both read the reaper, which the cleanup of this test stops and clears.
	watchers.Wait()
}
