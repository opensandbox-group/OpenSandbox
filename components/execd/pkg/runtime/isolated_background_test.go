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

//go:build !windows

package runtime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func waitForBackgroundRun(
	t *testing.T,
	runner *IsolatedRunner,
	sessionID string,
	runID string,
) *IsolatedBackgroundRunSnapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := runner.GetIsolatedBackgroundRun(sessionID, runID)
		if err != nil {
			t.Fatalf("GetIsolatedBackgroundRun: %v", err)
		}
		if !snapshot.Running {
			return snapshot
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("background run did not finish within deadline")
	return nil
}

func newBackgroundTestSession(t *testing.T, runner *IsolatedRunner, mode string) string {
	t.Helper()
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: filepath.Join(t.TempDir(), "ws"),
		WorkspaceMode: mode,
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}
	return id
}

func TestRunInIsolatedSessionBackground_CompletesWithLogs(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "echo hello-background", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	if runID == "" {
		t.Fatal("run ID is empty")
	}

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	if snapshot.ExitCode == nil || *snapshot.ExitCode != 0 {
		t.Errorf("ExitCode = %v, want 0", snapshot.ExitCode)
	}
	if snapshot.Error != "" {
		t.Errorf("Error = %q, want empty", snapshot.Error)
	}
	if snapshot.FinishedAt == nil {
		t.Error("FinishedAt is nil after completion")
	}

	output, cursor, err := runner.SeekIsolatedBackgroundOutput(id, runID, 0)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
	}
	if !strings.Contains(string(output), "hello-background") {
		t.Errorf("output = %q, want to contain hello-background", output)
	}
	if cursor <= 0 {
		t.Errorf("cursor = %d, want > 0", cursor)
	}

	output2, cursor2, err := runner.SeekIsolatedBackgroundOutput(id, runID, cursor)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput (incremental): %v", err)
	}
	if len(output2) != 0 {
		t.Errorf("incremental output = %q, want empty", output2)
	}
	if cursor2 != cursor {
		t.Errorf("cursor2 = %d, want %d", cursor2, cursor)
	}
}

func TestRunInIsolatedSessionBackground_ExitCode(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "exit 7", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	if snapshot.ExitCode == nil || *snapshot.ExitCode != 7 {
		t.Errorf("ExitCode = %v, want 7", snapshot.ExitCode)
	}
	if snapshot.Running {
		t.Error("run should be finished")
	}
}

func TestRunInIsolatedSessionBackground_Envs(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	runID, _, err := runner.RunInIsolatedSessionBackground(
		id,
		"echo $BG_VAR",
		map[string]string{"BG_VAR": "hello-env"},
	)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	waitForBackgroundRun(t, runner, id, runID)

	output, _, err := runner.SeekIsolatedBackgroundOutput(id, runID, 0)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
	}
	if !strings.Contains(string(output), "hello-env") {
		t.Errorf("output = %q, want to contain hello-env", output)
	}
}

// Caller envs reach only the code, not the wrapper, whose own D and code
// variables locate the run's log and hold its exit code.
func TestRunInIsolatedSessionBackground_EnvsDoNotReachWrapper(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	envs := map[string]string{"D": "/tmp/a b'c", "code": "7"}
	runID, _, err := runner.RunInIsolatedSessionBackground(id, `echo "D=$D code=$code"`, envs)
	require.NoError(t, err)

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	require.NotNil(t, snapshot.ExitCode)
	require.Equal(t, 0, *snapshot.ExitCode)
	output, _, err := runner.SeekIsolatedBackgroundOutput(id, runID, 0)
	require.NoError(t, err)
	require.Equal(t, "D=/tmp/a b'c code=7\n", string(output))
}

// A background run must not leak output into the session stdout that the
// next foreground run's end-marker scan consumes.
func TestRunInIsolatedSessionBackground_DoesNotPolluteForegroundOutput(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "echo bg-output", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	waitForBackgroundRun(t, runner, id, runID)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var lines []string
	err = runner.RunInIsolatedSession(ctx, id, "echo fg-output", nil, func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("RunInIsolatedSession: %v", err)
	}
	if len(lines) != 1 || lines[0] != "fg-output" {
		t.Errorf("foreground output = %v, want [fg-output]", lines)
	}
}

