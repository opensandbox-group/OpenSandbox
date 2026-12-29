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
	"time"
)

type warmMappingLockKey struct{}

// The key covers the mapping UID across all generations and agents. Keep it
// separate from receipt locks, which are acquired inside this outer lock.
func acquireWarmMappingLock(ctx context.Context, root, uid string) (context.Context, func(), error) {
	if !artifactKeyPattern.MatchString(uid) || uid == "." || uid == ".." {
		return nil, nil, errors.New("warm mapping lock requires a valid UID")
	}
	lockCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	f, err := acquireCleanupLockFile(lockCtx, root, "warm-map-"+uid)
	if err != nil {
		return nil, nil, err
	}
	return context.WithValue(ctx, warmMappingLockKey{}, f), func() { _ = f.Close() }, nil
}
