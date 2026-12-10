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

package mitmproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// CA_WORKER_TEST_ENV carries the isolated subprocess update request.
const CA_WORKER_TEST_ENV = "OPENSANDBOX_CA_UPDATE_TEST_WORKER"

type caWorkerRequest struct {
	Canonical                                     []byte
	Local, System, Config, Bundle, Updater, Ready string
	Args                                          []string
}

// Report when the worker subscribes to cancellation after a real lock conflict.
type caWaitContext struct {
	context.Context
	waiting func()
}

func (c caWaitContext) Done() <-chan struct{} {
	c.waiting()
	return c.Context.Done()
}

func TestCAUpdateWorkerProcess(t *testing.T) {
	input := os.Getenv(CA_WORKER_TEST_ENV)
	if input == "" {
		t.Skip("subprocess-only worker")
	}
	var r caWorkerRequest
	require.NoError(t, json.Unmarshal([]byte(input), &r))
	ctx, stop := signal.NotifyContext(t.Context(), unix.SIGTERM)
	defer stop()
	wait := caWaitContext{ctx, sync.OnceFunc(func() { require.NoError(t, os.WriteFile(r.Ready, nil, 0600)) })}
	err := updateMitmCATrust(wait, r.Canonical, caTrustSources{localDir: r.Local, systemDir: r.System, configPath: r.Config}, r.Bundle, r.Updater, r.Args...)
	if ctx.Err() != nil {
		require.ErrorIs(t, err, context.Canceled)
	} else {
		require.NoError(t, err)
	}
}

func startCAWorker(t *testing.T, s *caPathTestStore, canonical []byte, waitForContention bool) (*os.Process, <-chan error) {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	ready := filepath.Join(t.TempDir(), "ready")
	data, err := json.Marshal(caWorkerRequest{canonical, s.local, s.system, s.config, s.bundlePath, s.updater, ready, s.args})
	require.NoError(t, err)
	log, err := os.Create(filepath.Join(t.TempDir(), "worker.log"))
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestCAUpdateWorkerProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), CA_WORKER_TEST_ENV+"="+string(data))
	cmd.Stdout, cmd.Stderr = log, log
	require.NoError(t, cmd.Start())
	require.NoError(t, log.Close()) // The subprocess owns its copy; orphan output must not hold Wait open.
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("CA worker output:\n%s", readCAFixture(t, log.Name()))
		}
	})
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if waitForContention {
		require.Eventually(t, func() bool { _, e := os.Stat(ready); return e == nil }, 5*time.Second, 10*time.Millisecond, "worker did not encounter the held lock")
	}
	return cmd.Process, done
}

func waitCAWorker(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("CA worker did not exit")
	}
	return nil
}

