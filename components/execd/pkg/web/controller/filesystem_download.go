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

package controller

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/alibaba/opensandbox/execd/pkg/util/pathutil"
	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// DownloadFile serves a file for download with support for range requests
// and line-based reading via offset/limit query parameters.
func (c *FilesystemController) DownloadFile() {
	filePath := c.ctx.Query("path")
	if filePath == "" {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeMissingQuery,
			"missing query parameter 'path'",
		)
		return
	}
	resolvedFilePath, err := pathutil.ExpandPath(filePath)
	if err != nil {
		c.RespondError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error resolving file path: %s. %v", filePath, err),
		)
		return
	}
	if err := rejectStagingPath(resolvedFilePath); err != nil {
		c.handleFileError(err)
		return
	}

	rawOffset := c.ctx.Query("offset")
	rawLimit := c.ctx.Query("limit")
	hasLineParams := rawOffset != "" || rawLimit != ""
	rangeHeader := c.ctx.GetHeader("Range")

	if hasLineParams && rangeHeader != "" {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			"line-based reading (offset/limit) and byte range (Range header) are mutually exclusive",
		)
		return
	}

	// Stat before opening: opening a FIFO without a writer blocks until a
	// writer appears, so non-regular targets must be rejected up front.
	pathInfo, err := os.Stat(resolvedFilePath)
	if err != nil {
		c.handleFileError(err)
		return
	}
	if c.rejectUnsupportedDownloadTarget(pathInfo, resolvedFilePath) {
		return
	}

	file, err := openDownloadFile(resolvedFilePath)
	if err != nil {
		c.handleFileError(err)
		return
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if err != nil {
		c.RespondError(
			http.StatusInternalServerError,
			model.ErrorCodeRuntimeError,
			fmt.Sprintf("error getting file stat info: %s. %v", resolvedFilePath, err),
		)
		return
	}
	// The path may have been replaced between stat and open. Validate the
	// opened file as well before using its size or seeking it.
	if c.rejectUnsupportedDownloadTarget(fileInfo, resolvedFilePath) {
		return
	}

	if hasLineParams {
		c.serveLineRange(file, rawOffset, rawLimit)
		return
	}

	// Parse Range first: the 416 error body must not carry the file's headers.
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

	// procfs seq_file entries and sysfs/cgroupfs attributes are regular files
	// that report a zero size, so ServeContent seeks to the end, sees 0 bytes
	// and serves an empty body as a successful download. Their reads are
	// legitimate, so stream them: a byte range that selected nothing was
	// already dropped above, and an unsatisfiable one was answered with 416.
	// Peek first so an ordinary empty file, which yields no data at all, still
	// goes through ServeContent and keeps Content-Length: 0 and conditional GET
	// handling (304/412); only zero-size files that actually return data take
	// the streaming path.
	if fileInfo.Mode().IsRegular() && fileInfo.Size() == 0 && len(ranges) == 0 {
		var first [1]byte
		if n, _ := file.Read(first[:]); n > 0 {
			c.serveStreamedDownload(
				io.MultiReader(bytes.NewReader(first[:n]), file),
				filepath.Base(resolvedFilePath),
			)
			return
		}
		if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
			// Unseekable pseudo-file that returned no data: still stream it
			// instead of letting ServeContent fail on its seek to the end.
			c.serveStreamedDownload(file, filepath.Base(resolvedFilePath))
			return
		}
	}

	c.ctx.Header("Content-Type", "application/octet-stream")
	c.ctx.Header("Content-Disposition", formatContentDisposition(filepath.Base(resolvedFilePath)))

	if len(ranges) > 1 {
		// ServeContent would otherwise generate a multipart response.
		request = request.Clone(request.Context())
		request.Header.Del("Range")
	}

	http.ServeContent(c.ctx.Writer, request, filepath.Base(resolvedFilePath), fileInfo.ModTime(), file)
}

// rejectUnsupportedDownloadTarget answers a 400 when info does not describe a
// regular file. Directories keep their existing error; other non-regular
// entries (FIFO, socket, device) are rejected before they can block an open or
// be served with a misleading size.
func (c *FilesystemController) rejectUnsupportedDownloadTarget(fileInfo os.FileInfo, path string) bool {
	if fileInfo.IsDir() {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("path is a directory: %s", path),
		)
		return true
	}
	if !fileInfo.Mode().IsRegular() {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("path is not a regular file: %s", path),
		)
		return true
	}
	return false
}

// serveLineRange reads lines from file starting at a 1-based offset and
// returns up to limit lines as text/plain.
func (c *FilesystemController) serveLineRange(file *os.File, rawOffset, rawLimit string) {
	offset := int64(1)
	if rawOffset != "" {
		parsed, err := strconv.ParseInt(rawOffset, 10, 64)
		if err != nil || parsed < 1 {
			c.RespondError(
				http.StatusBadRequest,
				model.ErrorCodeInvalidRequest,
				fmt.Sprintf("invalid query parameter 'offset': %s", rawOffset),
			)
			return
		}
		offset = parsed
	}

	limit := int64(-1)
	if rawLimit != "" {
		parsed, err := strconv.ParseInt(rawLimit, 10, 64)
		if err != nil || parsed < 1 {
			c.RespondError(
				http.StatusBadRequest,
				model.ErrorCodeInvalidRequest,
				fmt.Sprintf("invalid query parameter 'limit': %s", rawLimit),
			)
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

// skipDownloadLines discards complete lines without allocating in proportion to
// their length. An unterminated last line has no following line to return.
func skipDownloadLines(reader *bufio.Reader, count int64) bool {
	for count > 0 {
		_, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return false
		}
		count--
	}
	return true
}

// serveStreamedDownload writes a zero-size regular file whose reads still
// return data. Without a known size there is no Content-Length, no range to
// honour and no way to fail after the 200 is sent.
func (c *FilesystemController) serveStreamedDownload(file io.Reader, name string) {
	c.ctx.Header("Content-Type", "application/octet-stream")
	c.ctx.Header("Content-Disposition", formatContentDisposition(name))
	c.ctx.Header("Accept-Ranges", "none")
	c.ctx.Status(http.StatusOK)
	_, _ = io.Copy(c.ctx.Writer, file)
}

// formatContentDisposition formats the Content-Disposition header value with proper
// encoding for non-ASCII filenames according to RFC 6266 and RFC 5987.
func formatContentDisposition(filename string) string {
	needsEncoding := false
	for _, r := range filename {
		// A quote closes, and a backslash escapes inside, the quoted-string below.
		// CR, LF, and other controls would split the header or inject another one.
		if r < 0x20 || r == 0x7f || r > 127 || r == '"' || r == '\\' {
			needsEncoding = true
			break
		}
	}

	if !needsEncoding {
		return "attachment; filename=\"" + filename + "\""
	}

	encodedFilename := encodeExtValue(filename)
	return "attachment; filename=\"" + encodedFilename + "\"; filename*=UTF-8''" + encodedFilename
}

// encodeExtValue percent-encodes every byte outside the RFC 8187 attr-char set.
// url.PathEscape is not enough: it keeps characters such as '=', ':' and '@',
// which an ext-value may not contain unencoded.
func encodeExtValue(value string) string {
	var b strings.Builder
	for i := range len(value) {
		if c := value[i]; isAttrChar(c) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func isAttrChar(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	return strings.IndexByte("!#$&+-.^_`|~", c) >= 0
}
