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
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/config"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/types"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/task-executor/utils"
	api "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/task-executor"
)

func setupTestExecutor(t *testing.T) (Executor, string) {
	dataDir := t.TempDir()
	cfg := &config.Config{
		DataDir:           dataDir,
		EnableSidecarMode: false,
	}
	executor, err := NewProcessExecutor(cfg)
	if err != nil {
		t.Fatalf("Failed to create executor: %v", err)
	}
	return executor, dataDir
}

// skipIfBinaryMissing skips the test when the given command is not available
// on the host (e.g. running on a non-Linux/Unix system without sh or sleep).
func skipIfBinaryMissing(t *testing.T, cmd string) {
	if _, err := exec.LookPath(cmd); err != nil {
		t.Skipf("%s not found, skipping process executor test", cmd)
	}
}

func TestProcessExecutor_UseNsenterForProcess(t *testing.T) {
	tests := []struct {
		name              string
		enableSidecarMode bool
		execMode          api.ExecMode
		want              bool
	}{
		{name: "local config with default mode", want: false},
		{name: "sidecar config with default mode", enableSidecarMode: true, want: true},
		{name: "local config overridden by Local", execMode: api.ExecModeLocal, want: false},
		{name: "sidecar config overridden by Local", enableSidecarMode: true, execMode: api.ExecModeLocal, want: false},
		{name: "local config overridden by Remote", execMode: api.ExecModeRemote, want: true},
		{name: "sidecar config overridden by Remote", enableSidecarMode: true, execMode: api.ExecModeRemote, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			executor := &processExecutor{config: &config.Config{EnableSidecarMode: tt.enableSidecarMode}}
			process := &api.Process{ExecMode: tt.execMode}
			assert.Equal(t, tt.want, executor.useNsenterForProcess(process))
		})
	}
}

func TestProcessExecutor_Lifecycle(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	// 1. Create a task that runs for a while
	task := &types.Task{
		Name: "long-running",
		Process: &api.Process{
			Command: []string{"/bin/sh", "-c", "sleep 10"},
		},
	}

	// Create task directory manually (normally handled by store)

	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	// 2. Start
	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Wait for process to fully start and PID file to be written
	time.Sleep(100 * time.Millisecond)

	// 3. Inspect (Running)
	status, err := executor.Inspect(ctx, task)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if status.State != types.TaskStateRunning {
		t.Errorf("Task should be running, got: %s", status.State)
	}

	// 4. Stop
	if err := executor.Stop(ctx, task); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	// 5. Inspect (Terminated)
	// Wait for exit file to be written
	time.Sleep(200 * time.Millisecond)
	status, err = executor.Inspect(ctx, task)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	// sleep command killed by signal results in non-zero exit code, so it's Failed
	if status.State != types.TaskStateFailed {
		t.Errorf("Task should be failed (terminated), got: %s", status.State)
	}
}

func TestProcessExecutor_StopWaitsForGracefulShutdown(t *testing.T) {
	skipIfBinaryMissing(t, "sh")
	t.Parallel()

	executor, dataDir := setupTestExecutor(t)
	ctx := context.Background()
	readyPath := filepath.Join(dataDir, "ready")
	donePath := filepath.Join(dataDir, "done")
	task := startSignalTask(t, executor, "graceful", fmt.Sprintf(
		`trap 'sleep 1; touch %s; exit 0' TERM; touch %s; while :; do sleep 0.1; done`, donePath, readyPath))
	waitForFile(t, readyPath)

	require.NoError(t, executor.Stop(ctx, task))

	assert.FileExists(t, donePath, "Stop returned before the process had shut down")
	status, err := executor.Inspect(ctx, task)
	require.NoError(t, err)
	assert.Equal(t, types.TaskStateFailed, status.State)
	require.Len(t, status.SubStatuses, 1)
	assert.Equal(t, 143, status.SubStatuses[0].ExitCode)
}

// This test waits out the full grace period that Stop gives a process before
// SIGKILL.
func TestProcessExecutor_StopKillsProcessThatIgnoresSIGTERM(t *testing.T) {
	skipIfBinaryMissing(t, "sh")
	t.Parallel()

	executor, dataDir := setupTestExecutor(t)
	readyPath := filepath.Join(dataDir, "ready")
	heartbeatPath := filepath.Join(dataDir, "heartbeat")
	task := startSignalTask(t, executor, "stubborn", fmt.Sprintf(
		`trap '' TERM; touch %s; while :; do touch %s; sleep 0.1; done`, readyPath, heartbeatPath))
	waitForFile(t, readyPath)

	require.NoError(t, executor.Stop(context.Background(), task))

	// SIGKILL is delivered asynchronously. Once it has landed, nothing
	// recreates the heartbeat.
	require.Eventually(t, func() bool {
		_ = os.Remove(heartbeatPath)
		time.Sleep(500 * time.Millisecond)
		_, err := os.Stat(heartbeatPath)
		return errors.Is(err, os.ErrNotExist)
	}, 5*time.Second, 10*time.Millisecond, "the process is still running after Stop")
}

