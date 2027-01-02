// Copyright 2026 The OpenSandbox Authors

//go:build !windows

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
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
)

func newInterruptTestSession(t *testing.T) (*IsolatedRunner, string) {
	t.Helper()
	runner := newTestRunner(t)
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: t.TempDir(),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(id) })
	return runner, id
}

// runWithTimeout runs code in the session and returns its output lines.
func runWithTimeout(runner *IsolatedRunner, id string, timeout time.Duration, code string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var lines []string
	err := runner.RunInIsolatedSession(ctx, id, code, nil, func(line string) {
		lines = append(lines, line)
	})
	return lines, err
}

// TestRunInIsolatedSession_InterruptKeepsSessionAlive verifies that a
// cancelled run interrupts the command but leaves the session alive and
// usable for the next run.
func TestRunInIsolatedSession_InterruptKeepsSessionAlive(t *testing.T) {
	runner, id := newInterruptTestSession(t)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err := runner.RunInIsolatedSession(ctx, id, "sleep 30", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted run error = %v, want context.DeadlineExceeded", err)
	}

	s := runner.lookup(id)
	if s == nil {
		t.Fatal("session was removed after run cancellation")
	}
	if s.dead() {
		t.Fatal("session is dead after run cancellation")
	}

	// The same session must accept a follow-up run.
	var lines []string
	runCtx, runCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer runCancel()
	err = runner.RunInIsolatedSession(runCtx, id, "echo next", nil, func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("follow-up run: %v", err)
	}
	if len(lines) != 1 || lines[0] != "next" {
		t.Fatalf("follow-up output = %v, want [next]", lines)
	}
}

// startupIsolator runs script with sh in place of the session shell. The script
// gets the shell's path as $0.
type startupIsolator struct {
	isolation.LifecycleIsolator
	script string
}

func (i *startupIsolator) WrapWithLifecycle(
	cmd *exec.Cmd,
	opts isolation.WrapOptions,
) (isolation.WorkloadLifecycle, error) {
	cmd.Args = []string{cmd.Path, "-c", i.script, cmd.Path}
	return i.LifecycleIsolator.WrapWithLifecycle(cmd, opts)
}

// TestRunInIsolatedSession_InterruptBeforeFirstRunKeepsSessionAlive verifies
// that a new session survives a SIGINT its shell gets before the first run's
// script, as when that run is cancelled right after it starts, even if the
// shell was slow to start.
func TestRunInIsolatedSession_InterruptBeforeFirstRunKeepsSessionAlive(t *testing.T) {
	runner := newTestRunner(t)
	runner.isolator = &startupIsolator{
		LifecycleIsolator: runner.isolator.(isolation.LifecycleIsolator),
		script:            `sleep 0.5; exec "$0"`,
	}
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: t.TempDir(),
		WorkspaceMode: "rw",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(id) })

	if err := runner.lookup(id).interruptWorkloadIfRunning(); err != nil {
		t.Fatalf("interrupt: %v", err)
	}

	var lines []string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = runner.RunInIsolatedSession(ctx, id, "echo first", nil, func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if len(lines) != 1 || lines[0] != "first" {
		t.Fatalf("first run output = %v, want [first]", lines)
	}
}

// TestCreateIsolatedSession_ReportsOutputOfFailedStartup verifies that what
// bwrap or the shell printed while Create waited for the shell reaches the
// caller.
func TestCreateIsolatedSession_ReportsOutputOfFailedStartup(t *testing.T) {
	runner := newTestRunner(t)
	runner.isolator = &startupIsolator{
		LifecycleIsolator: runner.isolator.(isolation.LifecycleIsolator),
		script:            `echo "mount failed" >&2; exit 1`,
	}

	_, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath: t.TempDir(),
		WorkspaceMode: "rw",
	})
	if err == nil || !strings.Contains(err.Error(), "mount failed") {
		t.Fatalf("create error = %v, want the startup output", err)
	}
}

