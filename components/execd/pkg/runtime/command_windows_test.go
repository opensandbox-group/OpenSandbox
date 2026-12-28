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
// +build windows

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
)

// runWindowsShellCommand returns stdout as one string because the output tail
// emits a CR and the following LF as separate events.
func runWindowsShellCommand(t *testing.T, code string) (string, *execute.ErrorOutput) {
	t.Helper()

	c := NewController("", "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		stdout strings.Builder
		gotErr *execute.ErrorOutput
	)
	req := &ExecuteCodeRequest{
		Code:    code,
		Cwd:     t.TempDir(),
		Timeout: 10 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteInit:     func(string) {},
			OnExecuteStdout:   func(s string) { stdout.WriteString(s) },
			OnExecuteStderr:   func(string) {},
			OnExecuteError:    func(err *execute.ErrorOutput) { gotErr = err },
			OnExecuteComplete: func(time.Duration) {},
		},
	}
	require.NoError(t, c.runCommand(ctx, req))
	return stdout.String(), gotErr
}

func TestRunCommand_WindowsPassesQuotesToCmdUnchanged(t *testing.T) {
	stdout, gotErr := runWindowsShellCommand(t, `echo "hello world"`)

	require.Nil(t, gotErr)
	require.Equal(t, "\"hello world\"\r\n", stdout)
}

// TestRunCommand_WindowsBackgroundPassesQuotesToCmdUnchanged covers the API
// shape from issue #3143: {"command": "echo \"hi\"", "background": true}.
func TestRunCommand_WindowsBackgroundPassesQuotesToCmdUnchanged(t *testing.T) {
	c := NewController("", "")

	var session string
	req := &ExecuteCodeRequest{
		Language: BackgroundCommand,
		Code:     `echo "hi"`,
		Cwd:      t.TempDir(),
		Timeout:  10 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteInit:     func(s string) { session = s },
			OnExecuteStdout:   func(string) {},
			OnExecuteStderr:   func(string) {},
			OnExecuteError:    func(*execute.ErrorOutput) {},
			OnExecuteComplete: func(time.Duration) {},
		},
	}
	require.NoError(t, c.Execute(req))
	require.NotEmpty(t, session)

	require.Eventually(t, func() bool {
		status, err := c.GetCommandStatus(session)
		return err == nil && !status.Running
	}, 10*time.Second, 50*time.Millisecond)

	status, err := c.GetCommandStatus(session)
	require.NoError(t, err)
	require.NotNil(t, status.ExitCode)
	require.Equal(t, 0, *status.ExitCode)

	output, _, err := c.SeekBackgroundCommandOutput(session, 0)
	require.NoError(t, err)
	require.Equal(t, "\"hi\"\r\n", string(output))
}

func TestRunCommand_WindowsRunsQuotedExecutablePath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir with space")
	require.NoError(t, os.Mkdir(dir, 0o755))
	script := filepath.Join(dir, "hello.cmd")
	require.NoError(t, os.WriteFile(script, []byte("@echo quoted-ok %1\r\n"), 0o644))

	stdout, gotErr := runWindowsShellCommand(t, `"`+script+`" "arg one"`)

	require.Nil(t, gotErr)
	require.Equal(t, "quoted-ok \"arg one\"\r\n", stdout)
}

func TestRunCommand_WindowsRunsEveryLine(t *testing.T) {
	temp := filepath.Join(t.TempDir(), "temp dir & more")
	require.NoError(t, os.Mkdir(temp, 0o755))
	t.Setenv("TEMP", temp)
	t.Setenv("TMP", temp)

	for _, tc := range []struct {
		name   string
		code   string
		stdout string
		exit   string
	}{
		{name: "LF", code: "echo 1\necho 2", stdout: "1\r\n2\r\n"},
		{name: "CRLF", code: "echo 1\r\necho 2\r\n", stdout: "1\r\n2\r\n"},
		{name: "leading line break", code: "\necho 1\n", stdout: "1\r\n"},
		{name: "exit code of a later line", code: "echo 1\necho 2\nexit 5", stdout: "1\r\n2\r\n", exit: "5"},
		{name: "variable set on an earlier line", code: "set X=a\necho [%X%]", stdout: "[a]\r\n"},
		{name: "block and quotes", code: "if exist missing (\n  echo yes\n) else (\n  echo \"no\"\n)", stdout: "\"no\"\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, gotErr := runWindowsShellCommand(t, tc.code)

			require.Equal(t, tc.stdout, stdout)
			if tc.exit == "" {
				require.Nil(t, gotErr)
			} else {
				require.NotNil(t, gotErr)
				require.Equal(t, tc.exit, gotErr.EValue)
			}
			dir := NewController("", "").commandOutputDir()
			require.DirExists(t, dir)
			left, err := filepath.Glob(filepath.Join(dir, "*.cmd"))
			require.NoError(t, err)
			require.Empty(t, left)
		})
	}
}

// A non-ASCII batch file could run partly or as other text, so it must not
// start. A single line does not need a batch file and keeps working.
func TestRunCommand_WindowsRefusesNonASCIILines(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	stdout, gotErr := runWindowsShellCommand(t, "echo x> \""+marker+"\"\necho é")

	require.Empty(t, stdout)
	require.NotNil(t, gotErr)
	require.Contains(t, gotErr.EValue, "must be ASCII")
	require.NoFileExists(t, marker)

	_, gotErr = runWindowsShellCommand(t, "echo é\n")
	require.Nil(t, gotErr)
}

func TestRunCommand_WindowsBackgroundRunsEveryLine(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TEMP", temp)
	t.Setenv("TMP", temp)
	c := NewController("", "")

	var session string
	req := &ExecuteCodeRequest{
		Language: BackgroundCommand,
		Code:     "echo 1\nping -n 2 127.0.0.1 >nul\necho 2\nexit 5",
		Cwd:      t.TempDir(),
		Timeout:  10 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteInit:     func(s string) { session = s },
			OnExecuteStdout:   func(string) {},
			OnExecuteStderr:   func(string) {},
			OnExecuteError:    func(*execute.ErrorOutput) {},
			OnExecuteComplete: func(time.Duration) {},
		},
	}
	require.NoError(t, c.Execute(req))

	// The hourly sweep takes a script that a killed execd left behind, but not
	// the script of a running command.
	script := filepath.Join(c.commandOutputDir(), session+".cmd")
	require.FileExists(t, script)
	orphan := filepath.Join(c.commandOutputDir(), strings.Repeat("0", 32)+".cmd")
	require.NoError(t, os.WriteFile(orphan, nil, 0o600))
	c.cleanupOrphanedCommandOutputs(time.Now().Add(2 * commandOutputRetention))
	require.FileExists(t, script)
	require.NoFileExists(t, orphan)

	require.Eventually(t, func() bool {
		status, err := c.GetCommandStatus(session)
		return err == nil && !status.Running
	}, 10*time.Second, 50*time.Millisecond)

	status, err := c.GetCommandStatus(session)
	require.NoError(t, err)
	require.NotNil(t, status.ExitCode)
	require.Equal(t, 5, *status.ExitCode)

	output, _, err := c.SeekBackgroundCommandOutput(session, 0)
	require.NoError(t, err)
	require.Equal(t, "1\r\n2\r\n", string(output))
	require.NoFileExists(t, script)
}
