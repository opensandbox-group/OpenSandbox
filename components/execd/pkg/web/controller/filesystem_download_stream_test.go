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

//go:build !windows

package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func downloadController(t *testing.T, path string, rangeHeader string) (*FilesystemController, *httptest.ResponseRecorder) {
	t.Helper()
	rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape(path))
	ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
	if rangeHeader != "" {
		ctx.Request.Header.Set("Range", rangeHeader)
	}
	return NewFilesystemController(ctx), rec
}

func TestDownloadFileStreamsZeroSizeProcfsFile(t *testing.T) {
	const path = "/proc/self/status"
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		t.Skipf("procfs unavailable: %v", err)
	}
	if info.Size() != 0 {
		t.Skipf("%s reports size %d, not the zero size this test covers", path, info.Size())
	}

	ctrl, rec := downloadController(t, path, "")

	ctrl.DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "Name:")
	require.Empty(t, rec.Header().Get("Content-Length"))
	require.Equal(t, "none", rec.Header().Get("Accept-Ranges"))
	require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	require.NotEmpty(t, rec.Header().Get("Content-Disposition"))
}

func TestDownloadFileStreamsZeroSizeCgroupAttribute(t *testing.T) {
	const path = "/sys/fs/cgroup/memory.max"
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		t.Skipf("cgroup v2 attribute unavailable: %v", err)
	}
	if info.Size() != 0 {
		t.Skipf("%s reports size %d, not the zero size this test covers", path, info.Size())
	}
	expected, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("cannot read %s: %v", path, err)
	}

	ctrl, rec := downloadController(t, path, "")

	ctrl.DownloadFile()

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, strings.TrimSpace(string(expected)), strings.TrimSpace(rec.Body.String()))
	require.Empty(t, rec.Header().Get("Content-Length"))
}

func TestDownloadFileRangeOnZeroSizeFileServesFullBody(t *testing.T) {
	const path = "/proc/self/status"
	if _, err := os.Stat(path); err != nil {
		t.Skipf("procfs unavailable: %v", err)
	}

	ctrl, rec := downloadController(t, path, "bytes=0-3")

	ctrl.DownloadFile()

	// The file reports no length, so the range selects nothing and is dropped
	// rather than failing on an unseekable read.
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "Name:")
	require.Equal(t, "none", rec.Header().Get("Accept-Ranges"))
}

func TestDownloadFileServesEmptyRegularFile(t *testing.T) {
	path := t.TempDir() + "/empty.txt"
	require.NoError(t, os.WriteFile(path, nil, 0o644))

	ctrl, rec := downloadController(t, path, "")

	ctrl.DownloadFile()

	// An ordinary empty file yields no data when peeked, so it stays on
	// ServeContent instead of taking the pseudo-file streaming path.
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, rec.Body.String())
	require.Equal(t, "0", rec.Header().Get("Content-Length"))
	require.NotEmpty(t, rec.Header().Get("Last-Modified"))
}

func TestDownloadFileEmptyRegularFileHonorsIfModifiedSince(t *testing.T) {
	path := t.TempDir() + "/empty.txt"
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	modTime := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, modTime, modTime))

	ctx, rec := newTestContext(http.MethodGet, "/files/download?path="+url.QueryEscape(path), nil)
	ctx.Request.Header.Set("If-Modified-Since", modTime.Format(http.TimeFormat))

	NewFilesystemController(ctx).DownloadFile()
	ctx.Writer.WriteHeaderNow()

	require.Equal(t, http.StatusNotModified, rec.Code)
	require.Empty(t, rec.Body.String())
}
