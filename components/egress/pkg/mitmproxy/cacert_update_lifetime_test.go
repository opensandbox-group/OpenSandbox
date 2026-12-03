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
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

func TestCAUpdateWorkerProcess(t *testing.T) {
	input := os.Getenv(CA_WORKER_TEST_ENV)
	if input == "" {
		t.Skip("subprocess-only worker")
	}
	var r caWorkerRequest
	require.NoError(t, json.Unmarshal([]byte(input), &r))
	require.NoError(t, os.WriteFile(r.Ready, nil, 0600))
	require.NoError(t, updateMitmCATrust(r.Canonical, caTrustSources{localDir: r.Local, systemDir: r.System, configPath: r.Config}, r.Bundle, r.Updater, r.Args...))
}

type caTestWorker struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func startCAWorker(t *testing.T, s *caPathTestStore, canonical []byte, path string) *caTestWorker {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	ready := filepath.Join(t.TempDir(), "ready")
	data, err := json.Marshal(caWorkerRequest{canonical, s.local, s.system, s.config, s.bundlePath, s.updater, ready, s.args})
	require.NoError(t, err)
	log, err := os.Create(filepath.Join(t.TempDir(), "worker.log"))
	require.NoError(t, err)
	t.Cleanup(func() {
		if t.Failed() {
			if output, err := os.ReadFile(log.Name()); err != nil {
				t.Logf("read CA update worker output: %v", err)
			} else {
				t.Logf("CA update worker output:\n%s", output)
			}
		}
		if err := log.Close(); err != nil {
			t.Errorf("close CA update worker log: %v", err)
		}
	})
	cmd := exec.Command(self, "-test.run=^TestCAUpdateWorkerProcess$", "-test.count=1")
	cmd.Env = os.Environ()
	for i, v := range cmd.Env {
		if strings.HasPrefix(v, "PATH=") {
			cmd.Env[i] = "PATH=" + path
		}
	}
	cmd.Env = append(cmd.Env, CA_WORKER_TEST_ENV+"="+string(data))
	cmd.Stdout, cmd.Stderr = log, log
	require.NoError(t, cmd.Start())
	w := &caTestWorker{cmd: cmd, done: make(chan struct{})}
	go func() { w.err = cmd.Wait(); close(w.done) }()
	t.Cleanup(func() {
		select {
		case <-w.done:
		default:
			_ = w.cmd.Process.Kill()
		}
		select {
		case <-w.done:
		case <-time.After(10 * time.Second):
			t.Error("worker did not stop")
		}
	})
	require.Eventually(t, func() bool { _, e := os.Stat(ready); return e == nil }, 10*time.Second, 10*time.Millisecond, "worker must enter the real update call")
	return w
}

