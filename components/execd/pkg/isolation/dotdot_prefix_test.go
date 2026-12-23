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

package isolation

import (
	"strings"
	"testing"
)

// A name that merely starts with two dots (".data", "..data", "..cache") is an
// ordinary file name, not a parent reference. Kubernetes projected volumes use
// "..data" for their atomic-update symlink.
func TestResolveRelAcceptsNamesStartingWithTwoDots(t *testing.T) {
	m := &MergedView{LowerDir: "/work", UpperDir: t.TempDir()}
	for _, name := range []string{"..data", "..data/token", "..hidden", "...", "a/..b"} {
		got, err := m.resolveRel(name)
		if err != nil {
			t.Errorf("MergedView.resolveRel(%q) rejected: %v", name, err)
			continue
		}
		if got != name {
			t.Errorf("MergedView.resolveRel(%q) = %q", name, got)
		}
	}
	for _, bad := range []string{"..", "../x", "a/../../x"} {
		if _, err := m.resolveRel(bad); err == nil {
			t.Errorf("MergedView.resolveRel(%q) accepted a parent reference", bad)
		}
	}
}

func TestBindViewAcceptsNamesStartingWithTwoDots(t *testing.T) {
	b := NewBindView("/srv/data", false, 0, 0)
	for _, name := range []string{"..data", "..data/token", "..hidden"} {
		got, err := b.rawResolve(name)
		if err != nil {
			t.Errorf("BindView.rawResolve(%q) rejected: %v", name, err)
			continue
		}
		if !strings.HasPrefix(got, "/srv/data/") {
			t.Errorf("BindView.rawResolve(%q) = %q", name, got)
		}
	}
	for _, bad := range []string{"..", "../x", "a/../../x"} {
		if _, err := b.rawResolve(bad); err == nil {
			t.Errorf("BindView.rawResolve(%q) accepted a parent reference", bad)
		}
	}
}
