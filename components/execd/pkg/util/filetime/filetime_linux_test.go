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

package filetime

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSetModifiedTimeFollowsOpenFileAndPreservesAccessTime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "upload")
	file, err := os.Create(path)
	require.NoError(t, err)
	defer file.Close()
	atime := time.Unix(1_500_000_000, 321)
	require.NoError(t, os.Chtimes(path, atime, atime))

	require.NoError(t, os.Rename(path, filepath.Join(dir, "original")))
	require.NoError(t, os.WriteFile(path, []byte("replacement"), 0o644))
	other, err := os.Stat(path)
	require.NoError(t, err)

	want := time.Unix(1_600_000_000, 123_456_789)
	require.NoError(t, SetModifiedTime(file, want, nil))
	var stat unix.Stat_t
	require.NoError(t, unix.Fstat(int(file.Fd()), &stat))
	require.Equal(t, atime.UnixNano(), stat.Atim.Nano())
	require.Equal(t, want.UnixNano(), stat.Mtim.Nano())
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, other.ModTime(), after.ModTime())
}

// A timestamp outside time.UnixNano's range must not overflow into another
// year when converted to a filesystem timespec.
func TestSetModifiedTimeOutsideUnixNanoRange(t *testing.T) {
	target := filepath.Join(t.TempDir(), "future.txt")
	file, err := os.Create(target)
	require.NoError(t, err)
	defer file.Close()

	want := time.Date(2300, 1, 2, 3, 4, 5, 123456789, time.UTC)
	require.NoError(t, SetModifiedTime(file, want, nil))

	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, want.Unix(), info.ModTime().Unix())
}
