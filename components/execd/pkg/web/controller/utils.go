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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func DeleteFile(filePath string) error {
	absPath, err := pathutil.ExpandAbsPath(filePath)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}

	// Lstat, so a symbolic link is removed itself, as os.Remove does.
	fileInfo, err := os.Lstat(absPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}

	if fileInfo.IsDir() {
		return fmt.Errorf("%w: %s", errPathIsDirectory, filePath)
	}

	if err := os.Remove(absPath); err != nil {
		return fmt.Errorf("failed to remove file: %w", err)
	}

	return nil
}

func ChmodFile(file string, perms model.Permission) error {
	abs, err := pathutil.ExpandAbsPath(file)
	if err != nil {
		return err
	}

	if perms.Mode != 0 {
		mode, err := strconv.ParseUint(strconv.Itoa(perms.Mode), 8, 32)
		if err != nil {
			return err
		}
		err = os.Chmod(abs, os.FileMode(mode))
		if err != nil {
			return err
		}
	}
	return SetFileOwnership(abs, perms.Owner, perms.Group)
}

func SetFileOwnership(absPath string, owner string, group string) error {
	ownership, err := resolveFileOwnership(owner, group)
	if err != nil {
		return err
	}
	return ownership.apply(absPath)
}

type fileOwnership struct {
	uid, gid int
}

func resolveFileOwnership(owner, group string) (fileOwnership, error) {
	uid := -1
	if owner != "" {
		userInfo, lookupErr := user.Lookup(owner)
		if lookupErr == nil {
			var err error
			uid, err = strconv.Atoi(userInfo.Uid)
			if err != nil {
				return fileOwnership{}, fmt.Errorf("failed to convert uid for user %s: %w", owner, err)
			}
		} else {
			var ok bool
			uid, ok = parseOwnershipID(owner)
			if !ok {
				return fileOwnership{}, fmt.Errorf("failed to lookup user %s: %w", owner, lookupErr)
			}
		}
	}

	gid := -1
	if group != "" {
		groupInfo, lookupErr := user.LookupGroup(group)
		if lookupErr == nil {
			var err error
			gid, err = strconv.Atoi(groupInfo.Gid)
			if err != nil {
				return fileOwnership{}, fmt.Errorf("failed to convert gid for group %s: %w", group, err)
			}
		} else {
			var ok bool
			gid, ok = parseOwnershipID(group)
			if !ok {
				return fileOwnership{}, fmt.Errorf("failed to lookup group %s: %w", group, lookupErr)
			}
		}
	}

	return fileOwnership{uid: uid, gid: gid}, nil
}

func (o fileOwnership) apply(path string) error {
	if o.uid == -1 && o.gid == -1 {
		return nil
	}
	if err := os.Chown(path, o.uid, o.gid); err != nil {
		return fmt.Errorf("failed to set owner/group for %s: %w", path, err)
	}
	return nil
}

func parseOwnershipID(value string) (int, bool) {
	id, err := strconv.ParseUint(value, 10, 32)
	// chown reserves (uid_t)-1 and (gid_t)-1 to leave ownership unchanged.
	return int(id), err == nil && id != 1<<32-1
}

func RenameFile(item model.RenameFileItem) error {
	srcPath, err := pathutil.ExpandAbsPath(item.Src)
	if err != nil {
		return fmt.Errorf("invalid source path: %w", err)
	}

	dstPath, err := pathutil.ExpandAbsPath(item.Dest)
	if err != nil {
		return fmt.Errorf("invalid destination path: %w", err)
	}

	// Lstat, so a symbolic link is moved itself, as os.Rename does.
	srcInfo, err := os.Lstat(srcPath)
	if os.IsNotExist(err) {
		return fmt.Errorf("source path not found: %s: %w", item.Src, err)
	}

	// Checked before the destination's parents are created, so a refused
	// move leaves nothing behind inside the source.
	if err == nil && movesIntoItself(srcPath, dstPath, srcInfo) {
		return fmt.Errorf("%w: %s -> %s", errMoveIntoItself, item.Src, item.Dest)
	}

	dstDir := filepath.Dir(dstPath)

	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return fmt.Errorf("failed to create destination directory: %w", err)
	}

	if _, err := os.Lstat(dstPath); err == nil {
		return fmt.Errorf("%w: %s", errDestinationExists, item.Dest)
	}

	if err := os.Rename(srcPath, dstPath); err != nil {
		return fmt.Errorf("failed to rename file: %w", err)
	}

	return nil
}