func TestMitmCApathLockSurvivesWorkerOrUpdaterExit(t *testing.T) {
	for _, crash := range []string{"worker", "updater"} {
		t.Run(crash, func(t *testing.T) {
			s := newCApathTestStore(t)
			first, second, operator := generateTestCA(t, "orphan-first"), generateTestCA(t, "orphan-second"), generateTestCA(t, "orphan-operator")
			operatorPath := filepath.Join(s.local, "operator.crt")
			require.NoError(t, os.WriteFile(operatorPath, operator.certPEM, 0644))
			require.NoError(t, updateMitmCATrust(t.Context(), first.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
			firstLeaf, secondLeaf, operatorLeaf := caPathTestLeaf(t, first.certPEM, first.keyPEM), caPathTestLeaf(t, second.certPEM, second.keyPEM), caPathTestLeaf(t, operator.certPEM, operator.keyPEM)
			s.verify(t, firstLeaf, operatorLeaf)
			originalPath := os.Getenv("PATH")
			gate := t.TempDir()
			pids, release := filepath.Join(gate, "pids"), filepath.Join(gate, "release")
			t.Setenv("OPENSANDBOX_CA_TEST_GATE", gate)
			t.Setenv("OPENSANDBOX_CA_TEST_CRASH", crash)
			interceptCApathRehash(t, s, `  set -e
  if [ "$OPENSANDBOX_CA_TEST_CRASH" = updater ]; then exec 1>&- 2>&-; fi
  echo "$PPID $$" > "$OPENSANDBOX_CA_TEST_GATE/writing"
  mv "$OPENSANDBOX_CA_TEST_GATE/writing" "$OPENSANDBOX_CA_TEST_GATE/pids"
  while [ ! -e "$OPENSANDBOX_CA_TEST_GATE/release" ]; do sleep 0.01; done`)
			both := append(append([]byte(nil), first.certPEM...), second.certPEM...)
			old, oldDone := startCAWorker(t, s, both, false)
			lockPath := filepath.Join(s.certs, MITM_CA_UPDATE_LOCK_FILE)
			tryLock := func() error {
				f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
				if err != nil {
					return err
				}
				defer f.Close()
				return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			}
			t.Cleanup(func() {
				require.NoError(t, os.WriteFile(release, nil, 0600))
				require.Eventually(t, func() bool { return tryLock() == nil }, 10*time.Second, 10*time.Millisecond, "updater subtree did not release its lock")
			})
			require.Eventually(t, func() bool { _, e := os.Stat(pids); return e == nil }, 10*time.Second, 10*time.Millisecond)
			var updaterPID, childPID int
			_, err := fmt.Sscan(string(readCAFixture(t, pids)), &updaterPID, &childPID)
			require.NoError(t, err)
			require.Greater(t, updaterPID, 1)
			require.Greater(t, childPID, 1)
			argv := readCAFixture(t, fmt.Sprintf("/proc/%d/cmdline", updaterPID))
			require.Contains(t, strings.Split(string(argv), "\x00"), s.updater)
			target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/3", childPID))
			require.NoError(t, err)
			require.Equal(t, lockPath, target, "rehash inherited the actual update lock")
			if crash == "worker" {
				require.NoError(t, old.Kill())
			} else {
				require.NoError(t, unix.Kill(updaterPID, unix.SIGKILL))
			}
			require.Error(t, waitCAWorker(t, oldDone))
			require.NoError(t, unix.Kill(childPID, 0), "the actual rehash child must outlive the crashed parent")
			require.ErrorIs(t, tryLock(), unix.EWOULDBLOCK)
			paths, err := filepath.Glob(filepath.Join(s.local, "opensandbox-mitmproxy", "*.crt"))
			require.NoError(t, err)
			require.Len(t, paths, 2)
			paths = append(paths, operatorPath, s.bundlePath, s.bundlePath+".new", filepath.Join(s.local, "opensandbox-mitmproxy", MITM_CA_REFRESH_MARKER))
			type snapshot struct {
				path string
				info os.FileInfo
				data []byte
			}
			saved := make([]snapshot, 0, len(paths))
			for _, path := range paths {
				info, e := os.Stat(path)
				require.NoError(t, e)
				saved = append(saved, snapshot{path, info, readCAFixture(t, path)})
			}
			t.Setenv("PATH", originalPath)
			s.recordUpdates(t)
			waiter, canceled := startCAWorker(t, s, second.certPEM, true)
			require.NoError(t, waiter.Signal(unix.SIGTERM))
			require.NoError(t, waitCAWorker(t, canceled), "worker must return context.Canceled, not die by signal")
			require.ErrorIs(t, tryLock(), unix.EWOULDBLOCK, "cancellation must leave the old writer locked")
			require.NoFileExists(t, s.updater+".args", "the canceled waiter must not invoke the updater")
			_, next := startCAWorker(t, s, second.certPEM, true)
			for _, before := range saved {
				info, e := os.Stat(before.path)
				require.NoError(t, e)
				require.True(t, os.SameFile(before.info, info), "a waiting worker replaced %s", before.path)
				require.Equal(t, before.info.ModTime(), info.ModTime())
				require.Equal(t, before.data, readCAFixture(t, before.path), "a waiting worker mutated %s", before.path)
			}
			require.NoError(t, os.WriteFile(release, nil, 0600))
			require.NoError(t, waitCAWorker(t, next), "uncanceled worker must resume after the old writer exits")
			s.verify(t, secondLeaf, operatorLeaf)
			s.rejectLeaf(t, firstLeaf)
		})
	}
}
