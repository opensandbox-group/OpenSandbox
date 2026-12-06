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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/alibaba/opensandbox/execd/pkg/vfs"
)

// MergedView provides a userspace overlay filesystem view: reads check upper
// first then fall through to lower; writes always go to upper.
//
// Limitation (overlay mode): MergedView writes to the upper directory on the
// host are NOT visible inside a running bwrap overlayfs mount. The kernel VFS
// caches directory entries at mount time; direct modifications to the upper
// directory bypass the overlay and are invisible to processes inside the
// namespace. Only the Run→API direction works (process writes go through the
// overlay to upper, MergedView reads upper on host). For bidirectional
// file exchange, use workspace mode "rw" instead of "overlay".
// Compile-time check: MergedView satisfies vfs.FS.
var _ vfs.FS = (*MergedView)(nil)

type MergedView struct {
	LowerDir string
	UpperDir string
	Uid, Gid uint32
	Mode     WorkspaceMode
}

// NewMergedView creates a merged view. upperDir may be empty (tmpfs).
func NewMergedView(lower, upper string, mode WorkspaceMode, uid, gid uint32) *MergedView {
	return &MergedView{
		LowerDir: lower,
		UpperDir: upper,
		Uid:      uid,
		Gid:      gid,
		Mode:     mode,
	}
}

func (m *MergedView) resolveUpper(rel string) string {
	return filepath.Join(m.UpperDir, rel)
}

func (m *MergedView) resolveLower(rel string) string {
	return filepath.Join(m.LowerDir, rel)
}

// safePath validates and returns a path relative to the workspace.
// Relative paths are cleaned; absolute paths must fall under LowerDir and
// are stripped to relative — anything else is rejected with
// ErrPathOutsideOverlays instead of being silently resolved against the
// workspace, where it would touch a different file than the namespace path
// refers to (bind destinations, the profile's private /tmp, etc.).
// A LowerDir of "/" is the namespace root and contains every absolute path.
func (m *MergedView) safePath(path string) (string, error) {
	rel, err := m.resolveRel(path)
	if err != nil {
		return "", err
	}
	// The staging prefix is reserved for execd's own temp files, so every
	// operation - read, stat, rename, remove - treats one as absent. A rename
	// in particular would otherwise expose an in-flight upload under a
	// user-visible name.
	if err := denyStagingName(rel, path); err != nil {
		return "", err
	}
	return rel, nil
}

// resolveRel validates path and returns it relative to the workspace without
// the staging-name check. safePath layers that check on top for every public
// operation; staged writes create their own temp name only after safePath has
// resolved the destination.
func (m *MergedView) resolveRel(path string) (string, error) {
	cleaned := filepath.Clean(path)
	if filepath.IsAbs(cleaned) {
		if m.LowerDir != "/" &&
			(m.LowerDir == "" ||
				(cleaned != m.LowerDir && !strings.HasPrefix(cleaned, m.LowerDir+"/"))) {
			return "", fmt.Errorf("%w: %s", ErrPathOutsideOverlays, path)
		}
		if cleaned == m.LowerDir {
			return ".", nil
		}
		if m.LowerDir == "/" {
			// No cleaned path starts with "//"; strip the single root slash.
			return strings.TrimPrefix(cleaned, "/"), nil
		}
		return strings.TrimPrefix(cleaned, m.LowerDir+"/"), nil
	}
	if strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("path traversal denied: %s", path)
	}
	return cleaned, nil
}

// denyStagingName rejects a resolved relative path whose final component is a
// staging file. The prefix is reserved, so no operation the session can invoke
// reaches an in-flight or orphaned temp file - not a read, a stat, a rename that
// would expose it under a user-visible name, nor a remove that would cut short a
// concurrent upload.
func denyStagingName(rel, path string) error {
	if !isStagingName(filepath.Base(rel)) {
		return nil
	}
	return &os.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
}

