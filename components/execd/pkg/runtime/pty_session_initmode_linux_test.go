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
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/internal/safego"
)

func enableSubreaperForTest(t *testing.T) {
	t.Helper()
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatalf("PR_SET_CHILD_SUBREAPER(1): %v", err)
	}
	t.Cleanup(func() {
		_ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0)
	})
}

func reaperCounts(r *reaper) (owned, held int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.owned), len(r.held)
}

func waitUntilZombie(t *testing.T, pid int) syscall.WaitStatus {
	t.Helper()
	var ws syscall.WaitStatus
	require.Eventually(t, func() bool {
		var info siginfoWait
		if err := waitidObservePid(pid, &info); err != nil || info.pid == 0 {
			return false
		}
		ws = info.waitStatus()
		return true
	}, 3*time.Second, 10*time.Millisecond, "child pid %d did not enter zombie state", pid)
	return ws
}

func TestPTYSession_InitMode_CloseAfterShellExitStopsBackgroundJobs(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	s := newPTYSession(uuidString(), "", "")
	require.NoError(t, s.StartPTY())
	t.Cleanup(func() { s.close() })
	stdoutR, _, detach := s.AttachOutput()
	defer detach()
	safego.Go(func() { _, _ = io.Copy(io.Discard, stdoutR) }) //nolint:errcheck

	dir := t.TempDir()
	shellPidFile := filepath.Join(dir, "shell.pid")
	jobPidFile := filepath.Join(dir, "job.pid")
	_, err := s.WriteStdin([]byte("echo $$ > " + shellPidFile + "; sleep 300 & echo $! > " + jobPidFile + "; exit 7\n"))
	require.NoError(t, err)

	shellPid := readPIDFile(t, shellPidFile)
	jobPid := readPIDFile(t, jobPidFile)
	t.Cleanup(func() { _ = syscall.Kill(jobPid, syscall.SIGKILL) })

	select {
	case <-s.Done():
	case <-time.After(ptyDrainTimeout + 5*time.Second):
		t.Fatal("shell did not exit within timeout")
	}
	require.False(t, s.IsRunning())
	require.Equal(t, 7, s.ExitCode())
	require.False(t, processGone(jobPid), "background job %d exited before close()", jobPid)
	require.False(t, processReaped(shellPid), "exited shell %d was reaped before close()", shellPid)

	s.close()

	assert.Eventually(t, func() bool { return processReaped(jobPid) }, 3*time.Second, 25*time.Millisecond,
		"PTY background job %d survived or stayed zombie after close() in init mode", jobPid)
	assert.Eventually(t, func() bool { return processReaped(shellPid) }, 3*time.Second, 25*time.Millisecond,
		"exited PTY shell %d remained unreaped zombie after close() in init mode", shellPid)
	assert.Eventually(t, func() bool {
		owned, held := reaperCounts(initReaper)
		return owned == 0 && held == 0
	}, 3*time.Second, 25*time.Millisecond)
}

func TestPTYSession_InitMode_PipeCloseAfterShellExitStopsBackgroundJobs(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	s := newPTYSession(uuidString(), "", "")
	require.NoError(t, s.StartPipe())
	t.Cleanup(func() { s.close() })
	stdoutR, stderrR, detach := s.AttachOutput()
	defer detach()
	safego.Go(func() { _, _ = io.Copy(io.Discard, stdoutR) }) //nolint:errcheck
	safego.Go(func() { _, _ = io.Copy(io.Discard, stderrR) }) //nolint:errcheck

	dir := t.TempDir()
	shellPidFile := filepath.Join(dir, "shell.pid")
	jobPidFile := filepath.Join(dir, "pipe_job.pid")
	_, err := s.WriteStdin([]byte("echo $$ > " + shellPidFile + "; sleep 300 & echo $! > " + jobPidFile + "; exit 9\n"))
	require.NoError(t, err)

	shellPid := readPIDFile(t, shellPidFile)
	jobPid := readPIDFile(t, jobPidFile)
	t.Cleanup(func() { _ = syscall.Kill(jobPid, syscall.SIGKILL) })

	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("pipe shell did not exit within 5s")
	}
	require.False(t, s.IsRunning())
	require.Equal(t, 9, s.ExitCode())
	require.False(t, processGone(jobPid), "pipe background job %d exited before close()", jobPid)

	s.close()

	assert.Eventually(t, func() bool { return processReaped(jobPid) }, 3*time.Second, 25*time.Millisecond,
		"pipe background job %d survived close() in init mode", jobPid)
	assert.Eventually(t, func() bool { return processReaped(shellPid) }, 3*time.Second, 25*time.Millisecond,
		"exited pipe shell %d remained unreaped zombie after close() in init mode", shellPid)
	select {
	case <-s.OutputDone():
	case <-time.After(3 * time.Second):
		t.Fatal("pipe output broadcasters did not exit after close() in init mode")
	}
}

