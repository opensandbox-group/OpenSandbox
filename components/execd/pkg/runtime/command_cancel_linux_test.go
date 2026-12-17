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

//go:build linux

package runtime

import (
	"bytes"
	"context"
	goruntime "runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// watchCtxGoroutines counts goroutines parked in os/exec's context watcher.
// In init mode nothing calls Cmd.Wait, so a watcher started by Cmd.Start
// blocks forever on its unbuffered result channel.
func watchCtxGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := goruntime.Stack(buf, true)
		if n < len(buf) {
			return bytes.Count(buf[:n], []byte("os/exec.(*Cmd).watchCtx"))
		}
		buf = make([]byte, 2*len(buf))
	}
}

func TestRunBackgroundCommandWithReaperDoesNotLeakWatchCtx(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)
	before := watchCtxGoroutines()

	c := NewController("", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var session string
	req := &ExecuteCodeRequest{
		Code: "exit 0",
		Cwd:  t.TempDir(),
		Hooks: ExecuteResultHook{
			OnExecuteInit: func(s string) { session = s },
		},
	}
	req.SetDefaultHooks()

	require.NoError(t, c.runBackgroundCommand(ctx, cancel, req))
	require.Eventually(t, func() bool {
		status, err := c.GetCommandStatus(session)
		return err == nil && !status.Running
	}, 5*time.Second, 10*time.Millisecond)

	require.LessOrEqual(t, watchCtxGoroutines(), before, "os/exec watchCtx goroutine leaked")
}

func TestBashSessionRunWithReaperDoesNotLeakWatchCtx(t *testing.T) {
	requireBash(t)
	startReaperForTest(t)

	session := newBashSession("", nil)
	t.Cleanup(func() { _ = session.close() })
	require.NoError(t, session.start())
	before := watchCtxGoroutines()

	require.NoError(t, session.run(context.Background(), &ExecuteCodeRequest{
		Code:    "exit 0",
		Timeout: 5 * time.Second,
	}))

	require.LessOrEqual(t, watchCtxGoroutines(), before, "os/exec watchCtx goroutine leaked")
}
