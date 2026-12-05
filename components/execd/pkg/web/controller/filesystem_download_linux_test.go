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

//go:build linux

package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

func TestDownloadFileProcfsAndSysfs(t *testing.T) {
	for _, target := range []string{"/proc/version", "/sys/kernel/osrelease"} {
		t.Run(target, func(t *testing.T) {
			expected, err := os.ReadFile(target)
			if err != nil {
				t.Skipf("%s unavailable: %v", target, err)
			}
			require.NotEmpty(t, expected)

			rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape(target))
			ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
			NewFilesystemController(ctx).DownloadFile()

			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, string(expected), rec.Body.String())
			require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
			require.Empty(t, rec.Header().Get("Content-Length"))
		})
	}
}

func TestDownloadFileProcfsRejectsRange(t *testing.T) {
	if _, err := os.Stat("/proc/version"); err != nil {
		t.Skipf("/proc/version unavailable: %v", err)
	}

	rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape("/proc/version"))
	ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
	ctx.Request.Header.Set("Range", "bytes=0-4")
	NewFilesystemController(ctx).DownloadFile()

	require.Equal(t, http.StatusBadRequest, rec.Code)
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
}

func TestDownloadFileProcSelfMemReturnsError(t *testing.T) {
	f, err := os.Open("/proc/self/mem")
	if err != nil {
		t.Skipf("/proc/self/mem unavailable: %v", err)
	}
	_ = f.Close()

	rawURL := fmt.Sprintf("/files/download?path=%s", url.QueryEscape("/proc/self/mem"))
	ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
	NewFilesystemController(ctx).DownloadFile()

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Empty(t, rec.Header().Get("Content-Disposition"))
	var resp model.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, model.ErrorCodeRuntimeError, resp.Code)
}
