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
// +build !windows

package runtime

import (
	"context"
	"fmt"
	"math/rand/v2"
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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/alibaba/opensandbox/internal/safego"
)

func TestBashSession_NonZeroExitEmitsError(t *testing.T) {
	requireBash(t)

	c := NewController("", "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		sessionID  string
		stdoutLine string
		errCh      = make(chan *execute.ErrorOutput, 1)
		completeCh = make(chan struct{}, 1)
	)

	req := &ExecuteCodeRequest{
		Language: Bash,
		Code:     `echo "before"; exit 7`,
		Cwd:      t.TempDir(),
		Timeout:  5 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteInit:   func(s string) { sessionID = s },
			OnExecuteStdout: func(s string) { stdoutLine = s },
			OnExecuteError:  func(err *execute.ErrorOutput) { errCh <- err },
			OnExecuteComplete: func(_ time.Duration) {
				completeCh <- struct{}{}
			},
		},
	}

	session, err := c.createBashSession(&CreateContextRequest{})
	assert.NoError(t, err)
	req.Context = session
	require.NoError(t, c.runBashSession(ctx, req))

	var gotErr *execute.ErrorOutput
	select {
	case gotErr = <-errCh:
	case <-time.After(2 * time.Second):
		require.Fail(t, "expected error hook to be called")
	}
	require.NotNil(t, gotErr, "expected non-nil error output")
	require.Equal(t, "CommandExecError", gotErr.EName)
	require.Equal(t, "7", gotErr.EValue)
	require.NotNil(t, gotErr.ExitCode, "expected exit_code for a command that ran")
	require.Equal(t, 7, *gotErr.ExitCode)
	require.NotEmpty(t, sessionID, "expected session id to be set")
	require.Equal(t, "before\n", stdoutLine)

	select {
	case <-completeCh:
		require.Fail(t, "did not expect completion hook on non-zero exit")
	default:
	}
}

func TestBashSession_RemovesScriptFile(t *testing.T) {
	requireBash(t)
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	for _, code := range []string{"exit 0", "exit 3"} {
		var stdoutLines []string
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			// List the script first to prove it was created under tmpDir.
			Code:    `ls "` + tmpDir + `"; ` + code,
			Timeout: 3 * time.Second,
			Hooks: ExecuteResultHook{
				OnExecuteStdout: func(line string) { stdoutLines = append(stdoutLines, line) },
			},
		}))
		require.True(t, slices.ContainsFunc(stdoutLines, func(line string) bool {
			return strings.HasPrefix(line, "execd_bash_")
		}), "script file was not created under TMPDIR: %v", stdoutLines)

		leftover, err := filepath.Glob(filepath.Join(tmpDir, "execd_bash_*.sh"))
		require.NoError(t, err)
		require.Empty(t, leftover, "script file left behind after %q", code)
	}
}

func TestBashSession_FallsBackToSh(t *testing.T) {
	useShOnlyPath(t)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    "export FALLBACK_VALUE='hello world'",
		Timeout: 3 * time.Second,
	}))

	var stdoutLines []string
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `printf '%s\n' "$FALLBACK_VALUE"`,
		Timeout: 3 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(line string) { stdoutLines = append(stdoutLines, line) },
		},
	}))
	require.Contains(t, stdoutLines, "hello world\n")
}

// Round-trip a value containing a single quote under sh to guard against
// silent corruption on bash-less images (dash / BusyBox ash).
func TestBashSession_FallsBackToSh_PersistsSingleQuotedValue(t *testing.T) {
	useShOnlyPath(t)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	const want = "it's fine"
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    fmt.Sprintf(`export QUOTED_VALUE=%s`, shellEscape(want)),
		Timeout: 3 * time.Second,
	}))

	var stdoutLines []string
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `printf '%s\n' "$QUOTED_VALUE"`,
		Timeout: 3 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(line string) { stdoutLines = append(stdoutLines, line) },
		},
	}))
	require.Contains(t, stdoutLines, want+"\n")
}

func TestParseExportLine_BashAndShFormats(t *testing.T) {
	tests := []struct {
		name      string
		line      string
		wantName  string
		wantValue string
		wantOK    bool
	}{
		{name: "bash", line: `declare -x FOO="hello world"`, wantName: "FOO", wantValue: "hello world", wantOK: true},
		{name: "sh", line: `export FOO='hello world'`, wantName: "FOO", wantValue: "hello world", wantOK: true},
		{name: "sh escaped quote bash style", line: `export FOO='it'\''s'`, wantName: "FOO", wantValue: "it's", wantOK: true},
		// dash / BusyBox ash write embedded quotes as a "'" segment concatenated
		// with '...' segments. The result does not always start or end with a
		// single quote when the value itself starts or ends with a quote.
		{name: "sh embedded quote dash style", line: `export FOO='it'"'"'s'`, wantName: "FOO", wantValue: "it's", wantOK: true},
		{name: "sh multiple embedded quotes dash style", line: `export FOO='a'"'"'b'"'"'c'`, wantName: "FOO", wantValue: "a'b'c", wantOK: true},
		{name: "sh trailing quote dash style", line: `export FOO='trailing'"'"`, wantName: "FOO", wantValue: "trailing'", wantOK: true},
		{name: "sh leading quote dash style", line: `export FOO=''"'"'leading'`, wantName: "FOO", wantValue: "'leading", wantOK: true},
		{name: "sh both-side quotes dash style", line: `export FOO=''"'"'both'"'"`, wantName: "FOO", wantValue: "'both'", wantOK: true},
		{name: "sh lone quote dash style", line: `export FOO=''"'"`, wantName: "FOO", wantValue: "'", wantOK: true},
		{name: "empty", line: `export FOO=""`, wantName: "FOO", wantValue: "", wantOK: true},
		{name: "lone quote", line: `export FOO='`, wantName: "FOO", wantValue: "'", wantOK: true},
		// bash writes values holding control characters in ANSI-C quoting.
		{name: "bash ansi-c newline", line: `declare -x FOO=$'line1\nline2'`, wantName: "FOO", wantValue: "line1\nline2", wantOK: true},
		{name: "bash ansi-c escapes", line: `declare -x FOO=$'a\tb\rc\001d\\e\'f\E'`, wantName: "FOO", wantValue: "a\tb\rc\x01d\\e'f\x1b", wantOK: true},
		{name: "bash ansi-c trailing newline", line: `declare -x FOO=$'end\n'`, wantName: "FOO", wantValue: "end\n", wantOK: true},
		{name: "bash ansi-c octal and raw utf-8", line: `declare -x FOO=$'\377\0010\101é'`, wantName: "FOO", wantValue: "\xff\x010Aé", wantOK: true},
		{name: "bash ansi-c unknown escape kept", line: `declare -x FOO=$'\q'`, wantName: "FOO", wantValue: `\q`, wantOK: true},
		{name: "bash ansi-c unterminated", line: `declare -x FOO=$'abc`, wantName: "FOO", wantValue: "$'abc", wantOK: true},
		{name: "dollar outside ansi-c", line: `export FOO='$'"'"'x'`, wantName: "FOO", wantValue: "$'x", wantOK: true},
		// bash 3.2 prints bytes that are not UTF-8 raw inside double quotes.
		{name: "bash 3.2 invalid utf-8", line: "declare -x FOO=\"\xff\xfe\\\\\"", wantName: "FOO", wantValue: "\xff\xfe\\", wantOK: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotName, gotValue, gotOK := parseExportLine(tt.line)
			require.Equal(t, tt.wantOK, gotOK)
			require.Equal(t, tt.wantName, gotName)
			require.Equal(t, tt.wantValue, gotValue)
		})
	}
}

// dashExportEscape mimics dash / BusyBox ash export -p output, splitting the
// value into '...' segments interleaved with "..."-quoted runs of literal
// single quotes. Notably this does NOT wrap the entire value in a single pair
// of quotes, so the resulting string may start or end with a character other
// than "'". Runs of consecutive quotes are grouped into one "..." segment,
// matching dash's actual output (verified against /bin/dash 0.5.x).
func dashExportEscape(v string) string {
	if v == "" {
		return `''`
	}
	var b strings.Builder
	b.WriteByte('\'')
	inSingle := true
	i := 0
	for i < len(v) {
		if v[i] == '\'' {
			if inSingle {
				b.WriteByte('\'')
				inSingle = false
			}
			b.WriteByte('"')
			for i < len(v) && v[i] == '\'' {
				b.WriteByte('\'')
				i++
			}
			b.WriteByte('"')
			continue
		}
		if !inSingle {
			b.WriteByte('\'')
			inSingle = true
		}
		b.WriteByte(v[i])
		i++
	}
	if inSingle {
		b.WriteByte('\'')
	}
	return b.String()
}

func TestParseExportLine_DashFormatRoundTrip(t *testing.T) {
	values := []string{
		"",
		"plain",
		"it's",
		"'leading",
		"trailing'",
		"'both'",
		"'",
		"''",
		"'''",
		"a'b'c",
		`with "double" and 'single'`,
	}
	for _, v := range values {
		t.Run(fmt.Sprintf("%q", v), func(t *testing.T) {
			line := "export FOO=" + dashExportEscape(v)
			name, got, ok := parseExportLine(line)
			require.True(t, ok, "line %q rejected", line)
			require.Equal(t, "FOO", name)
			require.Equal(t, v, got, "line %q", line)
		})
	}
}

