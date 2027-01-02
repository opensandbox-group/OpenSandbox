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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/vfs"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func (c *IsolatedSessionController) getMergedView() (vfs.FS, func(), error) {
	if isolatedRunner == nil {
		c.RespondError(http.StatusServiceUnavailable, model.ErrorCodeServiceUnavailable, "isolation unavailable")
		return nil, nil, fmt.Errorf("isolation unavailable")
	}
	sessionID := c.ctx.Param("sessionId")
	mv, release, err := isolatedRunner.GetMergedViewWithLease(sessionID)
	if err != nil {
		if errors.Is(err, runtime.ErrContextNotFound) {
			c.RespondError(http.StatusNotFound, model.ErrorCodeSessionNotFound, "session not found")
			return nil, nil, err
		}
		c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
		return nil, nil, err
	}
	if mv == nil {
		if release != nil {
			release()
		}
		c.RespondError(http.StatusNotFound, model.ErrorCodeSessionNotFound, "session not found")
		return nil, nil, fmt.Errorf("no merged view")
	}
	return mv, release, nil
}

func (c *IsolatedSessionController) GetFilesInfo() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	paths := c.ctx.QueryArray("path")
	if len(paths) == 0 {
		c.RespondSuccess(make(map[string]model.FileInfo))
		return
	}

	resp := make(map[string]model.FileInfo)
	for _, filePath := range paths {
		cleaned := filepath.Clean(filePath)
		info, err := mv.Stat(cleaned)
		if err != nil {
			if os.IsNotExist(err) {
				c.RespondError(http.StatusNotFound, model.ErrorCodeFileNotFound, err.Error())
			} else {
				c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			}
			return
		}
		resp[filePath] = buildIsolatedFileInfo(filePath, info)
	}
	c.RespondSuccess(resp)
}

func (c *IsolatedSessionController) SearchFiles() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	path := c.ctx.Query("path")
	if path == "" {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeMissingQuery, "missing query parameter 'path'")
		return
	}
	if _, err := mv.Stat(path); err != nil {
		if os.IsNotExist(err) {
			c.RespondError(http.StatusNotFound, model.ErrorCodeFileNotFound, err.Error())
		} else {
			c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
		}
		return
	}

	pattern := c.ctx.Query("pattern")
	if pattern == "" {
		pattern = "**"
	}

	results, err := mv.Search(path, pattern)
	if err != nil {
		if errors.Is(err, filepath.ErrBadPattern) {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
				fmt.Sprintf("invalid pattern %s", pattern))
			return
		}
		c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
		return
	}

	files := make([]model.FileInfo, 0, len(results))
	for _, rel := range results {
		if isAnyStagingName(filepath.Base(rel)) {
			continue
		}
		info, err := mv.Stat(rel)
		if err != nil {
			continue
		}
		files = append(files, buildIsolatedFileInfo(rel, info))
	}
	c.RespondSuccess(files)
}

func (c *IsolatedSessionController) DownloadFile() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	filePath := c.ctx.Query("path")
	if filePath == "" {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeMissingQuery, "path is required")
		return
	}

	rawOffset := c.ctx.Query("offset")
	rawLimit := c.ctx.Query("limit")
	hasLineParams := rawOffset != "" || rawLimit != ""
	rangeHeader := c.ctx.GetHeader("Range")

	if hasLineParams && rangeHeader != "" {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			"line-based reading (offset/limit) and byte range (Range header) are mutually exclusive")
		return
	}

	f, err := mv.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			c.RespondError(http.StatusNotFound, model.ErrorCodeFileNotFound, err.Error())
			return
		}
		c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
		return
	}
	defer f.Close()

	fileInfo, err := f.Stat()
	if err != nil {
		c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
		return
	}

	if fileInfo.IsDir() {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			fmt.Sprintf("path is a directory: %s", filePath))
		return
	}
	if !fileInfo.Mode().IsRegular() {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			fmt.Sprintf("path is not a regular file: %s", filePath))
		return
	}

	if hasLineParams {
		c.serveIsolatedLineRange(f, rawOffset, rawLimit)
		return
	}

	request := c.ctx.Request
	var ranges []httpRange
	if rangeHeader != "" {
		ranges, err = ParseRange(rangeHeader, fileInfo.Size())
		if err != nil {
			switch rangeErrorStatus(request, fileInfo.ModTime(), err) {
			case http.StatusNotModified:
				if modtime := fileInfo.ModTime(); !modtime.IsZero() {
					c.ctx.Header("Last-Modified", modtime.UTC().Format(http.TimeFormat))
				}
				c.ctx.Status(http.StatusNotModified)
				c.ctx.Writer.WriteHeaderNow()
				return
			case http.StatusPreconditionFailed:
				c.ctx.Status(http.StatusPreconditionFailed)
				c.ctx.Writer.WriteHeaderNow()
				return
			case http.StatusOK:
				request = request.Clone(request.Context())
				request.Header.Del("Range")
			default:
				c.respondRangeError(rangeHeader, fileInfo.Size(), err)
				return
			}
		} else if len(ranges) == 0 {
			// Let ServeContent serve the full body when the range is ignored.
			request = request.Clone(request.Context())
			request.Header.Del("Range")
		}
	}

	c.ctx.Header("Content-Type", "application/octet-stream")
	c.ctx.Header("Content-Disposition", formatContentDisposition(filepath.Base(filePath)))
	if len(ranges) > 1 {
		request = request.Clone(request.Context())
		request.Header.Del("Range")
	}
	http.ServeContent(c.ctx.Writer, request, filepath.Base(filePath), fileInfo.ModTime(), f)
}

