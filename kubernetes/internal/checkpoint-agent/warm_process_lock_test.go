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

// An operation-scoped key would let a new generation race an old importer.
func TestWarmMappingLockSerializesGenerations(t *testing.T) {
	root := t.TempDir()
	_, release, err := acquireWarmMappingLock(context.Background(), root, "mapping-a")
	require.NoError(t, err)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, _, err = acquireWarmMappingLock(ctx, root, "mapping-a")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, other, err := acquireWarmMappingLock(context.Background(), root, "mapping-b")
	require.NoError(t, err)
	other()
	release()
	_, next, err := acquireWarmMappingLock(context.Background(), root, "mapping-a")
	require.NoError(t, err)
	next()
}

func TestWarmMappingLockRejectsInvalidUID(t *testing.T) {
	for _, uid := range []string{"", ".", "..", "../foreign", "a/b"} {
		_, release, err := acquireWarmMappingLock(context.Background(), t.TempDir(), uid)
		if err == nil {
			release()
		}
		require.Error(t, err, "accepted invalid UID %q", uid)
	}
}
