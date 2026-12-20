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
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/alibaba/opensandbox/execd/pkg/util/glob"
	"github.com/alibaba/opensandbox/execd/pkg/vfs"
)

// BindView serves a bwrap bind mount's namespace paths directly from the
// bind's host source directory.
//
// Unlike MergedView, a bind is a live 1:1 mount with no copy-on-write
// layers, so the view has no overlay semantics: there are no whiteout
// conventions (a host file named ".wh.x" is a real file, exactly as the
// namespace sees it) and intra-bind symlinks are followed (matching how the
// kernel resolves them for processes inside the namespace). Read-only binds
// reject every mutation, matching --ro-bind.
//
// The bind source is an operator-allowlisted trusted host directory
// (validateBinds resolves symlinks and enforces allowed_writable before the
// session starts). However, because session.run writes land live in a rw bind
// source, sandbox code can plant (or race in) a symlink pointing outside the
// source. Every operation therefore goes through openConfinedRoot (os.Root)
// on the source: path resolution happens component by component relative to
// that directory fd, symlinks that stay inside the source are followed, and
// any that would escape it are refused atomically with the operation (#2332).
//
// Compile-time check: BindView satisfies vfs.FS.
var _ vfs.FS = (*BindView)(nil)

// BindView is a passthrough vfs.FS over a bind mount's host source.
type BindView struct {
	Source   string
	ReadOnly bool
	// Uid/Gid own newly created files and directories, mirroring the
	// MergedView rw chown so in-namespace identities can access what the
	// files API creates.
	Uid, Gid uint32
}

// NewBindView creates a passthrough view over source.
func NewBindView(source string, readOnly bool, uid, gid uint32) *BindView {
	return &BindView{Source: source, ReadOnly: readOnly, Uid: uid, Gid: gid}
}

// resolve maps a namespace path to a path relative to b.Source, suitable for
// the os.Root returned by openRoot.
func (b *BindView) resolve(path string) (string, error) {
	p, err := b.rawResolve(path)
	if err != nil {
		return "", err
	}
	// The staging prefix is reserved, so every operation treats one as absent:
	// a rename would otherwise expose an in-flight upload under a user-visible
	// name, and a remove would cut short a concurrent one.
	if err := denyStagingName(filepath.Base(p), path); err != nil {
		return "", err
	}
	return p, nil
}

// rawResolve is resolve without the staging-name check.
func (b *BindView) rawResolve(path string) (string, error) {
	cleaned := filepath.Clean(path)
	// Strip the source prefix so absolute namespace paths (which may arrive
	// with either the dest or the source prefix) resolve identically.
	if strings.HasPrefix(cleaned, b.Source+"/") {
		cleaned = strings.TrimPrefix(cleaned, b.Source+"/")
	} else if cleaned == b.Source {
		cleaned = "."
	}
	cleaned = strings.TrimPrefix(cleaned, string(filepath.Separator))
	if cleaned == "" {
		cleaned = "."
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path traversal denied: %s", path)
	}
	return cleaned, nil
}

// openRoot resolves path and opens the bind source through the shared
// openConfinedRoot helper. The caller must Close the returned root.
func (b *BindView) openRoot(path string) (*os.Root, string, error) {
	rel, err := b.resolve(path)
	if err != nil {
		return nil, "", err
	}
	root, err := openConfinedRoot(b.Source)
	if err != nil {
		return nil, "", err
	}
	return root, b.rebaseLinks(root, rel), nil
}

// maxLinkHops bounds rebaseLinks' symlink expansion, like the kernel's
// MAXSYMLINKS.
const maxLinkHops = 40

// rebaseLinks rewrites absolute symlinks that point back into b.Source into
// their source-relative form, since os.Root refuses every absolute link while
// such links legitimately resolve for the files API. It is purely a path
// rewrite: the caller still performs the operation through root, so a link
// swapped after this walk is resolved (and contained) by os.Root itself.
// Anything it cannot rewrite is returned unchanged for os.Root to refuse.
func (b *BindView) rebaseLinks(root *os.Root, rel string) string {
	src := filepath.Clean(b.Source)
	done := "."
	rest := strings.Split(rel, string(filepath.Separator))
	for hops := 0; len(rest) > 0; {
		seg := rest[0]
		rest = rest[1:]
		if seg == "" || seg == "." {
			continue
		}
		next := filepath.Join(done, seg)
		if next == ".." || strings.HasPrefix(next, ".."+string(filepath.Separator)) {
			return rel
		}
		info, err := root.Lstat(next)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			done = next
			continue
		}
		if hops++; hops > maxLinkHops {
			return rel
		}
		target, err := root.Readlink(next)
		if err != nil {
			return rel
		}
		if filepath.IsAbs(target) {
			t := filepath.Clean(target)
			if t != src && !strings.HasPrefix(t, src+string(filepath.Separator)) {
				return rel
			}
			done = "."
			target = strings.TrimPrefix(strings.TrimPrefix(t, src), string(filepath.Separator))
		}
		rest = append(strings.Split(target, string(filepath.Separator)), rest...)
	}
	return done
}