func (c *IsolatedSessionController) serveIsolatedLineRange(file *os.File, rawOffset, rawLimit string) {
	offset := int64(1)
	if rawOffset != "" {
		parsed, err := strconv.ParseInt(rawOffset, 10, 64)
		if err != nil || parsed < 1 {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
				fmt.Sprintf("invalid query parameter 'offset': %s", rawOffset))
			return
		}
		offset = parsed
	}

	limit := int64(-1)
	if rawLimit != "" {
		parsed, err := strconv.ParseInt(rawLimit, 10, 64)
		if err != nil || parsed < 1 {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
				fmt.Sprintf("invalid query parameter 'limit': %s", rawLimit))
			return
		}
		limit = parsed
	}

	c.ctx.Header("Content-Type", "text/plain; charset=utf-8")
	c.ctx.Status(http.StatusOK)

	reader := bufio.NewReader(file)
	if !skipDownloadLines(reader, offset-1) {
		return
	}
	var written int64
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimRight(line, "\r\n")
			if written > 0 {
				_, _ = c.ctx.Writer.Write([]byte("\n"))
			}
			_, _ = c.ctx.Writer.Write(line)
			written++
			if limit >= 0 && written >= limit {
				break
			}
		}
		if err != nil {
			break
		}
	}
}

func (c *IsolatedSessionController) UploadFile() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	metadataParts, fileParts, uerr := parseUploadForm(c.ctx)
	if uerr != nil {
		c.RespondError(uerr.status, uerr.code, uerr.message)
		return
	}

	for i := range metadataParts {
		meta, uerr := parseUploadMetadata(metadataParts[i])
		if uerr != nil {
			c.RespondError(uerr.status, uerr.code, uerr.message)
			return
		}

		file, err := fileParts[i].Open()
		if err != nil {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidFile, err.Error())
			return
		}

		filePath := filepath.Clean(meta.Path)
		dir := filepath.Dir(filePath)
		if dir != "." && dir != "/" {
			if err := mv.MkdirAll(dir, 0o755); err != nil {
				log.Warn("isolated upload: mkdir %s: %v", dir, err)
			}
		}

		perm := os.FileMode(0o644)
		if meta.Permission.Mode != 0 {
			mode, convErr := strconv.ParseUint(strconv.Itoa(meta.Permission.Mode), 8, 32)
			if convErr == nil {
				perm = os.FileMode(mode)
			}
		}

		if _, err := mv.WriteFileReader(filePath, file, perm); err != nil {
			file.Close()
			// A directory or FIFO at the path is the caller's mistake, as on
			// the non-isolated upload route.
			if errors.Is(err, isolation.ErrNotRegularFile) {
				c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidFileMetadata, err.Error())
				return
			}
			c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			return
		}
		file.Close()
	}

	c.RespondSuccess(nil)
}

func (c *IsolatedSessionController) RemoveFiles() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	paths := c.ctx.QueryArray("path")
	for _, p := range paths {
		if err := mv.Remove(p); err != nil {
			c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			return
		}
	}
	c.RespondSuccess(nil)
}