func (m *MergedView) rejectSymlink(path string) error {
	// Check every existing component, not just the final element.
	var check string
	for _, seg := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		if seg == "" {
			check = string(filepath.Separator)
			continue
		}
		check = filepath.Join(check, seg)
		info, err := os.Lstat(check)
		if err != nil {
			// ENOTDIR: a parent is a file or whiteout, so nothing below it
			// exists in this layer.
			if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink target denied: %s", check)
		}
	}
	return nil
}

// ensureUpperParentDir materializes relDir inside UpperDir while preserving
// existing lower directory permissions and ownership on implicit scaffolding
// directories so an ordinary file upload or whiteout never widens a 0700 lower
// directory to 0755 on subsequent overlay commit.
func (m *MergedView) ensureUpperParentDir(relDir string) (func(), error) {
	cleaned := filepath.Clean(relDir)
	if m.UpperDir == "" || m.UpperDir == m.LowerDir || cleaned == "." || cleaned == "" || cleaned == string(filepath.Separator) {
		return func() {}, os.MkdirAll(m.resolveUpper(cleaned), 0o755)
	}

	var restores []func()
	runRestores := func() {
		for i := len(restores) - 1; i >= 0; i-- {
			restores[i]()
		}
	}

	var cur string
	for _, seg := range strings.Split(cleaned, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		upperCur := m.resolveUpper(cur)
		if uInfo, err := os.Lstat(upperCur); err == nil {
			if cur == cleaned && uInfo.IsDir() && uInfo.Mode().Perm()&0o700 != 0o700 {
				origMode := uInfo.Mode() & (os.ModePerm | os.ModeSticky)
				if chmodErr := os.Chmod(upperCur, origMode|0o700); chmodErr == nil {
					pathCopy := upperCur
					restores = append(restores, func() { _ = os.Chmod(pathCopy, origMode) })
				}
			}
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			runRestores()
			return func() {}, err
		}

		if !m.lowerHidden(cur) {
			if lowerInfo, lErr := os.Lstat(m.resolveLower(cur)); lErr == nil && lowerInfo.IsDir() {
				if mkErr := os.Mkdir(upperCur, 0o700); mkErr != nil {
					runRestores()
					return func() {}, mkErr
				}
				targetMode := lowerInfo.Mode() & (os.ModePerm | os.ModeSticky)
				uid, gid, hasOwner := fileInfoUIDGID(lowerInfo)
				pathCopy := upperCur
				restores = append(restores, func() {
					if hasOwner {
						_ = os.Lchown(pathCopy, uid, gid)
					}
					_ = os.Chmod(pathCopy, targetMode)
				})
				continue
			}
		}

		if mkErr := os.Mkdir(upperCur, 0o755); mkErr != nil {
			runRestores()
			return func() {}, mkErr
		}
		_ = os.Lchown(upperCur, int(m.Uid), int(m.Gid))
	}
	return runRestores, nil
}

// createWhiteout creates a whiteout marker in upper to hide a lower entry.
func (m *MergedView) createWhiteout(rel string) error {
	whName := filepath.Join(filepath.Dir(rel), ".wh."+filepath.Base(rel))
	whPath := m.resolveUpper(whName)
	restore, err := m.ensureUpperParentDir(filepath.Dir(rel))
	if err != nil {
		return err
	}
	defer restore()
	f, err := os.Create(whPath)
	if err != nil {
		return err
	}
	return f.Close()
}

// upperEntryHidesLower reports whether the upper entry at upperPath hides
// the lower entry of the same name: any non-directory does, which includes a
// kernel whiteout, and so does an opaque directory. Kernel overlayfs records
// a process deleting a lower entry as a 0/0 character device, and marks a
// directory created in place of a deleted one opaque.
func upperEntryHidesLower(upperPath string, isDir bool) bool {
	return !isDir || isOpaqueDir(upperPath)
}

