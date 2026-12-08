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

// isVirtualFS reports whether file resides on a Linux pseudo-filesystem whose
// stat size (commonly 0 on procfs or a page size on sysfs) does not reflect
// the readable byte count and whose entries may not support seeking.
func isVirtualFS(file *os.File) bool {
	var statfs unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &statfs); err != nil {
		return false
	}
	switch statfs.Type {
	case unix.PROC_SUPER_MAGIC,
		unix.SYSFS_MAGIC,
		unix.DEBUGFS_MAGIC,
		unix.TRACEFS_MAGIC,
		unix.CGROUP_SUPER_MAGIC,
		unix.CGROUP2_SUPER_MAGIC:
		return true
	default:
		return false
	}
}
