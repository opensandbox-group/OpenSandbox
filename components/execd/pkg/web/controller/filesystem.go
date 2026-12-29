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
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/gin-gonic/gin"

	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/util/glob"
	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// TODO: migrate FilesystemController to use vfs.FS interface,
// unifying the filesystem backend with IsolatedSessionController's file handlers.

type FilesystemController struct {
	*basicController
}

func NewFilesystemController(ctx *gin.Context) *FilesystemController {
	return &FilesystemController{basicController: newBasicController(ctx)}
}

func (c *FilesystemController) handleFileError(err error) {
	if errors.Is(err, fs.ErrNotExist) {
		c.RespondError(
			http.StatusNotFound,
			model.ErrorCodeFileNotFound,
			fmt.Sprintf("file not found. %v", err),
		)
	} else if errors.Is(err, errDestinationExists) || errors.Is(err, errNotRegularFile) {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, err.Error())
	} else {
		c.RespondError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error accessing file: %v", err),
		)
	}
}

func (c *FilesystemController) GetFilesInfo() {
	paths := c.ctx.QueryArray("path")
	if len(paths) == 0 {
		c.RespondSuccess(make(map[string]model.FileInfo))
		return
	}

	resp := make(map[string]model.FileInfo)
	for _, filePath := range paths {
		if err := rejectStagingPath(filePath); err != nil {
			c.handleFileError(err)
			return
		}
		fileInfo, err := GetFileInfo(filePath)
		if err != nil {
			c.handleFileError(err)
			return
		}
		resp[filePath] = fileInfo
	}

	c.RespondSuccess(resp)
}

func (c *FilesystemController) RemoveFiles() {
	paths := c.ctx.QueryArray("path")
	for _, filePath := range paths {
		if err := rejectStagingPath(filePath); err != nil {
			c.handleFileError(err)
			return
		}
		if err := DeleteFile(filePath); err != nil {
			if errors.Is(err, errPathIsDirectory) {
				c.RespondError(
					http.StatusBadRequest,
					model.ErrorCodeInvalidRequest,
					fmt.Sprintf("%v; use DELETE /directories to remove a directory", err),
				)
				return
			}
			c.RespondError(
				http.StatusInternalServerError,
				model.ErrorCodeRuntimeError,
				fmt.Sprintf("error removing file %s. %v", filePath, err),
			)
			return
		}
	}

	c.RespondSuccess(nil)
}

func (c *FilesystemController) ChmodFiles() {
	var request map[string]model.Permission
	if err := c.bindJSON(&request); err != nil {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("error parsing request, MAYBE invalid body format. %v", err),
		)
		return
	}

	for file, item := range request {
		if err := rejectStagingPath(file); err != nil {
			c.handleFileError(err)
			return
		}
		err := ChmodFile(file, item)
		if err != nil {
			c.RespondError(
				http.StatusInternalServerError,
				model.ErrorCodeRuntimeError,
				fmt.Sprintf("error changing permissions for %s. %v", file, err),
			)
			return
		}
	}

	c.RespondSuccess(nil)
}

func (c *FilesystemController) RenameFiles() {
	var request []model.RenameFileItem
	if err := c.bindJSON(&request); err != nil {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("error parsing request, MAYBE invalid body format. %v", err),
		)
		return
	}

	if err := validateExpandedRenameFiles(request); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, err.Error())
		return
	}

	for _, renameItem := range request {
		if err := rejectStagingPath(renameItem.Src); err != nil {
			c.handleFileError(err)
			return
		}
		if err := rejectStagingPath(renameItem.Dest); err != nil {
			c.handleFileError(err)
			return
		}
		if err := RenameFile(renameItem); err != nil {
			c.handleFileError(err)
			return
		}
	}

	c.RespondSuccess(nil)
}

