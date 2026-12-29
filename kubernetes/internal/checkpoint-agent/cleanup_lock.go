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
	"os"
	"path/filepath"
	"time"
)

// Cleanup workers on the same node share this kernel lock through the mounted
// scratch directory. Keep lock files outside UID scratch paths being removed.
func acquireCleanupLock(ctx context.Context, root, uid string) (func(), error) {
	f, err := acquireCleanupLockFile(ctx, root, uid)
	if err != nil {
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func acquireCleanupLockFile(ctx context.Context, root, uid string) (*os.File, error) {
	if !artifactKeyPattern.MatchString(uid) || root == "" {
		return nil, errors.New("cleanup lock root and UID are required")
	}
	root, err := filepath.Abs(filepath.Join(root, ".publications", ".cleanup-locks"))
	if err != nil {
		return nil, err
	}
	if err := validateRealDirectoryAncestors(root); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(root, uid+".lock")
	if err := validateCleanupPath(root, path, false); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		if err := contextError(ctx); err != nil {
			_ = f.Close()
			return nil, err
		}
		locked, err := tryCleanupLock(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if locked {
			return f, nil
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