func TestPTYSession_InitMode_RestartAfterShellExitStopsBackgroundJobs(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	s := newPTYSession(uuidString(), "", "")
	require.NoError(t, s.StartPTY())
	t.Cleanup(func() { s.close() })
	stdoutR, _, detach := s.AttachOutput()
	defer detach()
	safego.Go(func() { _, _ = io.Copy(io.Discard, stdoutR) }) //nolint:errcheck

	dir := t.TempDir()
	shellPidFile := filepath.Join(dir, "shell.pid")
	jobPidFile := filepath.Join(dir, "restart_job.pid")
	_, err := s.WriteStdin([]byte("echo $$ > " + shellPidFile + "; sleep 300 & echo $! > " + jobPidFile + "; exit 0\n"))
	require.NoError(t, err)

	shellPid := readPIDFile(t, shellPidFile)
	jobPid := readPIDFile(t, jobPidFile)
	t.Cleanup(func() { _ = syscall.Kill(jobPid, syscall.SIGKILL) })

	select {
	case <-s.Done():
	case <-time.After(ptyDrainTimeout + 5*time.Second):
		t.Fatal("first shell did not exit within timeout")
	}

	require.NoError(t, s.StartPTY())
	require.True(t, s.IsRunning())
	assert.Eventually(t, func() bool { return processReaped(jobPid) }, 3*time.Second, 25*time.Millisecond,
		"old background job %d survived session restart in init mode", jobPid)
	assert.Eventually(t, func() bool { return processReaped(shellPid) }, 3*time.Second, 25*time.Millisecond,
		"old shell %d remained unreaped zombie after session restart in init mode", shellPid)
}

func TestPTYSession_InitMode_NormalExitWithoutBackgroundJobsReapsImmediately(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	s := newPTYSession(uuidString(), "", "")
	require.NoError(t, s.StartPTY())
	t.Cleanup(func() { s.close() })
	stdoutR, _, detach := s.AttachOutput()
	defer detach()
	safego.Go(func() { _, _ = io.Copy(io.Discard, stdoutR) }) //nolint:errcheck

	shellPidFile := filepath.Join(t.TempDir(), "shell.pid")
	_, err := s.WriteStdin([]byte("echo $$ > " + shellPidFile + "; exit 0\n"))
	require.NoError(t, err)
	shellPid := readPIDFile(t, shellPidFile)

	select {
	case <-s.Done():
	case <-time.After(ptyDrainTimeout + 5*time.Second):
		t.Fatal("shell did not exit within timeout")
	}
	assert.Eventually(t, func() bool { return processReaped(shellPid) }, 3*time.Second, 25*time.Millisecond,
		"shell %d without background jobs leaked as zombie before close() in init mode", shellPid)
	assert.Eventually(t, func() bool {
		_, held := reaperCounts(initReaper)
		return held == 0
	}, 3*time.Second, 25*time.Millisecond)
}

func TestPTYSession_InitMode_CloseStopsBackgroundJobsWhenShellIgnoresSIGHUP(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	dir := t.TempDir()
	s := newPTYSession(uuidString(), dir, "")
	require.NoError(t, s.StartPTY())
	t.Cleanup(func() { s.close() })
	stdoutR, _, detach := s.AttachOutput()
	defer detach()
	safego.Go(func() { _, _ = io.Copy(io.Discard, stdoutR) }) //nolint:errcheck

	shellPidFile := filepath.Join(dir, "shell.pid")
	jobPidFile := filepath.Join(dir, "job.pid")
	_, err := s.WriteStdin([]byte("echo $$ > " + shellPidFile + "; trap '' HUP; nohup sleep 300 & echo $! > " + jobPidFile + "\n"))
	require.NoError(t, err)

	shellPid := readPIDFile(t, shellPidFile)
	jobPid := readPIDFile(t, jobPidFile)
	t.Cleanup(func() { _ = syscall.Kill(jobPid, syscall.SIGKILL) })

	require.True(t, s.IsRunning())
	s.close()

	select {
	case <-s.Done():
	case <-time.After(ptyDrainTimeout + 5*time.Second):
		t.Fatal("session did not end within timeout after close()")
	}

	assert.Eventually(t, func() bool { return processReaped(jobPid) }, 3*time.Second, 25*time.Millisecond,
		"PTY background job %d survived close() when shell ignored SIGHUP in init mode", jobPid)
	assert.Eventually(t, func() bool { return processReaped(shellPid) }, 3*time.Second, 25*time.Millisecond,
		"killed PTY shell %d remained unreaped zombie after close() in init mode", shellPid)
}

