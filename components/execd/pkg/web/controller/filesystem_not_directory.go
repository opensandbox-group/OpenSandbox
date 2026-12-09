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
	"syscall"
)

// errNotDirectory marks a directory that cannot be created because a
// component of its path is a file. Looking such a path up fails with ENOTDIR
// too, which means nothing is there (404); creating it is the client's
// mistake (400), so this error deliberately does not wrap syscall.ENOTDIR.
var errNotDirectory = errors.New("a component of the path is a file, not a directory")

// notDirectoryError returns err, from creating a path's directories, as
// errNotDirectory naming the file in the way when it is ENOTDIR (os.MkdirAll
// reports it on Windows too); any other error is returned as it is.
func notDirectoryError(err error) error {
	if !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return fmt.Errorf("%w: %s", errNotDirectory, pathErr.Path)
	}
	return errNotDirectory
}
