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
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"syscall"
)

var errNotDirectory = errors.New("path is not a directory")

// A lookup through a regular file is a missing resource, while creating
// directories through one is an invalid destination.
func fileLookupError(err error) error {
	if !errors.Is(err, fs.ErrNotExist) && errors.Is(err, syscall.ENOTDIR) {
		return lookupNotExistError{err}
	}
	return err
}

// Keep the filesystem's diagnostic, while exposing both the missing-resource
// classification and the original error to callers.
type lookupNotExistError struct{ error }

func (e lookupNotExistError) Is(target error) bool { return target == fs.ErrNotExist }
func (e lookupNotExistError) Unwrap() error        { return e.error }

func directoryCreateError(err error) error {
	if !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	// Windows aliases ENOTDIR to ERROR_PATH_NOT_FOUND. Only classify it as
	// an invalid destination when the failed mkdir path is a non-directory.
	if runtime.GOOS == "windows" {
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			return err
		}
		if info, statErr := os.Stat(pathErr.Path); statErr != nil || info.IsDir() {
			return err
		}
	}
	return fmt.Errorf("%w: %w", errNotDirectory, err)
}
