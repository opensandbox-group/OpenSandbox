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

package native

import "testing"

func TestNormalizeEndpoint(t *testing.T) {
	for _, tt := range []struct{ raw, base, want string }{
		{"gateway.test/sandboxes/a/port/49983", "https://api.test/v1", "https://gateway.test/sandboxes/a/port/49983"},
		{"127.0.0.1:1234/base", "http://api.test/v1", "http://127.0.0.1:1234/base"},
		{"http://gateway.test/base", "https://api.test/v1", "http://gateway.test/base"},
	} {
		got, err := normalizeEndpoint(tt.raw, tt.base)
		if err != nil || got != tt.want {
			t.Fatal("normalization failed")
		}
	}
	for _, raw := range []string{"https:///missing", "ftp://host/path", "http://user@host", "/relative", "//host/path", "host/#fragment", "host:0/path", "host:bad/path", "http:opaque", "host\\path"} {
		if _, err := normalizeEndpoint(raw, "https://api.test/v1"); err == nil {
			t.Fatal("invalid endpoint accepted")
		}
	}
}
