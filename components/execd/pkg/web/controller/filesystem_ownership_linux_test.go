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

package controller

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFileOwnershipRoundTripsUnmappedIDs(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root with permission to assign test file ownership")
	}
	const uid, gid = 40123, 40124
	if _, err := user.LookupId("40123"); !errors.As(err, new(user.UnknownUserIdError)) {
		t.Skipf("requires an unmapped fixture UID: %v", err)
	}
	if _, err := user.LookupGroupId("40124"); !errors.As(err, new(user.UnknownGroupIdError)) {
		t.Skipf("requires an unmapped fixture GID: %v", err)
	}

	path := filepath.Join(t.TempDir(), "ordinary.txt")
	require.NoError(t, os.WriteFile(path, []byte("round trip"), 0o644))
	if err := os.Chown(path, uid, gid); errors.Is(err, syscall.EPERM) {
		t.Skip("requires permission to assign test file ownership")
	} else {
		require.NoError(t, err)
	}

	info, err := GetFileInfo(path, false, false)
	require.NoError(t, err)
	require.Equal(t, "40123", info.Owner)
	require.Equal(t, "40124", info.Group)

	require.NoError(t, SetFileOwnership(path, info.Owner, info.Group))
	require.NoError(t, SetFileOwnership(path, info.Owner, ""))
	require.NoError(t, SetFileOwnership(path, "", info.Group))
	after, err := os.Stat(path)
	require.NoError(t, err)
	stat := after.Sys().(*syscall.Stat_t)
	require.Equal(t, uint32(uid), stat.Uid)
	require.Equal(t, uint32(gid), stat.Gid)
}

func TestSetFileOwnershipRejectsInvalidNumericIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ordinary.txt")
	require.NoError(t, os.WriteFile(path, []byte("unchanged"), 0o644))

	for _, id := range []string{"-1", "+1", "0x1", "1_000", "4294967295", "4294967296"} {
		t.Run(id, func(t *testing.T) {
			require.ErrorContains(t, SetFileOwnership(path, id, ""), "failed to lookup user")
			require.ErrorContains(t, SetFileOwnership(path, "", id), "failed to lookup group")
		})
	}
}