// Starting a background run must not change the variables of the session
// shell that later foreground runs share.
func TestRunInIsolatedSessionBackground_KeepsSessionVariables(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runner.RunInIsolatedSession(ctx, id, "D=mine", nil, nil); err != nil {
		t.Fatalf("RunInIsolatedSession: %v", err)
	}

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "true", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	waitForBackgroundRun(t, runner, id, runID)

	var lines []string
	err = runner.RunInIsolatedSession(ctx, id, `echo "D=$D"`, nil, func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("RunInIsolatedSession: %v", err)
	}
	if len(lines) != 1 || lines[0] != "D=mine" {
		t.Errorf("session variable after a background run = %v, want [D=mine]", lines)
	}
}

func TestRunInIsolatedSessionBackground_NotFound(t *testing.T) {
	runner := newTestRunner(t)
	_, _, err := runner.RunInIsolatedSessionBackground("nonexistent", "echo hi", nil)
	if !errors.Is(err, ErrContextNotFound) {
		t.Errorf("error = %v, want ErrContextNotFound", err)
	}

	_, err = runner.GetIsolatedBackgroundRun("nonexistent", "nope")
	if !errors.Is(err, ErrContextNotFound) {
		t.Errorf("GetIsolatedBackgroundRun: error = %v, want ErrContextNotFound", err)
	}
}

func TestRunInIsolatedSessionBackground_ReadOnlyWorkspaceRejected(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "ro")
	defer runner.DeleteIsolatedSession(id)

	_, _, err := runner.RunInIsolatedSessionBackground(id, "echo hi", nil)
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("error = %v, want read-only rejection", err)
	}
}

func TestGetIsolatedBackgroundRun_WrongSession(t *testing.T) {
	runner := newTestRunner(t)
	id1 := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id1)
	id2 := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id2)

	runID, _, err := runner.RunInIsolatedSessionBackground(id1, "echo hi", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	_, err = runner.GetIsolatedBackgroundRun(id2, runID)
	if !errors.Is(err, ErrContextNotFound) {
		t.Errorf("error = %v, want ErrContextNotFound", err)
	}
}

// An in-flight background run must keep its session alive past the idle
// timeout; the session is collected once the run finishes.
func TestBackgroundRun_BlocksIdleGC(t *testing.T) {
	runner := newTestRunner(t)
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath:      filepath.Join(t.TempDir(), "ws"),
		WorkspaceMode:      "rw",
		IdleTimeoutSeconds: 1,
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "sleep 2", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	time.Sleep(1500 * time.Millisecond)
	runner.CollectIdle()
	if runner.lookup(id) == nil {
		t.Fatal("session was collected while a background run was active")
	}

	waitForBackgroundRun(t, runner, id, runID)

	time.Sleep(1100 * time.Millisecond)
	runner.CollectIdle()
	if runner.lookup(id) != nil {
		t.Error("session should be collected after the background run finished")
	}

	if _, err := runner.GetIsolatedBackgroundRun(id, runID); !errors.Is(err, ErrContextNotFound) {
		t.Errorf("GetIsolatedBackgroundRun after GC: error = %v, want ErrContextNotFound", err)
	}
}

func TestDeleteSessionWithActiveBackgroundRun(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "sleep 10", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	if err := runner.DeleteIsolatedSession(id); err != nil {
		t.Fatalf("DeleteIsolatedSession: %v", err)
	}

	if _, err := runner.GetIsolatedBackgroundRun(id, runID); !errors.Is(err, ErrContextNotFound) {
		t.Errorf("GetIsolatedBackgroundRun after delete: error = %v, want ErrContextNotFound", err)
	}
}