// hidesLowerAt reports whether upper hides the lower entry at rel itself,
// with the entry at rel or with a ".wh." marker, which is how this view
// records its own deletions.
func (m *MergedView) hidesLowerAt(rel string) bool {
	if m.UpperDir == "" {
		return false
	}
	whName := filepath.Join(filepath.Dir(rel), ".wh."+filepath.Base(rel))
	if _, err := os.Lstat(m.resolveUpper(whName)); err == nil {
		return true
	}
	upperPath := m.resolveUpper(rel)
	info, err := os.Lstat(upperPath)
	return err == nil && upperEntryHidesLower(upperPath, info.IsDir())
}

// lowerHidden reports whether upper hides the lower entry at rel, either at
// rel or at one of its parent directories.
func (m *MergedView) lowerHidden(rel string) bool {
	for p := rel; p != "."; p = filepath.Dir(p) {
		if m.hidesLowerAt(p) {
			return true
		}
	}
	return false
}

// inUpper reports whether upper holds an entry at upperPath other than a
// kernel whiteout. That entry alone answers a read of the path, including
// with an error.
func inUpper(upperPath string) bool {
	info, err := os.Lstat(upperPath)
	return err == nil && !isKernelWhiteout(info)
}

// isWhiteoutEntry reports whether e is a kernel overlayfs whiteout.
func isWhiteoutEntry(e fs.DirEntry) bool {
	if e.Type()&fs.ModeCharDevice == 0 {
		return false
	}
	info, err := e.Info()
	return err == nil && isKernelWhiteout(info)
}

// Stat returns file info for a path. Checks upper first, then lower.
func (m *MergedView) Stat(path string) (os.FileInfo, error) {
	rel, err := m.safePath(path)
	if err != nil {
		return nil, err
	}

	if m.UpperDir != "" {
		upperPath := m.resolveUpper(rel)
		if err := m.rejectSymlink(upperPath); err != nil {
			return nil, err
		}
		if info, err := os.Lstat(upperPath); err == nil && !isKernelWhiteout(info) {
			return info, nil
		}
		if m.lowerHidden(rel) {
			return nil, &os.PathError{Op: "stat", Path: path, Err: os.ErrNotExist}
		}
	}
	return os.Lstat(m.resolveLower(rel))
}

// ReadDir lists directory contents, merging upper and lower entries.
func (m *MergedView) ReadDir(path string) ([]os.DirEntry, error) {
	rel, err := m.safePath(path)
	if err != nil {
		return nil, err
	}

	entryMap := make(map[string]os.DirEntry)

	// Lower first, unless upper deleted or replaced this directory. Both
	// passes hide staging names: the prefix is reserved, and in rw mode
	// LowerDir is UpperDir, so filtering only the upper pass would hand back
	// the entries it just dropped.
	hidden := m.lowerHidden(rel)
	lowerErr := error(fs.ErrNotExist)
	if !hidden {
		var lowerEntries []os.DirEntry
		lowerEntries, lowerErr = os.ReadDir(m.resolveLower(rel))
		for _, e := range lowerEntries {
			if isStagingName(e.Name()) {
				continue
			}
			entryMap[e.Name()] = e
		}
	}

	// Upper overlays — takes precedence over lower.
	var upperErr error
	if m.UpperDir != "" {
		var upperEntries []os.DirEntry
		upperEntries, upperErr = os.ReadDir(m.resolveUpper(rel))
		for _, e := range upperEntries {
			if isStagingName(e.Name()) {
				continue
			}
			if strings.HasPrefix(e.Name(), ".wh.") {
				origName := strings.TrimPrefix(e.Name(), ".wh.")
				delete(entryMap, origName)
				continue
			}
			if isWhiteoutEntry(e) {
				delete(entryMap, e.Name())
				continue
			}
			entryMap[e.Name()] = e
		}
		// With the lower directory hidden, a path upper neither lists nor
		// holds was deleted: it is a whiteout, or sits under a deleted
		// directory.
		if hidden && upperErr != nil && !inUpper(m.resolveUpper(rel)) {
			return nil, &os.PathError{Op: "readdir", Path: path, Err: os.ErrNotExist}
		}
	}

	if len(entryMap) == 0 && os.IsNotExist(lowerErr) && (m.UpperDir == "" || os.IsNotExist(upperErr)) {
		return nil, &os.PathError{Op: "readdir", Path: path, Err: os.ErrNotExist}
	}

	entries := make([]os.DirEntry, 0, len(entryMap))
	for _, e := range entryMap {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})
	return entries, nil
}

