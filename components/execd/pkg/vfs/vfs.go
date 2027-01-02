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

// Package vfs defines a virtual filesystem interface used by file handlers.
package vfs

import (
	"errors"
	"io"
	"os"
	"time"
)

// FS abstracts filesystem operations so that both the host OS and
// overlay (MergedView) can be used interchangeably by file handlers.
type FS interface {
	Stat(path string) (os.FileInfo, error)
	ReadFile(path string) ([]byte, error)
	WriteFile(path string, data []byte, perm os.FileMode) error
	WriteFileReader(path string, r io.Reader, perm os.FileMode) (int64, error)
	Remove(path string) error
	RemoveAll(path string) error
	MkdirAll(path string, perm os.FileMode) error
	Rename(oldPath, newPath string) error
	Chmod(path string, mode os.FileMode) error
	ReadDir(path string) ([]os.DirEntry, error)
	Open(path string) (*os.File, error)
	Search(root, pattern string) ([]string, error)
	ReplaceContent(path, old, newStr string) error
}

type timedWriter interface {
	WriteFileReaderWithTime(path string, r io.Reader, perm os.FileMode, modifiedAt *time.Time) (int64, error)
}

// WriteFileReaderWithTime keeps ordinary writes compatible with any FS. A
// requested timestamp must be applied by the writer before it publishes the file.
func WriteFileReaderWithTime(fs FS, path string, r io.Reader, perm os.FileMode, modifiedAt *time.Time) (int64, error) {
	if modifiedAt == nil {
		return fs.WriteFileReader(path, r, perm)
	}
	writer, ok := fs.(timedWriter)
	if !ok {
		return 0, errors.ErrUnsupported
	}
	return writer.WriteFileReaderWithTime(path, r, perm, modifiedAt)
}
