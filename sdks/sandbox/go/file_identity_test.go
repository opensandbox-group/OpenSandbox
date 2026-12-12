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

package opensandbox

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
)

// The inode is the largest unsigned 64-bit value, which a signed or
// floating-point field would not hold exactly.
const fileWithIdentityJSON = `{"path":"/workspace/a.txt","size":7,"modified_at":"2025-11-16T14:30:45Z","created_at":"2025-11-16T14:30:45Z","changed_at":"2025-11-16T14:30:45.123456789Z","inode":18446744073709551615,"device":2049,"owner":"root","group":"root","mode":644}`

const fileWithoutIdentityJSON = `{"path":"/workspace/b.txt","size":7,"modified_at":"2025-11-16T14:30:45Z","created_at":"2025-11-16T14:30:45Z","owner":"root","group":"root","mode":644}`

func requireFileIdentity(t *testing.T, info FileInfo) {
	t.Helper()
	require.NotNil(t, info.Inode, "inode")
	require.NotNil(t, info.Device, "device")
	require.NotNil(t, info.ChangedAt, "changed_at")
	require.Equal(t, uint64(math.MaxUint64), *info.Inode)
	require.Equal(t, uint64(2049), *info.Device)
	require.Equal(t, int64(1763303445), info.ChangedAt.Unix())
	require.Equal(t, 123456789, info.ChangedAt.Nanosecond())
}

func requireNoFileIdentity(t *testing.T, info FileInfo) {
	t.Helper()
	require.True(t, info.Inode == nil, "inode = %v, want nil", info.Inode)
	require.True(t, info.Device == nil, "device = %v, want nil", info.Device)
	require.True(t, info.ChangedAt == nil, "changed_at = %v, want nil", info.ChangedAt)
}

func newFileIdentityServer(t *testing.T) *ExecdClient {
	t.Helper()
	_, client := newExecdServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/files/info"):
			_, _ = w.Write([]byte(`{"/workspace/a.txt":` + fileWithIdentityJSON + `,"/workspace/b.txt":` + fileWithoutIdentityJSON + `}`))
		default:
			_, _ = w.Write([]byte(`[` + fileWithIdentityJSON + `,` + fileWithoutIdentityJSON + `]`))
		}
	})
	return client
}

func TestFileInfoCarriesFileIdentity(t *testing.T) {
	client := newFileIdentityServer(t)
	ctx := context.Background()

	infos, err := client.GetFileInfo(ctx, "/workspace/a.txt")
	require.NoError(t, err)
	requireFileIdentity(t, infos["/workspace/a.txt"])
	requireNoFileIdentity(t, infos["/workspace/b.txt"])

	for name, list := range map[string]func() ([]FileInfo, error){
		"ListDirectory": func() ([]FileInfo, error) { return client.ListDirectory(ctx, "/workspace") },
		"SearchFiles":   func() ([]FileInfo, error) { return client.SearchFiles(ctx, "/workspace", "*.txt") },
	} {
		t.Run(name, func(t *testing.T) {
			entries, err := list()
			require.NoError(t, err)
			require.Len(t, entries, 2)
			requireFileIdentity(t, entries[0])
			requireNoFileIdentity(t, entries[1])
		})
	}
}
