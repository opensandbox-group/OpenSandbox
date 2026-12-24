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
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/runtime"
)

type Result struct {
	StartedAt  time.Time
	ExitCode   int
	Duration   time.Duration
	TimedOut   bool
	Incomplete bool
	Err        error
}

func RunHook(parent context.Context, hook Hook) Result {
	return runHook(parent, hook, os.Stdout, os.Stderr)
}

// runHook runs the hook with the given output sinks. A sink that is not a file
// is fed through a pipe, so the hook is not done until its process exits and
// every writer of that pipe is gone; WaitDelay keeps a background writer that
// the hook left behind from holding the hook open until its timeout.
func runHook(parent context.Context, hook Hook, stdout, stderr io.Writer) Result {
	if len(hook.Command) == 0 {
		return Result{ExitCode: -1, Err: errors.New("hook command must not be empty")}
	}
	ctx, cancel := context.WithTimeout(parent, hook.timeout())
	defer cancel()

	cmd := exec.Command(hook.Command[0], hook.Command[1:]...)
	cmd.Env = sanitizedHookEnvironment()
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	_, stdoutIsFile := stdout.(*os.File)
	_, stderrIsFile := stderr.(*os.File)
	if !stdoutIsFile || !stderrIsFile {
		cmd.WaitDelay = hookPipeCloseGrace
	}
	prepareCommand(cmd)

	started := time.Now()
	exitCode, err := runtime.RunManagedCommand(ctx, cmd, func() { terminateCommand(cmd) })
	if ctx.Err() == nil {
		err = withoutWaitDelay(err)
	}

	result := Result{StartedAt: started, ExitCode: exitCode, Duration: time.Since(started), Err: err}
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		result.TimedOut = true
	}
	result.Incomplete = errors.Is(err, runtime.ErrManagedCommandCancelTimeout)
	return result
}

// withoutWaitDelay drops exec.ErrWaitDelay. It only reports that a descendant
// kept the output pipes open after the hook's own process had exited.
func withoutWaitDelay(err error) error {
	if !errors.Is(err, exec.ErrWaitDelay) {
		return err
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr
	}
	return nil
}

func sanitizedHookEnvironment() []string {
	return runtime.UserProcessEnvironment()
}

// RunPreStart runs the configured preStart hook, if any, and tracks the outcome
// as the startup state.
func (s *Startup) RunPreStart(ctx context.Context, cfg *Config) error {
	if cfg == nil || cfg.PreStart == nil {
		s.setState(StartupSucceeded)
		return nil
	}
	s.setState(StartupRunning)
	result := RunHook(ctx, *cfg.PreStart)
	s.finishPreStart(result)
	if result.TimedOut {
		return fmt.Errorf("command %v timed out after %s: %w", cfg.PreStart.Command, cfg.PreStart.timeout(), result.Err)
	}
	if result.Err != nil {
		if result.ExitCode >= 0 {
			return fmt.Errorf("command %v failed with exit code %d: %w", cfg.PreStart.Command, result.ExitCode, result.Err)
		}
		return fmt.Errorf("command %v failed: %w", cfg.PreStart.Command, result.Err)
	}
	return nil
}
