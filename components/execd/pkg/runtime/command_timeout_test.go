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
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/stretchr/testify/require"
)

func TestCommandTimeoutClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      string
		timeout   time.Duration
		errorName string
		exitCode  int
	}{
		{"deadline", "printf before; sleep 30", 100 * time.Millisecond, "CommandTimeout", -1},
		{"nonzero_exit", "printf before; exit 7", 5 * time.Second, "CommandExecError", 7},
		{"signal_exit", "printf before; kill -KILL $$", 5 * time.Second, "CommandExecError", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewController("", "")
			var got *execute.ErrorOutput
			var output, session string
			var complete bool
			req := &ExecuteCodeRequest{Language: Command, Code: tc.code, Timeout: tc.timeout}
			req.SetDefaultHooks()
			req.Hooks.OnExecuteInit = func(id string) { session = id }
			req.Hooks.OnExecuteStdout = func(s string) { output += s }
			req.Hooks.OnExecuteError = func(e *execute.ErrorOutput) { got = e }
			req.Hooks.OnExecuteComplete = func(time.Duration) { complete = true }
			require.NoError(t, c.Execute(req))
			require.NotNil(t, got)
			require.Equal(t, tc.errorName, got.EName)
			require.Equal(t, strconv.Itoa(tc.exitCode), got.EValue)
			require.NotNil(t, got.ExitCode)
			require.Equal(t, tc.exitCode, *got.ExitCode)
			wantError := "signal: killed"
			if tc.exitCode == 7 {
				wantError = "exit status 7"
			}
			if tc.errorName == "CommandTimeout" {
				wantError = "command timed out after 100ms: " + wantError
			}
			require.Equal(t, []string{wantError}, got.Traceback)
			require.Equal(t, "before", output)
			require.False(t, complete)
			status, err := c.GetCommandStatus(session)
			require.NoError(t, err)
			require.False(t, status.Running)
			require.Equal(t, wantError, status.Error)
			require.Equal(t, tc.exitCode, *status.ExitCode)
			require.NoFileExists(t, c.stdoutFileName(session))
			require.NoFileExists(t, c.stderrFileName(session))
		})
	}
}

// A background command killed at its deadline reports the timeout in its
// status, as a foreground one does.
func TestBackgroundCommandTimeoutClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      string
		timeout   time.Duration
		wantError string
	}{
		{"deadline", "sleep 30", 100 * time.Millisecond, "command timed out after 100ms: signal: killed"},
		{"signal_exit", "kill -KILL $$", 5 * time.Second, "signal: killed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewController("", "")
			var session string
			req := &ExecuteCodeRequest{Language: BackgroundCommand, Code: tc.code, Timeout: tc.timeout}
			req.SetDefaultHooks()
			req.Hooks.OnExecuteInit = func(id string) { session = id }
			require.NoError(t, c.Execute(req))

			var status *CommandStatus
			require.Eventually(t, func() bool {
				var err error
				status, err = c.GetCommandStatus(session)
				return err == nil && !status.Running
			}, 5*time.Second, 10*time.Millisecond)
			require.Equal(t, tc.wantError, status.Error)
			require.Equal(t, -1, *status.ExitCode)
		})
	}
}

func TestCommandCancellationIsNotTimeout(t *testing.T) {
	for _, action := range []string{"cancel", "external_kill", "interrupt"} {
		t.Run(action, func(t *testing.T) {
			c := NewController("", "")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var got *execute.ErrorOutput
			actionResult := make(chan error, 1)
			req := &ExecuteCodeRequest{Code: "sleep 30"}
			req.SetDefaultHooks()
			req.Hooks.OnExecuteError = func(e *execute.ErrorOutput) { got = e }
			req.Hooks.OnExecuteInit = func(id string) {
				switch action {
				case "cancel":
					cancel()
					actionResult <- nil
				case "external_kill":
					actionResult <- syscall.Kill(-c.commandSnapshot(id).pid, syscall.SIGKILL)
				case "interrupt":
					go func() { actionResult <- c.Interrupt(id) }()
				}
			}
			require.NoError(t, c.runCommand(ctx, req))
			require.NoError(t, <-actionResult)
			require.NotNil(t, got)
			require.Equal(t, "CommandExecError", got.EName)
			require.Equal(t, "-1", got.EValue)
		})
	}
}