// dash and BusyBox ash print a value holding a newline verbatim, so its
// record spans several export -p lines; bash 3.2 does the same inside double
// quotes.
func TestParseExportDump_MultilineValues(t *testing.T) {
	values := []string{
		"line1\nline2",
		"end\n",
		"\n",
		"\n\nmiddle\n\n",
		"a\r\nb",
		"it's\n'quoted'\n",
		"x'\nexport INJECTED=1\n'",
		"x\ndeclare -x INJECTED=1",
	}
	for _, v := range values {
		t.Run(fmt.Sprintf("%q", v), func(t *testing.T) {
			for _, record := range []string{
				"export FOO=" + dashExportEscape(v),
				`declare -x FOO="` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(v) + `"`,
			} {
				dump := "export BEFORE='b'\n" + record + "\nexport AFTER='a'"
				env := parseExportDump(strings.Split(dump, "\n"))
				require.Equal(t, map[string]string{"BEFORE": "b", "FOO": v, "AFTER": "a"}, env, "dump %q", dump)
			}
		})
	}

	// A quote that never closes is not a shell's output; read the lines one
	// by one as before rather than swallowing the rest of the dump.
	env := parseExportDump([]string{"export A='a", "b'", "export FOO='open", "export BAR=bar", "export BAZ=baz"})
	require.Equal(t, map[string]string{"A": "a\nb", "FOO": "'open", "BAR": "bar", "BAZ": "baz"}, env)

	// bash 3.2 prints other attributes too, e.g. readonly as declare -rx. Such a
	// record is not restored, but its lines must not be read as other records.
	env = parseExportDump([]string{"export BEFORE='b'", `declare -rx RO="x`, `export INJECTED=1\"y"`, `declare -x AFTER="a"`})
	require.Equal(t, map[string]string{"BEFORE": "b", "AFTER": "a"}, env)

	// A line that is not a record (a background job's output) stands alone,
	// even with an unbalanced quote.
	env = parseExportDump([]string{"export A='a'", "it's a log line", "export B='b'", "export C='multi", "line'"})
	require.Equal(t, map[string]string{"A": "a", "B": "b", "C": "multi\nline"}, env)
}

// shellEscape → parseExportLine must round-trip so env persistence survives
// the sh fallback path (dash / BusyBox ash echo shellEscape's output verbatim).
func TestShellEscapeParseExportLine_RoundTrip(t *testing.T) {
	values := []string{
		"",
		"plain",
		"hello world",
		"it's",
		"'leading",
		"trailing'",
		"'both'",
		"'",
		"''",
		"a'b'c",
		`double"quote`,
		`mix "and" 'match'`,
		"multi\nline",
		"tab\there",
		`with\backslash`,
		// One-escape values that also read as a Go rune literal once quoted.
		`\t`,
		`\n`,
		`\\`,
		`\x41`,
		`\u00e9`,
	}

	for _, v := range values {
		t.Run(fmt.Sprintf("%q", v), func(t *testing.T) {
			line := "export FOO=" + shellEscape(v)
			name, got, ok := parseExportLine(line)
			require.True(t, ok, "line %q rejected", line)
			require.Equal(t, "FOO", name)
			require.Equal(t, v, got, "line %q", line)
		})
	}
}

func TestBashSession_envAndExitCode(t *testing.T) {
	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })

	require.NoError(t, session.start())

	var (
		initCalls     int
		completeCalls int
		stdoutLines   []string
	)

	hooks := ExecuteResultHook{
		OnExecuteInit: func(ctx string) {
			require.Equal(t, session.config.Session, ctx, "unexpected session in OnExecuteInit")
			initCalls++
		},
		OnExecuteStdout: func(text string) {
			t.Log(text)
			stdoutLines = append(stdoutLines, text)
		},
		OnExecuteComplete: func(_ time.Duration) {
			completeCalls++
		},
	}

	request := &ExecuteCodeRequest{
		Code:    "export FOO=hello",
		Hooks:   hooks,
		Timeout: 3 * time.Second,
	}
	require.NoError(t, session.run(context.Background(), request))
	exportStdoutCount := len(stdoutLines)

	request = &ExecuteCodeRequest{
		Code:    "echo $FOO",
		Hooks:   hooks,
		Timeout: 3 * time.Second,
	}
	require.NoError(t, session.run(context.Background(), request))
	echoLines := stdoutLines[exportStdoutCount:]
	foundHello := false
	for _, line := range echoLines {
		if strings.TrimSpace(line) == "hello" {
			foundHello = true
			break
		}
	}
	require.True(t, foundHello, "expected echo $FOO to output 'hello', got %v", echoLines)

	request = &ExecuteCodeRequest{
		Code:    "false; echo EXIT:$?",
		Hooks:   hooks,
		Timeout: 3 * time.Second,
	}
	prevCount := len(stdoutLines)
	require.NoError(t, session.run(context.Background(), request))
	exitLines := stdoutLines[prevCount:]
	foundExit := false
	for _, line := range exitLines {
		if strings.Contains(line, "EXIT:1") {
			foundExit = true
			break
		}
	}
	require.True(t, foundExit, "expected exit code output 'EXIT:1', got %v", exitLines)
	require.Equal(t, 3, initCalls, "OnExecuteInit expected 3 calls")
	require.Equal(t, 3, completeCalls, "OnExecuteComplete expected 3 calls")
}

func TestBashSession_envLargeOutputChained(t *testing.T) {
	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })

	require.NoError(t, session.start())

	var (
		initCalls     int
		completeCalls int
		stdoutLines   []string
	)

	hooks := ExecuteResultHook{
		OnExecuteInit: func(ctx string) {
			require.Equal(t, session.config.Session, ctx, "unexpected session in OnExecuteInit")
			initCalls++
		},
		OnExecuteStdout: func(text string) {
			t.Log(text)
			stdoutLines = append(stdoutLines, text)
		},
		OnExecuteComplete: func(_ time.Duration) {
			completeCalls++
		},
	}

	runAndCollect := func(cmd string) []string {
		start := len(stdoutLines)
		request := &ExecuteCodeRequest{
			Code:    cmd,
			Hooks:   hooks,
			Timeout: 10 * time.Second,
		}
		require.NoError(t, session.run(context.Background(), request))
		return append([]string(nil), stdoutLines[start:]...)
	}

	lines1 := runAndCollect("export FOO=hello1; for i in $(seq 1 60); do echo A${i}:$FOO; done")
	require.GreaterOrEqual(t, len(lines1), 60, "expected >=60 lines for cmd1")
	require.True(t, containsLine(lines1, "A1:hello1") && containsLine(lines1, "A60:hello1"), "env not reflected in cmd1 output, got %v", lines1[:3])

	lines2 := runAndCollect("export FOO=${FOO}_next; export BAR=bar1; for i in $(seq 1 60); do echo B${i}:$FOO:$BAR; done")
	require.GreaterOrEqual(t, len(lines2), 60, "expected >=60 lines for cmd2")
	require.True(t, containsLine(lines2, "B1:hello1_next:bar1") && containsLine(lines2, "B60:hello1_next:bar1"), "env not propagated to cmd2 output, sample %v", lines2[:3])

	lines3 := runAndCollect("export BAR=${BAR}_last; for i in $(seq 1 60); do echo C${i}:$FOO:$BAR; done; echo FINAL_FOO=$FOO; echo FINAL_BAR=$BAR")
	require.GreaterOrEqual(t, len(lines3), 62, "expected >=62 lines for cmd3") // 60 lines + 2 finals
	require.True(t, containsLine(lines3, "C1:hello1_next:bar1_last") && containsLine(lines3, "C60:hello1_next:bar1_last"), "env not propagated to cmd3 output, sample %v", lines3[:3])
	require.True(t, containsLine(lines3, "FINAL_FOO=hello1_next") && containsLine(lines3, "FINAL_BAR=bar1_last"), "final env lines missing, got %v", lines3[len(lines3)-5:])
	require.Equal(t, 3, initCalls, "OnExecuteInit expected 3 calls")
	require.Equal(t, 3, completeCalls, "OnExecuteComplete expected 3 calls")
}

func TestBashSession_cwdPersistsWithoutOverride(t *testing.T) {
	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })

	require.NoError(t, session.start())

	targetDir := t.TempDir()
	var stdoutLines []string
	hooks := ExecuteResultHook{
		OnExecuteStdout: func(line string) {
			stdoutLines = append(stdoutLines, line)
		},
	}

	runAndCollect := func(req *ExecuteCodeRequest) []string {
		start := len(stdoutLines)
		require.NoError(t, session.run(context.Background(), req))
		return append([]string(nil), stdoutLines[start:]...)
	}

	firstRunLines := runAndCollect(&ExecuteCodeRequest{
		Code:    fmt.Sprintf("cd %s\npwd", targetDir),
		Hooks:   hooks,
		Timeout: 3 * time.Second,
	})
	require.True(t, containsLine(firstRunLines, targetDir), "expected cd to update cwd to %q, got %v", targetDir, firstRunLines)

	secondRunLines := runAndCollect(&ExecuteCodeRequest{
		Code:    "pwd",
		Hooks:   hooks,
		Timeout: 3 * time.Second,
	})
	require.True(t, containsLine(secondRunLines, targetDir), "expected subsequent run to inherit cwd %q, got %v", targetDir, secondRunLines)

	session.mu.Lock()
	finalCwd := session.cwd
	session.mu.Unlock()
	require.Equal(t, targetDir, finalCwd, "expected session cwd to stay at %q", targetDir)
}

