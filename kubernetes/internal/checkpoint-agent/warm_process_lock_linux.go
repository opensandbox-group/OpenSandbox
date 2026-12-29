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

package checkpointagent

import (
	"context"
	"os"
	"os/exec"
)

// flock follows the open file description shared with ExtraFiles. If the
// agent dies while ctr/tar is active, the child retains this UID-wide lock.
// This proves process exclusion only; an uncertain RPC still needs its own
// completion evidence before recovery can acknowledge quiescence.
func inheritWarmMappingLock(ctx context.Context, cmd *exec.Cmd) error {
	f, ok := ctx.Value(warmMappingLockKey{}).(*os.File)
	if !ok {
		return nil
	}
	if _, err := f.Stat(); err != nil {
		return err
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	return nil
}
