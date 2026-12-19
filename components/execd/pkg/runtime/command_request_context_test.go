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
	goruntime "runtime"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/jupyter/execute"
	"github.com/stretchr/testify/require"
)

// By default a foreground command stays detached from the request context, so
// a transient client disconnect does not terminate it.
func TestExecute_ForegroundCommandDetachedByDefault(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	requireBash(t)

	c := NewController("", "")
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()

	var gotErr *execute.ErrorOutput
	var completed bool
	req := &ExecuteCodeRequest{
		Language:       Command,
		Code:           "sleep 0.3; printf done",
		Cwd:            t.TempDir(),
		Timeout:        5 * time.Second,
		RequestContext: parent,
		Hooks: ExecuteResultHook{
			OnExecuteError:    func(err *execute.ErrorOutput) { gotErr = err },
			OnExecuteComplete: func(time.Duration) { completed = true },
		},
	}
	req.SetDefaultHooks()

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancelParent()
	}()

	require.NoError(t, c.Execute(req))
	require.Nil(t, gotErr)
	require.True(t, completed)
}

// With CancelOnDisconnect enabled, cancelling the request context (client
// disconnect) kills the foreground command's process group.
func TestExecute_ForegroundCommandCancelOnDisconnect(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	requireBash(t)

	c := NewController("", "")
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()

	errCh := make(chan *execute.ErrorOutput, 1)
	req := &ExecuteCodeRequest{
		Language:           Command,
		Code:               "sleep 30",
		Cwd:                t.TempDir(),
		Timeout:            30 * time.Second,
		CancelOnDisconnect: true,
		RequestContext:     parent,
		Hooks: ExecuteResultHook{
			OnExecuteError: func(err *execute.ErrorOutput) { errCh <- err },
		},
	}
	req.SetDefaultHooks()

	go func() {
		time.Sleep(200 * time.Millisecond)
		cancelParent()
	}()

	start := time.Now()
	require.NoError(t, c.Execute(req))

	select {
	case err := <-errCh:
		require.Equal(t, "CommandExecError", err.EName)
	case <-time.After(10 * time.Second):
		require.Fail(t, "foreground command was not cancelled by the request context")
	}
	require.Less(t, time.Since(start), 10*time.Second,
		"command should be killed promptly, not run for its full timeout")
}

// Background commands stay detached even when CancelOnDisconnect is set.
func TestExecute_BackgroundCommandIgnoresCancelOnDisconnect(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("bash not available on windows")
	}
	requireBash(t)

	c := NewController("", "")
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()

	var id string
	req := &ExecuteCodeRequest{
		Language:           BackgroundCommand,
		Code:               "sleep 1; printf detached",
		Cwd:                t.TempDir(),
		Timeout:            5 * time.Second,
		CancelOnDisconnect: true,
		RequestContext:     parent,
		Hooks: ExecuteResultHook{
			OnExecuteInit: func(commandID string) { id = commandID },
		},
	}
	req.SetDefaultHooks()

	require.NoError(t, c.Execute(req))
	cancelParent()

	require.Eventually(t, func() bool {
		status, err := c.GetCommandStatus(id)
		return err == nil && !status.Running
	}, 5*time.Second, 10*time.Millisecond)
	status, err := c.GetCommandStatus(id)
	require.NoError(t, err)
	require.Equal(t, 0, *status.ExitCode)
	output, _, err := c.SeekBackgroundCommandOutput(id, 0)
	require.NoError(t, err)
	require.Equal(t, "detached", string(output))
}