// When the session's directory is gone, the run fails instead of running the
// command in execd's own working directory.
func TestBashSession_runFailsWhenCwdIsGone(t *testing.T) {
	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	execdDir := t.TempDir()
	t.Chdir(execdDir)
	sessionDir := filepath.Join(t.TempDir(), "work")
	require.NoError(t, os.Mkdir(sessionDir, 0o755))
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    "cd " + sessionDir,
		Timeout: 3 * time.Second,
	}))
	require.NoError(t, os.Remove(sessionDir))

	var exitCode *int
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    "touch ran-here",
		Timeout: 3 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteError: func(err *execute.ErrorOutput) { exitCode = err.ExitCode },
		},
	}))

	require.NotNil(t, exitCode, "the run should fail")
	require.NotZero(t, *exitCode)
	require.NoFileExists(t, filepath.Join(execdDir, "ran-here"))

	// A run that names a directory moves the session on.
	newDir := t.TempDir()
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    "touch ran-here",
		Cwd:     newDir,
		Timeout: 3 * time.Second,
	}))
	require.FileExists(t, filepath.Join(newDir, "ran-here"))
	session.mu.Lock()
	defer session.mu.Unlock()
	require.Equal(t, newDir, session.cwd)
}

// A set -x or set -v left on by the user traces the wrapper's lines into the
// output; the trace must not be read as the env dump, pwd or exit code.
func TestBashSession_tracingKeepsProtocol(t *testing.T) {
	for _, opt := range []string{"-x", "-v"} {
		t.Run(opt, func(t *testing.T) {
			session := newBashSession("", nil)
			t.Cleanup(func() { _ = session.close() })
			require.NoError(t, session.start())

			dir := t.TempDir()
			var stdout []string
			var exitCode *int
			require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
				Code:    "set " + opt + "\ncd " + dir + "\nexport FOO=traced\nfalse",
				Timeout: 3 * time.Second,
				Hooks: ExecuteResultHook{
					OnExecuteStdout: func(text string) { stdout = append(stdout, text) },
					OnExecuteError:  func(err *execute.ErrorOutput) { exitCode = err.ExitCode },
				},
			}))

			require.NotNil(t, exitCode)
			require.Equal(t, 1, *exitCode)
			for _, line := range stdout {
				require.NotContains(t, line, envDumpStartMarker)
				require.NotContains(t, line, envDumpEndMarker)
				require.NotContains(t, line, pwdMarkerPrefix)
			}
			session.mu.Lock()
			defer session.mu.Unlock()
			require.Equal(t, dir, session.cwd)
			require.Equal(t, "traced", session.env["FOO"])
		})
	}
}

func TestBashSession_requestCwdOverridesAfterCd(t *testing.T) {
	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })

	require.NoError(t, session.start())

	initialDir := t.TempDir()
	overrideDir := t.TempDir()

	var stdoutLines []string
	hooks := ExecuteResultHook{
		OnExecuteStdout: func(line string) {
			stdoutLines = append(stdoutLines, line)
		},
	}

	runAndCollect := func(req *ExecuteCodeRequest) []string {
		start := len(stdoutLines)
		require.NoError(t, session.run(context.Background(), req))
		return append([]string(nil), stdoutLines[start:]...)
	}

	firstRunLines := runAndCollect(&ExecuteCodeRequest{
		Code:    fmt.Sprintf("cd %s\npwd", initialDir),
		Hooks:   hooks,
		Timeout: 3 * time.Second,
	})
	require.True(t, containsLine(firstRunLines, initialDir), "expected cd to update cwd to %q, got %v", initialDir, firstRunLines)

	secondRunLines := runAndCollect(&ExecuteCodeRequest{
		Code:    "pwd",
		Cwd:     overrideDir,
		Hooks:   hooks,
		Timeout: 3 * time.Second,
	})
	require.True(t, containsLine(secondRunLines, overrideDir), "expected command to run in override cwd %q, got %v", overrideDir, secondRunLines)

	session.mu.Lock()
	finalCwd := session.cwd
	session.mu.Unlock()
	require.Equal(t, overrideDir, finalCwd, "expected session cwd updated to override dir %q", overrideDir)
}

func TestBashSession_envDumpNotLeakedWhenNoTrailingNewline(t *testing.T) {
	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })

	require.NoError(t, session.start())

	var stdoutLines []string
	hooks := ExecuteResultHook{
		OnExecuteStdout: func(line string) {
			stdoutLines = append(stdoutLines, line)
		},
	}

	request := &ExecuteCodeRequest{
		Code:    `set +x; printf '{"foo":1}'`,
		Hooks:   hooks,
		Timeout: 3 * time.Second,
	}
	require.NoError(t, session.run(context.Background(), request))

	require.Len(t, stdoutLines, 1, "expected exactly one stdout line")
	require.Equal(t, `{"foo":1}`, strings.TrimSpace(stdoutLines[0]))
	for _, line := range stdoutLines {
		require.NotContains(t, line, envDumpStartMarker, "env dump leaked into stdout: %v", stdoutLines)
		require.NotContains(t, line, "declare -x", "env dump leaked into stdout: %v", stdoutLines)
	}
}

func TestBashSession_envDumpNotLeakedWhenNoOutput(t *testing.T) {
	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })

	require.NoError(t, session.start())

	var stdoutLines []string
	hooks := ExecuteResultHook{
		OnExecuteStdout: func(line string) {
			stdoutLines = append(stdoutLines, line)
		},
	}

	request := &ExecuteCodeRequest{
		Code:    `set +x; true`,
		Hooks:   hooks,
		Timeout: 3 * time.Second,
	}
	require.NoError(t, session.run(context.Background(), request))

	require.LessOrEqual(t, len(stdoutLines), 1, "expected at most one stdout line, got %v", stdoutLines)
	if len(stdoutLines) == 1 {
		require.Empty(t, strings.TrimSpace(stdoutLines[0]), "expected empty stdout")
	}
	for _, line := range stdoutLines {
		require.NotContains(t, line, envDumpStartMarker, "env dump leaked into stdout: %v", stdoutLines)
		require.NotContains(t, line, "declare -x", "env dump leaked into stdout: %v", stdoutLines)
	}
}

func TestBashSession_heredoc(t *testing.T) {
	controller := NewController("", "")

	sessionID, err := controller.CreateBashSession(&CreateContextRequest{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = controller.DeleteBashSession(sessionID) })

	var stdoutLines []string
	hooks := ExecuteResultHook{
		OnExecuteStdout: func(line string) {
			stdoutLines = append(stdoutLines, line)
		},
	}

	script := `set -x
cat > /tmp/repro_script.sh <<'SHEOF'
#!/usr/bin/env sh
echo "hello heredoc"
SHEOF

chmod +x /tmp/repro_script.sh
/tmp/repro_script.sh
echo "after heredoc"
`

	ctx := context.Background()
	require.NoError(t, controller.RunInBashSession(ctx, &ExecuteCodeRequest{
		Context:  sessionID,
		Language: Bash,
		Timeout:  10 * time.Second,
		Code:     script,
		Hooks:    hooks,
	}))

	require.NoError(t, controller.RunInBashSession(ctx, &ExecuteCodeRequest{
		Context:  sessionID,
		Language: Bash,
		Timeout:  5 * time.Second,
		Code:     "echo 'second command works'",
		Hooks:    hooks,
	}))

	joined := strings.Join(stdoutLines, "\n")
	require.Contains(t, joined, "hello heredoc", "heredoc script output missing: %v", stdoutLines)
	require.Contains(t, joined, "after heredoc", "command after heredoc missing: %v", stdoutLines)
	require.Contains(t, joined, "second command works", "session unusable after heredoc: %v", stdoutLines)
}

func TestBashSession_execReplacesShell(t *testing.T) {
	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })

	require.NoError(t, session.start())

	var stdoutLines []string
	hooks := ExecuteResultHook{
		OnExecuteStdout: func(line string) {
			stdoutLines = append(stdoutLines, line)
		},
	}

	script := `
cat > /tmp/exec_child.sh <<'EOF'
echo "child says hi"
EOF
chmod +x /tmp/exec_child.sh
exec /tmp/exec_child.sh
`

	request := &ExecuteCodeRequest{
		Code:    script,
		Hooks:   hooks,
		Timeout: 5 * time.Second,
	}
	require.NoError(t, session.run(context.Background(), request), "expected exec to complete without killing the session")
	require.True(t, containsLine(stdoutLines, "child says hi"), "expected child output, got %v", stdoutLines)

	// Subsequent run should still work because we restart the shell per run.
	request = &ExecuteCodeRequest{
		Code:    "echo still-alive",
		Hooks:   hooks,
		Timeout: 2 * time.Second,
	}
	stdoutLines = nil
	require.NoError(t, session.run(context.Background(), request), "expected run to succeed after exec replaced the shell")
	require.True(t, containsLine(stdoutLines, "still-alive"), "expected follow-up output, got %v", stdoutLines)
}

