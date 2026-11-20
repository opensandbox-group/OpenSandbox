//go:build !linux && !windows

package checkpointagent

import (
	"errors"
	"os"
)

func tryCleanupLock(*os.File) (bool, error) {
	return false, errors.New("node cleanup locking is unsupported on this platform")
}