// TestIsolatedSessionStart_FailsOnceSessionEnds verifies that start does not
// wait for the shell when the session has already ended, even if a process
// still holds its output open.
func TestIsolatedSessionStart_FailsOnceSessionEnds(t *testing.T) {
	tests := []struct {
		name    string
		script  string
		onReady func(*lifecycleHarness)
		want    string
	}{
		{
			name:   "process exits",
			script: "sleep 5 & exit 1",
			want:   "bwrap process exited",
		},
		{
			name:   "lifecycle ends",
			script: "exec sleep 5",
			onReady: func(l *lifecycleHarness) {
				time.AfterFunc(100*time.Millisecond, func() { l.finish(nil) })
			},
			want: "lifecycle ended during startup",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lifecycle := newLifecycleHarness()
			if tt.onReady != nil {
				lifecycle.onReady = func() { tt.onReady(lifecycle) }
			}
			isolator := &lifecycleHarnessIsolator{
				lifecycle: lifecycle,
				configure: func(cmd *exec.Cmd) {
					cmd.Args = []string{cmd.Path, "-c", tt.script}
				},
			}
			s := newIsolatedSession("test", &IsolatedSessionOptions{}, isolator, nil)

			started := time.Now()
			err := s.start()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("start error = %v, want %q", err, tt.want)
			}
			if elapsed := time.Since(started); elapsed > 3*time.Second {
				t.Fatalf("start took %v", elapsed)
			}
		})
	}
}

func TestWaitForShell_StartupOutput(t *testing.T) {
	tests := []struct {
		name      string
		output    string
		wantReady bool
		wantTail  string
	}{
		{
			name:     "failed startup keeps the tail",
			output:   strings.Repeat("noise\n", startupStderrTailBytes) + "mount failed\n",
			wantTail: "mount failed\n",
		},
		{
			name:      "ready shell keeps nothing",
			output:    "warning\n" + shellReadyMarker + "\n",
			wantReady: true,
		},
		{
			// The é moves the first cut back a byte, so the second one lands
			// inside the marker.
			name: "marker split by a long line",
			output: strings.Repeat("x", maxScanLineBytes-1) + "é" +
				strings.Repeat("x", maxScanLineBytes-11) + shellReadyMarker + "\n",
			wantReady: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, shell, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdout.Close()
			go func() {
				_, _ = io.WriteString(shell, tt.output)
				_ = shell.Close()
			}()
			stdinR, stdinW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdinR.Close()
			defer stdinW.Close()

			s := &isolatedSession{stdin: stdinW, processWaited: make(chan struct{})}
			err = s.waitForShell(stdout, newLifecycleHarness())
			if ready := err == nil; ready != tt.wantReady {
				t.Fatalf("waitForShell error = %v, want ready = %v", err, tt.wantReady)
			}
			if tt.wantReady && s.startupOutput != nil {
				t.Fatalf("kept %d bytes of startup output, want none", len(s.startupOutput))
			}
			if len(s.startupOutput) > startupStderrTailBytes {
				t.Fatalf("kept %d bytes of startup output, want at most %d", len(s.startupOutput), startupStderrTailBytes)
			}
			if !strings.HasSuffix(string(s.startupOutput), tt.wantTail) {
				t.Fatalf("startup output = %q, want it to end with %q", s.startupOutput, tt.wantTail)
			}
		})
	}
}

// TestWaitForShell_ReportsTheExitABrokenPipeProves verifies that a shell which
// exited before its setup was written is reported like one whose output ends
// early. The exit may not be observed yet when the write fails, so start
// cannot swap the write error for the cause.
func TestWaitForShell_ReportsTheExitABrokenPipeProves(t *testing.T) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// The shell's end of the pipe is gone, so the script is never read.
	_ = stdinR.Close()
	defer stdinW.Close()
	// The output stays open, as it does while another process holds it.
	stdout, shell, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	defer shell.Close()

	s := &isolatedSession{stdin: stdinW, processWaited: make(chan struct{})}
	err = s.waitForShell(stdout, newLifecycleHarness())
	if err == nil || !strings.Contains(err.Error(), "bwrap process exited") {
		t.Fatalf("waitForShell error = %v, want the process exit", err)
	}
}

// TestRunInIsolatedSession_InterruptedRunEndsIdlePeriod verifies that a run
// counts as activity however it ends: a run cut short after the idle timeout
// must not leave the session to the next idle collection.
func TestRunInIsolatedSession_InterruptedRunEndsIdlePeriod(t *testing.T) {
	runner := newTestRunner(t)
	id, err := runner.CreateIsolatedSession(&IsolatedSessionOptions{
		WorkspacePath:      t.TempDir(),
		WorkspaceMode:      "rw",
		IdleTimeoutSeconds: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.DeleteIsolatedSession(id) })

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	err = runner.RunInIsolatedSession(ctx, id, "sleep 30", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted run error = %v, want context.DeadlineExceeded", err)
	}

	runner.CollectIdle()
	if runner.lookup(id) == nil {
		t.Fatal("idle GC removed the session right after an interrupted run")
	}
}