func TestBashSession_complexExec(t *testing.T) {
	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })

	require.NoError(t, session.start())

	var stdoutLines []string
	hooks := ExecuteResultHook{
		OnExecuteStdout: func(line string) {
			stdoutLines = append(stdoutLines, line)
		},
	}

	script := `
LOG_FILE=$(mktemp)
export LOG_FILE
exec 3>&1 4>&2
exec > >(tee "$LOG_FILE") 2>&1
tee_pid=$!

set -x
echo "from-complex-exec"
exec 1>&3 2>&4 # step record
# Drain the process substitution before the session captures its environment.
wait "$tee_pid"
echo "after-restore"
`

	request := &ExecuteCodeRequest{
		Code:    script,
		Hooks:   hooks,
		Timeout: 5 * time.Second,
	}
	require.NoError(t, session.run(context.Background(), request), "expected complex exec to finish")
	require.True(t, containsLine(stdoutLines, "from-complex-exec") && containsLine(stdoutLines, "after-restore"), "expected exec outputs, got %v", stdoutLines)

	request = &ExecuteCodeRequest{
		Code:    "echo still-alive",
		Hooks:   hooks,
		Timeout: 2 * time.Second,
	}
	stdoutLines = nil
	require.NoError(t, session.run(context.Background(), request), "expected run to succeed after complex exec")
	require.True(t, containsLine(stdoutLines, "still-alive"), "expected follow-up output, got %v", stdoutLines)
}

func containsLine(lines []string, target string) bool {
	for _, l := range lines {
		if strings.TrimSpace(l) == target {
			return true
		}
	}
	return false
}

func TestBashSession_CloseKillsRunningProcess(t *testing.T) {
	requireBash(t)

	session := newBashSession("", nil)
	require.NoError(t, session.start())

	runDone := make(chan error, 1)
	req := &ExecuteCodeRequest{
		Code:    "sleep 30",
		Timeout: 60 * time.Second,
		Hooks:   ExecuteResultHook{},
	}
	safego.Go(func() {
		runDone <- session.run(context.Background(), req)
	})

	// Give the child process time to start.
	time.Sleep(200 * time.Millisecond)

	// Close should kill the process group; run() should return soon (it may return nil
	// because the code path treats non-zero exit as success after calling OnExecuteError).
	require.NoError(t, session.close())

	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		require.Fail(t, "run did not return within 3s after close (process was not killed)")
	}
}

func TestBashSession_CloseKillsEveryOverlappingRun(t *testing.T) {
	requireBash(t)

	// startLongRun starts `sleep 30` and waits until the run's shell is
	// executing it, so the run is registered before the test acts.
	startLongRun := func(t *testing.T, session *bashSession, name string) <-chan error {
		t.Helper()
		ready := filepath.Join(t.TempDir(), name)
		done := make(chan error, 1)
		req := &ExecuteCodeRequest{Code: "touch " + ready + "; sleep 30", Timeout: 60 * time.Second, Hooks: ExecuteResultHook{}}
		safego.Go(func() { done <- session.run(context.Background(), req) })
		require.Eventually(t, func() bool {
			_, err := os.Stat(ready)
			return err == nil
		}, 5*time.Second, 10*time.Millisecond, "%s did not start", name)
		return done
	}
	requireReturns := func(t *testing.T, done <-chan error, name string) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			require.Fail(t, name+" did not return within 3s after close (process was not killed)")
		}
	}
	newSession := func(t *testing.T) *bashSession {
		session := newBashSession("", nil)
		require.NoError(t, session.start())
		t.Cleanup(func() { _ = session.close() })
		return session
	}

	t.Run("two runs still active", func(t *testing.T) {
		session := newSession(t)
		first := startLongRun(t, session, "first")
		second := startLongRun(t, session, "second")

		require.NoError(t, session.close())

		requireReturns(t, first, "first run")
		requireReturns(t, second, "second run")
	})

	t.Run("a shorter run already finished", func(t *testing.T) {
		session := newSession(t)
		long := startLongRun(t, session, "long")
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{Code: "true", Timeout: 10 * time.Second, Hooks: ExecuteResultHook{}}))

		require.NoError(t, session.close())

		requireReturns(t, long, "long run")
	})
}

func TestBashSession_DeleteBashSessionKillsRunningProcess(t *testing.T) {
	requireBash(t)

	c := NewController("", "")
	sessionID, err := c.CreateBashSession(&CreateContextRequest{})
	require.NoError(t, err)

	runDone := make(chan error, 1)
	req := &ExecuteCodeRequest{
		Language: Bash,
		Context:  sessionID,
		Code:     "sleep 30",
		Timeout:  60 * time.Second,
		Hooks:    ExecuteResultHook{},
	}
	safego.Go(func() {
		runDone <- c.RunInBashSession(context.Background(), req)
	})

	time.Sleep(200 * time.Millisecond)

	require.NoError(t, c.DeleteBashSession(sessionID))

	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		require.Fail(t, "RunInBashSession did not return within 3s after DeleteBashSession")
	}

	err = c.DeleteBashSession(sessionID)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrContextNotFound)
}

func TestBashSession_TimeoutWithDetachedChild(t *testing.T) {
	requireBash(t)
	requireSetsid(t)

	pidFile := filepath.Join(t.TempDir(), "escaped.pid")
	shellPidFile := filepath.Join(t.TempDir(), "shell.pid")
	workDir := t.TempDir()
	otherDir := t.TempDir()
	session := newBashSession("", map[string]string{
		"ESCAPED_PID_FILE": pidFile,
		"SHELL_PID_FILE":   shellPidFile,
	})
	t.Cleanup(func() { _ = session.close() })
	t.Cleanup(func() { killPIDFromFile(pidFile) })
	require.NoError(t, session.start())

	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    "cd " + shellEscape(workDir) + "\nexport KEEP_ME=kept",
		Timeout: 5 * time.Second,
	}))

	start := time.Now()
	err := session.run(context.Background(), &ExecuteCodeRequest{
		Code: `echo $$ > "$SHELL_PID_FILE"
cd ` + shellEscape(otherDir) + `
export KEEP_ME=mutated
setsid sh -c 'echo $$ > "$ESCAPED_PID_FILE"; exec sleep 30' &`,
		Timeout: 300 * time.Millisecond,
	})
	elapsed := time.Since(start)
	require.ErrorContains(t, err, "timeout after")
	require.Less(t, elapsed, 2*time.Second, "timed-out run hung on the detached child holding stdout")
	waitForPIDFile(t, pidFile, time.Second)
	shellPID := waitForPIDFile(t, shellPidFile, time.Second)
	requireLinuxProcessReaped(t, shellPID)

	session.mu.Lock()
	gotEnv := session.env["KEEP_ME"]
	gotCwd := session.cwd
	session.mu.Unlock()
	require.Equal(t, "kept", gotEnv)
	require.Equal(t, workDir, gotCwd)

	var stdoutLines []string
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `printf '%s\n' "$KEEP_ME"; pwd`,
		Timeout: 5 * time.Second,
		Hooks:   ExecuteResultHook{OnExecuteStdout: func(line string) { stdoutLines = append(stdoutLines, line) }},
	}))
	require.Contains(t, stdoutLines, "kept\n")
	require.Contains(t, stdoutLines, workDir+"\n")
}

func TestBashSession_InterruptWithDetachedChild(t *testing.T) {
	requireBash(t)
	requireSetsid(t)

	pidFile := filepath.Join(t.TempDir(), "escaped.pid")
	workDir := t.TempDir()
	otherDir := t.TempDir()
	session := newBashSession("", map[string]string{"ESCAPED_PID_FILE": pidFile})
	t.Cleanup(func() { _ = session.close() })
	t.Cleanup(func() { killPIDFromFile(pidFile) })
	require.NoError(t, session.start())

	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    "cd " + shellEscape(workDir) + "\nexport KEEP_ME=kept",
		Timeout: 5 * time.Second,
	}))

	runDone := make(chan error, 1)
	safego.Go(func() {
		runDone <- session.run(context.Background(), &ExecuteCodeRequest{
			Code: `cd ` + shellEscape(otherDir) + `
export KEEP_ME=mutated
setsid sh -c 'echo $$ > "$ESCAPED_PID_FILE"; exec sleep 30' &`,
			Timeout: 60 * time.Second,
		})
	})
	waitForPIDFile(t, pidFile, 3*time.Second)
	require.Eventually(t, func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return len(session.activeRuns) > 0
	}, 3*time.Second, 10*time.Millisecond)

	start := time.Now()
	session.interrupt()
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		require.Fail(t, "interrupted run did not return within 2s")
	}
	require.Less(t, time.Since(start), 2*time.Second, "interrupted run hung on the detached child holding stdout")

	session.mu.Lock()
	gotEnv := session.env["KEEP_ME"]
	gotCwd := session.cwd
	session.mu.Unlock()
	require.Equal(t, "kept", gotEnv)
	require.Equal(t, workDir, gotCwd)

	var stdoutLines []string
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `printf '%s\n' "$KEEP_ME"; pwd`,
		Timeout: 5 * time.Second,
		Hooks:   ExecuteResultHook{OnExecuteStdout: func(line string) { stdoutLines = append(stdoutLines, line) }},
	}))
	require.Contains(t, stdoutLines, "kept\n")
	require.Contains(t, stdoutLines, workDir+"\n")
}

