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

//go:build unix && !linux && !darwin

package runtime

import (
	"os/exec"
	"strconv"
	"strings"
)

func collectSessionProcessTable(_ sessionProcessRoots) ([]procEntry, uint64, error) {
	out, err := exec.Command("ps", "-axo", "pid=,ppid=,pgid=,state=").Output()
	if err != nil {
		return nil, 0, err
	}
	lines := strings.Split(string(out), "\n")
	procs := make([]procEntry, 0, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil || pid <= 0 {
			continue
		}
		state := fields[3]
		dead := len(state) > 0 && (state[0] == 'Z' || state[0] == 'X')
		procs = append(procs, procEntry{
			pid:  pid,
			ppid: ppid,
			pgid: pgid,
			dead: dead,
		})
	}
	return procs, 0, nil
}