func TestCommandOutputDrainDoesNotChangeExitClassification(t *testing.T) {
	c := NewController("", "")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var got *execute.ErrorOutput
	req := &ExecuteCodeRequest{Code: "printf before; exit 7"}
	req.SetDefaultHooks()
	req.Hooks.OnExecuteStdout = func(string) { <-ctx.Done() }
	req.Hooks.OnExecuteError = func(e *execute.ErrorOutput) { got = e }
	require.NoError(t, c.runCommand(ctx, req))
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.NotNil(t, got)
	require.Equal(t, "CommandExecError", got.EName)
	require.Equal(t, "7", got.EValue)
}

func TestCommandDelayedInitPreservesExitClassification(t *testing.T) {
	testCommandDelayedInit(t, func(pid int) bool {
		// Observe exit without reaping the process owned by runCommand.
		status, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			exitErr, ok := err.(*exec.ExitError)
			return ok && exitErr.ExitCode() == 1
		}
		return strings.HasPrefix(strings.TrimSpace(string(status)), "Z")
	})
}

func testCommandDelayedInit(t *testing.T, exited func(int) bool) {
	t.Helper()
	for _, tc := range []struct {
		name      string
		code      string
		kill      bool
		errorName string
		exitCode  int
	}{
		{"nonzero_exit", "exit 7", false, "CommandExecError", 7},
		{"external_kill", "sleep 30", true, "CommandExecError", -1},
		{"deadline", "sleep 30", false, "CommandTimeout", -1},
		{"success", "exit 0", false, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewController("", "")
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var got *execute.ErrorOutput
			var events []string
			req := &ExecuteCodeRequest{Code: tc.code}
			req.SetDefaultHooks()
			req.Hooks.OnExecuteInit = func(id string) {
				pid := c.commandSnapshot(id).pid
				if tc.kill {
					require.NoError(t, syscall.Kill(-pid, syscall.SIGKILL))
				}
				if tc.name != "deadline" {
					require.Eventually(t, func() bool { return exited(pid) }, 500*time.Millisecond, 10*time.Millisecond)
					require.NoError(t, ctx.Err(), "process must exit before its deadline")
				}
				<-ctx.Done()
				events = append(events, "init")
			}
			req.Hooks.OnExecuteError = func(e *execute.ErrorOutput) {
				got = e
				events = append(events, "error")
			}
			req.Hooks.OnExecuteComplete = func(time.Duration) { events = append(events, "complete") }
			require.NoError(t, c.runCommand(ctx, req))
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			if tc.errorName == "" {
				require.Nil(t, got)
				require.Equal(t, []string{"init", "complete"}, events)
			} else {
				require.Equal(t, []string{"init", "error"}, events)
				require.NotNil(t, got)
				require.Equal(t, tc.errorName, got.EName)
				require.Equal(t, strconv.Itoa(tc.exitCode), got.EValue)
				require.NotNil(t, got.ExitCode)
				require.Equal(t, tc.exitCode, *got.ExitCode)
				require.NotEmpty(t, got.Traceback)
			}
		})
	}
}

func TestExecuteFollowsCallerContext(t *testing.T) {
	for _, tc := range []struct {
		language Language
		finishes bool
	}{
		// A foreground command stops with its caller, such as a request
		// whose client has disconnected.
		{Command, false},
		// A background command outlives the request that started it.
		{BackgroundCommand, true},
	} {
		t.Run(string(tc.language), func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "finished")
			c := NewController("", "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := &ExecuteCodeRequest{Language: tc.language, Code: "sleep 0.5; touch " + marker}
			req.SetDefaultHooks()
			req.Hooks.OnExecuteInit = func(string) {
				if tc.language == Command {
					cancel()
				}
			}
			require.NoError(t, c.ExecuteContext(ctx, req))
			cancel()

			if tc.finishes {
				require.Eventually(t, func() bool {
					_, err := os.Stat(marker)
					return err == nil
				}, 5*time.Second, 50*time.Millisecond)
				return
			}
			time.Sleep(time.Second)
			require.NoFileExists(t, marker)
		})
	}
}
