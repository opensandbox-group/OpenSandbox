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
	dirSizeMaxOpenDepth = 64
	dirSizeFDReserve    = 128
)

var errSkipChildDir = errors.New("skip child dir")

type openedChildDir struct {
	fd       int
	fellBack bool
}

// dirSize sums the apparent byte sizes of all non-directory entries beneath
// root without following symlinks. Using relative openat/fstatat calls avoids
// repeated full-path resolution and directory sorting, which cause severe
// lookup/getattr overhead on FUSE/virtiofs mounts under filepath.Walk.
func dirSize(root string) (int64, error) {
	return dirSizeWithMaxDepth(root, dirSizeMaxRetainedDepth())
}

func dirSizeWithMaxDepth(root string, maxDepth int) (int64, error) {
	fd, err := openDirNoFollow(unix.AT_FDCWD, root)
	if err != nil {
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			return dirSizeNonDirRoot(root)
		}
		return 0, dirSizeWalkError(root, root, &os.PathError{Op: "open", Path: root, Err: err})
	}
	return dirSizeFD(root, root, fd, 0, maxDepth)
}

func dirSizeNonDirRoot(root string) (int64, error) {
	var st unix.Stat_t
	if err := fstatatNoFollow(unix.AT_FDCWD, root, &st); err != nil {
		return 0, dirSizeWalkError(root, root, &os.PathError{Op: "lstat", Path: root, Err: err})
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		if st.Size > 0 {
			return st.Size, nil
		}
		return 0, nil
	}
	fd, err := openDirNoFollow(unix.AT_FDCWD, root)
	if err != nil {
		return 0, dirSizeWalkError(root, root, &os.PathError{Op: "open", Path: root, Err: err})
	}
	return dirSizeFD(root, root, fd, 0, dirSizeMaxRetainedDepth())
}

func dirSizeFD(root, dirPath string, fd, depth, maxDepth int) (int64, error) {
	dirFile := os.NewFile(uintptr(fd), dirPath)
	closed := false
	closeDir := func() {
		if !closed {
			closed = true
			_ = dirFile.Close()
		}
	}
	defer closeDir()

	total, subdirs, err := readDirEntries(root, dirPath, dirFile, fd)
	if err != nil || len(subdirs) == 0 {
		return total, err
	}

	subTotal, err := walkSubdirs(root, dirPath, fd, closeDir, subdirs, depth, maxDepth)
	if err != nil {
		return 0, err
	}
	return total + subTotal, nil
}

func readDirEntries(root, dirPath string, dirFile *os.File, fd int) (int64, []string, error) {
	var total int64
	var subdirs []string

	for {
		names, readErr := dirFile.Readdirnames(dirSizeReadBatch)
		batchSize, batchDirs, err := statDirBatch(root, dirPath, fd, names)
		if err != nil {
			return 0, nil, err
		}
		total += batchSize
		subdirs = append(subdirs, batchDirs...)

		if errors.Is(readErr, io.EOF) {
			return total, subdirs, nil
		}
		if readErr != nil {
			if walkErr := dirSizeWalkError(root, dirPath, readErr); walkErr != nil {
				return 0, nil, walkErr
			}
			return total, subdirs, nil
		}
	}
}

func statDirBatch(root, dirPath string, fd int, names []string) (int64, []string, error) {
	var total int64
	var subdirs []string

	for _, name := range names {
		var st unix.Stat_t
		if err := fstatatNoFollow(fd, name, &st); err != nil {
			childPath := filepath.Join(dirPath, name)
			if walkErr := dirSizeWalkError(root, childPath, &os.PathError{
				Op:   "lstat",
				Path: childPath,
				Err:  err,
			}); walkErr != nil {
				return 0, nil, walkErr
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
	return total, subdirs, nil
}

func walkSubdirs(
	root, dirPath string,
	fd int,
	closeDir func(),
	subdirs []string,
	depth, maxDepth int,
) (int64, error) {
	useParentFD := depth < maxDepth
	if !useParentFD {
		closeDir()
	}

	var total int64
	for _, sub := range subdirs {
		subPath := filepath.Join(dirPath, sub)
		opened, err := openChildDir(useParentFD, fd, sub, subPath, closeDir, openDirNoFollow)
		if err != nil {
			if errors.Is(err, errSkipChildDir) {
				continue
			}
			return 0, dirSizeWalkError(root, subPath, &os.PathError{Op: "open", Path: subPath, Err: err})
		}
		if useParentFD && opened.fellBack {
			useParentFD = false
			maxDepth = depth
		}
		subSize, err := dirSizeFD(root, subPath, opened.fd, depth+1, maxDepth)
		if err != nil {
			return 0, err
		}
		total += subSize
	}
	return total, nil
}

func openChildDir(
	useParentFD bool,
	parentFD int,
	name, fullPath string,
	closeParent func(),
	openFn func(int, string) (int, error),
) (openedChildDir, error) {
	var (
		fd       int
		err      error
		fellBack bool
	)
	if useParentFD {
		fd, err = openFn(parentFD, name)
		if errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE) {
			closeParent()
			fellBack = true
			fd, err = openFn(unix.AT_FDCWD, fullPath)
		}
	} else {
		fd, err = openFn(unix.AT_FDCWD, fullPath)
	}
	if err != nil {
		// A child directory can be replaced by a non-directory or symlink
		// between fstatat and openat during a live walk.
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			return openedChildDir{}, errSkipChildDir
		}
		return openedChildDir{}, err
	}
	return openedChildDir{fd: fd, fellBack: fellBack}, nil
}

// dirSizeMaxRetainedDepth derives how many ancestor directory descriptors
// dirSize may hold open concurrently from the process soft RLIMIT_NOFILE,
// reserving dirSizeFDReserve descriptors for the rest of execd. Returning 0
// closes each parent FD before descending so traversal uses at most one FD.
func dirSizeMaxRetainedDepth() int {
	var rlim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &rlim); err != nil {
		return 0
	}
	return dirSizeDepthBudget(rlim.Cur)
}

func dirSizeDepthBudget(softLimit uint64) int {
	if softLimit <= dirSizeFDReserve {
		return 0
	}
	spare := (softLimit - dirSizeFDReserve) / 4
	if spare >= dirSizeMaxOpenDepth {
		return dirSizeMaxOpenDepth
	}
	return int(spare)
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
