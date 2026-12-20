//go:build !linux && !windows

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

// managedProcess fallback for non-Linux Unix platforms: degrades to plain
// Cmd.Start/Cmd.Wait so the shared launch paths keep compiling. Unlike Linux's
// waitid(WNOWAIT) barrier (command_wait_linux.go), this fallback marks exited
// only after Cmd.Wait returns and therefore still leaves the reaped-but-not-marked
// PGID reuse window open. It is compile/test compatibility support rather than a
// production fix (sandbox containers and isolated sessions run on Linux).
// Windows does not compile these — nothing there uses the managed-process
// launch paths.

package runtime

import (
	"os/exec"
	"sync"
)

type managedProcess struct {
	cmd     *exec.Cmd
	stateMu sync.Mutex
	exited  bool
}

func newManagedProcess(cmd *exec.Cmd) *managedProcess {
	return &managedProcess{cmd: cmd}
}

// Wait reaps cmd and then marks exited. This non-Linux compatibility fallback
// intentionally omits Linux's pre-reap WNOWAIT barrier (see file comment).
func (mp *managedProcess) Wait() error {
	err := mp.cmd.Wait()
	mp.stateMu.Lock()
	mp.exited = true
	mp.stateMu.Unlock()
	return err
}

func (mp *managedProcess) Cancel(cancel func()) {
	mp.stateMu.Lock()
	defer mp.stateMu.Unlock()
	if !mp.exited {
		cancel()
	}
}

func (mp *managedProcess) ExitCode() int {
	if mp.cmd.ProcessState == nil {
		return -1
	}
	return mp.cmd.ProcessState.ExitCode()
}

type launchOption func(*managedProcess)

func withPreReap(fn func()) launchOption {
	return func(*managedProcess) {}
}

func withBeforeReap(fn func()) launchOption {
	return func(*managedProcess) {}
}

func withDeferredReap() launchOption {
	return func(*managedProcess) {}
}

func (mp *managedProcess) forceReleaseCh() <-chan struct{} {
	return nil
}


// withoutHardening is a no-op off Linux (the floor never applies there).
func withoutHardening() launchOption {
	return func(*managedProcess) {}
}

func launchManagedWith(cmd *exec.Cmd, startFn func() error, opts ...launchOption) (*managedProcess, error) {
	if err := startFn(); err != nil {
		return nil, err
	}
	return newManagedProcess(cmd), nil
}

func launchManaged(cmd *exec.Cmd, opts ...launchOption) (*managedProcess, error) {
	return launchManagedWith(cmd, cmd.Start, opts...)
}

// initModeActive is always false off Linux: init mode never runs there.
func initModeActive() bool {
	return false
}
