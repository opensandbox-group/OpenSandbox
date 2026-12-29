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
