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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// validateReplaceItems checks every entry before any file is rewritten, so a
// rejected request leaves all of its files untouched.
func validateReplaceItems(request map[string]model.ReplaceFileContentItem) error {
	for _, item := range request {
		if item.Old == "" {
			return errors.New("old content must not be empty")
		}
	}
	return nil
}

// writeReplacement follows the final symlink and checks write access to the
// file itself. A rename alone would only require access to its directory.
func writeReplacement(path, content string) error {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if err := rejectStagingPath(target); err != nil {
		return err
	}
	probe, err := os.OpenFile(target, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	info, linked, err := replacementInfo(probe)
	if err = errors.Join(err, probe.Close()); err != nil {
		return err
	}

	// Replacing one name would leave the other links with stale content.
	if linked {
		return replaceInPlace(target, content, nil)
	}
	tmp, err := createUploadTemp(filepath.Dir(target), 0o600)
	if err != nil {
		// Some writable files have no writable siblings, including procfs
		// controls where creation fails with ENOENT.
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) ||
			errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.ENOTSUP) {
			return replaceInPlace(target, content, err)
		}
		return err
	}
	err = commitStagedFile(tmp, target, info, strings.NewReader(content), true)
	if replacementNeedsInPlace(err) {
		return replaceInPlace(target, content, err)
	}
	return err
}

// Sticky directories and bind mounts can forbid a rename even for
// writable files. Never retry storage or write failures with O_TRUNC.
func replacementNeedsInPlace(err error) bool {
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) && linkErr.Op == "rename" {
		return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EBUSY)
	}
	var pathErr *os.PathError
	return errors.As(err, &pathErr) && pathErr.Op == "chown" && errors.Is(err, fs.ErrPermission)
}

func replaceInPlace(path, content string, stageErr error) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return errors.Join(stageErr, err)
	}
	_, err = file.WriteString(content)
	if err = errors.Join(err, file.Close()); err != nil {
		return errors.Join(stageErr, err)
	}
	return nil
}
