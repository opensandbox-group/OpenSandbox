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

package isolation

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/util/glob"
	"github.com/alibaba/opensandbox/execd/pkg/vfs"
)

var errStaticFileReadOnly = errors.New("file mount is read-only")

// StaticFileView serves an immutable read-only single file at a namespace
// mount path, mirroring bwrap --perms 0444 --ro-bind-data in the files API.
type StaticFileView struct {
	mountPath string
	data      []byte
	modTime   time.Time
}

var _ vfs.FS = (*StaticFileView)(nil)

// NewStaticFileView creates an immutable read-only file view mounted at
// mountPath.
func NewStaticFileView(mountPath string, data []byte) *StaticFileView {
	return &StaticFileView{
		mountPath: filepath.Clean(mountPath),
		data:      append([]byte(nil), data...),
		modTime:   time.Now(),
	}
}

func (v *StaticFileView) checkPath(op, path string) error {
	cleaned := filepath.Clean(path)
	if cleaned == v.mountPath || cleaned == "." {
		return nil
	}
	if strings.HasPrefix(cleaned, v.mountPath+"/") {
		return &os.PathError{Op: op, Path: path, Err: syscall.ENOTDIR}
	}
	return &os.PathError{Op: op, Path: path, Err: os.ErrNotExist}
}

func (v *StaticFileView) denyWrite(op, path string) error {
	return &os.PathError{Op: op, Path: path, Err: errStaticFileReadOnly}
}

func (v *StaticFileView) fileInfo() os.FileInfo {
	return staticFileInfo{
		name:    filepath.Base(v.mountPath),
		size:    int64(len(v.data)),
		modTime: v.modTime,
	}
}

func (v *StaticFileView) Stat(path string) (os.FileInfo, error) {
	if err := v.checkPath("stat", path); err != nil {
		return nil, err
	}
	return v.fileInfo(), nil
}

func (v *StaticFileView) ReadFile(path string) ([]byte, error) {
	if err := v.checkPath("open", path); err != nil {
		return nil, err
	}
	return append([]byte(nil), v.data...), nil
}

func (v *StaticFileView) Open(path string) (*os.File, error) {
	if err := v.checkPath("open", path); err != nil {
		return nil, err
	}
	return openReadOnlyMemoryFile(filepath.Base(v.mountPath), v.data)
}

func (v *StaticFileView) WriteFile(path string, _ []byte, _ os.FileMode) error {
	return v.denyWrite("write", path)
}

func (v *StaticFileView) WriteFileReader(path string, _ io.Reader, _ os.FileMode) (int64, error) {
	return 0, v.denyWrite("write", path)
}

func (v *StaticFileView) Remove(path string) error {
	return v.denyWrite("remove", path)
}

func (v *StaticFileView) RemoveAll(path string) error {
	return v.denyWrite("remove", path)
}

func (v *StaticFileView) MkdirAll(path string, _ os.FileMode) error {
	return v.denyWrite("mkdir", path)
}

func (v *StaticFileView) Rename(oldPath, _ string) error {
	return v.denyWrite("rename", oldPath)
}

func (v *StaticFileView) Chmod(path string, _ os.FileMode) error {
	return v.denyWrite("chmod", path)
}

func (v *StaticFileView) ReadDir(path string) ([]os.DirEntry, error) {
	if err := v.checkPath("readdir", path); err != nil {
		return nil, err
	}
	return nil, &os.PathError{Op: "readdir", Path: path, Err: syscall.ENOTDIR}
}

func (v *StaticFileView) Search(root, pattern string) ([]string, error) {
	if !glob.ValidPattern(pattern) {
		return nil, filepath.ErrBadPattern
	}
	if err := v.checkPath("search", root); err != nil {
		return nil, err
	}
	if matched, _ := glob.PathMatch(pattern, filepath.Base(v.mountPath)); matched {
		return []string{"."}, nil
	}
	return nil, nil
}

func (v *StaticFileView) ReplaceContent(path, _, _ string) error {
	return v.denyWrite("write", path)
}

type staticFileInfo struct {
	name    string
	size    int64
	modTime time.Time
}

func (fi staticFileInfo) Name() string       { return fi.name }
func (fi staticFileInfo) Size() int64        { return fi.size }
func (fi staticFileInfo) Mode() os.FileMode  { return 0o444 }
func (fi staticFileInfo) ModTime() time.Time { return fi.modTime }
func (fi staticFileInfo) IsDir() bool        { return false }
func (fi staticFileInfo) Sys() any           { return nil }
