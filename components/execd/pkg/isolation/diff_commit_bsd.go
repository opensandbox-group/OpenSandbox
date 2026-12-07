//go:build unix && !linux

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
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// openUnreadableChildDirForRemoval unlocks a mode-0000 real child directory on
// BSD/macOS using AT_SYMLINK_NOFOLLOW before opening it with O_DIRECTORY.
func openUnreadableChildDirForRemoval(parentFD int, name string) (int, error) {
	if err := validateSingleComponent(name); err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return -1, err
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFDIR {
		return -1, unix.ENOTDIR
	}
	_ = unix.Fchmodat(parentFD, name, 0o700, unix.AT_SYMLINK_NOFOLLOW)
	return openChildDirNoFollow(parentFD, name)
}

// openUnreadableChildDirVerified unlocks an unreadable child directory on
// BSD/macOS using AT_SYMLINK_NOFOLLOW, opens it with O_DIRECTORY|O_NOFOLLOW,
// verifies (dev, ino) matches the pre-chmod stat, and returns a restore closure.
func openUnreadableChildDirVerified(
	parentFD int,
	name string,
	expectedSt *unix.Stat_t,
) (int, func(), error) {
	if err := validateSingleComponent(name); err != nil {
		return -1, nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return -1, nil, err
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFDIR {
		return -1, nil, unix.ENOTDIR
	}
	if expectedSt != nil && (st.Dev != expectedSt.Dev || st.Ino != expectedSt.Ino) {
		return -1, nil, unix.ELOOP
	}

	origPerm := uint32(st.Mode) & 0o7777
	if err := unix.Fchmodat(parentFD, name, origPerm|0o700, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return -1, nil, err
	}
	dirFD, err := openChildDirNoFollow(parentFD, name)
	if err != nil {
		_ = unix.Fchmodat(parentFD, name, origPerm, unix.AT_SYMLINK_NOFOLLOW)
		return -1, nil, err
	}
	var openSt unix.Stat_t
	if err := unix.Fstat(dirFD, &openSt); err != nil || openSt.Dev != st.Dev || openSt.Ino != st.Ino {
		_ = unix.Fchmod(dirFD, origPerm)
		_ = unix.Close(dirFD)
		if err != nil {
			return -1, nil, err
		}
		return -1, nil, unix.ELOOP
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			_ = unix.Fchmod(dirFD, origPerm)
		}
	}
	return dirFD, restore, nil
}

// openUnreadableDirRootVerified unlocks an unreadable root directory on
// BSD/macOS without following symlinks by pinning its parent directory and
// using AT_SYMLINK_NOFOLLOW + O_DIRECTORY|O_NOFOLLOW with (dev, ino) verification.
func openUnreadableDirRootVerified(dirPath string) (int, unix.Stat_t, func(), error) {
	var st unix.Stat_t
	cleaned := filepath.Clean(dirPath)
	if cleaned == "/" {
		if err := unix.Fstatat(unix.AT_FDCWD, "/", &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return -1, st, nil, err
		}
		if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFDIR {
			return -1, st, nil, unix.ENOTDIR
		}
		origPerm := uint32(st.Mode) & 0o7777
		if err := unix.Fchmodat(unix.AT_FDCWD, "/", origPerm|0o700, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return -1, st, nil, err
		}
		dirFD, err := openRealDirRoot("/")
		if err != nil {
			_ = unix.Fchmodat(unix.AT_FDCWD, "/", origPerm, unix.AT_SYMLINK_NOFOLLOW)
			return -1, st, nil, err
		}
		restored := false
		return dirFD, st, func() {
			if !restored {
				restored = true
				_ = unix.Fchmod(dirFD, origPerm)
			}
		}, nil
	}

	parentFD, err := openRealDirRoot(filepath.Dir(cleaned))
	if err != nil {
		return -1, st, nil, err
	}
	defer func() { _ = unix.Close(parentFD) }()

	base := filepath.Base(cleaned)
	if err := unix.Fstatat(parentFD, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return -1, st, nil, err
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFDIR {
		return -1, st, nil, unix.ENOTDIR
	}
	dirFD, restore, err := openUnreadableChildDirVerified(parentFD, base, &st)
	if err != nil {
		return -1, st, nil, err
	}
	return dirFD, st, restore, nil
}

// tryAtomicExchangeAt reports unsupported on BSD/macOS so directory-to-non-dir
// replacements use the sibling backup rename + rollback path.
func tryAtomicExchangeAt(_ int, _, _ string) (bool, error) {
	return false, nil
}

// openUnreadableRegularVerified unlocks an unreadable regular file on BSD/macOS
// using AT_SYMLINK_NOFOLLOW, opens it with O_NOFOLLOW, verifies (dev, ino), and
// returns a restore closure that resets origPerm.
func openUnreadableRegularVerified(
	parentFD int,
	name string,
) (*os.File, unix.Stat_t, func(), error) {
	var st unix.Stat_t
	if err := validateSingleComponent(name); err != nil {
		return nil, st, nil, err
	}
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, st, nil, err
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFREG {
		return nil, st, nil, fmt.Errorf("not a regular file (mode %#o)", uint32(st.Mode))
	}

	origPerm := uint32(st.Mode) & 0o7777
	if err := unix.Fchmodat(parentFD, name, origPerm|0o400, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, st, nil, err
	}
	fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Fchmodat(parentFD, name, origPerm, unix.AT_SYMLINK_NOFOLLOW)
		return nil, st, nil, err
	}
	var openSt unix.Stat_t
	if err := unix.Fstat(fd, &openSt); err != nil ||
		openSt.Dev != st.Dev ||
		openSt.Ino != st.Ino ||
		(uint32(openSt.Mode)&unix.S_IFMT) != unix.S_IFREG {
		_ = unix.Fchmod(fd, origPerm)
		_ = unix.Close(fd)
		if err != nil {
			return nil, st, nil, err
		}
		return nil, st, nil, unix.ELOOP
	}
	_ = unix.SetNonblock(fd, false)
	f := os.NewFile(uintptr(fd), name)
	if f == nil {
		_ = unix.Fchmod(fd, origPerm)
		_ = unix.Close(fd)
		return nil, st, nil, fmt.Errorf("invalid file descriptor")
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			_ = unix.Fchmod(int(f.Fd()), origPerm)
		}
	}
	return f, st, restore, nil
}
