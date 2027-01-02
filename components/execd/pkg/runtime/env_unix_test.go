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

//go:build unix

package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCommandRunsWithFIFOAtEnvFilePath(t *testing.T) {
	for _, tc := range []struct {
		name   string
		writer bool
	}{
		{"no_writer", false},
		{"writer", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fifo := filepath.Join(t.TempDir(), "env")
			require.NoError(t, unix.Mkfifo(fifo, 0o644))
			t.Setenv("EXECD_ENVS", fifo)
			if tc.writer {
				// O_RDWR keeps a writer attached without waiting for a reader.
				w, err := os.OpenFile(fifo, os.O_RDWR, 0)
				require.NoError(t, err)
				defer w.Close()
				_, err = w.WriteString("FOO=1\n") // fits in the pipe buffer
				require.NoError(t, err)
				// The close ends a read of the FIFO, so FOO=1 would show up below.
				defer time.AfterFunc(time.Second, func() { w.Close() }).Stop()
			}

			var output string
			req := &ExecuteCodeRequest{Language: Command, Code: "echo [$FOO]", Timeout: 5 * time.Second}
			req.SetDefaultHooks()
			req.Hooks.OnExecuteStdout = func(s string) { output += s }
			done := make(chan error, 1)
			go func() { done <- NewController("", "").Execute(req) }()
			select {
			case err := <-done:
				require.NoError(t, err)
				require.Equal(t, "[]", strings.TrimSpace(output))
			case <-time.After(10 * time.Second):
				t.Fatal("command blocked on the env file")
			}
		})
	}
}