// A stdin-reading background command (cat) must exit immediately and must
// not consume script lines meant for the next foreground run.
func TestRunInIsolatedSessionBackground_StdinDetached(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "cat", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	if snapshot.ExitCode == nil || *snapshot.ExitCode != 0 {
		t.Errorf("ExitCode = %v, want 0 (cat with stdin detached)", snapshot.ExitCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var lines []string
	err = runner.RunInIsolatedSession(ctx, id, "echo after-cat", nil, func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("RunInIsolatedSession: %v", err)
	}
	if len(lines) != 1 || lines[0] != "after-cat" {
		t.Errorf("foreground output = %v, want [after-cat]", lines)
	}
}

func TestRunInIsolatedSessionBackground_FallbackWhenRunDirBlocked(t *testing.T) {
	runner := newTestRunner(t)
	ws := filepath.Join(t.TempDir(), "ws")
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: ws,
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}
	defer runner.DeleteIsolatedSession(id)

	// A regular file named .execd makes mkdir -p .execd/background-runs fail.
	if err := os.WriteFile(filepath.Join(ws, ".execd"), []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "echo fallback-ok", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	if snapshot.ExitCode == nil || *snapshot.ExitCode != 0 {
		t.Errorf("ExitCode = %v, want 0", snapshot.ExitCode)
	}

	output, _, err := runner.SeekIsolatedBackgroundOutput(id, runID, 0)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
	}
	if !strings.Contains(string(output), "fallback-ok") {
		t.Errorf("output = %q, want to contain fallback-ok", output)
	}
}

func TestSeekIsolatedBackgroundOutput_CapsReadSize(t *testing.T) {
	runner := newTestRunner(t)
	dir := t.TempDir()
	runDir := filepath.Join(dir, isolatedBackgroundRunDir)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(runDir, "run-capped.log")
	payload := bytes.Repeat([]byte("x"), maxBackgroundLogReadBytes+1234)
	if err := os.WriteFile(logPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	run := &IsolatedBackgroundRun{
		ID:        "run-capped",
		SessionID: "session-capped",
		logPath:   logPath,
		logRoot:   dir,
	}
	runner.bgRuns.Store(run.ID, run)

	data, cursor, err := runner.SeekIsolatedBackgroundOutput(run.SessionID, run.ID, 0)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
	}
	if len(data) != maxBackgroundLogReadBytes {
		t.Errorf("len(data) = %d, want %d", len(data), maxBackgroundLogReadBytes)
	}
	if cursor != maxBackgroundLogReadBytes {
		t.Errorf("cursor = %d, want %d", cursor, maxBackgroundLogReadBytes)
	}

	data2, cursor2, err := runner.SeekIsolatedBackgroundOutput(run.SessionID, run.ID, cursor)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput (remainder): %v", err)
	}
	if len(data2) != 1234 {
		t.Errorf("len(remainder) = %d, want 1234", len(data2))
	}
	if cursor2 != int64(len(payload)) {
		t.Errorf("cursor2 = %d, want %d", cursor2, len(payload))
	}
}

func TestSeekIsolatedBackgroundOutput_KeepsUTF8Boundary(t *testing.T) {
	runner := newTestRunner(t)
	dir := t.TempDir()
	runDir := filepath.Join(dir, isolatedBackgroundRunDir)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(runDir, "run-utf8.log")

	// Place a 3-byte rune so that it straddles the cap: the first byte is
	// the last byte of the first page, the other two are the first bytes of
	// the second page.
	const multibyte = "中"
	payload := append(bytes.Repeat([]byte("a"), maxBackgroundLogReadBytes-1), []byte(multibyte+"tail")...)
	if err := os.WriteFile(logPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	run := &IsolatedBackgroundRun{
		ID:        "run-utf8",
		SessionID: "session-utf8",
		logPath:   logPath,
		logRoot:   dir,
	}
	runner.bgRuns.Store(run.ID, run)

	first, cursor, err := runner.SeekIsolatedBackgroundOutput(run.SessionID, run.ID, 0)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
	}
	if len(first) != maxBackgroundLogReadBytes-1 {
		t.Errorf("len(first) = %d, want %d (end before the split rune)", len(first), maxBackgroundLogReadBytes-1)
	}
	if cursor != int64(maxBackgroundLogReadBytes-1) {
		t.Errorf("cursor = %d, want %d (the rune start)", cursor, maxBackgroundLogReadBytes-1)
	}
	if !utf8.Valid(first) {
		t.Error("first page must be valid UTF-8 on its own")
	}

	second, cursor2, err := runner.SeekIsolatedBackgroundOutput(run.SessionID, run.ID, cursor)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput (remainder): %v", err)
	}
	if string(second) != multibyte+"tail" {
		t.Errorf("second page = %q, want %q", second, multibyte+"tail")
	}
	if cursor2 != int64(len(payload)) {
		t.Errorf("cursor2 = %d, want %d", cursor2, len(payload))
	}
	if string(first)+string(second) != string(payload) {
		t.Error("pages should reassemble the log")
	}
}

