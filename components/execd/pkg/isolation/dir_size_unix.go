//go:build unix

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
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const (
	dirSizeReadBatch    = 256
	dirSizeMaxOpenDepth = 128
)

// dirSize sums the apparent byte sizes of all non-directory entries beneath
// root without following symlinks. Using relative openat/fstatat calls avoids
// repeated full-path resolution and directory sorting, which cause severe
// lookup/getattr overhead on FUSE/virtiofs mounts under filepath.Walk.
func dirSize(root string) (int64, error) {
	fd, err := openDirNoFollow(unix.AT_FDCWD, root)
	if err != nil {
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			var st unix.Stat_t
			if statErr := fstatatNoFollow(unix.AT_FDCWD, root, &st); statErr != nil {
				return 0, dirSizeWalkError(root, root, &os.PathError{Op: "lstat", Path: root, Err: statErr})
			}
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				if st.Size > 0 {
					return st.Size, nil
				}
				return 0, nil
			}
			fd, err = openDirNoFollow(unix.AT_FDCWD, root)
		}
		if err != nil {
			return 0, dirSizeWalkError(root, root, &os.PathError{Op: "open", Path: root, Err: err})
		}
	}
	return dirSizeFD(root, root, fd, 0)
}

func dirSizeAt(root string, parentFD int, name, fullPath string, depth int) (int64, error) {
	fd, err := openDirNoFollow(parentFD, name)
	if err != nil {
		// A child directory can be replaced by a non-directory or symlink
		// between fstatat and openat during a live walk.
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			return 0, nil
		}
		return 0, dirSizeWalkError(root, fullPath, &os.PathError{Op: "open", Path: fullPath, Err: err})
	}
	return dirSizeFD(root, fullPath, fd, depth)
}

func dirSizeFD(root, dirPath string, fd, depth int) (int64, error) {
	dirFile := os.NewFile(uintptr(fd), dirPath)
	closed := false
	closeDir := func() {
		if !closed {
			closed = true
			_ = dirFile.Close()
		}
	}
	defer closeDir()

	var total int64
	var subdirs []string

	for {
		names, readErr := dirFile.Readdirnames(dirSizeReadBatch)
		for _, name := range names {
			var st unix.Stat_t
			if err := fstatatNoFollow(fd, name, &st); err != nil {
				childPath := filepath.Join(dirPath, name)
				if walkErr := dirSizeWalkError(root, childPath, &os.PathError{
					Op:   "lstat",
					Path: childPath,
					Err:  err,
				}); walkErr != nil {
					return 0, walkErr
				}
				continue
			}
			if st.Mode&unix.S_IFMT == unix.S_IFDIR {
				subdirs = append(subdirs, name)
				continue
			}
			if st.Size > 0 {
				total += st.Size
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			if walkErr := dirSizeWalkError(root, dirPath, readErr); walkErr != nil {
				return 0, walkErr
			}
			return total, nil
		}
	}

	if len(subdirs) == 0 {
		return total, nil
	}

	// Keep parent directory FDs open for relative openat up to a bounded depth
	// so pathological nesting cannot exhaust RLIMIT_NOFILE.
	if depth >= dirSizeMaxOpenDepth {
		closeDir()
		for _, sub := range subdirs {
			subPath := filepath.Join(dirPath, sub)
			subSize, err := dirSizeAt(root, unix.AT_FDCWD, subPath, subPath, depth)
			if err != nil {
				return 0, err
			}
			total += subSize
		}
		return total, nil
	}

	for _, sub := range subdirs {
		subPath := filepath.Join(dirPath, sub)
		subSize, err := dirSizeAt(root, fd, sub, subPath, depth+1)
		if err != nil {
			return 0, err
		}
		total += subSize
	}
	return total, nil
}

func openDirNoFollow(parentFD int, name string) (int, error) {
	for {
		fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func fstatatNoFollow(dirFD int, name string, st *unix.Stat_t) error {
	for {
		err := unix.Fstatat(dirFD, name, st, unix.AT_SYMLINK_NOFOLLOW)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
