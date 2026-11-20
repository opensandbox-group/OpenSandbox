//go:build !linux && !windows

package checkpointagent

import "errors"

func availableDiskBytes(string) (uint64, error) {
	return 0, errors.New("warm disk space measurement is unsupported on this platform")
}
