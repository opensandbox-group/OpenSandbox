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
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
)

// appendLineCommand returns a shell command that appends one line to path.
func appendLineCommand(path string) string {
	if goruntime.GOOS == "windows" {
		return `echo x>>"` + path + `"`
	}
	return "echo x >> '" + path + "'"
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	require.NoError(t, err)
	return len(strings.Fields(string(data)))
}

func idempotentBackgroundRequest(key, fingerprint, code string, onInit func(string)) *ExecuteCodeRequest {
	return &ExecuteCodeRequest{
		Language:               BackgroundCommand,
		Code:                   code,
		IdempotencyKey:         key,
		IdempotencyFingerprint: fingerprint,
		Hooks: ExecuteResultHook{
			OnExecuteInit:     onInit,
			OnExecuteComplete: func(time.Duration) {},
			OnExecuteError:    func(*execute.ErrorOutput) {},
		},
	}
}

func waitCommandFinished(t *testing.T, c *Controller, id string) {
	t.Helper()
	require.Eventually(t, func() bool {
		status, err := c.GetCommandStatus(id)
		return err == nil && !status.Running
	}, 10*time.Second, 20*time.Millisecond)
}

func TestIdempotencyKey_ConcurrentRequestsStartOneProcess(t *testing.T) {
	c := NewController("", "")
	counter := filepath.Join(t.TempDir(), "count.txt")
	code := appendLineCommand(counter)

	const requests = 20
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		started  []string
		replayed []string
		pending  int
	)
	for range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var id string
			err := c.Execute(idempotentBackgroundRequest("key-1", "fp-1", code, func(s string) { id = s }))
			mu.Lock()
			defer mu.Unlock()
			var replay *IdempotentReplayError
			switch {
			case err == nil:
				started = append(started, id)
			case errors.As(err, &replay):
				replayed = append(replayed, replay.CommandID)
			case errors.Is(err, ErrIdempotencyKeyInProgress):
				pending++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()

	require.Len(t, started, 1, "exactly one request starts the command")
	require.Equal(t, requests, len(started)+len(replayed)+pending)
	for _, id := range replayed {
		require.Equal(t, started[0], id)
	}

	waitCommandFinished(t, c, started[0])
	require.Equal(t, 1, countLines(t, counter))

	// A retry after the command finished still gets the original ID back.
	err := c.Execute(idempotentBackgroundRequest("key-1", "fp-1", code, func(string) {
		t.Error("a replay must not start a command")
	}))
	var replay *IdempotentReplayError
	require.ErrorAs(t, err, &replay)
	require.Equal(t, started[0], replay.CommandID)
	require.Equal(t, 1, countLines(t, counter))
}

func TestIdempotencyKey_DifferentRequestIsRejected(t *testing.T) {
	c := NewController("", "")
	counter := filepath.Join(t.TempDir(), "count.txt")
	code := appendLineCommand(counter)

	var id string
	require.NoError(t, c.Execute(idempotentBackgroundRequest("key-1", "fp-1", code, func(s string) { id = s })))
	waitCommandFinished(t, c, id)

	err := c.Execute(idempotentBackgroundRequest("key-1", "fp-2", code, func(string) {
		t.Error("a mismatched request must not start a command")
	}))
	require.ErrorIs(t, err, ErrIdempotencyKeyMismatch)
	require.Equal(t, 1, countLines(t, counter))
}

func TestIdempotencyKey_InProgressClaimReturnsConflict(t *testing.T) {
	c := NewController("", "")
	first := idempotentBackgroundRequest("key-1", "fp-1", "unused", nil)
	finish, err := c.claimIdempotencyKey(first)
	require.NoError(t, err)

	err = c.Execute(idempotentBackgroundRequest("key-1", "fp-1", "unused", func(string) {
		t.Error("a request must not start a command while the key is claimed")
	}))
	require.ErrorIs(t, err, ErrIdempotencyKeyInProgress)

	// The first request did not allocate a command, so finishing it releases
	// the key.
	finish(nil)
	_, err = c.claimIdempotencyKey(idempotentBackgroundRequest("key-1", "fp-1", "unused", nil))
	require.NoError(t, err)
}