// Open opens a file for reading. Checks upper first, then lower.
func (m *MergedView) Open(path string) (*os.File, error) {
	rel, err := m.safePath(path)
	if err != nil {
		return nil, err
	}

	if m.UpperDir != "" {
		upperPath := m.resolveUpper(rel)
		if err := m.rejectSymlink(upperPath); err != nil {
			return nil, err
		}
		if inUpper(upperPath) {
			return os.Open(upperPath)
		}
		if m.lowerHidden(rel) {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
		}
	}
	return os.Open(m.resolveLower(rel))
}

// ReadFile reads file content. Checks upper first, then lower.
func (m *MergedView) ReadFile(path string) ([]byte, error) {
	rel, err := m.safePath(path)
	if err != nil {
		return nil, err
	}

	if m.UpperDir != "" {
		upperPath := m.resolveUpper(rel)
		if err := m.rejectSymlink(upperPath); err != nil {
			return nil, err
		}
		if inUpper(upperPath) {
			return os.ReadFile(upperPath)
		}
		if m.lowerHidden(rel) {
			return nil, &os.PathError{Op: "read", Path: path, Err: os.ErrNotExist}
		}
	}
	return os.ReadFile(m.resolveLower(rel))
}

// WriteFile writes data to upper directory.
// In overlay mode, files written here are visible to subsequent MergedView
// reads but NOT to processes inside the bwrap namespace (see MergedView doc).
func (m *MergedView) WriteFile(path string, data []byte, perm os.FileMode) error {
	if m.Mode == WorkspaceRO {
		return fmt.Errorf("write denied: workspace is read-only")
	}
	if m.UpperDir == "" {
		return fmt.Errorf("no upper directory")
	}

	rel, err := m.safePath(path)
	if err != nil {
		return err
	}

	upperPath := m.resolveUpper(rel)
	if err := m.rejectSymlink(upperPath); err != nil {
		return err
	}
	restore, err := m.ensureUpperParentDir(filepath.Dir(rel))
	if err != nil {
		return err
	}
	defer restore()
	if err := writeFileStaged(upperPath, data, perm, false, newFileOwner(m.Uid, m.Gid)); err != nil {
		return err
	}
	return nil
}

// WriteFileReader writes from a reader to upper directory.
func (m *MergedView) WriteFileReader(path string, r io.Reader, perm os.FileMode) (int64, error) {
	if m.Mode == WorkspaceRO {
		return 0, fmt.Errorf("write denied: workspace is read-only")
	}
	if m.UpperDir == "" {
		return 0, fmt.Errorf("no upper directory")
	}

	rel, err := m.safePath(path)
	if err != nil {
		return 0, err
	}

	upperPath := m.resolveUpper(rel)
	if err := m.rejectSymlink(upperPath); err != nil {
		return 0, err
	}
	restore, err := m.ensureUpperParentDir(filepath.Dir(rel))
	if err != nil {
		return 0, err
	}
	defer restore()

	return writeReaderStaged(upperPath, r, perm, false, newFileOwner(m.Uid, m.Gid))
}

