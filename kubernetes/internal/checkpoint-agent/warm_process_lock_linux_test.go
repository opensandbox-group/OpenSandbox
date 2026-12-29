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

package checkpointagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Removing command FD inheritance must allow the second lock after SIGKILL,
// while the original child is still active: precisely the unsafe crash race.
func TestWarmCommandLockSurvivesParentExit(t *testing.T) {
	const roleEnv, rootEnv = "OSB_TEST_WARM_CHILD_ROLE", "OSB_TEST_WARM_CHILD_ROOT"
	root, role := os.Getenv(rootEnv), os.Getenv(roleEnv)
	executable, err := os.Executable()
	require.NoError(t, err)
	if role == "child" {
		require.NoError(t, os.WriteFile(filepath.Join(root, "child-ready"), []byte("ready"), 0o600))
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(root, "release-child")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("child was not released within test deadline")
	}
	if role == "parent" {
		ctx, release, err := acquireWarmMappingLock(context.Background(), root, "mapping-crash")
		require.NoError(t, err)
		defer release()
		t.Setenv(roleEnv, "child")
		output, err := execCommand(ctx, executable, "-test.run=^TestWarmCommandLockSurvivesParentExit$", "-test.timeout=12s")
		require.NoError(t, err, "%s", output)
		return
	}
	root = t.TempDir()
	t.Setenv(rootEnv, root)
	t.Setenv(roleEnv, "parent")
	cmd := exec.Command(executable, "-test.run=^TestWarmCommandLockSurvivesParentExit$", "-test.timeout=15s")
	cmd.Env = os.Environ()
	require.NoError(t, cmd.Start())
	defer func() {
		_ = os.WriteFile(filepath.Join(root, "release-child"), []byte("done"), 0o600)
		_ = cmd.Process.Kill()
	}()
	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(root, "child-ready")); err == nil {
			ready = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.True(t, ready, "helper did not reach the child boundary")
	require.NoError(t, cmd.Process.Kill())
	require.Error(t, cmd.Wait())
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, release, err := acquireWarmMappingLock(ctx, root, "mapping-crash")
	if err == nil {
		release()
	}
	require.ErrorIs(t, err, context.DeadlineExceeded, "surviving child lost its mapping lock")
	require.NoError(t, os.WriteFile(filepath.Join(root, "release-child"), []byte("done"), 0o600))
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	_, release2, err := acquireWarmMappingLock(ctx2, root, "mapping-crash")
	require.NoError(t, err, "completed child did not release the inherited lock")
	release2()
}
