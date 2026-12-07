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
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func collectSessionProcessTable(roots sessionProcessRoots) ([]procEntry, uint64, error) {
	return collectSessionProcessTableFromProc("/proc", roots)
}

func collectSessionProcessTableFromProc(procRoot string, roots sessionProcessRoots) ([]procEntry, uint64, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, 0, err
	}

	var isolatedPIDNS uint64
	if roots.workloadPID > 1 {
		selfNS, selfErr := readPIDNamespaceInode(procRoot, "self")
		workloadNS, wlErr := readPIDNamespaceInode(procRoot, strconv.Itoa(roots.workloadPID))
		if selfErr == nil && wlErr == nil && selfNS != 0 && workloadNS != 0 && workloadNS != selfNS {
			isolatedPIDNS = workloadNS
		}
	}

	procs := make([]procEntry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(procRoot, name, "stat"))
		if err != nil {
			continue
		}
		pe, ok := parseLinuxProcStat(pid, data)
		if !ok {
			continue
		}
		if isolatedPIDNS != 0 && !pe.dead && !roots.isInfrastructurePID(pid) {
			if ns, nsErr := readPIDNamespaceInode(procRoot, name); nsErr == nil {
				pe.pidNSInode = ns
			}
		}
		procs = append(procs, pe)
	}
	return procs, isolatedPIDNS, nil
}

func parseLinuxProcStat(pid int, data []byte) (procEntry, bool) {
	closeParen := bytes.LastIndexByte(data, ')')
	if closeParen < 0 || closeParen+1 >= len(data) {
		return procEntry{}, false
	}
	fields := strings.Fields(string(data[closeParen+1:]))
	// fields[0]=state (3), fields[1]=ppid (4), fields[2]=pgrp (5), fields[17]=num_threads (20).
	if len(fields) <= 17 || len(fields[0]) == 0 {
		return procEntry{}, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return procEntry{}, false
	}
	pgid, err := strconv.Atoi(fields[2])
	if err != nil {
		return procEntry{}, false
	}
	numThreads, err := strconv.Atoi(fields[17])
	if err != nil {
		numThreads = 1
	}
	state := fields[0][0]
	dead := (state == 'Z' || state == 'X' || state == 'x') && numThreads <= 1
	return procEntry{
		pid:  pid,
		ppid: ppid,
		pgid: pgid,
		dead: dead,
	}, true
}

func readPIDNamespaceInode(procRoot, pidEntry string) (uint64, error) {
	target, err := os.Readlink(filepath.Join(procRoot, pidEntry, "ns", "pid"))
	if err != nil {
		return 0, err
	}
	const prefix = "pid:["
	if !strings.HasPrefix(target, prefix) || !strings.HasSuffix(target, "]") {
		return 0, nil
	}
	inode, err := strconv.ParseUint(target[len(prefix):len(target)-1], 10, 64)
	if err != nil {
		return 0, err
	}
	return inode, nil
}
