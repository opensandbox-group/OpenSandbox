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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSearchRejectsBadGlobOnEmptyTree(t *testing.T) {
	mv := newTestMergedView(t, WorkspaceRW)
	_, err := mv.Search(".", "[")
	require.ErrorIs(t, err, filepath.ErrBadPattern)

	root := t.TempDir()
	confined := NewConfinedView(root, uint32(os.Getuid()), uint32(os.Getgid()))
	_, err = confined.Search(".", "[")
	require.ErrorIs(t, err, filepath.ErrBadPattern)

	bind := NewBindView(root, false, uint32(os.Getuid()), uint32(os.Getgid()))
	_, err = bind.Search(".", "[")
	require.ErrorIs(t, err, filepath.ErrBadPattern)
}

// Session search matches names the way the ordinary search route does, so a
// brace alternative such as *.{go,md} works in every view.
func TestSearchMatchesBraceAlternatives(t *testing.T) {
	const pattern = "*.{go,md}"
	want := []string{"a.go", "b.md"}
	writeFiles := func(dir string, names ...string) {
		for _, name := range names {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
		}
	}

	mv := newTestMergedView(t, WorkspaceOverlay)
	writeFiles(mv.LowerDir, "a.go", "c.txt")
	writeFiles(mv.UpperDir, "b.md")
	got, err := mv.Search(".", pattern)
	require.NoError(t, err)
	require.Equal(t, want, got, "merged view")

	root := t.TempDir()
	writeFiles(root, "a.go", "b.md", "c.txt")

	got, err = NewConfinedView(root, uint32(os.Getuid()), uint32(os.Getgid())).Search(root, pattern)
	require.NoError(t, err)
	require.Equal(t, want, got, "confined view")

	got, err = NewBindView(root, false, uint32(os.Getuid()), uint32(os.Getgid())).Search(root, pattern)
	require.NoError(t, err)
	require.Equal(t, want, got, "bind view")
}

// A negated group must honor the rest of the pattern in every view (#4111).
func TestSearchNegatedGroupKeepsRestOfPattern(t *testing.T) {
	const pattern = "!(test_*).py"
	want := []string{"main.py"}
	writeFiles := func(dir string, names ...string) {
		for _, name := range names {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
		}
	}

	mv := newTestMergedView(t, WorkspaceOverlay)
	writeFiles(mv.LowerDir, "test_main.py", "README.md")
	writeFiles(mv.UpperDir, "main.py")
	got, err := mv.Search(".", pattern)
	require.NoError(t, err)
	require.Equal(t, want, got, "merged view")

	root := t.TempDir()
	writeFiles(root, "main.py", "test_main.py", "README.md")

	got, err = NewConfinedView(root, uint32(os.Getuid()), uint32(os.Getgid())).Search(root, pattern)
	require.NoError(t, err)
	require.Equal(t, want, got, "confined view")

	got, err = NewBindView(root, false, uint32(os.Getuid()), uint32(os.Getgid())).Search(root, pattern)
	require.NoError(t, err)
	require.Equal(t, want, got, "bind view")
}