// startSignalTask starts a shell script as a task and kills its process group
// when the test ends.
func startSignalTask(t *testing.T, executor Executor, name, script string) *types.Task {
	t.Helper()
	task := &types.Task{
		Name:    name,
		Process: &api.Process{Command: []string{"/bin/sh", "-c", script}},
	}
	taskDir, err := utils.SafeJoin(executor.(*processExecutor).rootDir, name)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(taskDir, 0755))
	require.NoError(t, executor.Start(context.Background(), task))

	pidData, err := os.ReadFile(filepath.Join(taskDir, pidFile))
	require.NoError(t, err)
	pid, err := strconv.Atoi(string(pidData))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
	return task
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
}

func TestProcessExecutor_ShortLived(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	task := &types.Task{
		Name: "short-lived",
		Process: &api.Process{
			Command: []string{"echo", "done"},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Wait for process to finish
	time.Sleep(200 * time.Millisecond)

	status, err := executor.Inspect(ctx, task)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if status.State != types.TaskStateSucceeded {
		t.Errorf("Task should be succeeded, got: %s", status.State)
	}
	assert.NotEmpty(t, status.SubStatuses)
	if status.SubStatuses[0].ExitCode != 0 {
		t.Errorf("Exit code should be 0, got %d", status.SubStatuses[0].ExitCode)
	}
}

func TestProcessExecutor_Failure(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	task := &types.Task{
		Name: "failing-task",
		Process: &api.Process{
			Command: []string{"/bin/sh", "-c", "exit 1"},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	time.Sleep(200 * time.Millisecond)

	status, err := executor.Inspect(ctx, task)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if status.State != types.TaskStateFailed {
		t.Errorf("Task should be failed")
	}
	assert.NotEmpty(t, status.SubStatuses)
	if status.SubStatuses[0].ExitCode != 1 {
		t.Errorf("Exit code should be 1, got %d", status.SubStatuses[0].ExitCode)
	}
}

func TestProcessExecutor_InvalidArgs(t *testing.T) {
	exec, _ := setupTestExecutor(t)
	ctx := context.Background()

	// Nil task
	if err := exec.Start(ctx, nil); err == nil {
		t.Error("Start should fail with nil task")
	}

	// Missing process spec
	task := &types.Task{
		Name:    "invalid",
		Process: &api.Process{},
	}
	if err := exec.Start(ctx, task); err == nil {
		t.Error("Start should fail with missing process spec")
	}
}

func TestShellEscape(t *testing.T) {
	tests := []struct {
		input    []string
		expected string
	}{
		{[]string{"echo", "hello"}, "'echo' 'hello'"},
		{[]string{"echo", "hello world"}, "'echo' 'hello world'"},
		{[]string{"foo'bar"}, "'foo'\\''bar'"},
	}

	for _, tt := range tests {
		got := shellEscape(tt.input)
		if got != tt.expected {
			t.Errorf("shellEscape(%v) = %q, want %q", tt.input, got, tt.expected)
		}
	}
}

func TestNewExecutor(t *testing.T) {
	// 1. Container mode + Host Mode
	cfg := &config.Config{}
	e, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("NewExecutor(container) failed: %v", err)
	}
	if _, ok := e.(*compositeExecutor); !ok {
		t.Error("NewExecutor should return CompositeExecutor")
	}

	// 2. Process mode only
	cfg = &config.Config{
		DataDir: t.TempDir(),
	}
	e, err = NewExecutor(cfg)
	if err != nil {
		t.Fatalf("NewExecutor(process) failed: %v", err)
	}
	if _, ok := e.(*compositeExecutor); !ok {
		t.Error("NewExecutor should return CompositeExecutor")
	}

	// 3. Nil config
	if _, err := NewExecutor(nil); err == nil {
		t.Error("NewExecutor should fail with nil config")
	}
}

func TestProcessExecutor_EnvInheritance(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	// 1. Setup Host Environment
	expectedHostVar := "HOST_TEST_VAR=host_value"
	os.Setenv("HOST_TEST_VAR", "host_value")
	defer os.Unsetenv("HOST_TEST_VAR")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	// 2. Define Task with Custom Env
	task := &types.Task{
		Name: "env-test",
		Process: &api.Process{
			Command: []string{"env"},
			Env: []corev1.EnvVar{
				{Name: "TASK_TEST_VAR", Value: "task_value"},
			},
		},
	}
	expectedTaskVar := "TASK_TEST_VAR=task_value"

	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	// 3. Start Task
	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// 4. Wait for completion
	time.Sleep(200 * time.Millisecond)

	status, err := executor.Inspect(ctx, task)
	assert.Nil(t, err)
	assert.Equal(t, types.TaskStateSucceeded, status.State)

	// 5. Verify Output
	stdoutPath := filepath.Join(taskDir, stdoutFile)
	output, err := os.ReadFile(stdoutPath)
	assert.Nil(t, err)
	outputStr := string(output)

	assert.Contains(t, outputStr, expectedHostVar, "Should inherit host environment variables")
	assert.Contains(t, outputStr, expectedTaskVar, "Should include task-specific environment variables")
}

func TestProcessExecutor_TimeoutDetection(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	timeoutSec := int64(2)
	task := &types.Task{
		Name: "timeout-task",
		Process: &api.Process{
			Command:        []string{"sleep", "30"},
			TimeoutSeconds: &timeoutSec,
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Wait for timeout to be detected (2 seconds + margin)
	time.Sleep(2500 * time.Millisecond)

	status, err := executor.Inspect(ctx, task)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}

	assert.Equal(t, types.TaskStateTimeout, status.State, "Task should be in Timeout state")
	assert.NotEmpty(t, status.SubStatuses)
	assert.Equal(t, "TaskTimeout", status.SubStatuses[0].Reason)
	assert.Contains(t, status.SubStatuses[0].Message, "timeout of 2 seconds")

	executor.Stop(ctx, task)
}

func TestProcessExecutor_TimeoutNotExceeded(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	ctx := context.Background()

	timeoutSec := int64(10)
	task := &types.Task{
		Name: "quick-task",
		Process: &api.Process{
			Command:        []string{"echo", "done"},
			TimeoutSeconds: &timeoutSec,
		},
	}
	taskDir, err := utils.SafeJoin(executor.(*processExecutor).rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Wait for process to complete
	time.Sleep(200 * time.Millisecond)

	status, err := executor.Inspect(ctx, task)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}

	assert.Equal(t, types.TaskStateSucceeded, status.State, "Task should be Succeeded, not Timeout")
}

func TestProcessExecutor_PreStartHook(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	markerFile := filepath.Join(pExecutor.rootDir, "prestart-marker")

	task := &types.Task{
		Name: "prestart-test",
		Process: &api.Process{
			Command: []string{"echo", "main-process"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", "echo prestart-executed > " + markerFile},
					},
				},
			},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	// Start should execute preStart hook first, then main process
	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Wait for completion
	time.Sleep(300 * time.Millisecond)

	data, err := os.ReadFile(markerFile)
	assert.Nil(t, err, "preStart hook should have created marker file")
	assert.Contains(t, string(data), "prestart-executed")

	status, err := executor.Inspect(ctx, task)
	assert.Nil(t, err)
	assert.Equal(t, types.TaskStateSucceeded, status.State)
}

func TestProcessExecutor_PreStartHookFailure(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	task := &types.Task{
		Name: "prestart-fail-test",
		Process: &api.Process{
			Command: []string{"echo", "should-not-run"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", "exit 1"},
					},
				},
			},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	// Start should fail because preStart hook fails
	err = executor.Start(ctx, task)
	assert.NotNil(t, err, "Start should fail when preStart hook fails")
	assert.Contains(t, err.Error(), "preStart hook failed")

	var startErr *types.StartError
	assert.True(t, errors.As(err, &startErr), "error should be *types.StartError")
	assert.Equal(t, types.ReasonPreStartHookFailed, startErr.Reason)

	// Main process should not have started (no pid file)
	pidPath := filepath.Join(taskDir, pidFile)
	_, err = os.ReadFile(pidPath)
	assert.NotNil(t, err, "PID file should not exist when preStart hook fails")
}

func TestProcessExecutor_PreStartHookOutlivesCanceledRequest(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	dir := t.TempDir()
	hookStarted := filepath.Join(dir, "started")
	hookRelease := filepath.Join(dir, "release")

	task := &types.Task{
		Name: "prestart-canceled-request",
		Process: &api.Process{
			Command: []string{"true"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", fmt.Sprintf(
							"touch %s; while [ ! -e %s ]; do sleep 0.02; done", hookStarted, hookRelease)},
					},
					TimeoutSeconds: ptr.To(int64(10)),
				},
			},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(taskDir, 0755))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startErr := make(chan error, 1)
	go func() { startErr <- executor.Start(ctx, task) }()

	require.Eventually(t, func() bool {
		_, err := os.Stat(hookStarted)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "hook should start")
	cancel()
	select {
	case err := <-startErr:
		t.Fatalf("Start returned before the hook finished: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	require.NoError(t, os.WriteFile(hookRelease, nil, 0644))

	require.NoError(t, <-startErr)
	require.FileExists(t, filepath.Join(taskDir, pidFile), "main process should start after the hook")
}

func TestProcessExecutor_PreStartHookIgnoresCallerDeadline(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	task := &types.Task{
		Name: "prestart-caller-deadline",
		Process: &api.Process{
			Command: []string{"true"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{Command: []string{"sleep", "0.3"}},
				},
			},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(taskDir, 0755))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.NoError(t, executor.Start(ctx, task))
	require.Error(t, ctx.Err(), "the deadline should pass while the hook runs")
}

func TestExecLifecycleHook_CancellationIsNotTimeout(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	task := &types.Task{Name: "hook-canceled"}
	hook := &api.LifecycleHandler{
		Exec:           &api.ExecAction{Command: []string{"sleep", "30"}},
		TimeoutSeconds: ptr.To(int64(10)),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	err := pExecutor.execLifecycleHook(ctx, task, hook, 0)
	require.ErrorContains(t, err, "lifecycle hook failed")
	require.NotErrorIs(t, err, context.DeadlineExceeded)
}

func TestExecLifecycleHook_DefaultTimeout(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	task := &types.Task{Name: "hook-default-timeout"}

	for _, timeoutSeconds := range []*int64{nil, ptr.To(int64(0))} {
		hook := &api.LifecycleHandler{
			Exec:           &api.ExecAction{Command: []string{"sleep", "30"}},
			TimeoutSeconds: timeoutSeconds,
		}
		err := pExecutor.execLifecycleHook(context.Background(), task, hook, time.Second)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "timed out after 1s")
	}

	hook := &api.LifecycleHandler{
		Exec:           &api.ExecAction{Command: []string{"sleep", "0.3"}},
		TimeoutSeconds: ptr.To(int64(10)),
	}
	require.NoError(t, pExecutor.execLifecycleHook(context.Background(), task, hook, 50*time.Millisecond),
		"timeoutSeconds should replace the default")
}

func TestProcessExecutor_PostStopHook(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	markerFile := filepath.Join(pExecutor.rootDir, "poststop-marker")

	task := &types.Task{
		Name: "poststop-test",
		Process: &api.Process{
			Command: []string{"/bin/sh", "-c", "sleep 10"},
			Lifecycle: &api.ProcessLifecycle{
				PostStop: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", "echo poststop-executed > " + markerFile},
					},
				},
			},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	// Start the task
	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	time.Sleep(100 * time.Millisecond)
	status, err := executor.Inspect(ctx, task)
	assert.Nil(t, err)
	assert.Equal(t, types.TaskStateRunning, status.State)

	// Stop should execute postStop hook after main process stops
	if err := executor.Stop(ctx, task); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	time.Sleep(200 * time.Millisecond)
	data, err := os.ReadFile(markerFile)
	assert.Nil(t, err, "postStop hook should have created marker file")
	assert.Contains(t, string(data), "poststop-executed")
}

func TestProcessExecutor_StopSkipsStalePIDWhenExitMarkerExists(t *testing.T) {
	skipIfBinaryMissing(t, "sleep")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)

	unrelated := exec.Command("sleep", "30")
	if err := unrelated.Start(); err != nil {
		t.Fatalf("failed to start unrelated process: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- unrelated.Wait()
	}()
	unrelatedExited := false
	defer func() {
		if unrelatedExited {
			return
		}
		_ = unrelated.Process.Kill()
		<-waitCh
	}()

	markerFile := filepath.Join(pExecutor.rootDir, "poststop-after-exit-marker")
	task := &types.Task{
		Name: "terminal-task-with-stale-pid",
		Process: &api.Process{
			Lifecycle: &api.ProcessLifecycle{
				PostStop: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", "echo poststop-executed > " + markerFile},
					},
				},
			},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.NoError(t, err)
	assert.NoError(t, os.MkdirAll(taskDir, 0755))
	assert.NoError(t, os.WriteFile(filepath.Join(taskDir, exitFile), []byte("0"), 0644))
	assert.NoError(t, os.WriteFile(
		filepath.Join(taskDir, pidFile),
		[]byte(strconv.Itoa(unrelated.Process.Pid)),
		0644,
	))

	assert.NoError(t, pExecutor.Stop(context.Background(), task))
	data, err := os.ReadFile(markerFile)
	assert.NoError(t, err)
	assert.Contains(t, string(data), "poststop-executed")

	select {
	case waitErr := <-waitCh:
		unrelatedExited = true
		t.Errorf("unrelated process referenced by stale PID was terminated: %v", waitErr)
	case <-time.After(200 * time.Millisecond):
	}
}

// writeTaskFiles fakes the shim's pid and exit files for a task.
func writeTaskFiles(t *testing.T, rootDir, name string, pid int, exitData string) {
	t.Helper()
	taskDir, err := utils.SafeJoin(rootDir, name)
	assert.NoError(t, err)
	assert.NoError(t, os.MkdirAll(taskDir, 0755))
	assert.NoError(t, os.WriteFile(filepath.Join(taskDir, pidFile), []byte(strconv.Itoa(pid)), 0644))
	assert.NoError(t, os.WriteFile(filepath.Join(taskDir, exitFile), []byte(exitData), 0644))
}

func TestProcessExecutor_InspectEmptyExitFileWhileRunning(t *testing.T) {
	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)

	// The shim has created the exit file but not written the code yet.
	task := &types.Task{Name: "exit-file-being-written"}
	writeTaskFiles(t, pExecutor.rootDir, task.Name, os.Getpid(), "")

	status, err := executor.Inspect(context.Background(), task)
	assert.NoError(t, err)
	assert.Equal(t, types.TaskStateRunning, status.State)
}

func TestProcessExecutor_InspectEmptyExitFileAfterCrash(t *testing.T) {
	skipIfBinaryMissing(t, "true")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)

	exited := exec.Command("true")
	assert.NoError(t, exited.Run())

	// The shim was killed between creating the exit file and writing to it.
	task := &types.Task{Name: "exit-file-left-empty"}
	writeTaskFiles(t, pExecutor.rootDir, task.Name, exited.Process.Pid, "")

	status, err := executor.Inspect(context.Background(), task)
	assert.NoError(t, err)
	assert.Equal(t, types.TaskStateFailed, status.State)
	assert.Equal(t, "ProcessCrashed", status.SubStatuses[0].Reason)
}

func TestProcessExecutor_LifecycleExecModeLocal(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	// Even with EnableSidecarMode=true, ExecModeLocal should run locally
	dataDir := t.TempDir()
	cfg := &config.Config{
		DataDir:           dataDir,
		EnableSidecarMode: false, // Can't test nsenter without /proc, but verify Local works
	}
	executor, err := NewProcessExecutor(cfg)
	assert.Nil(t, err)
	ctx := context.Background()

	markerFile := filepath.Join(dataDir, "local-hook-marker")

	task := &types.Task{
		Name: "execmode-local-test",
		Process: &api.Process{
			Command: []string{"echo", "main"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", "echo local-hook > " + markerFile},
					},
					ExecMode: api.ExecModeLocal,
				},
			},
		},
	}

	taskDir, err := utils.SafeJoin(dataDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	time.Sleep(300 * time.Millisecond)

	data, err := os.ReadFile(markerFile)
	assert.Nil(t, err)
	assert.Contains(t, string(data), "local-hook")
}

func TestProcessExecutor_LifecycleHookDefaultExecModeIsLocalInSidecarMode(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	dataDir := t.TempDir()
	cfg := &config.Config{
		DataDir:           dataDir,
		EnableSidecarMode: true,
		MainContainerName: "sandbox",
	}
	executor, err := NewProcessExecutor(cfg)
	assert.Nil(t, err)
	ctx := context.Background()

	markerFile := filepath.Join(dataDir, "default-local-hook-marker")
	task := &types.Task{
		Name: "hook-default-local-test",
		Process: &api.Process{
			Command:  []string{"echo", "main"},
			ExecMode: api.ExecModeLocal,
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", "echo local-default > " + markerFile},
					},
				},
			},
		},
	}

	taskDir, err := utils.SafeJoin(dataDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	time.Sleep(300 * time.Millisecond)
	data, err := os.ReadFile(markerFile)
	assert.Nil(t, err)
	assert.Contains(t, string(data), "local-default")
}

