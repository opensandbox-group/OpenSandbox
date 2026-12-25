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

package lifecycle

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func transitionConfig() *Config {
	return &Config{
		Version:      1,
		PrePause:     &Hook{Command: []string{"sh", "-c", "echo pausing; exit 3"}, TimeoutSeconds: 30},
		PostResume:   &Hook{Command: []string{"sh", "-c", "echo resumed >&2"}, TimeoutSeconds: 45},
		PreTerminate: &Hook{Command: []string{"/opt/hooks/pre-terminate.sh"}, TimeoutSeconds: 20},
	}
}

func TestDecodeConfigReadsTransitionHooks(t *testing.T) {
	cfg, err := decodeConfig([]byte(`version = 1

[prePause]
command = ["sh", "-c", "sync"]
timeout_seconds = 30

[postResume]
command = ["sh", "-c", "restore"]

[preTerminate]
command = ["/opt/hooks/pre-terminate.sh"]
`))

	require.NoError(t, err)
	require.NotNil(t, cfg.PrePause)
	assert.Equal(t, 30, cfg.PrePause.TimeoutSeconds)
	require.NotNil(t, cfg.PostResume)
	assert.Equal(t, []string{"sh", "-c", "restore"}, cfg.PostResume.Command)
	require.NotNil(t, cfg.PreTerminate)
	assert.Equal(t, []string{"/opt/hooks/pre-terminate.sh"}, cfg.PreTerminate.Command)
}