// Remove deletes a file. For overlay mode, creates a whiteout to hide
// lower-only files.
func (m *MergedView) Remove(path string) error {
	if m.Mode == WorkspaceRO {
		return fmt.Errorf("remove denied: workspace is read-only")
	}

	rel, err := m.safePath(path)
	if err != nil {
		return err
	}

	if m.UpperDir != "" {
		upperPath := m.resolveUpper(rel)
		if _, err := os.Stat(upperPath); err == nil {
			if err := os.Remove(upperPath); err != nil {
				return err
			}
			// If it also exists in lower, create whiteout to hide it.
			if _, err := os.Stat(m.resolveLower(rel)); err == nil {
				return m.createWhiteout(rel)
			}
			return nil
		}
	}

	// File exists only in lower — create whiteout to mask it.
	lowerPath := m.resolveLower(rel)
	if _, err := os.Stat(lowerPath); err == nil {
		if m.UpperDir == "" {
			return fmt.Errorf("remove denied: no upper directory")
		}
		return m.createWhiteout(rel)
	}

	return fs.ErrNotExist
}

// RemoveAll deletes a path recursively. In overlay mode, removes the upper
// tree and creates a whiteout to hide any lower entry at the same path.
func (m *MergedView) RemoveAll(path string) error {
	if m.Mode == WorkspaceRO {
		return fmt.Errorf("remove denied: workspace is read-only")
	}

	rel, err := m.safePath(path)
	if err != nil {
		return err
	}

	if m.UpperDir == "" {
		return fmt.Errorf("remove denied: no upper directory")
	}

	upperPath := m.resolveUpper(rel)
	if err := os.RemoveAll(upperPath); err != nil {
		return err
	}

	if _, err := os.Stat(m.resolveLower(rel)); err == nil {
		return m.createWhiteout(rel)
	}
	return nil
}

// MkdirAll creates directories in upper.
func (m *MergedView) MkdirAll(path string, perm os.FileMode) error {
	if m.Mode == WorkspaceRO {
		return fmt.Errorf("mkdir denied: workspace is read-only")
	}
	if m.UpperDir == "" {
		return fmt.Errorf("no upper directory")
	}

	rel, err := m.safePath(path)
	if err != nil {
		return err
	}
	upperPath := m.resolveUpper(rel)
	if err := os.MkdirAll(upperPath, perm); err != nil {
		return err
	}
	return os.Chown(upperPath, int(m.Uid), int(m.Gid))
}

// Rename moves an entry within upper, copying up first whatever of it the
// view shows from lower, then creates a whiteout to hide the lower source.
func (m *MergedView) Rename(oldPath, newPath string) error {
	if m.Mode == WorkspaceRO {
		return fmt.Errorf("rename denied: workspace is read-only")
	}

	oldRel, err := m.safePath(oldPath)
	if err != nil {
		return err
	}
	newRel, err := m.safePath(newPath)
	if err != nil {
		return err
	}

	if m.UpperDir == "" {
		return fmt.Errorf("no upper directory")
	}

	oldUpper := m.resolveUpper(oldRel)
	newUpper := m.resolveUpper(newRel)

	// A hidden lower entry, at oldRel or above it, shows nothing to copy up.
	lowerHidden := m.lowerHidden(oldRel)
	if lowerHidden && !inUpper(oldUpper) {
		return &os.PathError{Op: "rename", Path: oldPath, Err: os.ErrNotExist}
	}
	// In rw mode upper is lower, so there is nothing to copy.
	if !lowerHidden && m.UpperDir != m.LowerDir {
		if err := m.copyUpTree(oldRel); err != nil {
			return err
		}
	}

	restoreNewParent, err := m.ensureUpperParentDir(filepath.Dir(newRel))
	if err != nil {
		return err
	}
	defer restoreNewParent()
	if err := os.Rename(oldUpper, newUpper); err != nil {
		return err
	}

	if _, err := os.Lstat(m.resolveLower(oldRel)); err == nil {
		return m.createWhiteout(oldRel)
	}
	return nil
}