func TestDeleteSessionRemovesRWRunArtifacts(t *testing.T) {
	runner := newTestRunner(t)
	ws := filepath.Join(t.TempDir(), "ws")
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: ws,
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "echo cleanup-me", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	waitForBackgroundRun(t, runner, id, runID)

	runDir := filepath.Join(ws, isolatedBackgroundRunDir)
	if _, err := os.Stat(filepath.Join(runDir, runID+".log")); err != nil {
		t.Fatalf("run log should exist before delete: %v", err)
	}

	if err := runner.DeleteIsolatedSession(id); err != nil {
		t.Fatalf("DeleteIsolatedSession: %v", err)
	}

	if _, err := os.Stat(filepath.Join(runDir, runID+".log")); !os.IsNotExist(err) {
		t.Errorf("run log should be removed after delete, stat err = %v", err)
	}
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Errorf("run dir should be removed after delete, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, ".execd")); !os.IsNotExist(err) {
		t.Errorf(".execd should be removed when empty, stat err = %v", err)
	}
}

func TestDeleteSessionRemovesRunningRunScript(t *testing.T) {
	runner := newTestRunner(t)
	ws := filepath.Join(t.TempDir(), "ws")
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: ws,
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "sleep 30", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	scriptPath := filepath.Join(ws, isolatedBackgroundRunDir, runID+".sh")
	require.Eventually(t, func() bool {
		_, err := os.Stat(scriptPath)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond, "script file should exist while the run is in flight")

	if err := runner.DeleteIsolatedSession(id); err != nil {
		t.Fatalf("DeleteIsolatedSession: %v", err)
	}
	if _, err := os.Stat(scriptPath); !os.IsNotExist(err) {
		t.Errorf("script file should be removed after delete, stat err = %v", err)
	}
}

func TestRunInIsolatedSessionBackground_RejectsUnwritableWorkspace(t *testing.T) {
	runner := newTestRunner(t)
	ws := filepath.Join(t.TempDir(), "ws")
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: ws,
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}
	defer runner.DeleteIsolatedSession(id)

	// Remove write permission from the workspace root (the run dir cannot be
	// created and the fallback is equally unwritable).
	if err := os.Chmod(ws, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(ws, 0o755)

	_, _, err = runner.RunInIsolatedSessionBackground(id, "echo hi", nil)
	if err == nil || !strings.Contains(err.Error(), "not writable") {
		t.Errorf("error = %v, want writability rejection", err)
	}
}

func TestSessionDeathPreservesRunRecordUntilDelete(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "sleep 30", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	// Kill the session's whole process group so the shell and the detached
	// background job die together (no exit-code file can be written).
	s := runner.lookup(id)
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		t.Fatal("session process unavailable")
	}
	if err := syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill session process group: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := runner.GetIsolatedBackgroundRun(id, runID)
		if err != nil {
			t.Fatalf("GetIsolatedBackgroundRun: %v", err)
		}
		if !snapshot.Running {
			if snapshot.Error != "session terminated" {
				t.Errorf("Error = %q, want %q", snapshot.Error, "session terminated")
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := runner.DeleteIsolatedSession(id); err != nil {
		t.Fatalf("DeleteIsolatedSession: %v", err)
	}
	if _, err := runner.GetIsolatedBackgroundRun(id, runID); !errors.Is(err, ErrContextNotFound) {
		t.Errorf("GetIsolatedBackgroundRun after delete: error = %v, want ErrContextNotFound", err)
	}
}

func TestDeleteKeepsUserExecdFile(t *testing.T) {
	runner := newTestRunner(t)
	ws := filepath.Join(t.TempDir(), "ws")
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: ws,
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}

	// A user-owned regular file named .execd forces the workspace-root
	// fallback for log files.
	if err := os.WriteFile(filepath.Join(ws, ".execd"), []byte("user data"), 0o644); err != nil {
		t.Fatal(err)
	}

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "echo fallback-again", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	waitForBackgroundRun(t, runner, id, runID)

	if err := runner.DeleteIsolatedSession(id); err != nil {
		t.Fatalf("DeleteIsolatedSession: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(ws, ".execd"))
	if err != nil {
		t.Fatalf("user .execd file was removed: %v", err)
	}
	if string(data) != "user data" {
		t.Errorf(".execd content = %q, want %q", data, "user data")
	}
	if _, err := os.Stat(filepath.Join(ws, runID+".log")); !os.IsNotExist(err) {
		t.Errorf("fallback run log should be removed after delete, stat err = %v", err)
	}
}

func TestRunInIsolatedSessionBackground_NilStdinNoPanic(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	s := runner.lookup(id)
	s.mu.Lock()
	s.stdin = nil
	s.mu.Unlock()

	_, _, err := runner.RunInIsolatedSessionBackground(id, "echo hi", nil)
	if err == nil || !strings.Contains(err.Error(), "session not started") {
		t.Errorf("error = %v, want 'session not started'", err)
	}
}

func TestBackgroundRunLogCappedOnDisk(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	runID, _, err := runner.RunInIsolatedSessionBackground(
		id, "dd if=/dev/zero bs=1048576 count=20 2>/dev/null", nil,
	)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	waitForBackgroundRun(t, runner, id, runID)

	v, ok := runner.bgRuns.Load(runID)
	if !ok {
		t.Fatal("run record missing")
	}
	run := v.(*IsolatedBackgroundRun)
	// The completion flag is published before the monitor caps the log.
	require.Eventually(t, func() bool {
		info, err := os.Stat(run.logPath)
		return err == nil && info.Size() == maxBackgroundLogReadBytes
	}, 5*time.Second, 10*time.Millisecond, "completed run log should be capped")
}

func TestSeekIsolatedBackgroundOutput_ClampsCursorPastEOF(t *testing.T) {
	runner := newTestRunner(t)
	dir := t.TempDir()
	runDir := filepath.Join(dir, isolatedBackgroundRunDir)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(runDir, "run-past-eof.log")
	if err := os.WriteFile(logPath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	run := &IsolatedBackgroundRun{
		ID:        "run-past-eof",
		SessionID: "session-past-eof",
		logPath:   logPath,
		logRoot:   dir,
	}
	runner.bgRuns.Store(run.ID, run)

	data, cursor, err := runner.SeekIsolatedBackgroundOutput(run.SessionID, run.ID, 10_000_000)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
	}
	if len(data) != 0 {
		t.Errorf("data = %q, want empty", data)
	}
	if cursor != 5 {
		t.Errorf("cursor = %d, want 5 (clamped to the end of the log)", cursor)
	}

	if err := os.WriteFile(logPath, []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, cursor, err = runner.SeekIsolatedBackgroundOutput(run.SessionID, run.ID, cursor)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput (remainder): %v", err)
	}
	if string(data) != " world" {
		t.Errorf("data = %q, want %q", data, " world")
	}
	if cursor != 11 {
		t.Errorf("cursor = %d, want 11", cursor)
	}
}

func TestSeekIsolatedBackgroundOutput_RejectsNegativeCursor(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "echo hi", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	waitForBackgroundRun(t, runner, id, runID)

	_, _, err = runner.SeekIsolatedBackgroundOutput(id, runID, -1)
	if err == nil || !strings.Contains(err.Error(), "negative") {
		t.Errorf("error = %v, want negative-cursor rejection", err)
	}
}

func TestRunInIsolatedSessionBackground_ReturnsStartedAt(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	runID, startedAt, err := runner.RunInIsolatedSessionBackground(id, "echo hi", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	if startedAt.IsZero() {
		t.Fatal("startedAt is zero")
	}

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	if !snapshot.StartedAt.Equal(startedAt) {
		t.Errorf("status StartedAt = %v, want %v (the submitted handle's time)", snapshot.StartedAt, startedAt)
	}
}

func TestReadIsolatedRunExitCode(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := os.WriteFile(filepath.Join(dir, "ok.code"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, ok := readIsolatedRunExitCode(root, "ok.code"); !ok || code != 0 {
		t.Errorf("ok.code = (%d, %v), want (0, true)", code, ok)
	}

	if err := os.WriteFile(filepath.Join(dir, "empty.code"), []byte("  \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := readIsolatedRunExitCode(root, "empty.code"); ok {
		t.Error("empty.code should not be ready")
	}

	if err := os.WriteFile(filepath.Join(dir, "bogus.code"), []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := readIsolatedRunExitCode(root, "bogus.code"); ok {
		t.Error("bogus.code should not be ready")
	}

	if _, ok := readIsolatedRunExitCode(root, "missing.code"); ok {
		t.Error("missing.code should not be ready")
	}

	// A symlink-replaced exit-code file must be refused, not read through.
	if err := os.Symlink("/etc/hostname", filepath.Join(dir, "linked.code")); err != nil {
		t.Fatal(err)
	}
	if _, ok := readIsolatedRunExitCode(root, "linked.code"); ok {
		t.Error("linked.code should not be readable through the symlink")
	}
}

func TestBackgroundRunCompletesDespiteShellSyntaxError(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	runID, _, err := runner.RunInIsolatedSessionBackground(id, `if [ 1 = 1 ]; then echo "unterminated`, nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	if snapshot.Running {
		t.Fatal("run should have finished")
	}
	if snapshot.ExitCode == nil || *snapshot.ExitCode == 0 {
		t.Errorf("ExitCode = %v, want non-zero (syntax error)", snapshot.ExitCode)
	}

	if err := runner.RunInIsolatedSession(context.Background(), id, "echo still-alive", nil, nil); err != nil {
		t.Errorf("foreground run after broken background code: %v", err)
	}

	output, _, err := runner.SeekIsolatedBackgroundOutput(id, runID, 0)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
	}
	if !strings.Contains(string(output), "unexpected EOF") &&
		!strings.Contains(string(output), "syntax error") {
		t.Errorf("log output = %q, want a shell syntax diagnostic", output)
	}
}

func TestRunInIsolatedSessionBackground_LargeCode(t *testing.T) {
	runner := newTestRunner(t)
	ws := filepath.Join(t.TempDir(), "ws")
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: ws,
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}
	defer runner.DeleteIsolatedSession(id)

	code := "#" + strings.Repeat("x", 150*1024) + "\necho large-code-done"
	runID, _, err := runner.RunInIsolatedSessionBackground(id, code, nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	output, _, err := runner.SeekIsolatedBackgroundOutput(id, runID, 0)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
	}
	if snapshot.ExitCode == nil || *snapshot.ExitCode != 0 {
		t.Fatalf("ExitCode = %v, want 0; output = %q", snapshot.ExitCode, output)
	}
	if !strings.Contains(string(output), "large-code-done") {
		t.Errorf("output = %q, want to contain large-code-done", output)
	}
	if _, err := os.Stat(filepath.Join(ws, isolatedBackgroundRunDir, runID+".sh")); !os.IsNotExist(err) {
		t.Errorf("script file should be removed after the run, stat err = %v", err)
	}
}

func TestRunInIsolatedSessionBackground_RunsCodeVerbatim(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	for _, tc := range []struct {
		code string
		envs map[string]string
		want string
	}{
		{code: `printf 'a\\b\n'`, want: "a\\b\n"},
		{code: `printf %s "$F"`, envs: map[string]string{"F": "from-caller"}, want: "from-caller"},
	} {
		runID, _, err := runner.RunInIsolatedSessionBackground(id, tc.code, tc.envs)
		if err != nil {
			t.Fatalf("RunInIsolatedSessionBackground(%q): %v", tc.code, err)
		}
		waitForBackgroundRun(t, runner, id, runID)
		output, _, err := runner.SeekIsolatedBackgroundOutput(id, runID, 0)
		if err != nil {
			t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
		}
		if string(output) != tc.want {
			t.Errorf("code %q: output = %q, want %q", tc.code, output, tc.want)
		}
	}
}

func TestRunInIsolatedSessionBackground_ScriptWriteFailure(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	// Limit file sizes in the session shell, and ignore SIGXFSZ so that an
	// oversized write fails instead of killing the shell.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runner.RunInIsolatedSession(ctx, id, "ulimit -f 8; trap '' XFSZ", nil, nil); err != nil {
		t.Fatalf("limit file size: %v", err)
	}

	code := "echo truncated-prefix-ran\n#" + strings.Repeat("x", 150*1024) + "\necho done"
	runID, _, err := runner.RunInIsolatedSessionBackground(id, code, nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	snapshot := waitForBackgroundRun(t, runner, id, runID)
	output, _, err := runner.SeekIsolatedBackgroundOutput(id, runID, 0)
	if err != nil {
		t.Fatalf("SeekIsolatedBackgroundOutput: %v", err)
	}
	if snapshot.ExitCode == nil || *snapshot.ExitCode != 126 {
		t.Errorf("ExitCode = %v, want 126; output = %q", snapshot.ExitCode, output)
	}
	if strings.Contains(string(output), "truncated-prefix-ran") {
		t.Errorf("a truncated script ran: output = %q", output)
	}
}

func TestBackgroundRunCompletesAfterRunDirDeleted(t *testing.T) {
	runner := newTestRunner(t)
	ws := filepath.Join(t.TempDir(), "ws")
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: ws,
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}
	defer runner.DeleteIsolatedSession(id)

	// Replace the execd-managed run directory with a regular file while the
	// run is in flight, so the wrapper's completion-marker re-resolve falls
	// back to the workspace root (mkdir -p "$D" fails on the file).
	execdPath := shellescape(filepath.Join(ws, ".execd"))
	runID, _, err := runner.RunInIsolatedSessionBackground(
		id, "rm -rf "+execdPath+" && touch "+execdPath+" && echo gone", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	if snapshot.Running {
		t.Fatal("run should have finished")
	}
	if snapshot.ExitCode == nil || *snapshot.ExitCode != 0 {
		t.Errorf("ExitCode = %v, want 0", snapshot.ExitCode)
	}

	if _, err := os.Stat(filepath.Join(ws, runID+".code")); err != nil {
		t.Errorf("fallback exit-code file should exist, stat err = %v", err)
	}
}

func TestSeekIsolatedBackgroundOutput_RefusesSymlinkedLog(t *testing.T) {
	runner := newTestRunner(t)
	ws := filepath.Join(t.TempDir(), "ws")
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: ws,
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatalf("CreateIsolatedSession: %v", err)
	}
	defer runner.DeleteIsolatedSession(id)

	runID, _, err := runner.RunInIsolatedSessionBackground(id, "echo legit-output", nil)
	if err != nil {
		t.Fatalf("RunInIsolatedSessionBackground: %v", err)
	}
	waitForBackgroundRun(t, runner, id, runID)

	// Replace the run's log with a symlink to a host file that is NOT the log.
	secretPath := filepath.Join(t.TempDir(), "host-secret.txt")
	if err := os.WriteFile(secretPath, []byte("HOST-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(ws, isolatedBackgroundRunDir, runID+".log")
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretPath, logPath); err != nil {
		t.Fatal(err)
	}

	output, _, err := runner.SeekIsolatedBackgroundOutput(id, runID, 0)
	if err == nil {
		t.Fatalf("SeekIsolatedBackgroundOutput should refuse the symlink, got output %q", output)
	}
	if strings.Contains(string(output), "HOST-SECRET") {
		t.Fatal("host file content leaked through the symlinked log")
	}
}

func TestCapIsolatedRunLog_RefusesSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	target := filepath.Join(dir, "big-target.bin")
	if err := os.WriteFile(target, make([]byte, 32<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "linked.log")); err != nil {
		t.Fatal(err)
	}

	capIsolatedRunLog(root, "linked.log")

	st, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 32<<20 {
		t.Errorf("symlink target truncated to %d bytes, want untouched %d", st.Size(), 32<<20)
	}
}

func TestOpenIsolatedControlFile_RefusesFIFO(t *testing.T) {
	for name, flag := range map[string]int{"read": os.O_RDONLY, "write": os.O_WRONLY} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fifo := filepath.Join(dir, "run.log")
			require.NoError(t, unix.Mkfifo(fifo, 0o644))
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()

			done := make(chan error, 1)
			go func() {
				_, err := openIsolatedControlFile(root, "run.log", flag)
				done <- err
			}()
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("open blocked on the FIFO")
			}
		})
	}
}

func TestBackgroundRunCompletesAfterFIFOAtExitCodePath(t *testing.T) {
	runner := newTestRunner(t)
	id := newBackgroundTestSession(t, runner, "rw")
	defer runner.DeleteIsolatedSession(id)

	// $0 is the run's script, next to its exit-code file. The sleep spans at
	// least one poll of the watcher.
	runID, _, err := runner.RunInIsolatedSessionBackground(
		id, `mkfifo "${0%.sh}.code" && sleep 1 && rm "${0%.sh}.code"; exit 3`, nil)
	require.NoError(t, err)

	snapshot := waitForBackgroundRun(t, runner, id, runID)
	require.NotNil(t, snapshot.ExitCode)
	require.Equal(t, 3, *snapshot.ExitCode)
}
