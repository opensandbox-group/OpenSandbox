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
	"path/filepath"
	"testing"
)

func TestIsBelow(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a")
	tests := []struct {
		path string
		want bool
	}{
		{filepath.Join(dir, "b"), true},
		{filepath.Join(dir, "b", "c"), true},
		{filepath.Join(dir, "..b"), true}, // a child named "..b", not a parent
		{dir, false},                      // same path: the destination-exists check owns it
		{filepath.Dir(dir), false},
		{dir + "b", false}, // a sibling sharing the name prefix
		{filepath.Join(filepath.Dir(dir), "c"), false},
	}
	for _, tt := range tests {
		if got := isBelow(dir, tt.path); got != tt.want {
			t.Errorf("isBelow(%q, %q) = %v, want %v", dir, tt.path, got, tt.want)
		}
	}
}