func TestProcessExecutor_NoTimeout(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	// Task without timeout setting
	task := &types.Task{
		Name: "no-timeout-task",
		Process: &api.Process{
			Command: []string{"sleep", "1"},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	if err := executor.Start(ctx, task); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Inspect immediately
	status, err := executor.Inspect(ctx, task)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}

	assert.Equal(t, types.TaskStateRunning, status.State, "Task should be Running when no timeout is set")

	executor.Stop(ctx, task)
}

func TestProcessExecutor_LifecycleHookTimeout(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	timeoutSec := int64(1)
	task := &types.Task{
		Name: "hook-timeout-test",
		Process: &api.Process{
			Command: []string{"echo", "main"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", "sleep 30"},
					},
					TimeoutSeconds: &timeoutSec,
				},
			},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	start := time.Now()
	err = executor.Start(ctx, task)
	elapsed := time.Since(start)

	assert.NotNil(t, err, "Start should fail when preStart hook times out")
	assert.Contains(t, err.Error(), "timed out", "Error should mention timeout")
	assert.Less(t, elapsed, 5*time.Second, "Should fail within a reasonable time after timeout")

	var startErr *types.StartError
	assert.True(t, errors.As(err, &startErr))
	assert.Equal(t, types.ReasonPreStartHookFailed, startErr.Reason)
}

func TestProcessExecutor_LifecycleHookStderrCaptured(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	task := &types.Task{
		Name: "hook-stderr-test",
		Process: &api.Process{
			Command: []string{"echo", "main"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", "echo 'mount error: device busy' >&2; exit 1"},
					},
				},
			},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	err = executor.Start(ctx, task)
	assert.NotNil(t, err)
	// The stderr output should be included in the error message
	assert.Contains(t, err.Error(), "mount error: device busy",
		"stderr from failed hook should be included in error message")
}

func TestProcessExecutor_LifecycleHookOutputIsBounded(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)

	script := `
		printf 'BEGIN_MARKER\n'
		i=0
		while [ "$i" -lt 9000 ]; do printf 'a'; i=$((i + 1)); done
		printf '\nMIDDLE_MARKER\n'
		i=0
		while [ "$i" -lt 9000 ]; do printf 'z'; i=$((i + 1)); done
		printf '\nEND_MARKER\n' >&2
		exit 1
	`
	task := &types.Task{Name: "hook-large-output-test"}
	hook := &api.LifecycleHandler{
		Exec: &api.ExecAction{Command: []string{"/bin/sh", "-c", script}},
	}

	err := pExecutor.execLifecycleHook(context.Background(), task, hook, 0)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "BEGIN_MARKER")
	assert.Contains(t, err.Error(), "END_MARKER")
	assert.NotContains(t, err.Error(), "MIDDLE_MARKER")
	assert.Contains(t, err.Error(), "output truncated; showing first 8 KiB and last 8 KiB")
	assert.LessOrEqual(t, len(err.Error()), 17*1024)
}