// MkdirAllWithOwnership creates targetDir and any missing parents, then applies
// owner/group only to the directories that were actually created (not pre-existing ones).
func MkdirAllWithOwnership(targetDir string, dirPerm os.FileMode, owner, group string) error {
	// Walk up to find the first directory that needs to be created.
	firstNew := ""
	cur := targetDir
	for {
		if _, err := os.Stat(cur); err == nil {
			break
		}
		firstNew = cur
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	if err := os.MkdirAll(targetDir, dirPerm); err != nil {
		return err
	}

	if firstNew == "" || (owner == "" && group == "") {
		return nil
	}

	// Apply ownership to every newly created directory from firstNew down to targetDir.
	rel, err := filepath.Rel(firstNew, targetDir)
	if err != nil {
		return err
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur = firstNew
	if err := SetFileOwnership(cur, owner, group); err != nil {
		return err
	}
	for _, p := range parts {
		if p == "." {
			continue
		}
		cur = filepath.Join(cur, p)
		if err := SetFileOwnership(cur, owner, group); err != nil {
			return err
		}
	}
	return nil
}

func fileType(fileInfo os.FileInfo) string {
	mode := fileInfo.Mode()
	if mode&os.ModeSymlink != 0 {
		return "symlink"
	}
	if fileInfo.IsDir() {
		return "directory"
	}
	if mode.IsRegular() {
		return "file"
	}
	return "other"
}

type fileInfoBuilder struct {
	users, groups ownershipNames
}

// Each walk gets its own names. Single-file lookups use the zero value.
func newFileInfoBuilder() fileInfoBuilder {
	return fileInfoBuilder{users: make(ownershipNames), groups: make(ownershipNames)}
}

type ownershipNames map[uint32]string

func (names ownershipNames) lookup(id uint32, resolve func(string) (string, error)) string {
	if name, ok := names[id]; ok {
		return name
	}
	number := strconv.FormatUint(uint64(id), 10)
	name, err := resolve(number)
	if err != nil {
		return number
	}
	if names != nil {
		names[id] = name
	}
	return name
}

func (b fileInfoBuilder) buildFileInfo(absPath string, fileInfo os.FileInfo) (model.FileInfo, error) {
	stat := fileInfo.Sys().(*syscall.Stat_t)
	owner := b.users.lookup(stat.Uid, func(id string) (string, error) {
		account, err := user.LookupId(id)
		if err != nil {
			return "", err
		}
		return account.Username, nil
	})
	group := b.groups.lookup(stat.Gid, func(id string) (string, error) {
		group, err := user.LookupGroupId(id)
		if err != nil {
			return "", err
		}
		return group.Name, nil
	})
	mode := strconv.FormatInt(int64(fileInfo.Mode().Perm()), 8)

	return model.FileInfo{
		Path:       absPath,
		Type:       fileType(fileInfo),
		Size:       fileInfo.Size(),
		ModifiedAt: fileInfo.ModTime(),
		CreatedAt:  getFileCreateTime(absPath, fileInfo),
		Permission: model.Permission{
			Owner: owner,
			Group: group,
			Mode:  func() int { i, _ := strconv.Atoi(mode); return i }(),
		},
	}, nil
}

func GetFileInfo(filePath string) (model.FileInfo, error) {
	absPath, err := pathutil.ExpandAbsPath(filePath)
	if err != nil {
		return model.FileInfo{}, fmt.Errorf("invalid path %s: %w", filePath, err)
	}

	fileInfo, err := os.Lstat(absPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return model.FileInfo{}, fmt.Errorf("file not found: %s: %w", filePath, err)
		}
		return model.FileInfo{}, fmt.Errorf("error accessing file %s: %w", filePath, err)
	}

	return fileInfoBuilder{}.buildFileInfo(absPath, fileInfo)
}
