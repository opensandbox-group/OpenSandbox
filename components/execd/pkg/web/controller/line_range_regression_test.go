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
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestLineRangeSkippedLongLines(t *testing.T) {
	long := strings.Repeat("x", 64*1024)
	for _, tt := range []struct{ name, content, offset, limit, want string }{
		{"selected LF", long + "\nlast", "1", "1", long},
		{"selected CRLF", long + "\r\nlast", "1", "2", long + "\nlast"},
		{"internal CR", long + strings.Repeat("\r", 8193) + "more\r\n", "1", "1", long + strings.Repeat("\r", 8193) + "more"},
		{"trailing CR", long + strings.Repeat("\r", 8193) + "\n\nlast", "1", "3", long + "\n\nlast"},
		{"exact buffer at EOF", "first\n" + long, "2", "1", long},
		{"LF", long + "\nsecond\nthird", "2", "1", "second"},
		{"CRLF and blank", long + "\r\n\r\nthird\r\n", "2", "2", "\nthird"},
		{"unterminated", long + "\nlast", "2", "1", "last"},
		{"past EOF", long, "2", "1", ""},
		{"bare carriage returns", long + "\r\r\nlast\r\r", "2", "1", "last"},
	} {
		for _, isolated := range []bool{false, true} {
			t.Run(tt.name+map[bool]string{false: "/ordinary", true: "/isolated"}[isolated], func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "data")
				require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))
				file, err := os.Open(path)
				require.NoError(t, err)
				defer file.Close()
				ctx, rec := newTestContext(http.MethodGet, "/", nil)
				if isolated {
					NewIsolatedSessionController(ctx).serveIsolatedLineRange(file, tt.offset, tt.limit)
				} else {
					NewFilesystemController(ctx).serveLineRange(file, tt.offset, tt.limit)
				}
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, tt.want, rec.Body.String())
			})
		}
	}
}

type failedDownloadWriter struct {
	gin.ResponseWriter
	writes int
}

func (w *failedDownloadWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, io.ErrClosedPipe
}

func TestLineRangeStopsOnWriteError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data")
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("x", 64<<10)+"\nnext\n"), 0o600))
	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	ctx, _ := newTestContext(http.MethodGet, "/", nil)
	writer := &failedDownloadWriter{ResponseWriter: ctx.Writer}
	ctx.Writer = writer
	NewFilesystemController(ctx).serveLineRange(file, "1", "")
	require.Equal(t, 1, writer.writes)
	pos, err := file.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.Less(t, pos, int64(64<<10))
}

func BenchmarkDownloadSelectedLines(b *testing.B) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"one", "hello"},
		{"short", strings.Repeat("short line\n", 8192) + "last"},
		{"long", strings.Repeat("x", 8<<20)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "data")
			require.NoError(b, os.WriteFile(path, []byte(tc.content), 0o600))
			file, err := os.Open(path)
			require.NoError(b, err)
			defer file.Close()
			b.SetBytes(int64(len(tc.content)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := file.Seek(0, io.SeekStart); err != nil {
					b.Fatal(err)
				}
				ctx, rec := newTestContext(http.MethodGet, "/", nil)
				rec.Body = nil
				NewFilesystemController(ctx).serveLineRange(file, "1", "")
				if ctx.Writer.Size() != len(tc.content) {
					b.Fatalf("wrote %d bytes, want %d", ctx.Writer.Size(), len(tc.content))
				}
			}
		})
	}
}
