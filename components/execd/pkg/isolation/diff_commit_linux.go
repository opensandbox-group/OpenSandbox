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
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openUnreadableChildDirForRemoval pins a mode-0000 child directory (such as
// kernel overlayfs's work/work dir) with O_PATH|O_DIRECTORY|O_NOFOLLOW so a
// concurrent symlink swap can never redirect chmod outside the pinned tree.
func openUnreadableChildDirForRemoval(parentFD int, name string) (int, error) {
	if err := validateSingleComponent(name); err != nil {
		return -1, err
	}
	pathFD, err := unix.Openat(parentFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(pathFD) }()

	procFDPath := fmt.Sprintf("/proc/self/fd/%d", pathFD)
	_ = unix.Chmod(procFDPath, 0o700)
	return unix.Open(procFDPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

// openUnreadableChildDirVerified opens an unreadable (e.g. mode-0000) child
// directory without following symlinks by pinning it with O_PATH|O_DIRECTORY|O_NOFOLLOW,
// verifying (dev, ino) against expectedSt, temporarily adding owner rwx (0700),
// and returning an idempotent restore closure that resets origPerm via Fchmod.
func openUnreadableChildDirVerified(
	parentFD int,
	name string,
	expectedSt *unix.Stat_t,
) (int, func(), error) {
	if err := validateSingleComponent(name); err != nil {
		return -1, nil, err
	}
	pathFD, err := unix.Openat(parentFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, nil, err
	}
	var pathSt unix.Stat_t
	if err := unix.Fstat(pathFD, &pathSt); err != nil {
		_ = unix.Close(pathFD)
		return -1, nil, err
	}
	if (uint32(pathSt.Mode) & unix.S_IFMT) != unix.S_IFDIR {
		_ = unix.Close(pathFD)
		return -1, nil, unix.ENOTDIR
	}
	if expectedSt != nil && (pathSt.Dev != expectedSt.Dev || pathSt.Ino != expectedSt.Ino) {
		_ = unix.Close(pathFD)
		return -1, nil, unix.ELOOP
	}

	origPerm := uint32(pathSt.Mode) & 0o7777
	procFDPath := fmt.Sprintf("/proc/self/fd/%d", pathFD)
	if err := unix.Chmod(procFDPath, origPerm|0o700); err != nil {
		_ = unix.Close(pathFD)
		return -1, nil, err
	}
	dirFD, err := unix.Open(procFDPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Chmod(procFDPath, origPerm)
		_ = unix.Close(pathFD)
		return -1, nil, err
	}
	_ = unix.Close(pathFD)

	var openSt unix.Stat_t
	if err := unix.Fstat(dirFD, &openSt); err != nil || openSt.Dev != pathSt.Dev || openSt.Ino != pathSt.Ino {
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

// openUnreadableDirRootVerified opens an unreadable (e.g. mode-0000) root
// directory without following symlinks by pinning it with
// O_PATH|O_DIRECTORY|O_NOFOLLOW, recording its pre-unlock stat, temporarily
// adding owner rwx (0700) via /proc/self/fd, verifying (dev, ino), and
// returning an idempotent restore closure that resets origPerm via Fchmod.
func openUnreadableDirRootVerified(dirPath string) (int, unix.Stat_t, func(), error) {
	var pathSt unix.Stat_t
	pathFD, err := unix.Open(dirPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, pathSt, nil, err
	}
	if err := unix.Fstat(pathFD, &pathSt); err != nil {
		_ = unix.Close(pathFD)
		return -1, pathSt, nil, err
	}
	if (uint32(pathSt.Mode) & unix.S_IFMT) != unix.S_IFDIR {
		_ = unix.Close(pathFD)
		return -1, pathSt, nil, unix.ENOTDIR
	}

	origPerm := uint32(pathSt.Mode) & 0o7777
	procFDPath := fmt.Sprintf("/proc/self/fd/%d", pathFD)
	if err := unix.Chmod(procFDPath, origPerm|0o700); err != nil {
		_ = unix.Close(pathFD)
		return -1, pathSt, nil, err
	}
	dirFD, err := unix.Open(procFDPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Chmod(procFDPath, origPerm)
		_ = unix.Close(pathFD)
		return -1, pathSt, nil, err
	}
	_ = unix.Close(pathFD)

	var openSt unix.Stat_t
	if err := unix.Fstat(dirFD, &openSt); err != nil || openSt.Dev != pathSt.Dev || openSt.Ino != pathSt.Ino {
		_ = unix.Fchmod(dirFD, origPerm)
		_ = unix.Close(dirFD)
		if err != nil {
			return -1, pathSt, nil, err
		}
		return -1, pathSt, nil, unix.ELOOP
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			_ = unix.Fchmod(dirFD, origPerm)
		}
	}
	return dirFD, pathSt, restore, nil
}

// tryAtomicExchangeAt atomically swaps tmpName and targetName inside dirFD when
// the kernel and filesystem support renameat2(RENAME_EXCHANGE). Returns
// (false, nil) when RENAME_EXCHANGE is unsupported so callers fall back to a
// sibling backup rename with rollback.
func tryAtomicExchangeAt(dirFD int, tmpName, targetName string) (bool, error) {
	err := unix.Renameat2(dirFD, tmpName, dirFD, targetName, unix.RENAME_EXCHANGE)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP) {
		return false, nil
	}
	return false, err
}

// openUnreadableRegularVerified opens an unreadable (e.g. mode-0000) regular
// file without following symlinks via O_PATH|O_NOFOLLOW + /proc/self/fd,
// verifying (dev, ino) and returning a restore closure that resets origPerm.
func openUnreadableRegularVerified(
	parentFD int,
	name string,
) (*os.File, unix.Stat_t, func(), error) {
	var st unix.Stat_t
	if err := validateSingleComponent(name); err != nil {
		return nil, st, nil, err
	}
	pathFD, err := unix.Openat(parentFD, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, st, nil, err
	}
	if err := unix.Fstat(pathFD, &st); err != nil {
		_ = unix.Close(pathFD)
		return nil, st, nil, err
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFREG {
		_ = unix.Close(pathFD)
		return nil, st, nil, fmt.Errorf("not a regular file (mode %#o)", uint32(st.Mode))
	}

	origPerm := uint32(st.Mode) & 0o7777
	procFDPath := fmt.Sprintf("/proc/self/fd/%d", pathFD)
	if err := unix.Chmod(procFDPath, origPerm|0o400); err != nil {
		_ = unix.Close(pathFD)
		return nil, st, nil, err
	}
	fd, err := unix.Open(procFDPath, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Chmod(procFDPath, origPerm)
		_ = unix.Close(pathFD)
		return nil, st, nil, err
	}
	_ = unix.Close(pathFD)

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