func TestDecodeConfigRejectsInvalidTransitionHooks(t *testing.T) {
	for name, raw := range map[string]string{
		"empty prePause command":   `{"prePause":{"command":[]}}`,
		"blank postResume command": `{"postResume":{"command":[" "]}}`,
		"negative preTerminate":    `{"preTerminate":{"command":["true"],"timeoutSeconds":-1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeConfig([]byte(raw))

			require.Error(t, err)
		})
	}
}

func TestPersistReplacementRoundTripsThroughLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "lifecycle.toml")
	t.Setenv(ConfigPathEnv, path)
	t.Setenv(ConfigEnv, "")

	cfg := transitionConfig()
	require.NoError(t, PersistReplacement(cfg, "sandbox-a"))

	reloaded, err := LoadConfig()
	require.NoError(t, err)
	require.NotNil(t, reloaded)
	assert.Equal(t, cfg, reloaded)
}

func TestPersistReplacementFailsWithoutAWritablePath(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(parent, []byte("file"), 0o600))
	t.Setenv(ConfigPathEnv, filepath.Join(parent, "lifecycle.toml"))

	err := PersistReplacement(transitionConfig(), "sandbox-a")

	require.ErrorContains(t, err, "create lifecycle config directory")
}

func TestHookForServesOnlyTriggerableEvents(t *testing.T) {
	cfg := transitionConfig()

	hook, ok := cfg.HookFor(EventPrePause)
	require.True(t, ok)
	assert.Equal(t, cfg.PrePause.Command, hook.Command)

	hook, ok = cfg.HookFor(EventPostResume)
	require.True(t, ok)
	assert.Equal(t, cfg.PostResume.Command, hook.Command)

	for _, event := range []string{"preStart", "preTerminate", "periodic", "", "PrePause"} {
		_, ok := cfg.HookFor(event)
		assert.False(t, ok, "event %q must not be triggerable", event)
		assert.False(t, Triggerable(event), "event %q must not be triggerable", event)
	}
}

func TestHookForReportsUnconfiguredHooks(t *testing.T) {
	cfg := transitionConfig()
	cfg.PostResume = nil

	_, ok := cfg.HookFor(EventPostResume)
	assert.False(t, ok, "a removed hook is not configured")

	var missing *Config
	_, ok = missing.HookFor(EventPrePause)
	assert.False(t, ok, "no config means no hook")

	_, ok = (&Config{}).HookFor(EventPrePause)
	assert.False(t, ok, "an empty config means no hook")
}

func TestRunHookReportedReturnsExitCodeAndOutputTail(t *testing.T) {
	// The sleep gives the run a duration a whole-milliseconds report can show.
	result := RunHookReported(context.Background(), Hook{
		Command: []string{"sh", "-c", "sleep 0.02; echo out; echo err >&2; exit 3"},
	})

	assert.True(t, result.Executed)
	assert.Empty(t, result.Reason)
	require.NotNil(t, result.ExitCode)
	assert.Equal(t, 3, *result.ExitCode)
	assert.Equal(t, "out\n", result.Stdout)
	assert.Equal(t, "err\n", result.Stderr)
	assert.GreaterOrEqual(t, result.DurationMs, int64(20))
}

// logFile stands in for one of execd's log streams. The hook writes to it
// through another descriptor, so it is read back by name.
func logFile(t *testing.T) *os.File {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "execd-log")
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func readLog(t *testing.T, file *os.File) string {
	t.Helper()
	raw, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	return string(raw)
}

func waitForLog(t *testing.T, file *os.File, want string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		raw, err := os.ReadFile(file.Name())
		require.NoError(t, err)
		if string(raw) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("log = %q, want %q", raw, want)
		}
	}
}

func TestRunHookReportedBoundsTheOutputItReturns(t *testing.T) {
	big := strings.Repeat("x", maxReportedHookOutput) + "tail"
	stdout, stderr := logFile(t), logFile(t)

	result := runHookReported(context.Background(), Hook{Command: []string{"printf", "%s", big}}, stdout, stderr)

	assert.Len(t, result.Stdout, maxReportedHookOutput)
	assert.True(t, strings.HasSuffix(result.Stdout, "tail"))
	assert.Equal(t, big, readLog(t, stdout), "the execd logs get all of it")
	assert.Empty(t, readLog(t, stderr))
}

func TestRunHookReportedWritesTheHookOutputToTheExecdLogs(t *testing.T) {
	stdout, stderr := logFile(t), logFile(t)

	result := runHookReported(context.Background(), Hook{
		Command: []string{"sh", "-c", "echo out; echo err >&2; exit 3"},
	}, stdout, stderr)

	assert.Equal(t, 3, *result.ExitCode)
	assert.Equal(t, "out\n", result.Stdout)
	assert.Equal(t, "err\n", result.Stderr)
	assert.Equal(t, "out\n", readLog(t, stdout))
	assert.Equal(t, "err\n", readLog(t, stderr))
}

// A process the hook left behind keeps the stream open. The run does not wait
// for it, and what it writes afterwards still reaches the execd logs instead
// of piling up in a file nobody reads.
func TestRunHookReportedKeepsLoggingABackgroundWriter(t *testing.T) {
	stdout, stderr := logFile(t), logFile(t)

	result := runHookReported(context.Background(), Hook{
		Command: []string{"sh", "-c", "(sleep 2; echo late) & echo done"},
	}, stdout, stderr)

	require.NotNil(t, result.ExitCode)
	assert.Equal(t, "done\n", result.Stdout)
	waitForLog(t, stdout, "done\nlate\n")
	assert.Empty(t, readLog(t, stderr))
}

// A log stream that stops draining must not hold the response back once the
// hook is gone: the reader blocks on the log, the tail stays available.
func TestRunHookReportedReturnsWhenTheLogStreamStalls(t *testing.T) {
	stalledRead, stalledWrite, err := os.Pipe()
	require.NoError(t, err)
	// Closing the read end releases the reader that is blocked on the log.
	t.Cleanup(func() { _ = stalledRead.Close(); _ = stalledWrite.Close() })
	stderr := logFile(t)
	started := time.Now()

	result := runHookReported(context.Background(), Hook{
		// More than the two pipes hold, so the reader ends up blocked on the log.
		Command:        []string{"sh", "-c", "yes | head -c 262144; sleep 30"},
		TimeoutSeconds: 1,
	}, stalledWrite, stderr)

	assert.False(t, result.Executed)
	assert.Equal(t, ReasonHookTimeout, result.Reason)
	assert.Less(t, time.Since(started), 20*time.Second, "the response waited for the log stream")
}

func TestRunHookReportedReportsTimeout(t *testing.T) {
	started := time.Now()
	result := RunHookReported(context.Background(), Hook{
		Command:        []string{"sh", "-c", "echo before; sleep 30"},
		TimeoutSeconds: 1,
	})

	assert.False(t, result.Executed)
	assert.Equal(t, ReasonHookTimeout, result.Reason)
	assert.Nil(t, result.ExitCode)
	assert.Equal(t, "before\n", result.Stdout, "output written before the timeout is reported")
	assert.Less(t, time.Since(started), 20*time.Second)
}

func TestRunHookReportedReportsACommandThatCannotStart(t *testing.T) {
	result := RunHookReported(context.Background(), Hook{
		Command: []string{filepath.Join(t.TempDir(), "missing")},
	})

	assert.True(t, result.Executed)
	assert.Nil(t, result.ExitCode)
	assert.NotEmpty(t, result.Error)
}

func TestRunHookReportedDoesNotWaitForABackgroundWriter(t *testing.T) {
	started := time.Now()
	result := RunHookReported(context.Background(), Hook{
		Command: []string{"sh", "-c", `(sleep 30) & echo done`},
	})

	require.NotNil(t, result.ExitCode)
	assert.Equal(t, 0, *result.ExitCode, "the hook is done when its own process exits")
	assert.Equal(t, "done\n", result.Stdout)
	assert.Less(t, time.Since(started), 20*time.Second)
}

func TestRunPreTerminateRunsTheHookAndOutlivesFailures(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "flushed")

	RunPreTerminate(Hook{Command: []string{"sh", "-c", "echo flushed > " + marker}})

	raw, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "flushed\n", string(raw))

	// Termination is best effort (OSEP-0020 R4): a failing hook changes nothing.
	RunPreTerminate(Hook{Command: []string{"sh", "-c", "exit 3"}})
	RunPreTerminate(Hook{Command: []string{filepath.Join(t.TempDir(), "missing-binary")}})
}

func TestRunPreTerminateIsBoundedByTheHookTimeout(t *testing.T) {
	started := time.Now()

	RunPreTerminate(Hook{Command: []string{"sh", "-c", "sleep 30"}, TimeoutSeconds: 1})

	// The kill path has its own grace; the point is that a hung hook does not run for 30s.
	require.LessOrEqual(t, time.Since(started), 10*time.Second)
}