func TestBashSession_DeleteWithDetachedChild(t *testing.T) {
	requireBash(t)
	requireSetsid(t)

	pidFile := filepath.Join(t.TempDir(), "escaped.pid")
	t.Setenv("BASH_SESSION_ESCAPED_PID_FILE", pidFile)
	t.Cleanup(func() { killPIDFromFile(pidFile) })

	c := NewController("", "")
	sessionID, err := c.CreateBashSession(&CreateContextRequest{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.DeleteBashSession(sessionID) })

	runDone := make(chan error, 1)
	req := &ExecuteCodeRequest{
		Language: Bash,
		Context:  sessionID,
		Code:     `setsid sh -c 'echo $$ > "$BASH_SESSION_ESCAPED_PID_FILE"; exec sleep 30' &`,
		Timeout:  60 * time.Second,
	}
	safego.Go(func() { runDone <- c.RunInBashSession(context.Background(), req) })

	waitForPIDFile(t, pidFile, 3*time.Second)
	start := time.Now()
	require.NoError(t, c.DeleteBashSession(sessionID))
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		require.Fail(t, "RunInBashSession did not return within 2s after DeleteBashSession")
	}
	require.Less(t, time.Since(start), 2*time.Second, "close hung on the detached child holding stdout")
}

// Interrupting a session stops its running command and keeps the session,
// as an isolated session does; DELETE /session is what ends it.
func TestBashSession_InterruptKeepsSession(t *testing.T) {
	requireBash(t)

	c := NewController("", "")
	sessionID, err := c.CreateBashSession(&CreateContextRequest{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.DeleteBashSession(sessionID) })
	run := func(code string, hooks ExecuteResultHook) error {
		return c.RunInBashSession(context.Background(), &ExecuteCodeRequest{
			Language: Bash,
			Context:  sessionID,
			Code:     code,
			Timeout:  60 * time.Second,
			Hooks:    hooks,
		})
	}
	require.NoError(t, run("export FOO=kept", ExecuteResultHook{}))

	runDone := make(chan error, 1)
	safego.Go(func() { runDone <- run("sleep 30", ExecuteResultHook{}) })
	session := c.getBashSession(sessionID)
	require.Eventually(t, func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return len(session.activeRuns) > 0
	}, 3*time.Second, 10*time.Millisecond)

	require.NoError(t, c.Interrupt(sessionID))
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		require.Fail(t, "the interrupted run did not return within 3s")
	}

	var stdout []string
	require.NoError(t, run("echo $FOO", ExecuteResultHook{
		OnExecuteStdout: func(text string) { stdout = append(stdout, text) },
	}))
	require.Equal(t, []string{"kept\n"}, stdout)
}

// An interrupt that lands after the run reported init but before its process
// is tracked still stops that run.
func TestBashSession_InterruptStopsRunStillStarting(t *testing.T) {
	session := newBashSession("", nil)
	require.NoError(t, session.start())
	t.Cleanup(func() { _ = session.close() })

	start := time.Now()
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    "sleep 30",
		Timeout: 60 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteInit: func(string) { session.interrupt() },
		},
	}))
	require.Less(t, time.Since(start), 10*time.Second, "the interrupted run kept running")
}

// A run killed partway through the wrapper's environment dump leaves the
// session environment as it was.
func TestBashSession_IncompleteEnvDumpKeepsEnv(t *testing.T) {
	requireBash(t)

	session := newBashSession("", nil)
	require.NoError(t, session.start())
	t.Cleanup(func() { _ = session.close() })
	run := func(code string, hooks ExecuteResultHook) {
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code: code, Timeout: 3 * time.Second, Hooks: hooks,
		}))
	}

	run("export FOO=kept", ExecuteResultHook{})
	// The markers carry a per-run nonce, so the cut has to come from the
	// wrapper's own dump: replace the export -p it runs with one that prints a
	// single record, holding a newline and a control character, and kills the
	// shell before the end marker.
	run(`export FOO=changed ONLY=$'partial\n\002value'
export() { builtin export -p | grep -F ONLY=; kill -KILL $$; }`, ExecuteResultHook{})

	var stdout []string
	run(`echo "$FOO|${ONLY-unset}"`, ExecuteResultHook{
		OnExecuteStdout: func(text string) { stdout = append(stdout, text) },
	})
	require.Equal(t, []string{"kept|unset\n"}, stdout)
}

// An interrupt keeps env values that hold newlines and control characters,
// and later runs still restore them byte for byte.
func TestBashSession_InterruptKeepsEnvWithControlCharacters(t *testing.T) {
	requireBash(t)

	session := newBashSession("", nil)
	require.NoError(t, session.start())
	t.Cleanup(func() { _ = session.close() })
	const value = "line1\nline2\ttab\r\x02\x1b[0m end"
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `export CTRL=$'line1\nline2\ttab\r\002\033[0m end'`,
		Timeout: 3 * time.Second,
	}))

	runDone := make(chan error, 1)
	safego.Go(func() {
		runDone <- session.run(context.Background(), &ExecuteCodeRequest{Code: "sleep 30", Timeout: 60 * time.Second})
	})
	require.Eventually(t, func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return len(session.activeRuns) > 0
	}, 3*time.Second, 10*time.Millisecond)
	session.interrupt()
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		require.Fail(t, "the interrupted run did not return within 3s")
	}

	for range 2 {
		var stdout strings.Builder
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    `printf '%s' "$CTRL"`,
			Timeout: 3 * time.Second,
			Hooks: ExecuteResultHook{
				OnExecuteStdout: func(text string) { stdout.WriteString(text) },
			},
		}))
		require.Equal(t, value, stdout.String())
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	require.Equal(t, value, session.env["CTRL"])
}

func TestBashSession_CloseWithNoActiveRun(t *testing.T) {
	session := newBashSession("", nil)
	require.NoError(t, session.start())

	done := make(chan struct{}, 1)
	safego.Go(func() {
		_ = session.close()
		done <- struct{}{}
	})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.Fail(t, "close() did not return within 2s when no run was active")
	}
}

func TestKillProcessGroupOnDoneStopWaitsForCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	release := make(chan struct{})
	released := false
	releaseCancel := func() {
		if !released {
			released = true
			close(release)
		}
	}
	defer releaseCancel()

	stop := killProcessGroupOnDone(ctx, func() {
		close(entered)
		<-release
	})
	cancel()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		require.Fail(t, "cancel callback was not invoked")
	}

	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		require.Fail(t, "stop returned while the cancel callback was still running")
	case <-time.After(100 * time.Millisecond):
	}

	releaseCancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		require.Fail(t, "stop did not return after the cancel callback completed")
	}

	again := make(chan struct{})
	go func() {
		stop()
		close(again)
	}()
	select {
	case <-again:
	case <-time.After(2 * time.Second):
		require.Fail(t, "second stop call blocked")
	}
}

func TestKillProcessGroupOnDoneStopPreventsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	stop := killProcessGroupOnDone(ctx, func() { calls.Add(1) })
	stop()
	stop()
	cancel()
	time.Sleep(50 * time.Millisecond)
	require.Zero(t, calls.Load(), "cancel callback ran after stop")
}

func TestManagedProcessCancelAfterWaitDoesNotInvokeCallback(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mp, err := launchManaged(cmd)
	require.NoError(t, err)
	require.NoError(t, mp.Wait())
	require.Equal(t, 0, mp.ExitCode())

	var invoked atomic.Bool
	mp.Cancel(func() { invoked.Store(true) })
	require.False(t, invoked.Load(), "Cancel invoked its callback after the process was reaped")
}

func TestManagedProcessCancelAfterWaitConcurrent(t *testing.T) {
	for i := 0; i < 50; i++ {
		cmd := exec.Command("sh", "-c", "exit 0")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		mp, err := launchManaged(cmd)
		require.NoError(t, err)

		var waitReturned atomic.Bool
		var callbackAfterWait atomic.Bool
		waitDone := make(chan error, 1)
		go func() {
			err := mp.Wait()
			waitReturned.Store(true)
			waitDone <- err
		}()

		cancelDone := make(chan struct{})
		go func() {
			defer close(cancelDone)
			mp.Cancel(func() {
				if waitReturned.Load() {
					callbackAfterWait.Store(true)
				}
			})
		}()

		require.NoError(t, <-waitDone)
		<-cancelDone
		require.False(t, callbackAfterWait.Load(), "iteration %d: Cancel invoked its callback after Wait returned", i)

		var late atomic.Bool
		mp.Cancel(func() { late.Store(true) })
		require.False(t, late.Load(), "iteration %d: late Cancel invoked its callback after reap", i)
	}
}

func TestBashSessionConcurrentRunInterruptClose(t *testing.T) {
	requireBash(t)

	for iter := 0; iter < 3; iter++ {
		session := newBashSession("", nil)
		require.NoError(t, session.start())

		var wg sync.WaitGroup
		for worker := 0; worker < 4; worker++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for j := 0; j < 3; j++ {
					_ = session.run(context.Background(), &ExecuteCodeRequest{
						Code:    fmt.Sprintf("echo run-%d-%d; sleep 0.02", worker, j),
						Timeout: 2 * time.Second,
						Hooks:   ExecuteResultHook{OnExecuteStdout: func(string) {}},
					})
				}
			}(worker)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 8; j++ {
				session.interrupt()
				time.Sleep(5 * time.Millisecond)
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(15 * time.Millisecond)
			_ = session.close()
		}()

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			require.Fail(t, "concurrent run/interrupt/close deadlocked")
		}
		_ = session.close()
	}
}

func writeExecdEnvsFile(t *testing.T, lines ...string) string {
	t.Helper()
	envFile := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(envFile, []byte(strings.Join(lines, "\n")), 0o644))
	t.Setenv("EXECD_ENVS", envFile)
	return envFile
}

