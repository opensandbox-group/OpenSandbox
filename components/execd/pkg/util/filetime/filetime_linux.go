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

// Package filetime applies caller-supplied file timestamps.
package filetime

import (
	"time"

	"golang.org/x/sys/unix"
)

// SetModifiedTime sets path's modification time and leaves its access time
// untouched, matching an upload that only asked for a new mtime. UTIME_OMIT is
// Linux-only; other platforms fall back to os.Chtimes.
func SetModifiedTime(path string, mtime time.Time) error {
	times := []unix.Timespec{
		{Nsec: unix.UTIME_OMIT},
		{Sec: mtime.Unix(), Nsec: int64(mtime.Nanosecond())},
	}
	return unix.UtimesNanoAt(unix.AT_FDCWD, path, times, 0)
}