func TestPTYSession_InitMode_CloseIsolatesConcurrentSessions(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	s1 := newPTYSession(uuidString(), "", "")
	s2 := newPTYSession(uuidString(), "", "")
	require.NoError(t, s1.StartPTY())
	require.NoError(t, s2.StartPTY())
	t.Cleanup(func() { s1.close(); s2.close() })

	out1, _, d1 := s1.AttachOutput()
	defer d1()
	safego.Go(func() { _, _ = io.Copy(io.Discard, out1) }) //nolint:errcheck
	out2, _, d2 := s2.AttachOutput()
	defer d2()
	safego.Go(func() { _, _ = io.Copy(io.Discard, out2) }) //nolint:errcheck

	dir := t.TempDir()
	job1File := filepath.Join(dir, "job1.pid")
	job2File := filepath.Join(dir, "job2.pid")
	_, err := s1.WriteStdin([]byte("sleep 300 & echo $! > " + job1File + "; exit 0\n"))
	require.NoError(t, err)
	_, err = s2.WriteStdin([]byte("sleep 300 & echo $! > " + job2File + "\n"))
	require.NoError(t, err)

	job1 := readPIDFile(t, job1File)
	job2 := readPIDFile(t, job2File)
	t.Cleanup(func() {
		_ = syscall.Kill(job1, syscall.SIGKILL)
		_ = syscall.Kill(job2, syscall.SIGKILL)
	})

	select {
	case <-s1.Done():
	case <-time.After(ptyDrainTimeout + 5*time.Second):
		t.Fatal("s1 did not exit")
	}
	s1.close()

	assert.Eventually(t, func() bool { return processReaped(job1) }, 3*time.Second, 25*time.Millisecond)
	assert.False(t, processGone(job2), "closing s1 killed unrelated session s2 background job %d", job2)
	assert.True(t, s2.IsRunning(), "closing s1 stopped unrelated session s2")
}

func TestPTYSession_InitMode_HeldShellDoesNotStallReapingOthers(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	// Hold an exited PTY shell unreaped via a lingering background job.
	heldSession := newPTYSession(uuidString(), "", "")
	require.NoError(t, heldSession.StartPTY())
	t.Cleanup(func() { heldSession.close() })
	out1, _, d1 := heldSession.AttachOutput()
	defer d1()
	safego.Go(func() { _, _ = io.Copy(io.Discard, out1) }) //nolint:errcheck

	dir := t.TempDir()
	heldShellFile := filepath.Join(dir, "held_shell.pid")
	heldJobFile := filepath.Join(dir, "held_job.pid")
	_, err := heldSession.WriteStdin([]byte("echo $$ > " + heldShellFile + "; sleep 300 & echo $! > " + heldJobFile + "; exit 0\n"))
	require.NoError(t, err)

	heldShellPid := readPIDFile(t, heldShellFile)
	heldJobPid := readPIDFile(t, heldJobFile)
	t.Cleanup(func() { _ = syscall.Kill(heldJobPid, syscall.SIGKILL) })

	select {
	case <-heldSession.Done():
	case <-time.After(ptyDrainTimeout + 5*time.Second):
		t.Fatal("held PTY shell did not exit")
	}
	require.Eventually(t, func() bool {
		_, held := reaperCounts(initReaper)
		return held == 1
	}, 2*time.Second, 10*time.Millisecond)

	// 1. A regular managed child with preReap and beforeReap must still be observed and reaped.
	var preReapCalls, beforeReapCalls atomic.Int32
	managedCmd := exec.Command("sh", "-c", "exit 19")
	managedCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(
		managedCmd,
		withPreReap(func() { preReapCalls.Add(1) }),
		withBeforeReap(func() { beforeReapCalls.Add(1) }),
	)
	require.NoError(t, err)
	managedPid := mp.pid()

	waitDone := make(chan error, 1)
	go func() { waitDone <- mp.Wait() }()
	select {
	case err := <-waitDone:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("managed child stalled behind held PTY shell")
	}
	require.Equal(t, 19, mp.ExitCode())
	require.Equal(t, int32(1), preReapCalls.Load(), "preReap hook did not run exactly once while PTY shell was held")
	require.Equal(t, int32(1), beforeReapCalls.Load(), "beforeReap hook did not run exactly once while PTY shell was held")
	require.Eventually(t, func() bool { return processReaped(managedPid) }, 2*time.Second, 10*time.Millisecond)

	// 2. An unowned direct child must be reaped via /proc orphan sweeping.
	directOrphan := exec.Command("sh", "-c", "exit 5")
	directOrphan.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, directOrphan.Start())
	directOrphanPid := directOrphan.Process.Pid
	require.Eventually(t, func() bool { return processReaped(directOrphanPid) }, 3*time.Second, 20*time.Millisecond,
		"unowned direct child %d was not reaped while PTY shell was held", directOrphanPid)

	// 3. A reparented grandchild orphan must be reaped by the subreaper.
	grandchildFile := filepath.Join(dir, "grandchild.pid")
	parentCmd := exec.Command("sh", "-c", "(sleep 0.05; exit 0) & echo $! > "+grandchildFile)
	parentCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	parentMp, err := launchManaged(parentCmd)
	require.NoError(t, err)
	require.NoError(t, parentMp.Wait())
	grandchildPid := readPIDFile(t, grandchildFile)
	require.Eventually(t, func() bool { return processReaped(grandchildPid) }, 3*time.Second, 20*time.Millisecond,
		"reparented grandchild orphan %d was not reaped while PTY shell was held", grandchildPid)

	// 4. A second PTY session with no residual jobs must exit and reap immediately.
	otherSession := newPTYSession(uuidString(), "", "")
	require.NoError(t, otherSession.StartPTY())
	t.Cleanup(func() { otherSession.close() })
	out2, _, d2 := otherSession.AttachOutput()
	defer d2()
	safego.Go(func() { _, _ = io.Copy(io.Discard, out2) }) //nolint:errcheck

	otherShellFile := filepath.Join(dir, "other_shell.pid")
	_, err = otherSession.WriteStdin([]byte("echo $$ > " + otherShellFile + "; exit 3\n"))
	require.NoError(t, err)
	otherShellPid := readPIDFile(t, otherShellFile)
	select {
	case <-otherSession.Done():
	case <-time.After(ptyDrainTimeout + 5*time.Second):
		t.Fatal("second PTY session did not exit while first was held")
	}
	require.Equal(t, 3, otherSession.ExitCode())
	require.Eventually(t, func() bool { return processReaped(otherShellPid) }, 3*time.Second, 20*time.Millisecond,
		"second PTY shell %d was not reaped while first was held", otherShellPid)

	// The first PTY shell and its background job must remain intact until close().
	require.False(t, processReaped(heldShellPid))
	require.False(t, processGone(heldJobPid))

	heldSession.close()
	require.Eventually(t, func() bool { return processReaped(heldJobPid) }, 3*time.Second, 25*time.Millisecond)
	require.Eventually(t, func() bool { return processReaped(heldShellPid) }, 3*time.Second, 25*time.Millisecond)
	require.Eventually(t, func() bool {
		owned, held := reaperCounts(initReaper)
		return owned == 0 && held == 0
	}, 3*time.Second, 25*time.Millisecond)
}