func TestIdempotencyKey_FailedStartReleasesKey(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*ExecuteCodeRequest)
		check   func(*testing.T, error)
	}{
		{
			name:    "missing working directory",
			prepare: func(r *ExecuteCodeRequest) { r.Cwd = filepath.Join(t.TempDir(), "missing") },
			check: func(t *testing.T, err error) {
				var invalid *InvalidWorkingDirError
				require.ErrorAs(t, err, &invalid)
			},
		},
		{
			name: "missing executable",
			prepare: func(r *ExecuteCodeRequest) {
				r.Code = ""
				r.Argv = []string{"opensandbox-idempotency-test-missing-executable"}
			},
			check: func(t *testing.T, err error) { require.Error(t, err) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewController("", "")
			counter := filepath.Join(t.TempDir(), "count.txt")
			code := appendLineCommand(counter)

			failing := idempotentBackgroundRequest("key-1", "fp-1", code, func(string) {})
			tc.prepare(failing)
			tc.check(t, c.Execute(failing))

			var id string
			require.NoError(t, c.Execute(idempotentBackgroundRequest("key-1", "fp-1", code, func(s string) { id = s })))
			waitCommandFinished(t, c, id)
			require.Equal(t, 1, countLines(t, counter))
		})
	}
}

func TestIdempotencyKey_ReplayDoesNotCheckWorkingDirectory(t *testing.T) {
	c := NewController("", "")
	workdir := filepath.Join(t.TempDir(), "work")
	require.NoError(t, os.Mkdir(workdir, 0o755))
	counter := filepath.Join(t.TempDir(), "count.txt")
	code := appendLineCommand(counter)

	first := idempotentBackgroundRequest("key-1", "fp-1", code, nil)
	var id string
	first.Hooks.OnExecuteInit = func(s string) { id = s }
	first.Cwd = workdir
	require.NoError(t, c.Execute(first))
	waitCommandFinished(t, c, id)
	require.NoError(t, os.Remove(workdir))

	retry := idempotentBackgroundRequest("key-1", "fp-1", code, func(string) {
		t.Error("a replay must not start a command")
	})
	retry.Cwd = workdir
	var replay *IdempotentReplayError
	require.ErrorAs(t, c.Execute(retry), &replay)
	require.Equal(t, id, replay.CommandID)
}

func TestIdempotencyKey_ResetForgetsKeys(t *testing.T) {
	c := NewController("", "")
	counter := filepath.Join(t.TempDir(), "count.txt")
	code := appendLineCommand(counter)

	var first string
	require.NoError(t, c.Execute(idempotentBackgroundRequest("key-1", "fp-1", code, func(s string) { first = s })))
	waitCommandFinished(t, c, first)

	c.Reset()
	c.mu.RLock()
	require.Empty(t, c.idempotencyKeys)
	c.mu.RUnlock()

	var second string
	require.NoError(t, c.Execute(idempotentBackgroundRequest("key-1", "fp-1", code, func(s string) { second = s })))
	waitCommandFinished(t, c, second)
	require.NotEqual(t, first, second)
	require.Equal(t, 2, countLines(t, counter))
}

func TestIdempotencyKey_ExpiresWithCommandRecord(t *testing.T) {
	c := NewController("", "")
	counter := filepath.Join(t.TempDir(), "count.txt")
	code := appendLineCommand(counter)

	var first string
	require.NoError(t, c.Execute(idempotentBackgroundRequest("key-1", "fp-1", code, func(s string) { first = s })))
	waitCommandFinished(t, c, first)

	c.cleanupFinishedCommands(time.Now().Add(time.Hour))
	c.mu.RLock()
	require.Empty(t, c.idempotencyKeys)
	c.mu.RUnlock()

	var second string
	require.NoError(t, c.Execute(idempotentBackgroundRequest("key-1", "fp-1", code, func(s string) { second = s })))
	waitCommandFinished(t, c, second)
	require.NotEqual(t, first, second)
	require.Equal(t, 2, countLines(t, counter))
}

func TestIdempotencyKey_ForegroundIsUnsupported(t *testing.T) {
	c := NewController("", "")
	req := idempotentBackgroundRequest("key-1", "fp-1", "unused", func(string) {
		t.Error("a foreground request with a key must not start a command")
	})
	req.Language = Command
	require.ErrorIs(t, c.Execute(req), ErrIdempotencyKeyUnsupported)
}