func TestBashSession_ExecdEnvsFileAppliedToSession(t *testing.T) {
	requireBash(t)

	writeExecdEnvsFile(t, "SESSION_FOO=bar")

	c := NewController("", "")
	sessionID, err := c.CreateBashSession(&CreateContextRequest{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.DeleteBashSession(sessionID) })

	var stdoutLines []string
	require.NoError(t, c.RunInBashSession(context.Background(), &ExecuteCodeRequest{
		Language: Bash,
		Context:  sessionID,
		Code:     `printf '%s\n' "$SESSION_FOO"`,
		Timeout:  5 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(line string) { stdoutLines = append(stdoutLines, line) },
		},
	}))
	require.Contains(t, stdoutLines, "bar\n")
}

func TestBashSession_ExecdEnvsFileExpandsSessionCwd(t *testing.T) {
	requireBash(t)

	workspace := t.TempDir()
	writeExecdEnvsFile(t, "SESSION_WORKSPACE="+workspace)

	c := NewController("", "")
	sessionID, err := c.CreateBashSession(&CreateContextRequest{Cwd: "$SESSION_WORKSPACE"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.DeleteBashSession(sessionID) })

	var stdoutLines []string
	require.NoError(t, c.RunInBashSession(context.Background(), &ExecuteCodeRequest{
		Language: Bash,
		Context:  sessionID,
		Code:     `pwd`,
		Timeout:  5 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(line string) { stdoutLines = append(stdoutLines, line) },
		},
	}))
	require.Contains(t, stdoutLines, workspace+"\n")
}

// Session stdout events must carry their original line endings so that
// concatenating event text per run reconstructs the exact output bytes,
// matching the foreground command stream contract. Unterminated output ends
// without a terminator, and the wrapper's protocol lines never leak into it.
func TestBashSession_PreservesLineEndings(t *testing.T) {
	requireBash(t)

	tests := []struct {
		name string
		code string
		want []string
	}{
		{
			name: "plain lines",
			code: `echo hi`,
			want: []string{"hi\n"},
		},
		{
			name: "blank lines",
			code: `printf 'a\n\nb\n'`,
			want: []string{"a\n", "\n", "b\n"},
		},
		{
			name: "carriage returns",
			code: `printf 'x\r\ny\rz\n'`,
			want: []string{"x\r", "\n", "y\r", "z\n"},
		},
		{
			name: "unterminated output",
			code: `printf 'partial'`,
			want: []string{"partial"},
		},
		{
			name: "unterminated output ending before carriage return",
			code: `printf 'a\rb'`,
			want: []string{"a\r", "b"},
		},
		{
			name: "bare blank line",
			code: `echo`,
			want: []string{"\n"},
		},
		{
			name: "no output",
			code: `true`,
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			session := newBashSession("", nil)
			t.Cleanup(func() { _ = session.close() })
			require.NoError(t, session.start())

			var got []string
			require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
				Code:    tt.code,
				Timeout: 5 * time.Second,
				Hooks: ExecuteResultHook{
					OnExecuteStdout: func(fragment string) { got = append(got, fragment) },
				},
			}))

			require.Equal(t, tt.want, got)
			for _, fragment := range got {
				require.NotContains(t, fragment, envDumpStartMarker)
				require.NotContains(t, fragment, exitMarkerPrefix)
				require.NotContains(t, fragment, pwdMarkerPrefix)
				require.NotContains(t, fragment, "declare -x")
			}
		})
	}
}

// A blank line must be delivered immediately, not held back until the next
// fragment or process exit.
func TestBashSession_FlushesBlankLineImmediately(t *testing.T) {
	requireBash(t)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	var blankAt time.Duration
	gotBlank := false
	start := time.Now()
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `echo; sleep 2`,
		Timeout: 10 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(fragment string) {
				if fragment == "\n" && !gotBlank {
					gotBlank = true
					blankAt = time.Since(start)
				}
			},
		},
	}))

	require.True(t, gotBlank, "blank line event was never delivered")
	require.Less(t, blankAt, 1500*time.Millisecond, "blank line was held back until the run finished")
}

// Output without any line ending must fail the run at the fragment cap
// instead of buffering without limit, mirroring the former 16 MiB scanner cap.
// A line longer than maxScanLineBytes arrives in pieces, and the output after
// it is still read: a reader that stopped would leave the command blocked on a
// full pipe until the run timed out.
func TestBashSession_LineLongerThanMaxScanLine(t *testing.T) {
	requireBash(t)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	const longLineBytes = maxScanLineBytes + 4*1024*1024
	var stdout strings.Builder
	start := time.Now()
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    fmt.Sprintf(`head -c %d /dev/zero | tr '\0' 'x'; echo; seq 1 100000`, longLineBytes),
		Timeout: 30 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(fragment string) { stdout.WriteString(fragment) },
		},
	}))
	require.Less(t, time.Since(start), 20*time.Second)

	var want strings.Builder
	want.WriteString(strings.Repeat("x", longLineBytes) + "\n")
	for i := 1; i <= 100000; i++ {
		fmt.Fprintf(&want, "%d\n", i)
	}
	require.True(t, stdout.String() == want.String(), "stdout has %d bytes, want %d", stdout.Len(), want.Len())
}

// Output without a trailing newline puts the env-dump marker on the same line.
// With this length the piece boundary falls inside the marker, which must
// still be recognized so the env dump is not sent as output.
func TestBashSession_EnvDumpMarkerSplitByLongLine(t *testing.T) {
	requireBash(t)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	const outputBytes = maxScanLineBytes - 5
	var stdout strings.Builder
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    fmt.Sprintf(`export SPLIT_MARKER_VAR=kept; head -c %d /dev/zero | tr '\0' 'x'`, outputBytes),
		Timeout: 30 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(fragment string) { stdout.WriteString(fragment) },
		},
	}))
	require.True(t, stdout.String() == strings.Repeat("x", outputBytes), "stdout has %d bytes, want %d", stdout.Len(), outputBytes)

	var got strings.Builder
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `printf '%s' "$SPLIT_MARKER_VAR"`,
		Timeout: 5 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(fragment string) { got.WriteString(fragment) },
		},
	}))
	require.Equal(t, "kept", got.String())
}

// Env values may carry a literal CR byte (dash quotes export -p values
// verbatim); the record must survive session persistence byte-exact.
func TestBashSession_EnvValueWithCRPersists(t *testing.T) {
	requireBash(t)
	useShOnlyPath(t)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `export CR_VALUE="$(printf 'a\rb')"`,
		Timeout: 5 * time.Second,
	}))

	var got []string
	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `printf '%s' "$CR_VALUE"`,
		Timeout: 5 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteStdout: func(fragment string) { got = append(got, fragment) },
		},
	}))
	require.Equal(t, []string{"a\r", "b"}, got, "CR inside the persisted env value was lost")
}

// On the sh fallback (dash, BusyBox ash) a multi-line value spans several
// export -p lines; it must still reach the next run byte-exact, even when one
// of its lines looks like a line the wrapper prints, and the variables after
// it in the dump must survive too.
func TestBashSession_MultilineEnvValuePersistsOnShFallback(t *testing.T) {
	useShOnlyPath(t)

	values := []string{
		"-----BEGIN KEY-----\nAAAA\n-----END KEY-----\nexport INJECTED=1\n",
		"x\n__ENV_DUMP_END__\ny",
		"x\n__PWD__:/etc\ny",
		"x\n__EXIT_CODE__:7\ny",
		"x__ENV_DUMP_START__\ny",
	}
	for _, value := range values {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			session := newBashSession("", nil)
			t.Cleanup(func() { _ = session.close() })
			require.NoError(t, session.start())

			var stdout strings.Builder
			require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
				Code:    fmt.Sprintf(`ML_VALUE=%s; export ML_VALUE; export ZZ_AFTER=kept`, shellEscape(value)),
				Timeout: 5 * time.Second,
				Hooks: ExecuteResultHook{
					OnExecuteStdout: func(fragment string) { stdout.WriteString(fragment) },
				},
			}))
			require.Empty(t, stdout.String(), "env dump leaked into stdout")

			var got strings.Builder
			require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
				Code:    `printf '%s|%s|%s' "$ML_VALUE" "${ZZ_AFTER-unset}" "${INJECTED-unset}"`,
				Timeout: 5 * time.Second,
				Hooks: ExecuteResultHook{
					OnExecuteStdout: func(fragment string) { got.WriteString(fragment) },
				},
			}))
			require.Equal(t, value+"|kept|unset", got.String())
		})
	}
}

// forEachSessionShell runs fn on the bash path and on the sh fallback.
func forEachSessionShell(t *testing.T, fn func(t *testing.T)) {
	t.Run("bash", func(t *testing.T) {
		requireBash(t)
		fn(t)
	})
	t.Run("sh", func(t *testing.T) {
		useShOnlyPath(t)
		fn(t)
	})
}

