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
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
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
	owner     string
	group     string
	ownership fileOwnership
	created   bool
}

func makeDirs(request map[string]model.Permission) error {
	dirs := make([]requestedDir, 0, len(request))
	for path, perm := range request {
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

		// A retry skips existing directories, so validate before creating any.
		mode, err := strconv.ParseUint(strconv.Itoa(perm.Mode), 8, 32)
		if err != nil {
			return err
		}
		ownership, err := resolveFileOwnership(perm.Owner, perm.Group)
		if err != nil {
			return err
		}
		dirs = append(dirs, requestedDir{
			path: abs, mode: os.FileMode(mode), ownership: ownership,
			owner: perm.Owner, group: perm.Group,
		})
	}

	// A parent has a shorter absolute path. Create it before a child can
	// implicitly create it with the child's ownership.
	slices.SortFunc(dirs, func(a, b requestedDir) int {
		return cmp.Compare(len(a.path), len(b.path))
	})

	var firstErr error
	for i := range dirs {
		if err := dirs[i].create(); err != nil {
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

func (dir *requestedDir) create() error {
	if err := MkdirAllWithOwnership(filepath.Dir(dir.path), os.ModePerm, dir.owner, dir.group); err != nil {
		return err
	}

	// Keep the directory private until its explicit mode is applied.
	mode := os.ModePerm
	if dir.mode != 0 {
		mode = 0o700
	}
	if err := os.Mkdir(dir.path, mode); err != nil {
		if info, statErr := os.Stat(dir.path); statErr == nil && info.IsDir() {
			return nil
		}
		return err
	}
	dir.created = true
	return nil
}

func (dir requestedDir) applyPermission() error {
	if !dir.created {
		return nil
	}
	if err := dir.ownership.apply(dir.path); err != nil {
		return err
	}
	if dir.mode == 0 {
		return nil
	}
	return os.Chmod(dir.path, dir.mode)
}