func TestPTYSession_InitMode_StopChildrenReleasesHeldShellWithoutGraceTimeout(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	oldGrace := initShutdownGrace
	initShutdownGrace = 5 * time.Second
	t.Cleanup(func() { initShutdownGrace = oldGrace })

	s := newPTYSession(uuidString(), "", "")
	require.NoError(t, s.StartPTY())
	t.Cleanup(func() { s.close() })
	stdoutR, _, detach := s.AttachOutput()
	defer detach()
	safego.Go(func() { _, _ = io.Copy(io.Discard, stdoutR) }) //nolint:errcheck

	dir := t.TempDir()
	shellPidFile := filepath.Join(dir, "shell.pid")
	jobPidFile := filepath.Join(dir, "job.pid")
	_, err := s.WriteStdin([]byte("echo $$ > " + shellPidFile + "; sleep 300 & echo $! > " + jobPidFile + "; exit 0\n"))
	require.NoError(t, err)

	shellPid := readPIDFile(t, shellPidFile)
	jobPid := readPIDFile(t, jobPidFile)
	t.Cleanup(func() { _ = syscall.Kill(jobPid, syscall.SIGKILL) })

	select {
	case <-s.Done():
	case <-time.After(ptyDrainTimeout + 5*time.Second):
		t.Fatal("shell did not exit")
	}
	require.False(t, processReaped(shellPid))
	require.False(t, processGone(jobPid))

	started := time.Now()
	stopChildrenExcept(nil)
	elapsed := time.Since(started)

	assert.Less(t, elapsed, 2*time.Second, "stopChildrenExcept stalled waiting on held PTY shell (%v)", elapsed)
	assert.Eventually(t, func() bool { return processReaped(jobPid) }, 3*time.Second, 25*time.Millisecond,
		"background job %d survived init shutdown", jobPid)
	assert.Eventually(t, func() bool { return processReaped(shellPid) }, 3*time.Second, 25*time.Millisecond,
		"held shell %d remained zombie after init shutdown", shellPid)
	owned, held := reaperCounts(initReaper)
	assert.Zero(t, owned)
	assert.Zero(t, held)
}