func (c *FilesystemController) RemoveDirs() {
	paths := c.ctx.QueryArray("path")
	for _, dir := range paths {
		resolvedDir, err := pathutil.ExpandPath(dir)
		if err != nil {
			c.RespondError(
				http.StatusInternalServerError,
				model.ErrorCodeRuntimeError,
				fmt.Sprintf("error resolving directory %s. %v", dir, err),
			)
			return
		}
		if err := rejectStagingPath(resolvedDir); err != nil {
			c.handleFileError(err)
			return
		}
		// Stat follows a symbolic link, so a link to a directory is still
		// accepted; RemoveAll then removes only the link.
		if info, err := os.Stat(resolvedDir); err == nil && !info.IsDir() {
			c.RespondError(
				http.StatusBadRequest,
				model.ErrorCodeInvalidRequest,
				fmt.Sprintf("path is not a directory: %s; use DELETE /files to remove a file", dir),
			)
			return
		}
		if err := os.RemoveAll(resolvedDir); err != nil {
			c.RespondError(
				http.StatusInternalServerError,
				model.ErrorCodeRuntimeError,
				fmt.Sprintf("error removing directory %s. %v", dir, err),
			)
			return
		}
	}

	c.RespondSuccess(nil)
}

func (c *FilesystemController) ListDirectory() {
	path := c.ctx.Query("path")
	if path == "" {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeMissingQuery,
			"missing query parameter 'path'",
		)
		return
	}

	depth := 1
	if rawDepth := c.ctx.Query("depth"); rawDepth != "" {
		parsedDepth, err := strconv.Atoi(rawDepth)
		if err != nil || parsedDepth < 0 {
			c.RespondError(
				http.StatusBadRequest,
				model.ErrorCodeInvalidRequest,
				fmt.Sprintf("invalid query parameter 'depth': %s", rawDepth),
			)
			return
		}
		depth = parsedDepth
	}

	path, err := pathutil.ExpandAbsPath(path)
	if err != nil {
		c.RespondError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error converting path %s to absolute. %v", path, err),
		)
		return
	}

	// Use Lstat so a symlink passed as the root is detected and rejected
	// rather than silently followed: /directories/list never traverses
	// symlinks (see the public spec), so listing through a symlink-as-root
	// would expose a different subtree than the caller asked for.
	info, err := os.Lstat(path)
	if err != nil {
		c.handleFileError(err)
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("path is a symbolic link, refusing to traverse: %s", path),
		)
		return
	}
	if !info.IsDir() {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("path is not a directory: %s", path),
		)
		return
	}

	entries, err := listDirectoryEntries(path, depth, os.ReadDir)
	if err != nil {
		c.RespondError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error listing directory %s. %v", path, err),
		)
		return
	}

	c.RespondSuccess(entries)
}

// listDirectoryEntries lists root and, to maxDepth levels, its subdirectories,
// reading each directory with readDir. The listing is not a snapshot: an entry
// removed while it is listed, a subdirectory included, is left out, as search
// leaves out a matched entry that disappeared, and so is a subdirectory
// replaced by a file before it is read. Any other error fails it.
func listDirectoryEntries(root string, maxDepth int, readDir func(string) ([]os.DirEntry, error)) ([]model.FileInfo, error) {
	entries := make([]model.FileInfo, 0, 16)
	if maxDepth == 0 {
		return entries, nil
	}

	var walk func(string, int) error
	walk = func(dir string, currentDepth int) error {
		dirEntries, err := readDir(dir)
		// A subdirectory removed, or replaced by a file, since its parent
		// was read is left out.
		if currentDepth > 0 && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
			return nil
		}
		if err != nil {
			return err
		}

		for _, entry := range dirEntries {
			if isAnyStagingName(entry.Name()) {
				continue
			}
			entryPath := filepath.Join(dir, entry.Name())
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}

			entryInfo, err := buildFileInfo(entryPath, info)
			if err != nil {
				return err
			}
			entries = append(entries, entryInfo)

			if entry.IsDir() && currentDepth+1 < maxDepth {
				if err := walk(entryPath, currentDepth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}

	return entries, walk(root, 0)
}

func (c *FilesystemController) SearchFiles() {
	path := c.ctx.Query("path")
	if path == "" {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeMissingQuery,
			"missing query parameter 'path'",
		)
		return
	}

	path, err := pathutil.ExpandAbsPath(path)
	if err != nil {
		c.RespondError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error converting path %s to absolute. %v", path, err),
		)
		return
	}

	_, err = os.Stat(path)
	if err != nil {
		c.handleFileError(err)
		return
	}

	pattern := c.ctx.Query("pattern")
	if pattern == "" {
		pattern = "**"
	}
	if !glob.ValidPattern(pattern) {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("invalid pattern %s", pattern),
		)
		return
	}

	files := make([]model.FileInfo, 0, 16)
	err = filepath.WalkDir(path, func(filePath string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("error accessing path %s: %w", filePath, err)
		}
		if entry.IsDir() {
			return nil
		}
		if isAnyStagingName(entry.Name()) {
			return nil
		}

		match, err := glob.PathMatch(pattern, entry.Name())
		if err != nil {
			return fmt.Errorf("invalid pattern %s: %w", pattern, err)
		}
		if !match {
			return nil
		}

		// Unmatched entries need no metadata; matched entries may have disappeared.
		info, err := os.Lstat(filePath)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("error accessing path %s: %w", filePath, err)
		}
		if info.IsDir() {
			return nil
		}
		fileInfo, err := buildFileInfo(filePath, info)
		if err != nil {
			return err
		}
		files = append(files, fileInfo)

		return nil
	})

	if err != nil {
		c.RespondError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error searching files. %v", err),
		)
		return
	}

	c.RespondSuccess(files)
}

