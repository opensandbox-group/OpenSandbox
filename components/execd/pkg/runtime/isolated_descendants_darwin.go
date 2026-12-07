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

//go:build darwin

package runtime

import "golang.org/x/sys/unix"

// darwinProcSZOMB matches SZOMB in Darwin <sys/proc.h>.
const darwinProcSZOMB = 5

func collectSessionProcessTable(_ sessionProcessRoots) ([]procEntry, uint64, error) {
	kprocs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, 0, err
	}
	procs := make([]procEntry, 0, len(kprocs))
	for i := range kprocs {
		pid := int(kprocs[i].Proc.P_pid)
		if pid <= 0 {
			continue
		}
		procs = append(procs, procEntry{
			pid:  pid,
			ppid: int(kprocs[i].Eproc.Ppid),
			pgid: int(kprocs[i].Eproc.Pgid),
			dead: kprocs[i].Proc.P_stat == darwinProcSZOMB,
		})
	}
	return procs, 0, nil
}