func TestPTYSession_InitMode_StopChildrenStopsLiveSessionWithBackgroundJob(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	oldGrace := initShutdownGrace
	initShutdownGrace = 5 * time.Second
	t.Cleanup(func() { initShutdownGrace = oldGrace })

	dir := t.TempDir()
	shellPidFile := filepath.Join(dir, "shell.pid")
	jobPidFile := filepath.Join(dir, "job.pid")
	readyFile := filepath.Join(dir, "ready")

	script := "trap 'exit 0' TERM; echo $$ > " + shellPidFile + "; sleep 300 & echo $! > " + jobPidFile + "; touch " + readyFile + "; while :; do sleep 0.05; done"
	s := newPTYSession(uuidString(), dir, script)
	require.NoError(t, s.StartPTY())
	t.Cleanup(func() { s.close() })
	stdoutR, _, detach := s.AttachOutput()
	defer detach()
	safego.Go(func() { _, _ = io.Copy(io.Discard, stdoutR) }) //nolint:errcheck

	waitForFile(t, readyFile, 5*time.Second)
	shellPid := readPIDFile(t, shellPidFile)
	jobPid := readPIDFile(t, jobPidFile)
	t.Cleanup(func() { _ = syscall.Kill(jobPid, syscall.SIGKILL) })

	started := time.Now()
	stopChildrenExcept(nil)
	elapsed := time.Since(started)

	assert.Less(t, elapsed, 2*time.Second, "stopChildrenExcept stalled on live PTY session with background job (%v)", elapsed)
	assert.Eventually(t, func() bool { return processReaped(jobPid) }, 3*time.Second, 25*time.Millisecond,
		"background job %d survived init shutdown of live PTY session", jobPid)
	assert.Eventually(t, func() bool { return processReaped(shellPid) }, 3*time.Second, 25*time.Millisecond,
		"shell %d remained zombie after init shutdown", shellPid)
}

func TestPTYSession_InitMode_ControllerResetCleansHeldSession(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	ctrl := NewController("", "")
	id := uuidString()
	sess, err := ctrl.CreatePTYSession(id, "", "")
	require.NoError(t, err)
	require.NoError(t, sess.StartPTY())
	t.Cleanup(func() { _ = ctrl.DeletePTYSession(id) })
	stdoutR, _, detach := sess.AttachOutput()
	defer detach()
	safego.Go(func() { _, _ = io.Copy(io.Discard, stdoutR) }) //nolint:errcheck

	dir := t.TempDir()
	shellPidFile := filepath.Join(dir, "shell.pid")
	jobPidFile := filepath.Join(dir, "job.pid")
	_, err = sess.WriteStdin([]byte("echo $$ > " + shellPidFile + "; sleep 300 & echo $! > " + jobPidFile + "; exit 0\n"))
	require.NoError(t, err)

	shellPid := readPIDFile(t, shellPidFile)
	jobPid := readPIDFile(t, jobPidFile)
	t.Cleanup(func() { _ = syscall.Kill(jobPid, syscall.SIGKILL) })

	select {
	case <-sess.Done():
	case <-time.After(ptyDrainTimeout + 5*time.Second):
		t.Fatal("shell did not exit")
	}

	ctrl.Reset()

	require.Nil(t, ctrl.GetPTYSession(id))
	assert.Eventually(t, func() bool { return processReaped(jobPid) }, 3*time.Second, 25*time.Millisecond,
		"background job %d survived Controller.Reset() in init mode", jobPid)
	assert.Eventually(t, func() bool { return processReaped(shellPid) }, 3*time.Second, 25*time.Millisecond,
		"held shell %d remained zombie after Controller.Reset() in init mode", shellPid)
}

func TestPTYSession_InitMode_MultipleHeldSessionsCloseIndependently(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	enableSubreaperForTest(t)

	s1 := newPTYSession(uuidString(), "", "")
	s2 := newPTYSession(uuidString(), "", "")
	require.NoError(t, s1.StartPTY())
	require.NoError(t, s2.StartPTY())
	t.Cleanup(func() { s1.close(); s2.close() })

	out1, _, d1 := s1.AttachOutput()
	defer d1()
	safego.Go(func() { _, _ = io.Copy(io.Discard, out1) }) //nolint:errcheck
	out2, _, d2 := s2.AttachOutput()
	defer d2()
	safego.Go(func() { _, _ = io.Copy(io.Discard, out2) }) //nolint:errcheck

	dir := t.TempDir()
	shell1File := filepath.Join(dir, "shell1.pid")
	job1File := filepath.Join(dir, "job1.pid")
	shell2File := filepath.Join(dir, "shell2.pid")
	job2File := filepath.Join(dir, "job2.pid")

	_, err := s1.WriteStdin([]byte("echo $$ > " + shell1File + "; sleep 300 & echo $! > " + job1File + "; exit 11\n"))
	require.NoError(t, err)
	_, err = s2.WriteStdin([]byte("echo $$ > " + shell2File + "; sleep 300 & echo $! > " + job2File + "; exit 12\n"))
	require.NoError(t, err)

	shell1 := readPIDFile(t, shell1File)
	job1 := readPIDFile(t, job1File)
	shell2 := readPIDFile(t, shell2File)
	job2 := readPIDFile(t, job2File)
	t.Cleanup(func() {
		_ = syscall.Kill(job1, syscall.SIGKILL)
		_ = syscall.Kill(job2, syscall.SIGKILL)
	})

	for _, ch := range []<-chan struct{}{s1.Done(), s2.Done()} {
		select {
		case <-ch:
		case <-time.After(ptyDrainTimeout + 5*time.Second):
			t.Fatal("held session did not exit within timeout")
		}
	}
	require.Equal(t, 11, s1.ExitCode())
	require.Equal(t, 12, s2.ExitCode())
	require.Eventually(t, func() bool {
		_, held := reaperCounts(initReaper)
		return held == 2
	}, 2*time.Second, 10*time.Millisecond)

	s1.close()
	assert.Eventually(t, func() bool { return processReaped(job1) }, 3*time.Second, 25*time.Millisecond)
	assert.Eventually(t, func() bool { return processReaped(shell1) }, 3*time.Second, 25*time.Millisecond)
	assert.False(t, processGone(job2), "closing s1 killed s2 background job %d", job2)
	assert.False(t, processReaped(shell2), "closing s1 prematurely reaped s2 shell %d", shell2)
	_, held := reaperCounts(initReaper)
	assert.Equal(t, 1, held)

	s2.close()
	assert.Eventually(t, func() bool { return processReaped(job2) }, 3*time.Second, 25*time.Millisecond)
	assert.Eventually(t, func() bool { return processReaped(shell2) }, 3*time.Second, 25*time.Millisecond)
	assert.Eventually(t, func() bool {
		owned, held := reaperCounts(initReaper)
		return owned == 0 && held == 0
	}, 3*time.Second, 25*time.Millisecond)
}

