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
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkSkipLongLineDownload(b *testing.B) {
	for _, size := range []int{1 << 20, 16 << 20} {
		b.Run(fmt.Sprintf("line_%dMiB", size>>20), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "long-line")
			f, err := os.Create(path)
			if err != nil {
				b.Fatal(err)
			}
			block := bytes.Repeat([]byte("x"), 1<<20)
			for written := 0; written < size; written += len(block) {
				if _, err := f.Write(block); err != nil {
					b.Fatal(err)
				}
			}
			if _, err := f.WriteString("\nsecond\n"); err != nil {
				b.Fatal(err)
			}
			if err := f.Close(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx, rec := newTestContext(http.MethodGet, "/files/download?path="+url.QueryEscape(path)+"&offset=2&limit=1", nil)
				NewFilesystemController(ctx).DownloadFile()
				if rec.Code != http.StatusOK || rec.Body.String() != "second" {
					b.Fatalf("unexpected response: %d %q", rec.Code, rec.Body.String())
				}
			}
		})
	}
}

func BenchmarkDownloadSelectedLines(b *testing.B) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"one", "hello"},
		{"short", strings.Repeat("short line\n", 8192) + "last"},
		{"long", strings.Repeat("x", 8<<20)},
		// End each full reader buffer with CRs that the following text must preserve.
		{"interior_cr", strings.Repeat("x"+strings.Repeat("\r", 4095), 256) + "x"},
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
