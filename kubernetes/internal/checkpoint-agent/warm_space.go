package checkpointagent

import (
	"context"
	"errors"
	"fmt"
)

var errWarmDiskSpace = errors.New("warm disk space is insufficient or unavailable")

// checkWarmSpace measures the filesystem used by operation-owned import staging.
// This is a headroom check, not a reservation or a content-store capacity check.
func (w *WarmAgent) checkWarmSpace(ctx context.Context, path string, artifactSize, totalSize int64) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if artifactSize <= 0 || totalSize <= 0 {
		return fmt.Errorf("%w: verified artifact and content sizes must be positive", errWarmDiskSpace)
	}
	measure := w.AvailableBytes
	if measure == nil {
		measure = availableDiskBytes
	}
	available, err := measure(path)
	if err != nil {
		return fmt.Errorf("%w: %w", errWarmDiskSpace, err)
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	// Both inputs are positive int64, so doubling the larger as uint64 is safe.
	required := uint64(max(artifactSize, totalSize)) * 2
	if available < required {
		return fmt.Errorf("%w: available %d bytes, require %d bytes", errWarmDiskSpace, available, required)
	}
	return nil
}
