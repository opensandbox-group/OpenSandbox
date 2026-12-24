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

package controller

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

var (
	errConflictingDirectoryPermissions = errors.New("conflicting permissions for the same directory")
	errInvalidDirectoryMode            = errors.New("invalid mode")
)

func (c *FilesystemController) MakeDirs() {
	var request map[string]model.Permission
	if err := c.bindJSON(&request); err != nil {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("error parsing request, MAYBE invalid body format. %v", err),
		)
		return
	}

	if err := makeDirs(request); err != nil {
		if errors.Is(err, errConflictingDirectoryPermissions) || errors.Is(err, errInvalidDirectoryMode) {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, err.Error())
			return
		}
		c.handleFileError(err)
		return
	}
	c.RespondSuccess(nil)
}

func MakeDir(dir string, perm model.Permission) error {
	return makeDirs(map[string]model.Permission{dir: perm})
}

type requestedDir struct {
	path      string
	mode      os.FileMode
	modeSet   bool
	owner     string
	group     string
	ownership fileOwnership
	created   bool
}

func makeDirs(request map[string]model.Permission) error {
	pending := make(map[string]model.Permission, len(request))
	for path, perm := range request {
		perm.ModeSet = perm.ModeSet || perm.Mode != 0
		abs, err := pathutil.ExpandAbsPath(path)
		if err != nil {
			return err
		}
		if err := rejectStagingPath(abs); err != nil {
			return err
		}
		if info, err := os.Stat(abs); err == nil && info.IsDir() {
			continue
		}
		if prior, ok := pending[abs]; ok && prior != perm {
			return errConflictingDirectoryPermissions
		}
		pending[abs] = perm
	}

	// A retry skips existing directories, so validate before creating any.
	dirs := make([]requestedDir, 0, len(pending))
	for abs, perm := range pending {
		mode, err := permissionFileMode(perm.Mode)
		if err != nil {
			return fmt.Errorf("%w for %s: %w", errInvalidDirectoryMode, abs, err)
		}
		dirs = append(dirs, requestedDir{
			path: abs, mode: mode, modeSet: perm.ModeSet,
			owner: perm.Owner, group: perm.Group,
		})
	}
	// An ownership error must not mask a bad mode elsewhere in the batch.
	for i := range dirs {
		ownership, err := resolveFileOwnership(dirs[i].owner, dirs[i].group)
		if err != nil {
			return err
		}
		dirs[i].ownership = ownership
	}

	// A parent has a shorter absolute path. Create it before a child can
	// implicitly create it with the child's ownership.
	slices.SortFunc(dirs, func(a, b requestedDir) int {
		return cmp.Compare(len(a.path), len(b.path))
	})

	var firstErr error
	for i := range dirs {
		if err := dirs[i].create(i < len(dirs)-1); err != nil {
			firstErr = err
			break
		}
	}

	// A restrictive parent can block access to its children. Finish from
	// the bottom up, including directories created before a later failure.
	for _, dir := range slices.Backward(dirs) {
		applyErr := dir.applyPermission()
		firstErr = cmp.Or(firstErr, applyErr)
	}
	return firstErr
}

func (dir *requestedDir) create(mayHaveChildren bool) error {
	if err := MkdirAllWithOwnership(filepath.Dir(dir.path), os.ModePerm, dir.owner, dir.group); err != nil {
		return err
	}

	// Keep the directory private until its explicit mode is applied.
	mode := os.ModePerm
	if dir.modeSet {
		mode = 0o700
	}
	if err := os.Mkdir(dir.path, mode); err != nil {
		if info, statErr := os.Stat(dir.path); statErr == nil && info.IsDir() {
			// A concurrent creator owns the permissions, even if our initial stat missed it.
			return nil
		}
		return err
	}
	dir.created = true
	// Linux children inherit both setgid and the current GID. Keep the
	// creator as owner so 0700 still allows traversal until the batch ends.
	if runtime.GOOS == "linux" && mayHaveChildren && dir.modeSet {
		setgid := dir.mode & os.ModeSetgid
		if setgid != 0 {
			if err := dir.ownership.applyGroup(dir.path); err != nil {
				return err
			}
		}
		info, err := os.Stat(dir.path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSetgid != setgid {
			return os.Chmod(dir.path, info.Mode().Perm()|setgid)
		}
	}
	return nil
}

func (dir requestedDir) applyPermission() error {
	if !dir.created {
		return nil
	}
	if err := dir.ownership.apply(dir.path); err != nil {
		return err
	}
	if !dir.modeSet {
		return nil
	}
	return os.Chmod(dir.path, dir.mode)
}
