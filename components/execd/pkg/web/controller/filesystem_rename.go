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
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// errDestinationExists marks a move refused because its destination is taken.
var errDestinationExists = errors.New("destination path already exists")

// errMoveIntoItself marks a move refused because its destination lies below
// its source, which no rename can do.
var errMoveIntoItself = errors.New("cannot move a path into itself")

// isBelow reports whether path lies strictly below dir. Both are clean
// absolute paths, so the check is lexical.
func isBelow(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// movesIntoItself reports whether renaming src (with Lstat info srcInfo) to
// dst would put a directory inside itself. Only a real directory can contain
// its destination: a symbolic link is moved itself, so moving it into its
// target is fine. Both paths are compared after resolving symbolic links, so
// a destination reached through a link that leaves the source is allowed.
func movesIntoItself(src, dst string, srcInfo os.FileInfo) bool {
	if !srcInfo.IsDir() {
		return false
	}
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return isBelow(src, dst)
	}
	return isBelow(realSrc, resolveExisting(dst))
}

// resolveExisting resolves symbolic links in the longest existing prefix of
// a clean absolute path and keeps the components that do not exist yet.
func resolveExisting(path string) string {
	rest := ""
	for p := path; ; p = filepath.Dir(p) {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		if parent := filepath.Dir(p); parent == p {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// errPathIsDirectory marks a file delete refused because the path is a directory.
var errPathIsDirectory = errors.New("path is a directory")

func validateRenameFiles(request []model.RenameFileItem) error {
	for _, item := range request {
		if item.Src == "" || item.Dest == "" {
			return errors.New("src and dest must not be empty")
		}
	}
	return nil
}

func validateExpandedRenameFiles(request []model.RenameFileItem) error {
	if err := validateRenameFiles(request); err != nil {
		return err
	}
	for _, item := range request {
		for _, path := range []string{item.Src, item.Dest} {
			expanded, err := pathutil.ExpandPath(path)
			// Leave expansion errors to RenameFile's existing error handling.
			if err == nil && expanded == "" {
				return errors.New("src and dest must not expand to empty paths")
			}
		}
	}
	return nil
}
