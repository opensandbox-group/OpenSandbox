// Copyright 2025 The OpenSandbox Authors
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
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestGetCommandStatus_NotFound(t *testing.T) {
	c := NewController("", "")

	_, err := c.GetCommandStatus("missing")
	require.Error(t, err, "expected error for missing session")
}

func TestGetCommandStatus_Running(t *testing.T) {
	c := NewController("", "")

	var session string
	req := &ExecuteCodeRequest{
		Language: BackgroundCommand,
		Code:     "sleep 2",
		Hooks: ExecuteResultHook{
			OnExecuteInit:     func(id string) { session = id },
			OnExecuteComplete: func(time.Duration) {},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, c.runBackgroundCommand(ctx, cancel, req))
	require.NotEmpty(t, session, "session should be set by OnExecuteInit")

	deadline := time.Now().Add(5 * time.Second)
	var (
		status *CommandStatus
		err    error
	)
	for time.Now().Before(deadline) {
		status, err = c.GetCommandStatus(session)
		if err == nil {
			break
		}
		if strings.Contains(err.Error(), "not found") {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		require.NoError(t, err, "GetCommandStatus unexpected error")
	}
	require.NoError(t, err, "GetCommandStatus error after retry")

	require.NotNil(t, status)
	require.True(t, status.Running, "expected running=true")
	require.Nil(t, status.ExitCode, "expected exitCode to be nil while running")
	require.Nil(t, status.FinishedAt, "expected finishedAt to be nil while running")
	require.False(t, status.StartedAt.IsZero(), "expected startedAt to be set")
	t.Log(status)
}

func TestSeekBackgroundCommandOutput_Completed(t *testing.T) {
	c := NewController("", "")

	tmpDir := t.TempDir()
	session := "sess-done"
	stdoutPath := filepath.Join(tmpDir, session+".stdout")

	stdoutContent := "hello stdout"
	require.NoError(t, os.WriteFile(stdoutPath, []byte(stdoutContent), 0o644))

	started := time.Now().Add(-2 * time.Second)
	finished := time.Now()
	exitCode := 0
	kernel := &commandKernel{
		pid:          456,
		stdoutPath:   stdoutPath,
		isBackground: true,
		startedAt:    started,
		finishedAt:   &finished,
		exitCode:     &exitCode,
		errMsg:       "",
		running:      false,
	}
	c.storeCommandKernel(session, kernel)

	output, cursor, err := c.SeekBackgroundCommandOutput(session, 0)
	require.NoError(t, err, "GetCommandOutput error")

	require.Greater(t, cursor, int64(0), "expected cursor>=0")
	require.Equal(t, stdoutContent, string(output))
}

func TestSeekBackgroundCommandOutput_ClampsCursorPastEOF(t *testing.T) {
	c := NewController("", "")

	tmpDir := t.TempDir()
	session := "sess-past-eof"
	stdoutPath := filepath.Join(tmpDir, session+".stdout")
	require.NoError(t, os.WriteFile(stdoutPath, []byte("hello"), 0o644))

	c.storeCommandKernel(session, &commandKernel{
		pid:          789,
		stdoutPath:   stdoutPath,
		isBackground: true,
		startedAt:    time.Now(),
		running:      true,
	})

	output, cursor, err := c.SeekBackgroundCommandOutput(session, 10_000_000)
	require.NoError(t, err)
	require.Empty(t, output)
	require.Equal(t, int64(5), cursor, "cursor should be clamped to the current end of the log")

	require.NoError(t, os.WriteFile(stdoutPath, []byte("hello world"), 0o644))
	output, cursor, err = c.SeekBackgroundCommandOutput(session, cursor)
	require.NoError(t, err)
	require.Equal(t, " world", string(output))
	require.Equal(t, int64(11), cursor)
}

func TestSeekBackgroundCommandOutput_CapsReadSize(t *testing.T) {
	c := NewController("", "")

	tmpDir := t.TempDir()
	session := "sess-capped"
	stdoutPath := filepath.Join(tmpDir, session+".stdout")

	payload := bytes.Repeat([]byte("x"), maxBackgroundLogReadBytes+1234)
	require.NoError(t, os.WriteFile(stdoutPath, payload, 0o644))

	c.storeCommandKernel(session, &commandKernel{
		pid:          791,
		stdoutPath:   stdoutPath,
		isBackground: true,
		startedAt:    time.Now(),
		running:      true,
	})

	output, cursor, err := c.SeekBackgroundCommandOutput(session, 0)
	require.NoError(t, err)
	require.Len(t, output, maxBackgroundLogReadBytes, "a single read must not exceed the cap")
	require.Equal(t, int64(maxBackgroundLogReadBytes), cursor, "cursor should advance to the end of the returned bytes")

	output, cursor, err = c.SeekBackgroundCommandOutput(session, cursor)
	require.NoError(t, err)
	require.Len(t, output, 1234, "the remainder should be returned on the next poll")
	require.Equal(t, int64(len(payload)), cursor)
}

func TestSeekBackgroundCommandOutput_KeepsUTF8Boundary(t *testing.T) {
	c := NewController("", "")

	tmpDir := t.TempDir()
	session := "sess-rune"
	stdoutPath := filepath.Join(tmpDir, session+".stdout")

	// Place a 3-byte rune so that it straddles the cap: the first byte is
	// the last byte of the first page, the other two are the first bytes of
	// the second page.
	const multibyte = "中"
	payload := append(bytes.Repeat([]byte("a"), maxBackgroundLogReadBytes-1), []byte(multibyte+"tail")...)
	require.NoError(t, os.WriteFile(stdoutPath, payload, 0o644))

	c.storeCommandKernel(session, &commandKernel{
		pid:          792,
		stdoutPath:   stdoutPath,
		isBackground: true,
		startedAt:    time.Now(),
		running:      true,
	})

	first, cursor, err := c.SeekBackgroundCommandOutput(session, 0)
	require.NoError(t, err)
	require.Len(t, first, maxBackgroundLogReadBytes-1, "first page should end before the split rune")
	require.Equal(t, int64(maxBackgroundLogReadBytes-1), cursor, "cursor should point at the rune start")
	require.True(t, utf8.Valid(first), "first page must be valid UTF-8 on its own")

	second, cursor, err := c.SeekBackgroundCommandOutput(session, cursor)
	require.NoError(t, err)
	require.Equal(t, multibyte+"tail", string(second), "second page should start with the whole rune")
	require.Equal(t, int64(len(payload)), cursor)

	require.Equal(t, string(payload), string(first)+string(second), "pages should reassemble the log")
}

func TestSeekBackgroundCommandOutput_RejectsNegativeCursor(t *testing.T) {
	c := NewController("", "")

	tmpDir := t.TempDir()
	session := "sess-negative"
	stdoutPath := filepath.Join(tmpDir, session+".stdout")
	require.NoError(t, os.WriteFile(stdoutPath, []byte("hello"), 0o644))

	c.storeCommandKernel(session, &commandKernel{
		pid:          790,
		stdoutPath:   stdoutPath,
		isBackground: true,
		startedAt:    time.Now(),
		running:      true,
	})

	_, _, err := c.SeekBackgroundCommandOutput(session, -1)
	require.ErrorContains(t, err, "negative")
}

func TestSeekBackgroundCommandOutput_WithRunBackgroundCommand(t *testing.T) {
	c := NewController("", "")

	expected := "line1\nline2\n"
	var session string
	req := &ExecuteCodeRequest{
		Language: BackgroundCommand,
		Code:     "printf 'line1\nline2\n'",
		Hooks: ExecuteResultHook{
			OnExecuteInit:     func(id string) { session = id },
			OnExecuteComplete: func(executionTime time.Duration) {},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, c.runBackgroundCommand(ctx, cancel, req))
	require.NotEmpty(t, session, "session should be set by OnExecuteInit")

	var (
		output []byte
		cursor int64
		err    error
	)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		output, cursor, err = c.SeekBackgroundCommandOutput(session, 0)
		if err == nil && len(output) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.NoError(t, err, "SeekBackgroundCommandOutput error")
	require.Equal(t, expected, string(output))
	require.GreaterOrEqual(t, cursor, int64(len(expected)), "cursor should advance to end of file")

	output2, cursor2, err := c.SeekBackgroundCommandOutput(session, cursor)
	require.NoError(t, err, "SeekBackgroundCommandOutput (second call) error")
	require.Empty(t, output2, "expected no new output")
	require.GreaterOrEqual(t, cursor2, cursor, "cursor should not move backwards")
}

func TestListRunningCommands_OrdersRunningCommandsAndPages(t *testing.T) {
	c := NewController("", "")
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	finishedAt := base.Add(time.Minute)
	exitCode := 0
	c.storeCommandKernel("old", &commandKernel{running: true, startedAt: base, content: "sleep 1"})
	c.storeCommandKernel("tie-a", &commandKernel{running: true, startedAt: base.Add(time.Second), content: "sleep 2"})
	c.storeCommandKernel("tie-b", &commandKernel{running: true, startedAt: base.Add(time.Second), isBackground: true})
	c.storeCommandKernel("new", &commandKernel{running: true, startedAt: base.Add(2 * time.Second)})
	c.storeCommandKernel("done", &commandKernel{startedAt: base.Add(3 * time.Second), finishedAt: &finishedAt, exitCode: &exitCode})

	ids := func(commands []CommandStatus) []string {
		out := make([]string, 0, len(commands))
		for _, command := range commands {
			require.True(t, command.Running)
			require.Empty(t, command.Content, "list must not expose command content")
			out = append(out, command.Session)
		}
		return out
	}

	all, hasMore := c.ListRunningCommands(nil, 50)
	require.Equal(t, []string{"new", "tie-b", "tie-a", "old"}, ids(all))
	require.False(t, hasMore)

	first, hasMore := c.ListRunningCommands(nil, 2)
	require.Equal(t, []string{"new", "tie-b"}, ids(first))
	require.True(t, hasMore)

	last := first[len(first)-1]
	// A position decoded from a cursor has no monotonic clock reading.
	after := &CommandListPosition{StartedAt: time.Unix(0, last.StartedAt.UnixNano()), ID: last.Session}
	second, hasMore := c.ListRunningCommands(after, 2)
	require.Equal(t, []string{"tie-a", "old"}, ids(second))
	require.False(t, hasMore)
}

func TestListRunningCommands_Empty(t *testing.T) {
	c := NewController("", "")

	commands, hasMore := c.ListRunningCommands(nil, 50)
	require.Empty(t, commands)
	require.False(t, hasMore)
}