// copyUpTree copies into upper every lower entry the view shows at or below
// rel, so that renaming the upper entry moves all of it. The caller has
// checked that nothing above rel hides lower. Lower entries that upper
// replaces or deletes are left behind. Each copy keeps its lower mode.
//
// A copy that fails part way is removed again, so the lower entries stay
// visible and a retry starts over. Copied directories therefore get their
// lower mode only once the whole tree is in place: until then they stay
// private and writable, so a read-only one neither refuses its own entries
// nor blocks the cleanup.
func (m *MergedView) copyUpTree(rel string) error {
	restoreParent, err := m.ensureUpperParentDir(filepath.Dir(rel))
	if err != nil {
		return err
	}
	defer restoreParent()

	var c treeCopy
	if err := m.copyUpSubtree(rel, false, &c); err != nil {
		for _, created := range c.created {
			err = errors.Join(err, os.RemoveAll(m.resolveUpper(created)))
		}
		return err
	}
	for _, dir := range c.dirs {
		if err := os.Chmod(m.resolveUpper(dir.rel), dir.mode); err != nil {
			return err
		}
	}
	return nil
}

// treeCopy records what copyUpTree has copied so far.
type treeCopy struct {
	// created holds the outermost copies, those whose parent was already in
	// upper; removing them removes everything copied.
	created []string
	// dirs holds the copied directories and their lower modes, innermost
	// first.
	dirs []copiedDir
}

type copiedDir struct {
	rel  string
	mode os.FileMode
}

func (m *MergedView) copyUpSubtree(rel string, parentCopied bool, c *treeCopy) error {
	if m.hidesLowerAt(rel) {
		return nil
	}
	lowerPath := m.resolveLower(rel)
	info, err := os.Lstat(lowerPath)
	// ENOTDIR: a lower ancestor is a file, so nothing below it is in lower.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	copied := false
	if _, err := os.Lstat(m.resolveUpper(rel)); errors.Is(err, fs.ErrNotExist) {
		if err := m.copyUp(rel, info); err != nil {
			return err
		}
		copied = true
		if !parentCopied {
			c.created = append(c.created, rel)
		}
	} else if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(lowerPath)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if isStagingName(e.Name()) {
			continue
		}
		if err := m.copyUpSubtree(filepath.Join(rel, e.Name()), copied, c); err != nil {
			return err
		}
	}
	if copied {
		c.dirs = append(c.dirs, copiedDir{rel: rel, mode: info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)})
	}
	return nil
}

// copyUp copies the lower entry at rel, described by info, into upper so it
// can change there without touching lower: a file keeps its content, a
// symlink its target, and a directory is created empty and private to its
// owner until the caller sets its mode. The copy belongs to the session's
// UID/GID, like every write through this view. A copy that fails leaves
// nothing in upper, so lower stays visible and a retry starts over.
func (m *MergedView) copyUp(rel string, info os.FileInfo) error {
	lowerPath := m.resolveLower(rel)
	upperPath := m.resolveUpper(rel)
	if err := os.MkdirAll(filepath.Dir(upperPath), 0o755); err != nil {
		return err
	}

	switch {
	case info.Mode().IsRegular():
		in, err := os.Open(lowerPath)
		if err != nil {
			return err
		}
		defer in.Close()
		// Staged, so the file appears in upper only once fully copied.
		_, err = writeReaderStaged(upperPath, in, info.Mode().Perm(), false, newFileOwner(m.Uid, m.Gid))
		return err
	case info.IsDir():
		if err := os.Mkdir(upperPath, 0o700); err != nil {
			return err
		}
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(lowerPath)
		if err != nil {
			return err
		}
		if err := os.Symlink(target, upperPath); err != nil {
			return err
		}
	default:
		return fmt.Errorf("cannot copy up %s: unsupported file type %s", rel, info.Mode().Type())
	}
	if err := os.Lchown(upperPath, int(m.Uid), int(m.Gid)); err != nil {
		_ = os.Remove(upperPath)
		return err
	}
	return nil
}

