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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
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
