//go:build !linux

package checkpointagent

import (
	"context"
	"errors"
	"os/exec"
)

func inheritWarmMappingLock(ctx context.Context, _ *exec.Cmd) error {
	if ctx.Value(warmMappingLockKey{}) != nil {
		return errors.New("warm runtime command lock inheritance requires Linux")
	}
	return nil
}
