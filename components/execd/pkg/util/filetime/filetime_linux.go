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
	"os"
	"runtime"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// SetModifiedTime updates the open file without resolving a possibly replaced
// directory entry. UTIME_OMIT preserves the access time.
func SetModifiedTime(file *os.File, mtime time.Time, _ func(time.Time, time.Time) error) error {
	times := []unix.Timespec{
		{Nsec: unix.UTIME_OMIT},
		{Sec: mtime.Unix(), Nsec: int64(mtime.Nanosecond())},
	}
	fd := int(file.Fd())
	err := unix.UtimesNanoAt(fd, "", times, unix.AT_EMPTY_PATH)
	if err == unix.EINVAL || err == unix.ENOENT {
		// Linux before 5.8 lacks AT_EMPTY_PATH for utimensat.
		err = unix.UtimesNano("/proc/self/fd/"+strconv.Itoa(fd), times)
	}
	runtime.KeepAlive(file)
	return err
}
