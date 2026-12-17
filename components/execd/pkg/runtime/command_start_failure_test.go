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
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A command that fails to start has a status, finished with exit code 255,
// under the id its init event reported, whether it ran in the foreground or
// the background.
func TestCommandThatFailsToStartHasStatus(t *testing.T) {
	notExecutable := filepath.Join(t.TempDir(), "not-executable")
	require.NoError(t, os.WriteFile(notExecutable, []byte("#!/bin/sh\n"), 0o644))

	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprint(background), func(t *testing.T) {
			c := NewController("", "")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var id string
			req := &ExecuteCodeRequest{
				Argv: []string{notExecutable},
				Hooks: ExecuteResultHook{
					OnExecuteInit: func(s string) { id = s },
				},
			}
			req.SetDefaultHooks()
			if background {
				require.Error(t, c.runBackgroundCommand(ctx, cancel, req))
			} else {
				require.NoError(t, c.runCommand(ctx, req))
			}
			require.NotEmpty(t, id)

			status, err := c.GetCommandStatus(id)
			require.NoError(t, err)
			require.False(t, status.Running)
			require.NotNil(t, status.ExitCode)
			require.Equal(t, 255, *status.ExitCode)
			require.Contains(t, status.Error, "permission denied")
		})
	}
}
