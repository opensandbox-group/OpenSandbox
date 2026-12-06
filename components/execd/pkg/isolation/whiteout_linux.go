//go:build linux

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

package isolation

import (
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"
)

var overlayOpaqueXattrs = [...]string{
	"user.overlay.opaque",
	"trusted.overlay.opaque",
}

// isKernelWhiteout reports whether info is the 0/0 character device kernel
// overlayfs leaves in upper when a process deletes a lower entry.
func isKernelWhiteout(info fs.FileInfo) bool {
	if info.Mode().Type() != fs.ModeDevice|fs.ModeCharDevice {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Rdev == 0
}

// isKernelWhiteoutStat reports whether raw stat fields describe a 0/0
// character-device whiteout created by kernel overlayfs.
func isKernelWhiteoutStat(mode uint32, rdev uint64) bool {
	return (mode&unix.S_IFMT) == unix.S_IFCHR && rdev == 0
}

// isOpaqueDir reports whether kernel overlayfs marked the upper directory at
// path opaque, checking both userxattr (user.overlay.opaque) and privileged
// overlayfs (trusted.overlay.opaque) markers without following symlinks.
func isOpaqueDir(path string) bool {
	buf := make([]byte, 1)
	for _, attr := range overlayOpaqueXattrs {
		if n, err := unix.Lgetxattr(path, attr, buf); err == nil && n == 1 && buf[0] == 'y' {
			return true
		}
	}
	return false
}

// isOpaqueDirFD reports whether kernel overlayfs marked the open directory
// descriptor fd opaque via user.overlay.opaque or trusted.overlay.opaque.
func isOpaqueDirFD(fd int) bool {
	buf := make([]byte, 1)
	for _, attr := range overlayOpaqueXattrs {
		if n, err := unix.Fgetxattr(fd, attr, buf); err == nil && n == 1 && buf[0] == 'y' {
			return true
		}
	}
	return false
}
