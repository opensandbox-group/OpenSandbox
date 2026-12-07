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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLinuxProcStat_AndCollectFromProc(t *testing.T) {
	// Single-threaded zombie is marked dead; multi-threaded zombie leader is still live.
	singleZombie := []byte("123 (weird ) name) Z 102 102 102 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 999 0 0 0")
	pe, ok := parseLinuxProcStat(123, singleZombie)
	require.True(t, ok)
	assert.Equal(t, 102, pe.ppid)
	assert.Equal(t, 102, pe.pgid)
	assert.True(t, pe.dead)

	multiThreadZombieLeader := []byte("124 (worker) Z 102 102 102 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 2 0 999 0 0 0")
	peLive, ok := parseLinuxProcStat(124, multiThreadZombieLeader)
	require.True(t, ok)
	assert.False(t, peLive.dead)

	fakeProc := t.TempDir()
	writeProcPID := func(dir, statLine, pidNS string) {
		require.NoError(t, os.MkdirAll(filepath.Join(fakeProc, dir, "ns"), 0o755))
		if statLine != "" {
			require.NoError(t, os.WriteFile(filepath.Join(fakeProc, dir, "stat"), []byte(statLine), 0o644))
		}
		if pidNS != "" {
			require.NoError(t, os.Symlink(pidNS, filepath.Join(fakeProc, dir, "ns", "pid")))
		}
	}

	writeProcPID("self", "", "pid:[1000]")
	writeProcPID("101", "101 (bwrap) S 100 100 100 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 10 0 0 0", "pid:[2000]")
	writeProcPID("102", "102 (bash) S 101 102 102 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 11 0 0 0", "pid:[2000]")
	writeProcPID("250", "250 (daemon) S 1 250 250 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 12 0 0 0", "pid:[2000]")

	roots := sessionProcessRoots{cmdPID: 100, sandboxPID: 101, workloadPID: 102}
	procs, isolatedNS, err := collectSessionProcessTableFromProc(fakeProc, roots)
	require.NoError(t, err)
	assert.Equal(t, uint64(2000), isolatedNS)
	assert.True(t, matchSurvivingProcess(procs, roots, isolatedNS))
}