func (c *IsolatedSessionController) RenameFiles() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	var request []model.RenameFileItem
	if err := c.bindJSON(&request); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			fmt.Sprintf("error parsing request, MAYBE invalid body format. %v", err))
		return
	}

	if err := validateRenameFiles(request); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, err.Error())
		return
	}

	for _, item := range request {
		if err := mv.Rename(item.Src, item.Dest); err != nil {
			if os.IsNotExist(err) {
				c.RespondError(http.StatusNotFound, model.ErrorCodeFileNotFound, err.Error())
			} else {
				c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			}
			return
		}
	}
	c.RespondSuccess(nil)
}

func (c *IsolatedSessionController) ChmodFiles() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	var request map[string]model.Permission
	if err := c.bindJSON(&request); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			fmt.Sprintf("error parsing request, MAYBE invalid body format. %v", err))
		return
	}

	if err := validatePermissionModes(request); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, err.Error())
		return
	}

	for file, item := range request {
		if err := chmodIsolatedFile(mv, file, item); err != nil {
			c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			return
		}
	}
	c.RespondSuccess(nil)
}

// chmodIsolatedFile retains the view's ownership policy; metadata owner/group
// are ignored, as they are for isolated-session directory creation.
func chmodIsolatedFile(mv vfs.FS, file string, perm model.Permission) error {
	perm.ModeSet = perm.ModeSet || perm.Mode != 0
	if !perm.ModeSet {
		return nil
	}
	mode, err := permissionFileMode(perm.Mode)
	if err != nil {
		return err
	}
	return mv.Chmod(file, mode)
}

func (c *IsolatedSessionController) ReplaceContent() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	verbose := c.ctx.Query("verbose") == "true"

	var request map[string]model.ReplaceFileContentItem
	if err := c.bindJSON(&request); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			fmt.Sprintf("error parsing request, MAYBE invalid body format. %v", err))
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
		info, err := mv.Stat(file)
		if err != nil {
			if os.IsNotExist(err) {
				c.RespondError(http.StatusNotFound, model.ErrorCodeFileNotFound, err.Error())
			} else {
				c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			}
			return
		}
		// The overlay view reports a lower-layer symlink without following it;
		// readRegularFile below goes through it. Checking here first keeps a
		// FIFO from blocking the open.
		if mode := info.Mode().Type(); mode != 0 && mode != os.ModeSymlink {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
				fmt.Sprintf("path is not a regular file: %s", file))
			return
		}

		data, perm, err := readRegularFile(mv, file)
		if err != nil {
			switch {
			case os.IsNotExist(err):
				c.RespondError(http.StatusNotFound, model.ErrorCodeFileNotFound, err.Error())
			case errors.Is(err, errNotRegularFile):
				c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
					fmt.Sprintf("path is not a regular file: %s", file))
			default:
				c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			}
			return
		}

		contentStr := string(data)
		if verbose {
			results[file] = model.ReplaceFileContentResult{
				ReplacedCount: strings.Count(contentStr, item.Old),
			}
		}

		newContent := strings.ReplaceAll(contentStr, item.Old, item.New)
		if err := mv.WriteFile(file, []byte(newContent), perm); err != nil {
			c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			return
		}
	}

	if verbose {
		c.RespondSuccess(results)
	} else {
		c.RespondSuccess(nil)
	}
}

var errNotRegularFile = errors.New("not a regular file")

// readRegularFile reads a file through the view and returns its permission
// bits. Opening follows a symbolic link, so the bits are the target's rather
// than the link's 0777.
func readRegularFile(mv vfs.FS, file string) ([]byte, os.FileMode, error) {
	f, err := mv.Open(file)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, errNotRegularFile
	}
	data, err := io.ReadAll(f)
	return data, info.Mode().Perm(), err
}

func (c *IsolatedSessionController) MakeDirs() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	var request map[string]model.Permission
	if err := c.bindJSON(&request); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			fmt.Sprintf("error parsing request, MAYBE invalid body format. %v", err))
		return
	}

	if err := validatePermissionModes(request); err != nil {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest, err.Error())
		return
	}

	for dir, perm := range request {
		if err := makeIsolatedDir(mv, dir, perm); err != nil {
			if os.IsNotExist(err) {
				c.RespondError(http.StatusNotFound, model.ErrorCodeFileNotFound, err.Error())
			} else {
				c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			}
			return
		}
	}
	c.RespondSuccess(nil)
}