// Chmod changes permissions on a path. Copy-up from lower if needed
// to avoid mutating the original workspace.
func (m *MergedView) Chmod(path string, mode os.FileMode) error {
	if m.Mode == WorkspaceRO {
		return fmt.Errorf("chmod denied: workspace is read-only")
	}

	rel, err := m.safePath(path)
	if err != nil {
		return err
	}

	if m.UpperDir != "" {
		upperPath := m.resolveUpper(rel)
		if err := m.rejectSymlink(upperPath); err != nil {
			return err
		}
		if !inUpper(upperPath) {
			if m.lowerHidden(rel) {
				return &os.PathError{Op: "chmod", Path: path, Err: os.ErrNotExist}
			}
			// Only in lower: copy up first to avoid mutating the original.
			info, err := os.Lstat(m.resolveLower(rel))
			if err != nil {
				return err
			}
			// chmod follows a symlink, and on the host its target is not
			// the namespace path it names.
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink target denied: %s", path)
			}
			restoreParent, err := m.ensureUpperParentDir(filepath.Dir(rel))
			if err != nil {
				return err
			}
			defer restoreParent()
			if err := m.copyUp(rel, info); err != nil {
				return err
			}
		}
		return os.Chmod(upperPath, mode)
	}

	if m.Mode == WorkspaceRW {
		return os.Chmod(m.resolveLower(rel), mode)
	}
	return fmt.Errorf("chmod denied: no upper directory")
}

// Search walks the merged view under root and returns matching file paths.
// Directories are excluded from results. Whiteout entries are respected.
func (m *MergedView) Search(root, pattern string) ([]string, error) { //nolint:gocognit
	if _, err := filepath.Match(pattern, ""); err != nil {
		return nil, err
	}
	rootRel, err := m.safePath(root)
	if err != nil {
		return nil, err
	}

	var results []string
	hidden := make(map[string]bool)
	sameRWRoot := m.Mode == WorkspaceRW && m.UpperDir != "" && m.UpperDir == m.LowerDir
	hasWhiteoutMarkers := false

	if m.UpperDir != "" {
		upperRoot := m.resolveUpper(rootRel)
		_ = filepath.WalkDir(upperRoot, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // skip unreadable dirs
			}
			rel, _ := filepath.Rel(m.UpperDir, p)
			if origName, ok := strings.CutPrefix(d.Name(), ".wh."); ok {
				hasWhiteoutMarkers = true
				hidden[filepath.Join(filepath.Dir(rel), origName)] = true
			} else if upperEntryHidesLower(p, d.IsDir()) {
				hidden[rel] = true
			}
			// Entries excluded from results can still hide lower entries.
			if d.IsDir() || strings.HasPrefix(d.Name(), ".wh.") || isWhiteoutEntry(d) || isStagingName(d.Name()) {
				return nil
			}
			if matched, _ := filepath.Match(pattern, filepath.Base(rel)); matched {
				results = append(results, rel)
			}
			return nil
		})
	}

	// The lower scan can expose marker-shaped files in a shared RW root.
	// Preserve that behavior when markers exist; otherwise upper already covers it.
	if m.LowerDir != "" && (!sameRWRoot || hasWhiteoutMarkers) && !m.lowerHidden(rootRel) {
		lowerRoot := m.resolveLower(rootRel)
		_ = filepath.WalkDir(lowerRoot, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // skip unreadable dirs
			}
			rel, _ := filepath.Rel(m.LowerDir, p)
			if hidden[rel] {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if isStagingName(d.Name()) {
				return nil
			}
			if matched, _ := filepath.Match(pattern, filepath.Base(rel)); matched {
				results = append(results, rel)
			}
			return nil
		})
	}

	sort.Strings(results)
	return results, nil
}

// ReplaceContent reads a file, replaces text, and writes to upper.
func (m *MergedView) ReplaceContent(path, old, newStr string) error {
	data, err := m.ReadFile(path)
	if err != nil {
		return err
	}
	content := strings.ReplaceAll(string(data), old, newStr)
	return m.WriteFile(path, []byte(content), 0o644) //nolint:gosec
}
