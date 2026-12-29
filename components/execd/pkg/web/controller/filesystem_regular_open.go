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
	"io"
	"os"
)

// openRegularFileNonBlocking opens path without letting a FIFO or device
// swapped in after a caller's stat block the request, then verifies the opened
// descriptor itself is a regular file. Callers operate on the returned handle
// rather than reopening the path.
func openRegularFileNonBlocking(path string, flag int, perm os.FileMode) (*os.File, os.FileInfo, error) {
	file, err := openFileNonBlocking(path, flag, perm)
	if err != nil {
		if isNonRegularOpenError(err) {
			return nil, nil, &os.PathError{Op: "open", Path: path, Err: errNotRegularFile}
		}
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: errNotRegularFile}
	}
	return file, info, nil
}

// overwriteOpenFile replaces the contents of an already-open regular file.
// Truncating only after the descriptor has been validated avoids opening a
// swapped-in FIFO with O_TRUNC.
func overwriteOpenFile(file *os.File, content []byte) error {
	if err := file.Truncate(0); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	for len(content) > 0 {
		n, err := file.Write(content)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		content = content[n:]
	}
	return nil
}
