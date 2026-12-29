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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCleanupLockSerializesWorkersAndHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	unlock, err := acquireCleanupLock(context.Background(), root, "snapshot-a")
	require.NoError(t, err)
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err = acquireCleanupLock(ctx, root, "snapshot-a")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	other, err := acquireCleanupLock(context.Background(), root, "snapshot-b")
	require.NoError(t, err)
	other()
	unlock()
	again, err := acquireCleanupLock(context.Background(), root, "snapshot-a")
	require.NoError(t, err)
	again()
}