func (b *BindView) denyWrite(op string) error {
	return &os.PathError{Op: op, Path: b.Source, Err: fmt.Errorf("bind is read-only")}
}

func (b *BindView) Stat(path string) (os.FileInfo, error) {
	root, rel, err := b.openRoot(path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Stat(rel)
}

func (b *BindView) ReadFile(path string) ([]byte, error) {
	root, rel, err := b.openRoot(path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(rel)
}

func (b *BindView) WriteFile(path string, data []byte, perm os.FileMode) error {
	if b.ReadOnly {
		return b.denyWrite("write")
	}
	root, rel, err := b.openRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	if dir := filepath.Dir(rel); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return writeFileConfinedStaged(root, rel, data, perm, newFileOwner(b.Uid, b.Gid))
}

func (b *BindView) WriteFileReader(path string, r io.Reader, perm os.FileMode) (int64, error) {
	if b.ReadOnly {
		return 0, b.denyWrite("write")
	}
	root, rel, err := b.openRoot(path)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if dir := filepath.Dir(rel); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
	}
	return writeReaderConfinedStaged(root, rel, r, perm, newFileOwner(b.Uid, b.Gid))
}

func (b *BindView) Remove(path string) error {
	if b.ReadOnly {
		return b.denyWrite("remove")
	}
	root, rel, err := b.openRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(rel)
}

func (b *BindView) RemoveAll(path string) error {
	if b.ReadOnly {
		return b.denyWrite("remove")
	}
	root, rel, err := b.openRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(rel)
}

func (b *BindView) MkdirAll(path string, perm os.FileMode) error {
	if b.ReadOnly {
		return b.denyWrite("mkdir")
	}
	root, rel, err := b.openRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(rel, perm); err != nil {
		return err
	}
	return root.Chown(rel, int(b.Uid), int(b.Gid))
}

func (b *BindView) Rename(oldPath, newPath string) error {
	if b.ReadOnly {
		return b.denyWrite("rename")
	}
	oldRel, err := b.resolve(oldPath)
	if err != nil {
		return err
	}
	newRel, err := b.resolve(newPath)
	if err != nil {
		return err
	}
	root, err := openConfinedRoot(b.Source)
	if err != nil {
		return err
	}
	defer root.Close()
	oldRel = b.rebaseLinks(root, oldRel)
	newRel = b.rebaseLinks(root, newRel)
	if dir := filepath.Dir(newRel); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return root.Rename(oldRel, newRel)
}

func (b *BindView) Chmod(path string, mode os.FileMode) error {
	if b.ReadOnly {
		return b.denyWrite("chmod")
	}
	root, rel, err := b.openRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Chmod(rel, mode)
}

func (b *BindView) ReadDir(path string) ([]os.DirEntry, error) {
	root, rel, err := b.openRoot(path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	return hideStagingEntries(entries), nil
}

func (b *BindView) Open(path string) (*os.File, error) {
	root, rel, err := b.openRoot(path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.OpenFile(rel, os.O_RDONLY|nonBlockingOpenFlag, 0)
}

// Search walks the source directory through os.Root (no whiteout masking;
// escaping symlinks surface as walk errors and are skipped) and returns paths
// relative to the source root, matching MergedView.Search's convention; the
// router rebases rewritten-route results onto the namespace mount path.
func (b *BindView) Search(rootPath, pattern string) ([]string, error) {
	if !glob.ValidPattern(pattern) {
		return nil, filepath.ErrBadPattern
	}
	root, rootRel, err := b.openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	var results []string
	_ = fs.WalkDir(root.FS(), rootRel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip unreadable or escaping entries
		}
		if d.IsDir() {
			return nil
		}
		if isStagingName(d.Name()) {
			return nil
		}
		rel := filepath.FromSlash(p)
		if matched, _ := glob.PathMatch(pattern, filepath.Base(rel)); matched {
			results = append(results, rel)
		}
		return nil
	})
	sort.Strings(results)
	return results, nil
}

func (b *BindView) ReplaceContent(path, old, newStr string) error {
	data, err := b.ReadFile(path)
	if err != nil {
		return err
	}
	content := strings.ReplaceAll(string(data), old, newStr)
	return b.WriteFile(path, []byte(content), 0o644) //nolint:gosec
}