// The view creates traversable parents. Limit a new target's access until the
// view has assigned ownership and the final chmod can install special bits.
func makeIsolatedDir(mv vfs.FS, dir string, perm model.Permission) error {
	perm.ModeSet = perm.ModeSet || perm.Mode != 0
	mode := os.FileMode(0o755)
	if perm.ModeSet {
		var err error
		mode, err = permissionFileMode(perm.Mode)
		if err != nil {
			return err
		}
	}
	_, statErr := mv.Stat(dir)
	if statErr == nil {
		// An overlay may materialize a lower-only directory in upper here.
		return mv.MkdirAll(dir, mode)
	}
	// A lower non-directory can be shadowed by an upper directory.
	if !errors.Is(statErr, os.ErrNotExist) && !errors.Is(statErr, syscall.ENOTDIR) {
		return statErr
	}
	if err := mv.MkdirAll(dir, mode.Perm()&0o755); err != nil {
		return err
	}
	if perm.ModeSet {
		return mv.Chmod(dir, mode)
	}
	return nil
}

func (c *IsolatedSessionController) RemoveDirs() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	paths := c.ctx.QueryArray("path")
	for _, p := range paths {
		if err := mv.RemoveAll(p); err != nil {
			c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
			return
		}
	}
	c.RespondSuccess(nil)
}

func (c *IsolatedSessionController) ListDirectory() {
	mv, release, _ := c.getMergedView()
	if mv == nil {
		return
	}
	defer release()

	path := c.ctx.Query("path")
	if path == "" {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeMissingQuery, "missing query parameter 'path'")
		return
	}

	depth := 1
	if rawDepth := c.ctx.Query("depth"); rawDepth != "" {
		parsedDepth, err := strconv.Atoi(rawDepth)
		if err != nil || parsedDepth < 0 {
			c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
				fmt.Sprintf("invalid query parameter 'depth': %s", rawDepth))
			return
		}
		depth = parsedDepth
	}

	// Only a directory is listed, as on GET /directories/list.
	info, err := mv.Stat(path)
	if err != nil {
		c.respondListError(path, err)
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		c.respondListError(path, isolation.ErrSymlinkDenied)
		return
	}
	if !info.IsDir() {
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			fmt.Sprintf("path is not a directory: %s", path))
		return
	}

	entries, err := c.listIsolatedDir(mv, path, depth)
	if err != nil {
		c.respondListError(path, err)
		return
	}
	c.RespondSuccess(entries)
}

// respondListError answers a failure to list path the way GET
// /directories/list does. A path below a file does not exist.
func (c *IsolatedSessionController) respondListError(path string, err error) {
	switch {
	case errors.Is(err, isolation.ErrSymlinkDenied):
		c.RespondError(http.StatusBadRequest, model.ErrorCodeInvalidRequest,
			fmt.Sprintf("path is a symbolic link, refusing to traverse: %s", path))
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		c.RespondError(http.StatusNotFound, model.ErrorCodeFileNotFound, err.Error())
	default:
		c.RespondError(http.StatusInternalServerError, model.ErrorCodeRuntimeError, err.Error())
	}
}

// listIsolatedDir lists root and, to maxDepth levels, its subdirectories. Like
// listDirectoryEntries it leaves out an entry removed while it is listed and a
// subdirectory replaced by a file before it is read.
func (c *IsolatedSessionController) listIsolatedDir(mv vfs.FS, root string, maxDepth int) ([]model.FileInfo, error) {
	entries := make([]model.FileInfo, 0, 16)
	if maxDepth == 0 {
		return entries, nil
	}

	var walk func(string, int) error
	walk = func(dir string, currentDepth int) error {
		dirEntries, err := mv.ReadDir(dir)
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
			entries = append(entries, buildIsolatedFileInfo(entryPath, info))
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

func buildIsolatedFileInfo(path string, info os.FileInfo) model.FileInfo {
	modeStr := strconv.FormatInt(int64(info.Mode().Perm()), 8)
	modeInt, _ := strconv.Atoi(modeStr)

	return model.FileInfo{
		Path:       path,
		Type:       fileType(info),
		Size:       info.Size(),
		ModifiedAt: info.ModTime(),
		Permission: model.Permission{
			Mode: modeInt,
		},
	}
}
