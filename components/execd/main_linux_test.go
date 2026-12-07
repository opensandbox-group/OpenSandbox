//go:build linux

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

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const stalledSamplerTestDir = "EXECD_STALLED_SAMPLER_TEST_DIR"

func TestInitModeExitsWithStalledSampler(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		stop func(*testing.T, *os.Process, string)
	}{
		{"natural exit", 37, func(t *testing.T, _ *os.Process, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "exit"), nil, 0600))
		}},
		{"SIGTERM", 43, func(t *testing.T, process *os.Process, _ string) {
			require.NoError(t, process.Signal(syscall.SIGTERM))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var output bytes.Buffer
			newCommand := func() *exec.Cmd {
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStalledSamplerInitHelper$")
				// The root test may follow smoke tests that left a non-root command output directory in /tmp.
				cmd.Env = append(os.Environ(),
					stalledSamplerTestDir+"="+dir,
					"TMPDIR="+dir,
					"OTEL_SDK_DISABLED=true",
					"EXECD_LOG_FILE=",
					"EXECD_LIFECYCLE=",
					"EXECD_LIFECYCLE_PATH=",
				)
				cmd.Stdout, cmd.Stderr = &output, &output
				cmd.WaitDelay = time.Second
				return cmd
			}
			cmd := newCommand()
			cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWPID}
			err := cmd.Start()
			pid1 := err == nil
			if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EINVAL) {
				t.Log("PID namespace unavailable; exercising execd's subreaper mode")
				cmd = newCommand()
				err = cmd.Start()
			}
			require.NoError(t, err)
			done := make(chan struct{})
			var waitErr error
			go func() {
				waitErr = cmd.Wait()
				close(done)
			}()
			t.Cleanup(func() {
				_ = os.WriteFile(filepath.Join(dir, "exit"), nil, 0600)
				cancel()
				<-done
				if t.Failed() {
					t.Logf("execd helper output:\n%s", output.String())
				}
			})
			require.Eventually(t, func() bool {
				_, err := os.Stat(filepath.Join(dir, "entrypoint-ready"))
				return err == nil
			}, 10*time.Second, 10*time.Millisecond)
			tc.stop(t, cmd.Process, dir)
			select {
			case <-done:
				var exitErr *exec.ExitError
				require.ErrorAs(t, waitErr, &exitErr, "%s", output.String())
				require.Equal(t, tc.code, exitErr.ExitCode(), "%s", output.String())
				require.Contains(t, output.String(), "sampler did not stop before shutdown deadline")
				if pid1 {
					require.Contains(t, output.String(), "pid=1 mode=pid1")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("execd exit stalled behind a blocked sampler read")
			}
		})
	}
}

func TestStalledSamplerInitHelper(t *testing.T) {
	dir := os.Getenv(stalledSamplerTestDir)
	if dir == "" {
		return
	}
	var pipe [2]int
	require.NoError(t, unix.Pipe2(pipe[:], unix.O_CLOEXEC))
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	os.Args = []string{os.Args[0], "--init", "--runtime-init=false", "--port=0", "--isolation-config=", "--", "sh", "-c", `
		trap 'exit 43' TERM
		: > "$1/entrypoint-ready"
		while [ ! -f "$1/exit" ]; do sleep 0.02; done
		exit 37
	`, "sh", dir}
	os.Exit(run(func(context.Context) <-chan struct{} {
		started := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			close(started)
			// A synchronous read with no writer data models a stalled cgroup read.
			var buf [1]byte
			for {
				if _, err := unix.Read(pipe[0], buf[:]); err != unix.EINTR {
					return
				}
			}
		}()
		<-started
		return done
	}))
}