// TestRunInIsolatedSession_InterruptedRunDoesNotLeakIntoNext verifies that an
// interrupt aborts a subshell-wrapped (envs) script before its later lines
// run, without polluting the next run's output.
func TestRunInIsolatedSession_InterruptedRunDoesNotLeakIntoNext(t *testing.T) {
	runner, id := newInterruptTestSession(t)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err := runner.RunInIsolatedSession(
		ctx,
		id,
		"sleep 30\necho SHOULD_NOT_APPEAR",
		map[string]string{"RUN_ENVELOPE": "1"},
		nil,
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted run error = %v, want context.DeadlineExceeded", err)
	}

	var lines []string
	runCtx, runCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer runCancel()
	err = runner.RunInIsolatedSession(runCtx, id, "echo next", nil, func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("follow-up run: %v", err)
	}
	if len(lines) != 1 || lines[0] != "next" {
		t.Fatalf("follow-up output = %v, want exactly [next]", lines)
	}
}

// TestRunInIsolatedSession_InterruptStopsWholeScript verifies that an interrupt
// ends the script and not only the command it is running, and that the session
// then works as before, with its state.
func TestRunInIsolatedSession_InterruptStopsWholeScript(t *testing.T) {
	tests := []struct {
		name string
		code string
		// bashOnly marks code that a plain sh may not stop, or not parse.
		bashOnly bool
	}{
		{
			name: "later lines",
			code: "sleep 30\ntouch leaked",
		},
		{
			name: "loop",
			code: "while true; do sleep 0.1; done\ntouch leaked",
		},
		{
			name:     "rest of a function",
			code:     "work() { sleep 30; touch leaked; }\nwork\ntouch leaked",
			bashOnly: true,
		},
		{
			name:     "loop inside a function",
			code:     "work() { while true; do :; done; }\nwork\ntouch leaked",
			bashOnly: true,
		},
		{
			name:     "loop calling a function",
			code:     "work() { sleep 0.1; }\nwhile true; do work; done\ntouch leaked",
			bashOnly: true,
		},
		{
			name: "loops after a function",
			code: "work() { sleep 30; }\nwork\n" +
				"for i in 1 2; do touch leaked; done\n" +
				"for ((i = 0; i < 2; i++)); do touch leaked; done",
			bashOnly: true,
		},
		{
			name: "function that sets a variable later",
			code: "set -u\nwork() { sleep 30; local items=x; for i in $items; do touch leaked; done; }\n" +
				"work",
			bashOnly: true,
		},
		{
			name:     "function with an inherited RETURN trap",
			code:     "set -T\ntrap : RETURN\nwork() { sleep 30; touch leaked; }\nwork",
			bashOnly: true,
		},
	}

	originalEscalation := isolatedInterruptEscalationTimeout
	isolatedInterruptEscalationTimeout = 3 * time.Second
	t.Cleanup(func() { isolatedInterruptEscalationTimeout = originalEscalation })

	for _, shell := range []string{"bash", "sh"} {
		for _, tt := range tests {
			if shell == "sh" && tt.bashOnly {
				continue
			}
			t.Run(shell+"/"+tt.name, func(t *testing.T) {
				path := os.Getenv("PATH")
				if shell == "sh" {
					useShOnlyPath(t)
				} else if getShell() != bashShell {
					t.Skip("bash not found")
				}
				runner, id := newInterruptTestSession(t)
				dir := t.TempDir()

				setup := "export PATH=" + shellescape(path) + "\ncd " + shellescape(dir) + "\nSTATE=kept"
				if _, err := runWithTimeout(runner, id, 5*time.Second, setup); err != nil {
					t.Fatalf("setup run: %v", err)
				}
				lines, err := runWithTimeout(runner, id, 300*time.Millisecond, tt.code)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("interrupted run error = %v, want context.DeadlineExceeded", err)
				}
				if len(lines) > 0 {
					t.Errorf("the interrupt added output: %q", lines)
				}
				if _, err := os.Stat(filepath.Join(dir, "leaked")); err == nil {
					t.Error("the script kept running after the interrupt")
				}

				lines, err = runWithTimeout(runner, id, 5*time.Second,
					`next() { for i in 1 2; do echo "$STATE $i"; done; }`+"\nnext")
				if err != nil {
					t.Fatalf("follow-up run: %v", err)
				}
				if got, want := strings.Join(lines, ","), "kept 1,kept 2"; got != want {
					t.Fatalf("follow-up output = %q, want %q", got, want)
				}
			})
		}
	}
}