func TestMitmCApathLockSurvivesWorkerOrUpdaterExit(t *testing.T) {
	for _, crash := range []string{"worker", "updater"} {
		t.Run(crash, func(t *testing.T) {
			s := newCApathTestStore(t)
			first, second, operator := generateTestCA(t, "orphan-first"), generateTestCA(t, "orphan-second"), generateTestCA(t, "orphan-operator")
			operatorPath := filepath.Join(s.local, "operator.crt")
			require.NoError(t, os.WriteFile(operatorPath, operator.certPEM, 0644))
			require.NoError(t, updateMitmCATrust(first.certPEM, s.sources(), s.bundlePath, s.updater, s.args...))
			firstLeaf, secondLeaf, operatorLeaf := caPathTestLeaf(t, first.certPEM, first.keyPEM), caPathTestLeaf(t, second.certPEM, second.keyPEM), caPathTestLeaf(t, operator.certPEM, operator.keyPEM)
			s.verify(t, firstLeaf)
			s.verify(t, operatorLeaf)
			originalPath := os.Getenv("PATH")
			gate, release, pids := filepath.Join(t.TempDir(), "gate"), filepath.Join(t.TempDir(), "release"), filepath.Join(t.TempDir(), "pids")
			python, err := exec.LookPath("python3")
			require.NoError(t, err)
			t.Setenv("OPENSANDBOX_CA_TEST_PYTHON", python)
			t.Setenv("OPENSANDBOX_CA_TEST_UPDATER", s.updater)
			t.Setenv("OPENSANDBOX_CA_TEST_PIDS", pids)
			t.Setenv("OPENSANDBOX_CA_TEST_STARTED", gate)
			t.Setenv("OPENSANDBOX_CA_TEST_RELEASE", release)
			if crash == "updater" {
				t.Setenv("OPENSANDBOX_CA_TEST_CLOSE_OUTPUT", "1")
			} else {
				t.Setenv("OPENSANDBOX_CA_TEST_CLOSE_OUTPUT", "0")
			}
			t.Setenv("OPENSANDBOX_CA_TEST_GATE_CODE", "import os,sys,time\nfrom pathlib import Path\np=os.getppid(); assert p>1\nassert os.get_inheritable(3)\nargv=(Path('/proc')/str(p)/'cmdline').read_bytes().split(bytes([0]))\nassert os.fsencode(os.environ['OPENSANDBOX_CA_TEST_UPDATER']) in argv\nPath(os.environ['OPENSANDBOX_CA_TEST_PIDS']).write_text(str(p)+' '+str(os.getpid()))\nif os.environ.get('OPENSANDBOX_CA_TEST_CLOSE_OUTPUT')=='1': os.close(1); os.close(2)\nPath(os.environ['OPENSANDBOX_CA_TEST_STARTED']).touch()\nrelease=Path(os.environ['OPENSANDBOX_CA_TEST_RELEASE'])\nwhile not release.exists(): time.sleep(0.01)\nreal=os.environ['OPENSANDBOX_CA_TEST_OPENSSL']; os.execv(real,[real]+sys.argv[1:])")
			interceptCApathRehash(t, s, "  exec \"$OPENSANDBOX_CA_TEST_PYTHON\" -c \"$OPENSANDBOX_CA_TEST_GATE_CODE\" \"$@\"")
			both := append(append([]byte(nil), first.certPEM...), second.certPEM...)
			old := startCAWorker(t, s, both, os.Getenv("PATH"))
			lockPath := filepath.Join(s.certs, MITM_CA_UPDATE_LOCK_FILE)
			t.Cleanup(func() {
				if err := os.WriteFile(release, nil, 0600); err != nil {
					t.Errorf("release updater gate: %v", err)
				}
				require.Eventually(t, func() bool {
					f, e := os.OpenFile(lockPath, os.O_RDWR, 0)
					if e != nil {
						return false
					}
					defer f.Close()
					return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil
				}, 10*time.Second, 10*time.Millisecond, "released updater subtree must eventually close its inherited lock")
			})
			require.Eventually(t, func() bool { _, e := os.Stat(gate); return e == nil }, 10*time.Second, 10*time.Millisecond)
			pidData, err := os.ReadFile(pids)
			require.NoError(t, err)
			fields := strings.Fields(string(pidData))
			require.Len(t, fields, 2)
			updaterPID, err := strconv.Atoi(fields[0])
			require.NoError(t, err)
			childPID, err := strconv.Atoi(fields[1])
			require.NoError(t, err)
			require.Greater(t, updaterPID, 1)
			require.Greater(t, childPID, 1)
			if crash == "worker" {
				require.NoError(t, old.cmd.Process.Kill())
			} else {
				argv, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(updaterPID), "cmdline"))
				require.NoError(t, err)
				require.Contains(t, strings.Split(string(argv), string([]byte{0})), s.updater)
				require.NoError(t, unix.Kill(updaterPID, unix.SIGKILL))
				// The gated child closed only stdout/stderr, not the lock descriptor.
				// The worker returns through its ordinary error cleanup while rehash lives.
			}
			select {
			case <-old.done:
			case <-time.After(10 * time.Second):
				t.Fatal("old worker did not exit")
			}
			require.Error(t, old.err)
			require.NoError(t, unix.Kill(childPID, 0), "the actual rehash child must outlive the crashed parent")
			probe, err := os.OpenFile(lockPath, os.O_RDWR, 0)
			require.NoError(t, err)
			lockErr := unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			require.NoError(t, probe.Close())
			require.True(t, errors.Is(lockErr, unix.EWOULDBLOCK), "an inherited child descriptor, not the dead worker, must retain the lock: %v", lockErr)
			paths, err := filepath.Glob(filepath.Join(s.local, "opensandbox-mitmproxy", "*.crt"))
			require.NoError(t, err)
			paths = append(paths, operatorPath, s.bundlePath+".new", filepath.Join(s.local, "opensandbox-mitmproxy", MITM_CA_REFRESH_MARKER))
			type snapshot struct {
				path string
				info os.FileInfo
				data []byte
			}
			saved := make([]snapshot, 0, len(paths))
			for _, path := range paths {
				info, e := os.Stat(path)
				require.NoError(t, e)
				data, e := os.ReadFile(path)
				require.NoError(t, e)
				saved = append(saved, snapshot{path, info, data})
			}
			next := startCAWorker(t, s, second.certPEM, originalPath)
			timer, tick := time.NewTimer(150*time.Millisecond), time.NewTicker(10*time.Millisecond)
			defer timer.Stop()
			defer tick.Stop()
		blocked:
			for {
				for _, before := range saved {
					info, e := os.Stat(before.path)
					require.NoError(t, e)
					require.True(t, os.SameFile(before.info, info), "a waiting worker replaced %s", before.path)
					require.Equal(t, before.info.ModTime(), info.ModTime())
					data, e := os.ReadFile(before.path)
					require.NoError(t, e)
					require.Equal(t, before.data, data, "a waiting worker mutated %s", before.path)
				}
				select {
				case <-next.done:
					t.Fatalf("next worker completed while old rehash was alive: %v", next.err)
				case <-timer.C:
					break blocked
				case <-tick.C:
				}
			}
			require.NoError(t, os.WriteFile(release, nil, 0600))
			select {
			case <-next.done:
			case <-time.After(10 * time.Second):
				t.Fatal("next worker did not resume after the old updater subtree finished")
			}
			require.NoError(t, next.err)
			s.verify(t, secondLeaf)
			s.verify(t, operatorLeaf)
			s.rejectLeaf(t, firstLeaf)
		})
	}
}
