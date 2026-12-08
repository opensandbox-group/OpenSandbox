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

	file, err := os.Open(resolvedFilePath)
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
	// A directory opens like a file but cannot be read or seeked as one, so
	// refuse it before either download mode starts.
	if fileInfo.IsDir() {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("path is a directory: %s", resolvedFilePath),
		)
		return
	}

	if hasLineParams {
		c.serveLineRange(file, rawOffset, rawLimit)
		return
	}

	stream, size, prefix, err := probeStreamDownload(file, fileInfo)
	if err != nil {
		c.handleFileError(err)
		return
	}
	if stream {
		c.serveStreamDownload(file, resolvedFilePath, rangeHeader, prefix)
		return
	}

	// Parse Range first: the 416 error body must not carry the file's headers.
	var ranges []httpRange
	if rangeHeader != "" {
		ranges, err = ParseRange(rangeHeader, size)
		if err != nil {
			c.RespondError(
				http.StatusRequestedRangeNotSatisfiable,
				model.ErrorCodeUnknown,
				fmt.Sprintf("invalid Range header: %s", rangeHeader),
			)
			return
		}
	}

	c.ctx.Header("Content-Type", "application/octet-stream")
	c.ctx.Header("Content-Disposition", formatContentDisposition(filepath.Base(resolvedFilePath)))
	c.ctx.Header("Content-Length", strconv.FormatInt(size, 10))

	if len(ranges) == 1 {
		r := ranges[0]
		c.ctx.Status(http.StatusPartialContent)
		c.ctx.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", r.start, r.start+r.length-1, size))
		c.ctx.Header("Content-Length", strconv.FormatInt(r.length, 10))

		_, _ = file.Seek(r.start, io.SeekStart)
		_, _ = io.CopyN(c.ctx.Writer, file, r.length)
		return
	}

	request := c.ctx.Request
	if len(ranges) > 1 {
		// ServeContent would otherwise generate a multipart response.
		request = request.Clone(request.Context())
		request.Header.Del("Range")
	}

	http.ServeContent(c.ctx.Writer, request, filepath.Base(resolvedFilePath), fileInfo.ModTime(), file)
}

// probeStreamDownload reports whether file must be streamed directly with io.Copy
// rather than served via http.ServeContent with a stat-derived Content-Length.
// Non-regular files (such as FIFOs), Linux pseudo-filesystems (procfs/sysfs),
// unseekable descriptors, and 0-size files that yield bytes on read all require
// streaming so clients neither receive empty 200 responses nor 500 "seeker can't seek".
// For seekable regular files it returns the seeked end offset as the authoritative size.
func probeStreamDownload(file *os.File, fileInfo os.FileInfo) (bool, int64, []byte, error) {
	if !fileInfo.Mode().IsRegular() || isVirtualFS(file) {
		return true, 0, nil, nil
	}
	end, seekErr := file.Seek(0, io.SeekEnd)
	if seekErr != nil {
		return true, 0, nil, nil //nolint:nilerr // unseekable file falls back to streaming
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return true, 0, nil, nil //nolint:nilerr // unseekable file falls back to streaming
	}
	if end == 0 {
		var buf [1]byte
		n, readErr := file.Read(buf[:])
		if n > 0 {
			return true, 0, buf[:n], nil
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return false, 0, nil, readErr
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return true, 0, nil, nil //nolint:nilerr // unseekable file falls back to streaming
		}
	}
	return false, end, nil, nil
}

func (c *basicController) serveStreamDownload(reader io.Reader, filePath, rangeHeader string, prefix []byte) {
	if rangeHeader != "" {
		c.RespondError(
			http.StatusBadRequest,
			model.ErrorCodeInvalidRequest,
			fmt.Sprintf("byte range requests are not supported for non-seekable file: %s", filePath),
		)
		return
	}

	// Read the first chunk before committing HTTP 200 so files that open
	// cleanly but fail on the first read (e.g. /proc/self/mem returning EIO)
	// still answer with a JSON error instead of an empty 200 OK.
	firstChunk := prefix
	var firstErr error
	if len(firstChunk) == 0 {
		buf := make([]byte, 32*1024)
		var n int
		n, firstErr = reader.Read(buf)
		if firstErr != nil && !errors.Is(firstErr, io.EOF) {
			c.RespondError(
				http.StatusInternalServerError,
				model.ErrorCodeRuntimeError,
				fmt.Sprintf("error reading file: %v", firstErr),
			)
			return
		}
		firstChunk = buf[:n]
	}

	c.ctx.Header("Content-Type", "application/octet-stream")
	c.ctx.Header("Content-Disposition", formatContentDisposition(filepath.Base(filePath)))
	c.ctx.Status(http.StatusOK)

	if len(firstChunk) > 0 {
		if _, err := c.ctx.Writer.Write(firstChunk); err != nil {
			return
		}
	}
	if !errors.Is(firstErr, io.EOF) {
		_, _ = io.Copy(c.ctx.Writer, reader)
	}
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