func TestReaperCancelDeferredReap(t *testing.T) {
	startReaperForTest(t)

	t.Run("after_observed", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", "exit 23")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		mp, err := launchManaged(cmd, withDeferredReap())
		require.NoError(t, err)
		pid := mp.pid()

		select {
		case <-mp.observed:
		case <-time.After(3 * time.Second):
			t.Fatal("deferred child was not observed")
		}
		require.False(t, processReaped(pid))

		initReaper.cancelDeferredReap(mp)
		require.Error(t, mp.Wait())
		require.Equal(t, 23, mp.ExitCode())
		assert.Eventually(t, func() bool { return processReaped(pid) }, 2*time.Second, 10*time.Millisecond)
		owned, held := reaperCounts(initReaper)
		assert.Zero(t, owned)
		assert.Zero(t, held)
	})

	t.Run("before_exit", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", "sleep 0.05; exit 29")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		mp, err := launchManaged(cmd, withDeferredReap())
		require.NoError(t, err)
		pid := mp.pid()

		initReaper.cancelDeferredReap(mp)
		require.Error(t, mp.Wait())
		require.Equal(t, 29, mp.ExitCode())
		assert.Eventually(t, func() bool { return processReaped(pid) }, 2*time.Second, 10*time.Millisecond)
		owned, held := reaperCounts(initReaper)
		assert.Zero(t, owned)
		assert.Zero(t, held)
	})
}

