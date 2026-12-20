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

//go:build !windows
// +build !windows

package controller

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/execd/pkg/log"
)

// moveFile renames src to dst. When rename(2) reports EXDEV, it copies src and
// then removes it, as mv does. EXDEV does not only mean that dst is on another
// mount: overlayfs also reports it for a directory that comes from the image.
func moveFile(src, dst string) error {
	err := os.Rename(src, dst)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	// rename(2) reports EXDEV before it checks for this, so a copy would recurse.
	if inside, err := isInside(src, filepath.Dir(dst)); err != nil {
		return err
	} else if inside {
		return fmt.Errorf("cannot move %s into itself", src)
	}

	// The copy goes through os.Root, so a process that can write to either
	// directory cannot point it at a file elsewhere with a symbolic link.
	from, err := os.OpenRoot(filepath.Dir(src))
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenRoot(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer to.Close()

	// Copy under a staging name, so dst only appears when it is complete and the
	// listing and search routes hide a copy that is still in progress.
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	staged := uploadTempPattern + hex.EncodeToString(suffix[:])
	defer func() { _ = to.RemoveAll(staged) }()
	if err := copyTree(from, filepath.Base(src), to, staged); err != nil {
		return err
	}
	// The copy can take long enough for another process to create dst.
	if _, err := to.Lstat(filepath.Base(dst)); err == nil {
		return fmt.Errorf("%w: %s", errDestinationExists, dst)
	}
	if err := to.Rename(staged, filepath.Base(dst)); err != nil {
		return err
	}
	if err := from.RemoveAll(filepath.Base(src)); err != nil {
		return fmt.Errorf("copied to %s, but could not remove the source: %w", dst, err)
	}
	return nil
}

// isInside reports whether dir is src or a directory below it.
func isInside(src, dir string) (bool, error) {
	srcInfo, err := os.Lstat(src)
	if err != nil || !srcInfo.IsDir() {
		return false, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return false, err
	}
	for {
		info, err := os.Stat(dir)
		if err != nil {
			return false, err
		}
		if os.SameFile(srcInfo, info) {
			return true, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, nil
		}
		dir = parent
	}
}

// copyTree copies src to the new path dst with its mode, modification time and,
// where permitted, owner. It copies a symbolic link as a link.
func copyTree(from *os.Root, src string, to *os.Root, dst string) error {
	info, err := from.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := from.Readlink(src)
		if err != nil {
			return err
		}
		if err := to.Symlink(target, dst); err != nil {
			return err
		}
		copyOwner(info, dst, to.Lchown)
		if err := setLinkTime(to, dst, info.ModTime()); err != nil {
			log.Warn("move: preserve modification time of %s: %v", dst, err)
		}
		return nil
	case info.IsDir():
		if err := to.Mkdir(dst, 0o700); err != nil {
			return err
		}
		dir, err := from.Open(src)
		if err != nil {
			return err
		}
		entries, err := dir.ReadDir(-1)
		_ = dir.Close()
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := copyTree(from, filepath.Join(src, entry.Name()), to, filepath.Join(dst, entry.Name())); err != nil {
				return err
			}
		}
		out, err := to.Open(dst)
		if err != nil {
			return err
		}
		copyMetadata(info, out)
		_ = out.Close()
		return to.Chtimes(dst, info.ModTime(), info.ModTime())
	case info.Mode().IsRegular():
		return copyRegularFile(from, src, to, dst)
	default:
		return specialFileError(src)
	}
}

// setLinkTime sets the modification time of a symbolic link itself. os.Root has
// no call for this, so it opens the parent directory through root.
func setLinkTime(root *os.Root, name string, modTime time.Time) error {
	dir, err := root.Open(filepath.Dir(name))
	if err != nil {
		return err
	}
	defer dir.Close()
	ts, err := unix.TimeToTimespec(modTime)
	if err != nil {
		return err
	}
	return unix.UtimesNanoAt(int(dir.Fd()), filepath.Base(name), []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}

func specialFileError(src string) error {
	return fmt.Errorf("cannot move special file %s to another filesystem", src)
}

func copyRegularFile(from *os.Root, src string, to *os.Root, dst string) error {
	in, err := from.OpenFile(src, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	// Take the metadata from the open file: src may have been replaced since.
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return specialFileError(src)
	}
	out, err := to.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	copyMetadata(info, out)
	if err := out.Close(); err != nil {
		return err
	}
	return to.Chtimes(dst, info.ModTime(), info.ModTime())
}

// copyMetadata sets the owner and mode where the destination allows it. Like mv,
// it does not fail the move: some volumes refuse chown or chmod.
func copyMetadata(info fs.FileInfo, out *os.File) {
	mode := info.Mode()
	// Set the owner first, because chown clears setuid and setgid.
	if !copyOwner(info, out.Name(), func(_ string, uid, gid int) error { return out.Chown(uid, gid) }) {
		mode &^= fs.ModeSetuid | fs.ModeSetgid
	}
	if err := out.Chmod(mode); err != nil {
		log.Warn("move: preserve mode of %s: %v", out.Name(), err)
	}
}

func copyOwner(info fs.FileInfo, name string, chown func(string, int, int) error) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	if err := chown(name, int(stat.Uid), int(stat.Gid)); err != nil {
		log.Warn("move: preserve owner of %s: %v", name, err)
		return false
	}
	return true
}
