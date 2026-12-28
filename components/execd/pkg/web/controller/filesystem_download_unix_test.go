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
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// Downloading a FIFO must fail immediately with a 400 instead of blocking the
// handler in open until a writer appears. The same validation must cover every
// download mode and follow symlinks to non-regular targets.
func TestDownloadFileRejectsNonRegularTarget(t *testing.T) {
	tmpDir := t.TempDir()
	fifo := filepath.Join(tmpDir, "pipe")
	require.NoError(t, unix.Mkfifo(fifo, 0o644))
	link := filepath.Join(tmpDir, "pipe-link")
	require.NoError(t, os.Symlink(fifo, link))

	targets := map[string]string{
		"fifo":            fifo,
		"symlink to fifo": link,
	}
	tests := []struct {
		name  string
		query string
		rng   string
	}{
		{name: "plain"},
		{name: "range header", rng: "bytes=0-3"},
		{name: "offset and limit", query: "&offset=1&limit=2"},
		{name: "offset only", query: "&offset=1"},
		{name: "limit only", query: "&limit=2"},
	}

	for targetName, target := range targets {
		for _, tt := range tests {
			t.Run(targetName+"/"+tt.name, func(t *testing.T) {
				rawURL := fmt.Sprintf("/files/download?path=%s%s", url.QueryEscape(target), tt.query)
				ctx, rec := newTestContext(http.MethodGet, rawURL, nil)
				if tt.rng != "" {
					ctx.Request.Header.Set("Range", tt.rng)
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					NewFilesystemController(ctx).DownloadFile()
				}()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("DownloadFile blocked on non-regular target")
				}

				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Empty(t, rec.Header().Get("Content-Disposition"))
				require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
				var resp model.ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				require.Equal(t, model.ErrorCodeInvalidRequest, resp.Code)
				require.Contains(t, resp.Message, target)
			})
		}
	}
}