func TestReaperDrainOwnedWithHeldECHILD(t *testing.T) {
	startHeldChild := func(t *testing.T, r *reaper) *managedProcess {
		t.Helper()
		cmd := exec.Command("sh", "-c", "exit 0")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		require.NoError(t, cmd.Start())
		pid := cmd.Process.Pid
		ws := waitUntilZombie(t, pid)
		mp := newManagedProcess(cmd)
		withDeferredReap()(mp)
		mp.reaper = r
		r.mu.Lock()
		r.owned[pid] = mp
		r.holdLocked(pid, mp, ws)
		r.mu.Unlock()
		t.Cleanup(func() {
			r.reapHeld(mp)
			_, _, _ = waitidConsumeRetry(pid)
		})
		return mp
	}

	t.Run("non_deferred_child", func(t *testing.T) {
		r := newReaper()
		heldMp := startHeldChild(t, r)

		lostCmd := exec.Command("sh", "-c", "exit 17")
		lostCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		require.NoError(t, lostCmd.Start())
		lostPid := lostCmd.Process.Pid

		var preReapCalls, beforeReapCalls atomic.Int32
		lostMp := newManagedProcess(lostCmd)
		withPreReap(func() { preReapCalls.Add(1) })(lostMp)
		withBeforeReap(func() { beforeReapCalls.Add(1) })(lostMp)
		lostMp.reaper = r
		r.mu.Lock()
		r.owned[lostPid] = lostMp
		r.mu.Unlock()

		// Simulate another waiter reaping the child before drainOwnedWithHeldLocked observes it.
		require.Error(t, lostCmd.Wait())

		r.drain(false)

		assert.Equal(t, int32(1), preReapCalls.Load(), "preReap should run once on ECHILD cleanup")
		assert.Equal(t, int32(1), beforeReapCalls.Load(), "beforeReap should run once on ECHILD cleanup")
		select {
		case <-lostMp.done:
		default:
			t.Fatal("lost child done channel was not closed on ECHILD")
		}
		owned, held := reaperCounts(r)
		assert.Equal(t, 1, owned, "stale ECHILD entry must be removed from r.owned")
		assert.Equal(t, 1, held)

		r.reapHeld(heldMp)
		owned, held = reaperCounts(r)
		assert.Zero(t, owned)
		assert.Zero(t, held)
	})

	t.Run("deferred_child", func(t *testing.T) {
		r := newReaper()
		heldMp := startHeldChild(t, r)

		lostCmd := exec.Command("sh", "-c", "exit 17")
		lostCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		require.NoError(t, lostCmd.Start())
		lostPid := lostCmd.Process.Pid

		lostMp := newManagedProcess(lostCmd)
		withDeferredReap()(lostMp)
		lostMp.reaper = r
		r.mu.Lock()
		r.owned[lostPid] = lostMp
		r.mu.Unlock()

		require.Error(t, lostCmd.Wait())

		r.drain(false)

		select {
		case <-lostMp.observed:
		default:
			t.Fatal("lost deferred child observed channel was not closed on ECHILD")
		}
		assert.False(t, lostMp.observedHeld, "ECHILD child must not be marked as held")
		select {
		case <-lostMp.done:
		default:
			t.Fatal("lost deferred child done channel was not closed on ECHILD")
		}
		owned, held := reaperCounts(r)
		assert.Equal(t, 1, owned)
		assert.Equal(t, 1, held)

		var gotCanHold, gotHasResidual, waitForReapCalled bool
		waitPTYProcessExitBarrier(lostMp, true, func(_ int, canHoldReap, hasResidual bool) bool {
			gotCanHold = canHoldReap
			gotHasResidual = hasResidual
			return true
		}, func() {
			waitForReapCalled = true
		})
		assert.False(t, gotCanHold)
		assert.False(t, gotHasResidual)
		assert.False(t, waitForReapCalled)

		r.reapHeld(heldMp)
		owned, held = reaperCounts(r)
		assert.Zero(t, owned)
		assert.Zero(t, held)
	})
}

func TestReaperConsumeHeldNotConsumedRetries(t *testing.T) {
	startReaperForTest(t)

	gate := filepath.Join(t.TempDir(), "exit.gate")
	cmd := exec.Command("sh", "-c", "while [ ! -f \"$1\" ]; do sleep 0.01; done; exit 31", "sh", gate)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var preReapCalls, beforeReapCalls atomic.Int32
	mp, err := launchManaged(
		cmd,
		withDeferredReap(),
		withPreReap(func() { preReapCalls.Add(1) }),
		withBeforeReap(func() { beforeReapCalls.Add(1) }),
	)
	require.NoError(t, err)
	pid := mp.pid()
	t.Cleanup(func() {
		_ = os.WriteFile(gate, nil, 0o600)
		mp.Cancel(func() { _ = killGroup(pid, syscall.SIGKILL) })
	})

	// Place the still-running child into r.held so waitidConsumeRetry returns (0, false, nil).
	initReaper.mu.Lock()
	initReaper.held[pid] = mp
	initReaper.mu.Unlock()

	initReaper.reapHeld(mp)

	owned, held := reaperCounts(initReaper)
	assert.Equal(t, 1, owned, "child must remain in r.owned when consume returns !consumed")
	assert.Equal(t, 0, held, "hold must be dropped so normal drain passes can retry reaping")
	assert.False(t, mp.deferReap.Load(), "deferReap must be cleared when releasing hold for retry")
	select {
	case <-mp.done:
		t.Fatal("consumeHeldLocked must not deliver fabricated exit status 0 on !consumed")
	default:
	}

	require.NoError(t, os.WriteFile(gate, nil, 0o600))
	require.Error(t, mp.Wait())
	assert.Equal(t, 31, mp.ExitCode())
	assert.Equal(t, int32(1), preReapCalls.Load(), "preReap must run at most once across retry")
	assert.Equal(t, int32(1), beforeReapCalls.Load(), "beforeReap must run at most once across retry")
	assert.Eventually(t, func() bool { return processReaped(pid) }, 3*time.Second, 10*time.Millisecond)
	assert.Eventually(t, func() bool {
		o, h := reaperCounts(initReaper)
		return o == 0 && h == 0
	}, 2*time.Second, 10*time.Millisecond)
}

