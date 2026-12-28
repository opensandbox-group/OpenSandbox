// Copyright 2025 The OpenSandbox Authors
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

//go:build linux
// +build linux

package controller

import (
	"errors"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func getFileCreateTime(filePath string, fileInfo os.FileInfo) time.Time {
	stat, ok := fileInfo.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return fileInfo.ModTime()
	}

	var statx unix.Statx_t
	// The path may have been replaced since fileInfo was read.
	if err := unix.Statx(unix.AT_FDCWD, filePath, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME|unix.STATX_INO, &statx); err == nil &&
		statx.Mask&unix.STATX_BTIME != 0 && statx.Mask&unix.STATX_INO != 0 &&
		statx.Ino == stat.Ino &&
		statx.Dev_major == unix.Major(uint64(stat.Dev)) && statx.Dev_minor == unix.Minor(uint64(stat.Dev)) {
		return time.Unix(statx.Btime.Sec, int64(statx.Btime.Nsec))
	}

	// Preserve the legacy fallback when birth time is unavailable or the entry changed.
	// Inode change time is not creation time and can change after metadata updates.
	return time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec)
}

// copyReplacementACL uses the open files so a path change cannot redirect the
// ACL read or write. Restore the ACL before chmod can widen an inherited mask.
func copyReplacementACL(source, staged *os.File) error {
	const access = "system.posix_acl_access"
	size, err := unix.Fgetxattr(int(source.Fd()), access, nil)
	switch {
	case errors.Is(err, unix.ENOTSUP):
		return nil
	case errors.Is(err, unix.ENODATA):
		// The directory may have gained a default ACL since source was created.
		err = unix.Fremovexattr(int(staged.Fd()), access)
		if errors.Is(err, unix.ENODATA) {
			return nil
		}
		return err
	case err != nil:
		return err
	}

	acl := make([]byte, size)
	n, err := unix.Fgetxattr(int(source.Fd()), access, acl)
	if err != nil {
		return err
	}
	return unix.Fsetxattr(int(staged.Fd()), access, acl[:n], 0)
}
