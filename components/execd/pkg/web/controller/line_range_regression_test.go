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
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLineRangeSkippedLongLines(t *testing.T) {
	long := strings.Repeat("x", 64*1024)
	for _, tt := range []struct{ name, content, offset, limit, want string }{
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