// User output is passed through byte-exact even when it holds text that looks
// like the wrapper's protocol lines; only this run's markers are protocol.
func TestBashSession_MarkerLikeOutputIsForwarded(t *testing.T) {
	forEachSessionShell(t, func(t *testing.T) {
		dir := t.TempDir()
		session := newBashSession(dir, nil)
		t.Cleanup(func() { _ = session.close() })
		require.NoError(t, session.start())

		const output = "__PWD__:/etc\n__EXIT_CODE__:7\nx__ENV_DUMP_START__\nexport INJECTED=1\n__ENV_DUMP_END__\n__ENV_DUMP_START__\n"
		var (
			stdout   strings.Builder
			complete bool
		)
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    fmt.Sprintf(`printf '%%s' %s`, shellEscape(output)),
			Timeout: 5 * time.Second,
			Hooks: ExecuteResultHook{
				OnExecuteStdout:   func(fragment string) { stdout.WriteString(fragment) },
				OnExecuteError:    func(err *execute.ErrorOutput) { t.Errorf("unexpected error %+v", err) },
				OnExecuteComplete: func(time.Duration) { complete = true },
			},
		}))
		require.Equal(t, output, stdout.String())
		require.True(t, complete)

		var got strings.Builder
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    `printf '%s|%s' "$(pwd)" "${INJECTED-unset}"`,
			Timeout: 5 * time.Second,
			Hooks: ExecuteResultHook{
				OnExecuteStdout: func(fragment string) { got.WriteString(fragment) },
			},
		}))
		wantDir, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		gotDir, _, _ := strings.Cut(got.String(), "|")
		gotDir, err = filepath.EvalSymlinks(gotDir)
		require.NoError(t, err)
		require.Equal(t, wantDir, gotDir)
		require.True(t, strings.HasSuffix(got.String(), "|unset"), "got %q", got.String())
	})
}

// A working directory whose name holds a newline (including trailing newlines)
// or CR is printed over several lines; the next run must still start in it
// byte-exact, even if the user unsets or overwrites PWD.
func TestBashSession_CwdWithNewlinePersists(t *testing.T) {
	tests := []struct {
		name      string
		dirName   string
		extraCode string
	}{
		{name: "middle newline and CR", dirName: "a\nb\rc"},
		{name: "trailing newline", dirName: "work\n"},
		{name: "multiple trailing newlines", dirName: "work\n\n"},
		{name: "trailing newline with unset PWD", dirName: "work\n", extraCode: "\nunset PWD"},
		{name: "trailing newline with overwritten PWD", dirName: "work\n", extraCode: "\nPWD=/nonexistent"},
	}

	forEachSessionShell(t, func(t *testing.T) {
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), tt.dirName)
				require.NoError(t, os.Mkdir(dir, 0o755))
				session := newBashSession("", nil)
				t.Cleanup(func() { _ = session.close() })
				require.NoError(t, session.start())

				var stdout strings.Builder
				require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
					Code:    "cd " + shellEscape(dir) + tt.extraCode,
					Timeout: 5 * time.Second,
					Hooks: ExecuteResultHook{
						OnExecuteStdout: func(fragment string) { stdout.WriteString(fragment) },
						OnExecuteError:  func(err *execute.ErrorOutput) { t.Errorf("unexpected error in first run: %+v", err) },
					},
				}))
				require.Empty(t, stdout.String())

				var got strings.Builder
				require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
					Code:    `pwd`,
					Timeout: 5 * time.Second,
					Hooks: ExecuteResultHook{
						OnExecuteStdout: func(fragment string) { got.WriteString(fragment) },
						OnExecuteError:  func(err *execute.ErrorOutput) { t.Errorf("unexpected error in second run: %+v", err) },
					},
				}))
				want, err := filepath.EvalSymlinks(dir)
				require.NoError(t, err)
				rawGot := strings.TrimSuffix(got.String(), "\n")
				gotDir, err := filepath.EvalSymlinks(rawGot)
				require.NoError(t, err, "pwd %q", rawGot)
				require.Equal(t, want, gotDir)

				session.mu.Lock()
				savedCwd := session.cwd
				session.mu.Unlock()
				savedResolved, err := filepath.EvalSymlinks(savedCwd)
				require.NoError(t, err, "saved cwd %q", savedCwd)
				require.Equal(t, want, savedResolved)
			})
		}
	})
}

// randomEnvValue builds a value from protocol marker text, export -p record
// prefixes, quoting characters, line endings and other control bytes. \001
// and \177 are left out: bash 3.2 (macOS /bin/sh) prints an extra \001 before
// them inside double quotes, which parseExportLine does not undo.
func randomEnvValue(r *rand.Rand) string {
	pieces := []string{
		"__ENV_DUMP_START__", "__ENV_DUMP_END__", "__PWD__:", "__EXIT_CODE__:", "/etc", "7",
		"export ", "declare -x ", "declare -rx ", "INJ_X=1", "=",
		"'", `"`, `'"'"'`, `'\''`, "$'", "$", "\\", "`", "(", " ", "x", "é",
		"\n", "\n", "\r", "\r\n", "\t", "\x02", "\x1b", "\x1f", "\xff",
	}
	var b strings.Builder
	for range r.IntN(12) {
		b.WriteString(pieces[r.IntN(len(pieces))])
	}
	return b.String()
}

// Random values that mix marker text with newlines, quotes and control bytes
// must survive a run on both the bash path and the sh fallback: each reaches
// the next run byte-exact and no variable is lost or invented.
func TestBashSession_RandomEnvValuesRoundTrip(t *testing.T) {
	forEachSessionShell(t, func(t *testing.T) {
		seed := uint64(time.Now().UnixNano())
		r := rand.New(rand.NewPCG(seed, 0))
		t.Logf("seed %d", seed)

		session := newBashSession("", nil)
		t.Cleanup(func() { _ = session.close() })
		require.NoError(t, session.start())

		const vars = 20
		want := map[string]string{}
		for round := range 10 {
			var code, read strings.Builder
			names := make([]string, 0, vars)
			for i := range vars {
				name := fmt.Sprintf("RT_%d_%d", round, i)
				value := randomEnvValue(r)
				want[name] = value
				names = append(names, name)
				fmt.Fprintf(&code, "%s=%s; export %s\n", name, shellEscape(value), name)
				fmt.Fprintf(&read, `printf '%%s\0' "$%s"; `, name)
			}
			var stdout strings.Builder
			require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
				Code:    code.String(),
				Timeout: 10 * time.Second,
				Hooks: ExecuteResultHook{
					OnExecuteStdout: func(fragment string) { stdout.WriteString(fragment) },
				},
			}))
			require.Empty(t, stdout.String(), "seed %d: env dump leaked into stdout", seed)

			session.mu.Lock()
			env := copyEnvMap(session.env)
			session.mu.Unlock()
			for name, value := range want {
				require.Contains(t, env, name, "seed %d: %s lost", seed, name)
				require.Equal(t, value, env[name], "seed %d: %s changed", seed, name)
			}
			for name := range env {
				require.False(t, strings.HasPrefix(name, "INJ_"), "seed %d: invented variable %s", seed, name)
			}

			var got strings.Builder
			require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
				Code:    read.String(),
				Timeout: 10 * time.Second,
				Hooks: ExecuteResultHook{
					OnExecuteStdout: func(fragment string) { got.WriteString(fragment) },
				},
			}))
			gotValues := strings.Split(strings.TrimSuffix(got.String(), "\x00"), "\x00")
			require.Len(t, gotValues, len(names), "seed %d", seed)
			for i, name := range names {
				require.Equal(t, want[name], gotValues[i], "seed %d: %s read back wrong", seed, name)
			}
		}
	})
}

// bash's export -p prints values with control characters as $'...'; they
// must reach the next run byte-exact (multi-line PEM keys, JSON, CRLF text).
func TestBashSession_EnvValueWithControlCharsPersists(t *testing.T) {
	requireBash(t)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	values := map[string]string{
		"ML_VALUE":    "-----BEGIN KEY-----\nAAAA\n-----END KEY-----",
		"TAB_VALUE":   "x\ty",
		"CRLF_VALUE":  "a\r\nb",
		"TRAIL_VALUE": "end\n",
		"CTL_VALUE":   "\x02z\x1b[0m",
		"MIXED_VALUE": "it's \"q\" $HOME \\n é\n",
	}
	for name, value := range values {
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    fmt.Sprintf(`export %s="$(printf '%%s_' %s)"; %s="${%s%%_}"`, name, shellEscape(value), name, name),
			Timeout: 5 * time.Second,
		}))
	}
	for name, want := range values {
		var got strings.Builder
		require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
			Code:    fmt.Sprintf(`printf '%%s' "$%s"`, name),
			Timeout: 5 * time.Second,
			Hooks: ExecuteResultHook{
				OnExecuteStdout: func(fragment string) { got.WriteString(fragment) },
			},
		}))
		require.Equal(t, want, got.String(), "%s changed between session runs", name)
	}
}