func (c *FilesystemController) ReplaceContent() {
	verbose := c.ctx.Query("verbose") == "true"

	var request map[string]model.ReplaceFileContentItem
	if err := c.bindJSON(&request); err != nil {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("error parsing request, MAYBE invalid body format. %v", err),
		)
		return
	}

	if err := validateReplaceItems(request); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, err.Error())
		return
	}

	var results map[string]model.ReplaceFileContentResult
	if verbose {
		results = make(map[string]model.ReplaceFileContentResult)
	}

	for file, item := range request {
		origPath := file
		file, err := pathutil.ExpandAbsPath(file)
		if err != nil {
			c.handleFileError(err)
			return
		}
		if err := rejectStagingPath(file); err != nil {
			c.handleFileError(err)
			return
		}

		info, err := os.Stat(file)
		if err != nil {
			c.handleFileError(err)
			return
		}
		if !info.Mode().IsRegular() {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
				fmt.Sprintf("path is not a regular file: %s", file))
			return
		}

		content, err := os.ReadFile(file)
		if err != nil {
			c.handleFileError(err)
			return
		}

		contentStr := string(content)
		newContent := strings.ReplaceAll(contentStr, item.Old, item.New)
		if err := writeReplacement(file, newContent); err != nil {
			c.handleFileError(err)
			return
		}

		if verbose {
			results[origPath] = model.ReplaceFileContentResult{
				ReplacedCount: strings.Count(contentStr, item.Old),
			}
		}
	}

	if verbose {
		c.RespondSuccess(results)
	} else {
		c.RespondSuccess(nil)
	}
}

// writeReplacement follows the final symlink and checks write access to the
// file itself. A rename alone would only require access to its directory.
func writeReplacement(path, content string) (err error) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if err := rejectStagingPath(target); err != nil {
		return err
	}
	// The target can change after the initial check. A FIFO with no reader
	// would block the open before we could check the descriptor.
	source, err := os.OpenFile(target, os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, syscall.ENXIO) {
		return errNotRegularFile
	}
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if closeErr := source.Close(); closeErr != nil {
			if committed {
				log.Warn("replace: close source file: %v", closeErr)
			} else {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errNotRegularFile
	}

	// Replacing one name would leave the other links with stale content.
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink > 1 {
		return replaceInPlace(source, content, nil)
	}
	tmp, err := createUploadTemp(filepath.Dir(target), 0o600)
	if err != nil {
		// Some writable files have no writable siblings, including procfs
		// controls where creation fails with ENOENT.
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) ||
			errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.ENOTSUP) {
			return replaceInPlace(source, content, err)
		}
		return err
	}
	err = commitStagedFile(tmp, target, info, strings.NewReader(content), source)
	if replacementNeedsInPlace(err) {
		return replaceInPlace(source, content, err)
	}
	committed = err == nil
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

// Reuse the checked descriptor so the fallback cannot reopen a different file.
func replaceInPlace(file *os.File, content string, stageErr error) error {
	if err := file.Truncate(0); err != nil {
		return errors.Join(stageErr, err)
	}
	if _, err := file.WriteString(content); err != nil {
		return errors.Join(stageErr, err)
	}
	return nil
}