func TestProcessExecutor_LifecycleHookTimeoutZero_NoDeadline(t *testing.T) {
	skipIfBinaryMissing(t, "sh")

	executor, _ := setupTestExecutor(t)
	pExecutor := executor.(*processExecutor)
	ctx := context.Background()

	// TimeoutSeconds = 0 means no timeout — hook that finishes quickly should succeed.
	zero := int64(0)
	markerFile := filepath.Join(pExecutor.rootDir, "zero-timeout-marker")
	task := &types.Task{
		Name: "hook-zero-timeout",
		Process: &api.Process{
			Command: []string{"echo", "main"},
			Lifecycle: &api.ProcessLifecycle{
				PreStart: &api.LifecycleHandler{
					Exec: &api.ExecAction{
						Command: []string{"/bin/sh", "-c", "echo ok > " + markerFile},
					},
					TimeoutSeconds: &zero,
				},
			},
		},
	}
	taskDir, err := utils.SafeJoin(pExecutor.rootDir, task.Name)
	assert.Nil(t, err)
	os.MkdirAll(taskDir, 0755)

	assert.Nil(t, executor.Start(ctx, task))

	time.Sleep(300 * time.Millisecond)
	data, err := os.ReadFile(markerFile)
	assert.Nil(t, err)
	assert.Contains(t, string(data), "ok")
}