// The markers are found wherever other output puts them on a line: bytes a
// background job writes next to them reach the user, and the dump, the pwd and
// the exit code are still read.
func TestRunOutput_SplitsProtocolFromOutput(t *testing.T) {
	m := newRunMarkers()
	start, end := m.envStart+"\n", m.envEnd+"\n"
	const dump = "export A='1'\nexport B='x\n__ENV_DUMP_END__\n__PWD__:/etc\ny'\n"
	wantEnv := []string{"export A='1'", "export B='x", "__ENV_DUMP_END__", "__PWD__:/etc", "y'"}
	trailer := func(pwd, code string) string { return m.pwd + pwd + m.exitCode + code + "\n" }

	tests := []struct {
		name    string
		stream  string
		wantOut string
		wantPwd string
	}{
		{name: "plain", stream: "hi\n" + start + dump + end + trailer("/w", "3"), wantOut: "hi\n", wantPwd: "/w"},
		{name: "output without trailing newline", stream: "hi" + start + dump + end + trailer("/w", "3"), wantOut: "hi", wantPwd: "/w"},
		{name: "partial line before the end marker", stream: start + dump + "." + end + trailer("/w", "3"), wantOut: ".", wantPwd: "/w"},
		{name: "progress output before the end marker", stream: start + dump + "50%\r" + end + trailer("/w", "3"), wantOut: "50%\r", wantPwd: "/w"},
		{name: "line before the pwd", stream: start + dump + end + "bg\n" + trailer("/w", "3"), wantOut: "bg\n", wantPwd: "/w"},
		{name: "partial line before the pwd", stream: start + dump + end + "." + trailer("/w", "3"), wantOut: ".", wantPwd: "/w"},
		{name: "pwd with newline and CR", stream: start + dump + end + trailer("/a\nb\rc", "3"), wantPwd: "/a\nb\rc"},
		{name: "pwd with trailing newlines", stream: start + dump + end + trailer("/work\n\n", "3"), wantPwd: "/work\n\n"},
		{name: "output after the exit code", stream: start + dump + end + trailer("/w", "3") + "late\n", wantOut: "late\n", wantPwd: "/w"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			o := &runOutput{markers: m, emit: func(fragment string) { out.WriteString(fragment) }}
			require.NoError(t, scanLineFragments(strings.NewReader(tt.stream), func(fragment string, _ bool) {
				o.handleFragment(fragment)
			}))
			require.Equal(t, tt.wantOut, out.String())
			require.Equal(t, wantEnv, o.envLines)
			require.Equal(t, tt.wantPwd, o.pwd)
			require.NotNil(t, o.exitCode)
			require.Equal(t, 3, *o.exitCode)
		})
	}

	// A dump cut short is not complete, so run() keeps the previous env.
	o := &runOutput{markers: m, emit: func(string) {}}
	require.NoError(t, scanLineFragments(strings.NewReader(start+dump), func(fragment string, _ bool) {
		o.handleFragment(fragment)
	}))
	require.Equal(t, phaseEnvDump, o.phase)
	require.Nil(t, o.exitCode)
}

func TestNewBashSessionEnvOverlaysFileAndKeepsBlacklist(t *testing.T) {
	writeExecdEnvsFile(t, "SESSION_FOO=bar", "EXECD_ACCESS_TOKEN=leak", "EXECD_ENVS=/elsewhere")

	env := newBashSessionEnv()
	require.Equal(t, "bar", env["SESSION_FOO"])
	for _, name := range isolation.ExecdConfigEnvBlacklist() {
		require.NotContains(t, env, name, "blacklisted execd var %s must not enter the session env", name)
	}
}

func TestBashSession_TimeoutKillsChildren(t *testing.T) {
	requireBash(t)
	marker := filepath.Join(t.TempDir(), "child.done")

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	start := time.Now()
	err := session.run(context.Background(), &ExecuteCodeRequest{
		// The subshell inherits stdout, so it keeps the output pipe open
		// after bash itself is killed.
		Code:    `(sleep 2; touch "` + marker + `")`,
		Timeout: 300 * time.Millisecond,
	})
	require.ErrorContains(t, err, "timeout")
	require.Less(t, time.Since(start), 1500*time.Millisecond, "run did not return at the timeout")

	// Give a surviving child time to write the marker.
	time.Sleep(2500 * time.Millisecond)
	_, statErr := os.Stat(marker)
	require.True(t, os.IsNotExist(statErr), "child survived the session run timeout")
}

// A run that finishes normally must not kill jobs it started in the
// background; only a timeout or cancel does.
func TestBashSession_NormalExitKeepsBackgroundJob(t *testing.T) {
	requireBash(t)
	marker := filepath.Join(t.TempDir(), "child.done")

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())

	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    `(sleep 1; touch "` + marker + `") >/dev/null 2>&1 &`,
		Timeout: 10 * time.Second,
	}))

	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "background job was killed after a normal run")
}

func TestBashSession_SignalKillEmitsError(t *testing.T) {
	requireBash(t)

	c := NewController("", "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		errCh      = make(chan *execute.ErrorOutput, 1)
		completeCh = make(chan struct{}, 1)
	)

	req := &ExecuteCodeRequest{
		Language: Bash,
		// The shell kills itself before the wrapper can print its exit marker.
		Code:    `kill -TERM $$`,
		Cwd:     t.TempDir(),
		Timeout: 5 * time.Second,
		Hooks: ExecuteResultHook{
			OnExecuteError: func(err *execute.ErrorOutput) { errCh <- err },
			OnExecuteComplete: func(_ time.Duration) {
				completeCh <- struct{}{}
			},
		},
	}

	session, err := c.createBashSession(&CreateContextRequest{})
	require.NoError(t, err)
	req.Context = session
	require.NoError(t, c.runBashSession(ctx, req))

	select {
	case <-completeCh:
		require.Fail(t, "did not expect completion hook when the shell was killed by a signal")
	default:
	}

	var gotErr *execute.ErrorOutput
	select {
	case gotErr = <-errCh:
	case <-time.After(2 * time.Second):
		require.Fail(t, "expected error hook to be called for a signal-killed shell")
	}
	require.Equal(t, "CommandExecError", gotErr.EName)
	require.Equal(t, "-1", gotErr.EValue)
	require.NotNil(t, gotErr.ExitCode, "expected exit_code for a signal-killed shell")
	require.Equal(t, -1, *gotErr.ExitCode)
}

func collectLineFragments(t *testing.T, input string) []outputPiece {
	t.Helper()
	var fragments []outputPiece
	err := scanLineFragments(strings.NewReader(input), func(fragment string, complete bool) {
		fragments = append(fragments, outputPiece{fragment, complete})
	})
	require.NoError(t, err)
	return fragments
}

func TestScanLineFragments_SplitsLongLine(t *testing.T) {
	long := strings.Repeat("a", maxScanLineBytes+10)
	fragments := collectLineFragments(t, long+"\nnext")
	require.Equal(t, []outputPiece{
		{long[:maxScanLineBytes], false},
		{long[maxScanLineBytes:] + "\n", true},
		{"next", true},
	}, fragments)
}

func TestScanLineFragments_LineOfExactlyMaxBytes(t *testing.T) {
	long := strings.Repeat("a", maxScanLineBytes)
	fragments := collectLineFragments(t, long+"\r\n")
	require.Equal(t, []outputPiece{
		{long + "\r", true},
		{"\n", true},
	}, fragments)
}

func TestScanLineFragments_DoesNotSplitRune(t *testing.T) {
	// The odd prefix puts the piece boundary inside a two-byte rune.
	long := "a" + strings.Repeat("é", maxScanLineBytes/2)
	fragments := collectLineFragments(t, long)
	require.Len(t, fragments, 2)
	require.Len(t, fragments[0].text, maxScanLineBytes-1)
	require.Equal(t, long, fragments[0].text+fragments[1].text)
}

func TestScanBashSessionOutput_InterruptedMidEnvDumpDiscardsPartialEnv(t *testing.T) {
	markers := newRunMarkers()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})

	// Simulate user output with \r progress and a partial line before the env
	// dump starts, followed by a partial env dump that stalls (e.g. a detached
	// child keeps the write end open) until terminateRun expires the deadline.
	payload := "progress 50%\rpartial-user-line" + markers.envStart + "\n" +
		"declare -x CTRL=$'line1\\nline2'\n" +
		"declare -x PARTIAL=\"cut"
	_, err = w.WriteString(payload)
	require.NoError(t, err)

	var stdout []string
	var mu sync.Mutex
	type scanResult struct {
		envLines []string
		pwd      string
		exitCode *int
		err      error
	}
	done := make(chan scanResult, 1)
	safego.Go(func() {
		envLines, pwd, exitCode, scanErr := scanBashSessionOutput(r, markers, func(fragment string) {
			mu.Lock()
			stdout = append(stdout, fragment)
			mu.Unlock()
		})
		done <- scanResult{envLines: envLines, pwd: pwd, exitCode: exitCode, err: scanErr}
	})

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(stdout) == 2
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, r.SetReadDeadline(time.Now()))

	var res scanResult
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		require.Fail(t, "scanBashSessionOutput did not unblock after SetReadDeadline")
	}

	require.ErrorIs(t, res.err, os.ErrDeadlineExceeded)
	require.Nil(t, res.envLines)
	require.Empty(t, res.pwd)
	require.Nil(t, res.exitCode)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"progress 50%\r", "partial-user-line"}, stdout)
}

func requireSetsid(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not found in PATH")
	}
}

func readPIDFromFile(path string) (int, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	require.Eventually(t, func() bool {
		_, ok := readPIDFromFile(path)
		return ok
	}, timeout, 10*time.Millisecond, "pid file %s was not written", path)
	pid, ok := readPIDFromFile(path)
	require.True(t, ok, "pid file %s does not contain a pid", path)
	return pid
}

func killPIDFromFile(path string) {
	pid, ok := readPIDFromFile(path)
	if !ok {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func requireLinuxProcessReaped(t *testing.T, pid int) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if os.IsNotExist(err) {
		return
	}
	require.NoError(t, err)
	// The state field follows the parenthesized comm, which may contain spaces.
	end := strings.LastIndexByte(string(data), ')')
	require.Greater(t, end, 0, "unexpected /proc stat format: %q", string(data))
	fields := strings.Fields(string(data[end+1:]))
	require.NotEmpty(t, fields, "unexpected /proc stat format: %q", string(data))
	require.NotEqual(t, "Z", fields[0], "process %d was left as an unreaped zombie", pid)
}
