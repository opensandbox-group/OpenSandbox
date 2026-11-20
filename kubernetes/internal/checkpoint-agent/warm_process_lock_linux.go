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