// TestRunInIsolatedSession_InterruptKeepsShellOptions verifies that ending a
// function leaves the options and the DEBUG trap of the session shell as they
// were.
func TestRunInIsolatedSession_InterruptKeepsShellOptions(t *testing.T) {
	if getShell() != bashShell {
		t.Skip("bash not found")
	}
	const show = `echo "$-"; shopt extdebug; trap -p DEBUG`

	for _, setup := range []string{"set +ET", "set -E", "set -T"} {
		t.Run(setup, func(t *testing.T) {
			runner, id := newInterruptTestSession(t)
			// shopt fails when the option is off, so the runs that show it do too.
			before, _ := runWithTimeout(runner, id, 5*time.Second, setup+"; "+show)
			_, err := runWithTimeout(runner, id, 300*time.Millisecond, "work() { sleep 30; }\nwork")
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("interrupted run error = %v, want context.DeadlineExceeded", err)
			}
			after, _ := runWithTimeout(runner, id, 5*time.Second, show)
			if len(before) != 2 || strings.Join(after, "\n") != strings.Join(before, "\n") {
				t.Fatalf("shell state after the interrupt = %q, want %q", after, before)
			}
		})
	}
}

// TestRunInIsolatedSession_ExpiredWhileQueuedDoesNotRun verifies that a run
// whose context ends while it waits behind another run returns without
// running its code.
func TestRunInIsolatedSession_ExpiredWhileQueuedDoesNotRun(t *testing.T) {
	runner, id := newInterruptTestSession(t)
	s := runner.lookup(id)

	// Holding runMu stands in for a long run ahead of the queued one.
	s.runMu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- runner.RunInIsolatedSession(ctx, id, "export QUEUED=ran", nil, nil)
	}()
	cancel()
	s.runMu.Unlock()

	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("queued run error = %v, want context.Canceled", err)
	}

	var lines []string
	runCtx, runCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer runCancel()
	err := runner.RunInIsolatedSession(runCtx, id, `echo "${QUEUED:-unset}"`, nil, func(line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatalf("follow-up run: %v", err)
	}
	if len(lines) != 1 || lines[0] != "unset" {
		t.Fatalf("follow-up output = %v, want [unset]: the queued run's code ran", lines)
	}
}

// TestRunInIsolatedSession_CancelledScriptTailDoesNotKillSession verifies
// that repeated SIGINTs drain a cancelled no-envs script tail without
// tripping the SIGKILL escalation, so the session survives follow-up runs.
func TestRunInIsolatedSession_CancelledScriptTailDoesNotKillSession(t *testing.T) {
	runner, id := newInterruptTestSession(t)

	originalEscalation := isolatedInterruptEscalationTimeout
	isolatedInterruptEscalationTimeout = 1500 * time.Millisecond
	t.Cleanup(func() { isolatedInterruptEscalationTimeout = originalEscalation })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := runner.RunInIsolatedSession(ctx, id, "sleep 30\nsleep 30", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted run error = %v, want context.DeadlineExceeded", err)
	}

	// Past the escalation deadline: a single-SIGINT watcher would have
	// SIGKILLed the session by now.
	time.Sleep(2 * time.Second)

	s := runner.lookup(id)
	if s == nil {
		t.Fatal("session was removed after cancelled-run tail drained")
	}
	if s.dead() {
		t.Fatal("session was killed after cancelled-run tail drained")
	}

	runCtx, runCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer runCancel()
	if err := runner.RunInIsolatedSession(runCtx, id, "echo next", nil, nil); err != nil {
		t.Fatalf("follow-up run: %v", err)
	}
}

// TestRunInIsolatedSession_EscalatesWhenInterruptIgnored verifies that a
// SIGINT-immune command cannot wedge the session forever: the watcher
// escalates to SIGKILL and the session reports dead.
func TestRunInIsolatedSession_EscalatesWhenInterruptIgnored(t *testing.T) {
	runner, id := newInterruptTestSession(t)

	originalEscalation := isolatedInterruptEscalationTimeout
	isolatedInterruptEscalationTimeout = 300 * time.Millisecond
	t.Cleanup(func() { isolatedInterruptEscalationTimeout = originalEscalation })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := runner.RunInIsolatedSession(ctx, id, "trap '' INT; sleep 30", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("escalated run error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("escalated run took %v; SIGINT-immune command was not killed", elapsed)
	}

	// SIGKILL reaps the session process; the registry entry only goes away
	// on explicit delete, so assert dead() instead.
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := runner.lookup(id)
		if s == nil {
			t.Fatal("session record should still exist until deletion")
		}
		if s.dead() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session should be dead after SIGKILL escalation")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := runner.RunInIsolatedSession(context.Background(), id, "echo hi", nil, nil); !errors.Is(err, ErrSessionNotActive) {
		t.Fatalf("run on escalated session error = %v, want ErrSessionNotActive", err)
	}
}
