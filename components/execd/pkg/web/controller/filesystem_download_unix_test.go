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

//go:build unix

package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func createTestFIFO(t *testing.T, name string, payload string, allowBrokenPipe bool) string {
	t.Helper()
	fifoPath := filepath.Join(t.TempDir(), name)
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

	errCh := make(chan error, 1)
	go func() {
		w, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			errCh <- err
			return
		}
		_, writeErr := w.WriteString(payload)
		closeErr := w.Close()
		if writeErr != nil {
			errCh <- writeErr
			return
		}
		errCh <- closeErr
	}()
	t.Cleanup(func() {
		err := <-errCh
		if allowBrokenPipe && errors.Is(err, syscall.EPIPE) {
			return
		}
		require.NoError(t, err)
	})
	return fifoPath
}

func TestDownloadFileFIFO(t *testing.T) {
	const payload = "hello from fifo\nsecond line\n"
	fifoPath := createTestFIFO(t, "pipe.fifo", payload, false)

	rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape(fifoPath))
	ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
	NewFilesystemController(ctx).DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, payload, rec.Body.String())
	require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	require.Equal(t, `attachment; filename="pipe.fifo"`, rec.Header().Get("Content-Disposition"))
	require.Empty(t, rec.Header().Get("Content-Length"))
}

func TestDownloadFileFIFORejectsRange(t *testing.T) {
	fifoPath := createTestFIFO(t, "range.fifo", "0123456789", true)

	rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape(fifoPath))
	ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
	ctx.Request.Header.Set("Range", "bytes=0-4")
	NewFilesystemController(ctx).DownloadFile()

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Empty(t, rec.Header().Get("Content-Disposition"))
	require.Empty(t, rec.Header().Get("Content-Length"))
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
	require.Contains(t, resp.Message, "non-seekable")
}

func TestDownloadFileFIFOLineRange(t *testing.T) {
	fifoPath := createTestFIFO(t, "lines.fifo", "line1\nline2\nline3\n", true)

	rawURL := fmt.Sprintf("/files/download?path=%s&offset=2&limit=1", url.QueryEscape(fifoPath))
	ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
	NewFilesystemController(ctx).DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "line2", rec.Body.String())
	require.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
}

func TestProbeStreamDownloadGrowingRegularFileStaysSeekable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "growing.log")
	require.NoError(t, os.WriteFile(path, []byte("initial"), 0o600))

	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()

	staleInfo, err := f.Stat()
	require.NoError(t, err)
	require.Equal(t, int64(7), staleInfo.Size())

	// Append after Stat so Seek(0, SeekEnd) exceeds staleInfo.Size().
	w, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	_, err = w.WriteString("-appended")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	stream, size, prefix, err := probeStreamDownload(f, staleInfo)
	require.NoError(t, err)
	require.False(t, stream)
	require.Equal(t, int64(16), size)
	require.Nil(t, prefix)
}

type failingReader struct {
	err error
}

func (r failingReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestServeStreamDownloadFirstReadErrorReturnsJSONError(t *testing.T) {
	ctx, rec := newTestContext(http.MethodGet, "/files/download?path=/proc/self/mem", nil)
	NewFilesystemController(ctx).serveStreamDownload(failingReader{err: syscall.EIO}, "/proc/self/mem", "", nil)

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Empty(t, rec.Header().Get("Content-Disposition"))
	require.Empty(t, rec.Header().Get("Content-Length"))
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeRuntimeError, resp.Code)
	require.Contains(t, resp.Message, syscall.EIO.Error())
}

func TestServeStreamDownloadEmptyEOFReturnsOK(t *testing.T) {
	ctx, rec := newTestContext(http.MethodGet, "/files/download?path=/tmp/empty.fifo", nil)
	NewFilesystemController(ctx).serveStreamDownload(bytes.NewReader(nil), "/tmp/empty.fifo", "", nil)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, rec.Body.String())
	require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	require.Equal(t, `attachment; filename="empty.fifo"`, rec.Header().Get("Content-Disposition"))
	require.Empty(t, rec.Header().Get("Content-Length"))
}
