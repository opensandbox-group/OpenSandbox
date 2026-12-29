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

package checkpointagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// checkpointProcessArgs reads the workload command line recorded in the
// checkpoint's spec.dump.
//
// A restored container runs the already checkpointed process, and the published
// checkpoint image carries no OCI image config, so containerd cannot derive a
// command from the image the way it does for a normally pulled image. Publishing
// the recorded arguments lets the controller replay them on the restore Pod so
// the rebuilt container spec matches the checkpointed workload instead of
// failing with "no command specified".
//
// The value is optional restore metadata: a missing or unparsable spec.dump
// leaves it empty and does not fail the checkpoint.
func checkpointProcessArgs(checkpointDir string) []string {
	for _, candidate := range []string{
		filepath.Join(checkpointDir, "spec.dump"),
		filepath.Join(checkpointDir, "checkpoint", "spec.dump"),
	} {
		raw, err := os.ReadFile(candidate)
		if err != nil {
			continue
		}
		var spec struct {
			Process *struct {
				Args []string `json:"args"`
			} `json:"process"`
		}
		if err := json.Unmarshal(raw, &spec); err != nil || spec.Process == nil {
			return nil
		}
		args := make([]string, 0, len(spec.Process.Args))
		for _, arg := range spec.Process.Args {
			if strings.TrimSpace(arg) == "" && len(args) == 0 {
				return nil
			}
			args = append(args, arg)
		}
		if len(args) == 0 {
			return nil
		}
		return args
	}
	return nil
}