func TestReaperOrphanSweepThrottledWhileHeld(t *testing.T) {
	r := newReaper()

	heldCmd := exec.Command("sh", "-c", "exit 0")
	heldCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, heldCmd.Start())
	heldPid := heldCmd.Process.Pid
	heldWS := waitUntilZombie(t, heldPid)
	heldMp := newManagedProcess(heldCmd)
	withDeferredReap()(heldMp)
	heldMp.reaper = r
	r.mu.Lock()
	r.owned[heldPid] = heldMp
	r.holdLocked(heldPid, heldMp, heldWS)
	r.mu.Unlock()
	t.Cleanup(func() {
		r.reapHeld(heldMp)
		_, _, _ = waitidConsumeRetry(heldPid)
	})

	orphanCmd := exec.Command("sh", "-c", "exit 5")
	orphanCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, orphanCmd.Start())
	orphanPid := orphanCmd.Process.Pid
	t.Cleanup(func() {
		_, _, _ = waitidConsumeRetry(orphanPid)
	})
	waitUntilZombie(t, orphanPid)

	// SIGCHLD/wake drains skip the /proc orphan scan while a child is held.
	r.drain(false)
	assert.False(t, processReaped(orphanPid), "drain(false) should skip /proc orphan sweep while held")

	// Periodic sweep drains scan /proc outside r.mu and reap zombie orphans.
	r.drain(true)
	assert.True(t, processReaped(orphanPid), "drain(true) should reap zombie orphan while held")

	r.reapHeld(heldMp)
	assert.True(t, processReaped(heldPid))
}

func TestReaperRunPreReapHooksOnceAcrossPaths(t *testing.T) {
	startZombie := func(t *testing.T, r *reaper, opts ...launchOption) (*managedProcess, int, syscall.WaitStatus) {
		t.Helper()
		cmd := exec.Command("sh", "-c", "exit 0")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		require.NoError(t, cmd.Start())
		pid := cmd.Process.Pid
		ws := waitUntilZombie(t, pid)
		mp := newManagedProcess(cmd)
		for _, opt := range opts {
			opt(mp)
		}
		mp.reaper = r
		r.mu.Lock()
		r.owned[pid] = mp
		r.mu.Unlock()
		t.Cleanup(func() {
			r.reapHeld(mp)
			_, _, _ = waitidConsumeRetry(pid)
		})
		return mp, pid, ws
	}

	t.Run("drainOwned", func(t *testing.T) {
		r := newReaper()
		var preCalls, beforeCalls atomic.Int32
		mp, pid, _ := startZombie(t, r,
			withPreReap(func() { preCalls.Add(1) }),
			withBeforeReap(func() { beforeCalls.Add(1) }),
		)

		r.drain(false)

		assert.Equal(t, int32(1), preCalls.Load())
		assert.Equal(t, int32(1), beforeCalls.Load())
		assert.True(t, processReaped(pid))
		r.mu.Lock()
		mp.runPreReapHooks()
		r.mu.Unlock()
		assert.Equal(t, int32(1), preCalls.Load(), "preReap must be cleared after running")
		assert.Equal(t, int32(1), beforeCalls.Load(), "beforeReap must be cleared after running")
	})

	t.Run("drainOwnedWithHeldLocked", func(t *testing.T) {
		r := newReaper()
		heldMp, heldPid, heldWS := startZombie(t, r, withDeferredReap())
		r.mu.Lock()
		r.holdLocked(heldPid, heldMp, heldWS)
		r.mu.Unlock()

		var preCalls, beforeCalls atomic.Int32
		mp, pid, _ := startZombie(t, r,
			withPreReap(func() { preCalls.Add(1) }),
			withBeforeReap(func() { beforeCalls.Add(1) }),
		)

		r.drain(false)

		assert.Equal(t, int32(1), preCalls.Load())
		assert.Equal(t, int32(1), beforeCalls.Load())
		assert.True(t, processReaped(pid))
		r.mu.Lock()
		mp.runPreReapHooks()
		r.mu.Unlock()
		assert.Equal(t, int32(1), preCalls.Load(), "preReap must be cleared after running")
		assert.Equal(t, int32(1), beforeCalls.Load(), "beforeReap must be cleared after running")

		r.reapHeld(heldMp)
		assert.True(t, processReaped(heldPid))
	})

	t.Run("consumeHeldLocked", func(t *testing.T) {
		r := newReaper()
		var preCalls, beforeCalls atomic.Int32
		heldMp, heldPid, _ := startZombie(t, r,
			withDeferredReap(),
			withPreReap(func() { preCalls.Add(1) }),
			withBeforeReap(func() { beforeCalls.Add(1) }),
		)

		r.drain(false)
		assert.Zero(t, preCalls.Load(), "preReap must not run while child is merely held")
		assert.Zero(t, beforeCalls.Load(), "beforeReap must not run while child is merely held")
		assert.False(t, processReaped(heldPid))

		r.reapHeld(heldMp)
		assert.Equal(t, int32(1), preCalls.Load())
		assert.Equal(t, int32(1), beforeCalls.Load())
		assert.True(t, processReaped(heldPid))
		r.mu.Lock()
		heldMp.runPreReapHooks()
		r.mu.Unlock()
		assert.Equal(t, int32(1), preCalls.Load(), "preReap must be cleared after running")
		assert.Equal(t, int32(1), beforeCalls.Load(), "beforeReap must be cleared after running")
	})
}
