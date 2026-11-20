package checkpointagent

import (
	"errors"
	"math"

	"golang.org/x/sys/unix"
)

func availableDiskBytes(path string) (uint64, error) {
	var stats unix.Statfs_t
	if err := unix.Statfs(path, &stats); err != nil {
		return 0, err
	}
	if stats.Bsize <= 0 || stats.Bavail > math.MaxUint64/uint64(stats.Bsize) {
		return 0, errors.New("invalid or overflowing disk space measurement")
	}
	return stats.Bavail * uint64(stats.Bsize), nil
}
