//go:build unix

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
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type upperNodeKind uint8

const (
	upperNodeDir upperNodeKind = iota + 1
	upperNodeFile
	upperNodeSymlink
)

type upperNode struct {
	name              string
	kind              upperNodeKind
	mode              uint32
	uid               uint32
	gid               uint32
	size              int64
	modTime           time.Time
	linkTarget        string
	opaque            bool
	preserveLowerPerm bool
	whiteouts         []string
	children          []*upperNode
}

// DiffPlan holds a pre-scanned, size-checked snapshot of an overlay upper
// directory ready to stream as a deterministic OCI-compatible .tar.gz archive.
type DiffPlan struct {
	upperDir   string
	root       *upperNode
	TotalBytes int64
}

// PrepareUpperDiff scans upperDir without following symlinks, filters internal
// execd artifacts, and verifies total uncompressed regular-file size against
// maxBytes (when maxBytes > 0) before HTTP response headers are committed.
func PrepareUpperDiff(upperDir string, maxBytes int64, filter ArtifactFilter) (*DiffPlan, error) {
	if upperDir == "" {
		return nil, errors.New("isolation: upper directory is required")
	}
	root, totalBytes, err := scanUpperTree(upperDir, maxBytes, filter)
	if err != nil {
		return nil, err
	}
	return &DiffPlan{
		upperDir:   upperDir,
		root:       root,
		TotalBytes: totalBytes,
	}, nil
}

// WriteTarGz streams the pre-scanned upper directory as a gzip-compressed PAX
// tar archive with relative POSIX paths, OCI whiteout markers (.wh.<name>),
// and opaque directory markers (.wh..wh..opq).
func (p *DiffPlan) WriteTarGz(ctx context.Context, w io.Writer) error {
	if p == nil || p.root == nil {
		return errors.New("isolation: nil diff plan")
	}
	upperRootFD, _, restoreUpperRoot, err := openDirRootForScan(p.upperDir)
	if err != nil {
		return fmt.Errorf("isolation: open upper root %s: %w", p.upperDir, err)
	}
	defer func() {
		restoreUpperRoot()
		_ = unix.Close(upperRootFD)
	}()

	gzw := gzip.NewWriter(w)
	tw := tar.NewWriter(gzw)

	if err := writeDiffDirNode(ctx, tw, upperRootFD, "", p.root, true); err != nil {
		// Intentionally omit tw.Close()/gzw.Close() on error so a mid-stream
		// failure never emits a valid tar/gzip trailer over a partial archive.
		return err
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("isolation: close tar stream: %w", err)
	}
	if err := gzw.Close(); err != nil {
		return fmt.Errorf("isolation: close gzip stream: %w", err)
	}
	return nil
}

func writeDiffDirNode(
	ctx context.Context,
	tw *tar.Writer,
	dirFD int,
	dirRel string,
	node *upperNode,
	isRoot bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if isRoot && node.opaque {
		if err := writeWhiteoutTarHeader(tw, opaqueWhiteoutMarker, node.modTime); err != nil {
			return err
		}
	}
	for _, wh := range node.whiteouts {
		if err := ctx.Err(); err != nil {
			return err
		}
		whRel := joinPosixRel(dirRel, whiteoutPrefix+wh)
		if err := writeWhiteoutTarHeader(tw, whRel, node.modTime); err != nil {
			return err
		}
	}
	for _, child := range node.children {
		if err := ctx.Err(); err != nil {
			return err
		}
		childRel := joinPosixRel(dirRel, child.name)
		switch child.kind {
		case upperNodeDir:
			dirMode := int64(child.mode & 0o1777)
			dirUID := int(child.uid)
			dirGID := int(child.gid)
			if child.preserveLowerPerm {
				dirMode = 0o755
				dirUID = 0
				dirGID = 0
			}
			hdr := &tar.Header{
				Typeflag: tar.TypeDir,
				Name:     childRel + "/",
				Mode:     dirMode,
				Uid:      dirUID,
				Gid:      dirGID,
				ModTime:  child.modTime,
				Format:   tar.FormatPAX,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if child.opaque {
				if err := writeWhiteoutTarHeader(tw, joinPosixRel(childRel, opaqueWhiteoutMarker), child.modTime); err != nil {
					return err
				}
			}
			childFD, _, restoreChild, err := openChildDirForScanAt(dirFD, child.name)
			if err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return fmt.Errorf("isolation: open upper directory %s: %w", childRel, err)
			}
			err = writeDiffDirNode(ctx, tw, childFD, childRel, child, false)
			restoreChild()
			_ = unix.Close(childFD)
			if err != nil {
				return err
			}

		case upperNodeSymlink:
			hdr := &tar.Header{
				Typeflag: tar.TypeSymlink,
				Name:     childRel,
				Linkname: child.linkTarget,
				Mode:     0o777,
				Uid:      int(child.uid),
				Gid:      int(child.gid),
				ModTime:  child.modTime,
				Format:   tar.FormatPAX,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}

		case upperNodeFile:
			if err := writeDiffFileEntry(tw, dirFD, childRel, child); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeWhiteoutTarHeader(tw *tar.Writer, rel string, modTime time.Time) error {
	if modTime.IsZero() {
		modTime = time.Unix(0, 0)
	}
	return tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     rel,
		Size:     0,
		Mode:     0o600,
		ModTime:  modTime,
		Format:   tar.FormatPAX,
	})
}

func writeDiffFileEntry(tw *tar.Writer, dirFD int, rel string, node *upperNode) error {
	file, st, restoreFile, err := openRegularAtForRead(dirFD, node.name)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("isolation: open upper file %s: %w", rel, err)
	}
	defer file.Close()
	defer restoreFile()

	size := node.size
	if st.Size < size {
		size = st.Size
	}
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     rel,
		Size:     size,
		// Strip setuid/setgid bits from exported tar headers so extracting an
		// untrusted session diff as root cannot materialize a setuid binary.
		Mode:    int64(node.mode & 0o777),
		Uid:     int(node.uid),
		Gid:     int(node.gid),
		ModTime: node.modTime,
		Format:  tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	written, copyErr := io.Copy(tw, io.LimitReader(file, size))
	if copyErr != nil {
		return copyErr
	}
	if written < size {
		// Pad any concurrent truncation shortfall so tar stream framing stays intact.
		if _, padErr := io.CopyN(tw, zeroReader{}, size-written); padErr != nil {
			return padErr
		}
	}
	return nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// ValidateCommitSource scans upperDir prior to mutating any lower mount so
// invalid entries (e.g. forged device nodes) abort multi-overlay commits cleanly.
// If protectedSubmountRels is non-empty, it also verifies that no ancestor
// directory along a nested session mount path is deleted, marked opaque, or
// replaced with a non-directory/symlink in upperDir.
func ValidateCommitSource(upperDir string, filter ArtifactFilter, protectedSubmountRels ...string) error {
	if upperDir == "" {
		return errors.New("isolation: upper directory is required")
	}
	rootNode, _, err := scanUpperTree(upperDir, 0, filter)
	if err != nil {
		return err
	}
	for _, subRel := range protectedSubmountRels {
		if err := validateSubmountAncestryIntact(rootNode, subRel); err != nil {
			return err
		}
	}
	return nil
}

func validateSubmountAncestryIntact(root *upperNode, subRel string) error {
	cleaned := strings.Trim(path.Clean(subRel), "/")
	if cleaned == "" || cleaned == "." {
		return nil
	}
	segments := strings.Split(cleaned, "/")
	cur := root
	var prefix string
	for _, seg := range segments {
		prefix = joinPosixRel(prefix, seg)
		for _, wh := range cur.whiteouts {
			if wh == seg {
				return fmt.Errorf("isolation: ancestor overlay deletes nested mount path component %q", prefix)
			}
		}
		var next *upperNode
		for _, ch := range cur.children {
			if ch.name == seg {
				next = ch
				break
			}
		}
		if next == nil {
			return nil
		}
		if next.kind != upperNodeDir {
			return fmt.Errorf("isolation: ancestor overlay replaces nested mount path component %q with non-directory", prefix)
		}
		if next.opaque {
			return fmt.Errorf("isolation: ancestor overlay marks nested mount path component %q opaque", prefix)
		}
		cur = next
	}
	return nil
}

// OpenDescendantDirNoFollow opens descendantDir by opening ancestorDir with
// O_DIRECTORY|O_NOFOLLOW and walking every intermediate path segment using
// O_DIRECTORY|O_NOFOLLOW so symlinks inside ancestorDir can never redirect a
// nested overlay commit outside the workspace.
func OpenDescendantDirNoFollow(ancestorDir, descendantDir string) (int, error) {
	ancClean := path.Clean(ancestorDir)
	descClean := path.Clean(descendantDir)
	fd, err := openRealDirRoot(ancClean)
	if err != nil {
		return -1, err
	}
	if ancClean == descClean {
		return fd, nil
	}
	var rel string
	switch {
	case ancClean == "/":
		rel = strings.TrimPrefix(descClean, "/")
	case strings.HasPrefix(descClean, ancClean+"/"):
		rel = strings.TrimPrefix(descClean, ancClean+"/")
	default:
		_ = unix.Close(fd)
		return -1, fmt.Errorf("isolation: %q is not under ancestor %q", descClean, ancClean)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" {
			continue
		}
		nextFD, openErr := openChildDirNoFollow(fd, seg)
		_ = unix.Close(fd)
		if openErr != nil {
			return -1, openErr
		}
		fd = nextFD
	}
	return fd, nil
}

// CommitUpper merges upperDir onto lowerDir using FD-pinned, non-symlink-following
// operations for both layers. Regular files and symlinks are installed via
// staged temp entries + atomic renameat; whiteouts and opaque directories
// confine-delete lower entries without traversing symlinks.
func CommitUpper(upperDir, lowerDir string, filter ArtifactFilter) (CommitStats, error) {
	if upperDir == "" || lowerDir == "" {
		return CommitStats{}, errors.New("isolation: upper and lower directories are required")
	}
	lowerRootFD, err := openRealDirRoot(lowerDir)
	if err != nil {
		return CommitStats{}, fmt.Errorf("isolation: open lower root %s: %w", lowerDir, err)
	}
	defer func() { _ = unix.Close(lowerRootFD) }()
	return CommitUpperToFD(upperDir, lowerRootFD, filter)
}

// CommitUpperToFD merges upperDir onto an already-pinned lower directory FD.
func CommitUpperToFD(upperDir string, lowerRootFD int, filter ArtifactFilter) (CommitStats, error) {
	if upperDir == "" || lowerRootFD < 0 {
		return CommitStats{}, errors.New("isolation: upper directory and valid lower fd are required")
	}
	rootNode, _, err := scanUpperTree(upperDir, 0, filter)
	if err != nil {
		return CommitStats{}, err
	}

	upperRootFD, _, restoreUpperRoot, err := openDirRootForScan(upperDir)
	if err != nil {
		return CommitStats{}, fmt.Errorf("isolation: open upper root %s: %w", upperDir, err)
	}
	defer func() {
		restoreUpperRoot()
		_ = unix.Close(upperRootFD)
	}()

	var stats CommitStats
	if err := applyCommitDir(upperRootFD, lowerRootFD, rootNode, true, &stats); err != nil {
		return stats, err
	}
	_ = unix.Fsync(lowerRootFD)
	return stats, nil
}

// ClearDirContents removes every direct child of dirPath without following
// symlinks while keeping dirPath itself intact (used for reset_upper_after).
func ClearDirContents(dirPath string) error {
	if dirPath == "" {
		return nil
	}
	dirFD, _, restoreDir, err := openDirRootForScan(dirPath)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("isolation: open directory %s: %w", dirPath, err)
	}
	defer func() {
		restoreDir()
		_ = unix.Close(dirFD)
	}()

	_, err = clearOpenDirContents(dirFD)
	return err
}

func scanUpperTree(upperDir string, maxBytes int64, filter ArtifactFilter) (*upperNode, int64, error) {
	rootFD, rootSt, restoreRoot, err := openDirRootForScan(upperDir)
	if err != nil {
		return nil, 0, fmt.Errorf("isolation: open upper root %s: %w", upperDir, err)
	}
	defer func() {
		restoreRoot()
		_ = unix.Close(rootFD)
	}()

	var totalBytes int64
	root, _, err := scanUpperDir(rootFD, "", maxBytes, &totalBytes, filter)
	if err != nil {
		return nil, 0, err
	}
	// Preserve the true pre-unlock mode/mtime captured before openDirRootForScan
	// temporarily granted owner 0700 access on an unreadable upper root.
	root.mode = uint32(rootSt.Mode)
	root.modTime = statModTime(&rootSt)
	return root, totalBytes, nil
}

func scanUpperDir(
	dirFD int,
	dirRel string,
	maxBytes int64,
	totalBytes *int64,
	filter ArtifactFilter,
) (*upperNode, bool, error) {
	var dirStat unix.Stat_t
	if err := unix.Fstat(dirFD, &dirStat); err != nil {
		return nil, false, fmt.Errorf("isolation: stat upper dir %s: %w", dirRel, err)
	}

	names, err := readDirNamesFD(dirFD)
	if err != nil {
		return nil, false, fmt.Errorf("isolation: readdir upper %s: %w", dirRel, err)
	}
	sort.Strings(names)

	node := &upperNode{
		name:    path.Base(dirRel),
		kind:    upperNodeDir,
		mode:    uint32(dirStat.Mode),
		uid:     dirStat.Uid,
		gid:     dirStat.Gid,
		modTime: statModTime(&dirStat),
		// Kernel overlayfs never treats the mount root itself as opaque;
		// ignoring root-level opaque xattrs prevents an untrusted userns
		// workload from wiping the lower mount root via setfattr on "/".
		opaque: dirRel != "" && isOpaqueDirFD(dirFD),
	}

	whSet := make(map[string]struct{})
	liveByName := make(map[string]*upperNode)
	hadInternalExecdChild := false

	for _, name := range names {
		if name == "" || name == "." || name == ".." {
			continue
		}
		if excluded, internalExecd := isExcludedOverlayEntry(dirRel, name, filter); excluded {
			if internalExecd {
				hadInternalExecdChild = true
			}
			continue
		}
		if name == opaqueWhiteoutMarker {
			if dirRel != "" {
				node.opaque = true
			}
			continue
		}
		if origName, ok := strings.CutPrefix(name, whiteoutPrefix); ok {
			if origName != "" {
				whSet[origName] = struct{}{}
			}
			continue
		}

		var st unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			return nil, false, fmt.Errorf("isolation: lstat upper %s: %w", joinPosixRel(dirRel, name), err)
		}

		mode := uint32(st.Mode)
		ftype := mode & unix.S_IFMT
		entryRel := joinPosixRel(dirRel, name)

		switch {
		case isKernelWhiteoutStat(mode, uint64(st.Rdev)):
			whSet[name] = struct{}{}

		case ftype == unix.S_IFDIR:
			childFD, restoreChild, err := openChildDirForScan(dirFD, name, &st)
			if err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return nil, false, fmt.Errorf("isolation: open upper dir %s: %w", entryRel, err)
			}
			childNode, childHadInternalExecd, err := scanUpperDir(childFD, entryRel, maxBytes, totalBytes, filter)
			restoreChild()
			_ = unix.Close(childFD)
			if err != nil {
				return nil, false, err
			}
			childNode.name = name
			// Preserve the true pre-unlock mode/mtime captured by Fstatat before
			// openChildDirForScan temporarily granted owner 0700 access.
			childNode.mode = mode
			childNode.modTime = statModTime(&st)
			// Omit upper/.execd when it exists solely to hold internal
			// background-runs state and carries no user files or whiteouts.
			if entryRel == ".execd" &&
				filter.ExcludeBackgroundRunDir &&
				childHadInternalExecd &&
				!childNode.opaque &&
				len(childNode.whiteouts) == 0 &&
				len(childNode.children) == 0 {
				if _, whOnExecd := whSet[name]; !whOnExecd {
					continue
				}
			}
			if isProtectedAncestorRel(entryRel, filter) {
				childNode.opaque = false
				childNode.preserveLowerPerm = true
				if len(childNode.whiteouts) == 0 && len(childNode.children) == 0 {
					continue
				}
			}
			liveByName[name] = childNode
			node.children = append(node.children, childNode)

		case ftype == unix.S_IFREG:
			if isProtectedAncestorRel(entryRel, filter) {
				continue
			}
			if st.Size < 0 {
				return nil, false, fmt.Errorf("isolation: invalid negative file size for %s", entryRel)
			}
			*totalBytes += st.Size
			if maxBytes > 0 && *totalBytes > maxBytes {
				return nil, false, fmt.Errorf("%w: %d > %d bytes", ErrDiffLimitExceeded, *totalBytes, maxBytes)
			}
			childNode := &upperNode{
				name:    name,
				kind:    upperNodeFile,
				mode:    mode,
				uid:     st.Uid,
				gid:     st.Gid,
				size:    st.Size,
				modTime: statModTime(&st),
			}
			liveByName[name] = childNode
			node.children = append(node.children, childNode)

		case ftype == unix.S_IFLNK:
			if isProtectedAncestorRel(entryRel, filter) {
				continue
			}
			target, err := readlinkAtNoFollow(dirFD, name)
			if err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return nil, false, fmt.Errorf("isolation: readlink upper %s: %w", entryRel, err)
			}
			childNode := &upperNode{
				name:       name,
				kind:       upperNodeSymlink,
				mode:       mode,
				uid:        st.Uid,
				gid:        st.Gid,
				modTime:    statModTime(&st),
				linkTarget: target,
			}
			liveByName[name] = childNode
			node.children = append(node.children, childNode)

		case ftype == unix.S_IFSOCK || ftype == unix.S_IFIFO:
			// Ephemeral IPC endpoints left by in-session tools are never opened
			// or materialized as persistent workspace artifacts.
			continue

		default:
			return nil, false, fmt.Errorf("isolation: unsupported special file in upper directory: %s (mode %#o)", entryRel, mode)
		}
	}

	for whName := range whSet {
		whRel := joinPosixRel(dirRel, whName)
		if isProtectedAncestorRel(whRel, filter) {
			continue
		}
		live, hasLive := liveByName[whName]
		if !hasLive {
			node.whiteouts = append(node.whiteouts, whName)
			continue
		}
		if live.kind == upperNodeDir {
			// MergedView.RemoveAll writes .wh.<dir> and a subsequent files-API
			// write recreates <dir>/ alongside it; the directory replaces lower.
			live.opaque = true
		}
	}
	sort.Strings(node.whiteouts)
	sort.Slice(node.children, func(i, j int) bool {
		return node.children[i].name < node.children[j].name
	})

	return node, hadInternalExecdChild, nil
}

func applyCommitDir(
	upperDirFD int,
	lowerDirFD int,
	node *upperNode,
	isRoot bool,
	stats *CommitStats,
) error {
	if isRoot && node.opaque {
		removed, err := clearOpenDirContents(lowerDirFD)
		if err != nil {
			return err
		}
		stats.EntriesDeleted += removed
	}

	for _, whName := range node.whiteouts {
		existed, err := removeEntryIfExistsAt(lowerDirFD, whName)
		if err != nil {
			return err
		}
		if existed {
			stats.EntriesDeleted++
		}
	}

	for _, child := range node.children {
		switch child.kind {
		case upperNodeDir:
			if err := applyCommitChildDir(upperDirFD, lowerDirFD, child, stats); err != nil {
				return err
			}
		case upperNodeFile:
			if err := applyCommitRegularFile(upperDirFD, lowerDirFD, child, stats); err != nil {
				return err
			}
		case upperNodeSymlink:
			if err := applyCommitSymlink(lowerDirFD, child, stats); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyCommitChildDir(
	upperParentFD int,
	lowerParentFD int,
	child *upperNode,
	stats *CommitStats,
) error {
	if err := validateSingleComponent(child.name); err != nil {
		return err
	}
	childUpperFD, _, restoreUpper, err := openChildDirForScanAt(upperParentFD, child.name)
	if err != nil {
		return fmt.Errorf("isolation: open upper child dir %s: %w", child.name, err)
	}
	defer func() {
		restoreUpper()
		_ = unix.Close(childUpperFD)
	}()

	var lowerSt unix.Stat_t
	lowerStatErr := unix.Fstatat(lowerParentFD, child.name, &lowerSt, unix.AT_SYMLINK_NOFOLLOW)
	if lowerStatErr != nil && !errors.Is(lowerStatErr, unix.ENOENT) {
		return fmt.Errorf("isolation: lstat lower %s: %w", child.name, lowerStatErr)
	}
	lowerExists := lowerStatErr == nil
	lowerIsRealDir := lowerExists && (uint32(lowerSt.Mode)&unix.S_IFMT) == unix.S_IFDIR

	createdNewDir := false
	if child.opaque || !lowerIsRealDir {
		if lowerExists {
			if _, err := removeEntryIfExistsAt(lowerParentFD, child.name); err != nil {
				return err
			}
			stats.EntriesDeleted++
		}
		if err := withWritableDirFD(lowerParentFD, func() error {
			return unix.Mkdirat(lowerParentFD, child.name, 0o700)
		}); err != nil {
			return fmt.Errorf("isolation: mkdir lower %s: %w", child.name, err)
		}
		createdNewDir = true
	}

	var childLowerFD int
	restoreLower := func() {}
	if createdNewDir {
		childLowerFD, err = openChildDirNoFollow(lowerParentFD, child.name)
		if err != nil {
			return fmt.Errorf("isolation: open lower child dir %s: %w", child.name, err)
		}
	} else {
		childLowerFD, restoreLower, err = openChildDirForScan(lowerParentFD, child.name, &lowerSt)
		if err != nil {
			return fmt.Errorf("isolation: open lower child dir %s: %w", child.name, err)
		}
	}
	defer func() { _ = unix.Close(childLowerFD) }()

	if err := applyCommitDir(childUpperFD, childLowerFD, child, false, stats); err != nil {
		restoreLower()
		return err
	}

	if createdNewDir {
		if err := applyCommittedFDMetadata(childLowerFD, child.uid, child.gid, child.mode&0o1777); err != nil {
			return fmt.Errorf("isolation: set metadata on lower dir %s: %w", child.name, err)
		}
		stats.FilesWritten++
	} else if !child.preserveLowerPerm {
		if err := applyCommittedFDMetadata(childLowerFD, child.uid, child.gid, child.mode&0o1777); err != nil {
			restoreLower()
			return fmt.Errorf("isolation: set metadata on existing lower dir %s: %w", child.name, err)
		}
	} else {
		restoreLower()
	}
	return nil
}

func applyCommitRegularFile(
	upperParentFD int,
	lowerParentFD int,
	child *upperNode,
	stats *CommitStats,
) error {
	if err := validateSingleComponent(child.name); err != nil {
		return err
	}
	srcFile, _, restoreSrc, err := openRegularAtForRead(upperParentFD, child.name)
	if err != nil {
		return fmt.Errorf("isolation: open upper file %s: %w", child.name, err)
	}
	defer srcFile.Close()
	defer restoreSrc()

	return withWritableDirFD(lowerParentFD, func() error {
		tmpName, tmpFile, err := createStagedTempFileAt(lowerParentFD)
		if err != nil {
			return fmt.Errorf("isolation: stage lower file %s: %w", child.name, err)
		}
		committed := false
		closed := false
		defer func() {
			if !closed {
				_ = tmpFile.Close()
			}
			if !committed {
				_ = unix.Unlinkat(lowerParentFD, tmpName, 0)
			}
		}()

		if hook := CommitFaultHookForTesting; hook != nil {
			if err := hook(child.name); err != nil {
				return err
			}
		}
		if _, err := io.Copy(tmpFile, srcFile); err != nil {
			return fmt.Errorf("isolation: copy upper file %s: %w", child.name, err)
		}
		// Never carry setuid/setgid bits onto committed regular files: in userns
		// mode an unprivileged workload maps to execd's host UID (often root).
		if err := applyCommittedFDMetadata(int(tmpFile.Fd()), child.uid, child.gid, child.mode&0o777); err != nil {
			return fmt.Errorf("isolation: set metadata on lower file %s: %w", child.name, err)
		}
		if err := tmpFile.Sync(); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOTSUP) {
			return fmt.Errorf("isolation: sync staged file %s: %w", child.name, err)
		}
		closed = true
		if err := tmpFile.Close(); err != nil {
			return fmt.Errorf("isolation: close staged file %s: %w", child.name, err)
		}
		var replaceErr error
		committed, replaceErr = replaceLowerEntryWithStagedAt(lowerParentFD, tmpName, child.name, stats)
		return replaceErr
	})
}

func applyCommitSymlink(
	lowerParentFD int,
	child *upperNode,
	stats *CommitStats,
) error {
	if err := validateSingleComponent(child.name); err != nil {
		return err
	}

	return withWritableDirFD(lowerParentFD, func() error {
		tmpName, err := createStagedSymlinkAt(lowerParentFD, child.linkTarget)
		if err != nil {
			return fmt.Errorf("isolation: stage lower symlink %s: %w", child.name, err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = unix.Unlinkat(lowerParentFD, tmpName, 0)
			}
		}()

		if hook := CommitFaultHookForTesting; hook != nil {
			if err := hook(child.name); err != nil {
				return err
			}
		}
		if err := fchownatNoFollowBestEffort(lowerParentFD, tmpName, child.uid, child.gid); err != nil {
			return fmt.Errorf("isolation: chown lower symlink %s: %w", child.name, err)
		}
		var replaceErr error
		committed, replaceErr = replaceLowerEntryWithStagedAt(lowerParentFD, tmpName, child.name, stats)
		return replaceErr
	})
}

// replaceLowerEntryWithStagedAt installs an already-staged regular file or
// symlink tmpName onto targetName inside lowerParentFD. When targetName is an
// existing directory, the directory is atomically exchanged (Linux
// RENAME_EXCHANGE) or moved to a sibling backup before installing tmpName (with
// rollback if installing tmpName fails) and only deleted after targetName holds
// the replacement entry.
func replaceLowerEntryWithStagedAt(
	lowerParentFD int,
	tmpName string,
	targetName string,
	stats *CommitStats,
) (bool, error) {
	var st unix.Stat_t
	statErr := unix.Fstatat(lowerParentFD, targetName, &st, unix.AT_SYMLINK_NOFOLLOW)
	if statErr != nil && !errors.Is(statErr, unix.ENOENT) {
		return false, fmt.Errorf("isolation: lstat lower %s: %w", targetName, statErr)
	}
	if statErr != nil || (uint32(st.Mode)&unix.S_IFMT) != unix.S_IFDIR {
		if err := unix.Renameat(lowerParentFD, tmpName, lowerParentFD, targetName); err != nil {
			if !errors.Is(err, unix.EISDIR) {
				return false, fmt.Errorf("isolation: commit staged entry %s: %w", targetName, err)
			}
		} else {
			stats.FilesWritten++
			return true, nil
		}
	}

	exchanged, exchErr := tryAtomicExchangeAt(lowerParentFD, tmpName, targetName)
	if exchErr != nil {
		return false, fmt.Errorf("isolation: exchange staged entry %s: %w", targetName, exchErr)
	}
	if exchanged {
		stats.FilesWritten++
		existed, rmErr := removeEntryIfExistsAt(lowerParentFD, tmpName)
		if existed {
			stats.EntriesDeleted++
		}
		if rmErr != nil {
			return true, fmt.Errorf("isolation: remove replaced lower directory %s: %w", targetName, rmErr)
		}
		return true, nil
	}

	return replaceDirectoryViaBackupAt(lowerParentFD, tmpName, targetName, stats, unix.Renameat)
}

func replaceDirectoryViaBackupAt(
	lowerParentFD int,
	tmpName string,
	targetName string,
	stats *CommitStats,
	renameFn func(olddirfd int, oldpath string, newdirfd int, newpath string) error,
) (bool, error) {
	backupName, err := allocateUnusedStagingNameAt(lowerParentFD)
	if err != nil {
		return false, err
	}
	if err := renameFn(lowerParentFD, targetName, lowerParentFD, backupName); err != nil {
		return false, fmt.Errorf("isolation: backup lower directory %s: %w", targetName, err)
	}
	if err := renameFn(lowerParentFD, tmpName, lowerParentFD, targetName); err != nil {
		if rbErr := renameFn(lowerParentFD, backupName, lowerParentFD, targetName); rbErr != nil {
			return false, errors.Join(
				fmt.Errorf("isolation: commit staged entry %s: %w", targetName, err),
				fmt.Errorf("isolation: rollback lower directory %s: %w", targetName, rbErr),
			)
		}
		return false, fmt.Errorf("isolation: commit staged entry %s: %w", targetName, err)
	}
	stats.FilesWritten++
	existed, rmErr := removeEntryIfExistsAt(lowerParentFD, backupName)
	if existed {
		stats.EntriesDeleted++
	}
	if rmErr != nil {
		return true, fmt.Errorf("isolation: remove replaced lower directory %s: %w", targetName, rmErr)
	}
	return true, nil
}

func allocateUnusedStagingNameAt(dirFD int) (string, error) {
	var st unix.Stat_t
	for range 16 {
		name, err := randomStagingName()
		if err != nil {
			return "", err
		}
		err = unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			return name, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("could not allocate unique backup directory name")
}

func clearOpenDirContents(dirFD int) (int, error) {
	var removed int
	err := withReadableWritableDirFD(dirFD, func() error {
		names, err := readDirNamesFD(dirFD)
		if err != nil {
			return err
		}
		sort.Strings(names)
		for _, name := range names {
			if name == "" || name == "." || name == ".." {
				continue
			}
			existed, err := removeEntryIfExistsAt(dirFD, name)
			if err != nil {
				return err
			}
			if existed {
				removed++
			}
		}
		return nil
	})
	return removed, err
}

func removeEntryIfExistsAt(parentFD int, name string) (bool, error) {
	if err := validateSingleComponent(name); err != nil {
		return false, err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}
		return false, fmt.Errorf("isolation: lstat %s: %w", name, err)
	}

	if (uint32(st.Mode) & unix.S_IFMT) == unix.S_IFDIR {
		childFD, openErr := openChildDirForRemoval(parentFD, name)
		if openErr != nil {
			if errors.Is(openErr, unix.ENOENT) {
				return false, nil
			}
			return false, fmt.Errorf("isolation: open dir for removal %s: %w", name, openErr)
		}
		_, clearErr := clearOpenDirContents(childFD)
		_ = unix.Close(childFD)
		if clearErr != nil {
			return false, clearErr
		}
		if err := withWritableDirFD(parentFD, func() error {
			return unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
		}); err != nil && !errors.Is(err, unix.ENOENT) {
			return false, fmt.Errorf("isolation: rmdir %s: %w", name, err)
		}
		return true, nil
	}

	if err := withWritableDirFD(parentFD, func() error {
		return unix.Unlinkat(parentFD, name, 0)
	}); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}
		return false, fmt.Errorf("isolation: unlink %s: %w", name, err)
	}
	return true, nil
}

func openRealDirRoot(dirPath string) (int, error) {
	fd, err := unix.Open(dirPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFDIR {
		_ = unix.Close(fd)
		return -1, unix.ENOTDIR
	}
	return fd, nil
}

func openDirRootForScan(dirPath string) (int, unix.Stat_t, func(), error) {
	var st unix.Stat_t
	fd, err := openRealDirRoot(dirPath)
	if err == nil {
		if statErr := unix.Fstat(fd, &st); statErr != nil {
			_ = unix.Close(fd)
			return -1, st, nil, statErr
		}
		origPerm := uint32(st.Mode) & 0o7777
		if origPerm&0o700 != 0o700 {
			if unix.Fchmod(fd, origPerm|0o700) == nil {
				restored := false
				return fd, st, func() {
					if !restored {
						restored = true
						_ = unix.Fchmod(fd, origPerm)
					}
				}, nil
			}
		}
		return fd, st, func() {}, nil
	}
	if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) {
		return -1, st, nil, err
	}
	return openUnreadableDirRootVerified(dirPath)
}

func openChildDirNoFollow(parentFD int, name string) (int, error) {
	if err := validateSingleComponent(name); err != nil {
		return -1, err
	}
	return unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func openChildDirForRemoval(parentFD int, name string) (int, error) {
	fd, err := openChildDirNoFollow(parentFD, name)
	if err == nil {
		return fd, nil
	}
	if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) {
		return -1, err
	}
	return openUnreadableChildDirForRemoval(parentFD, name)
}

func openChildDirForScanAt(parentFD int, name string) (int, unix.Stat_t, func(), error) {
	var st unix.Stat_t
	if err := validateSingleComponent(name); err != nil {
		return -1, st, nil, err
	}
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return -1, st, nil, err
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFDIR {
		return -1, st, nil, unix.ENOTDIR
	}
	fd, restore, err := openChildDirForScan(parentFD, name, &st)
	return fd, st, restore, err
}

func openChildDirForScan(parentFD int, name string, expectedSt *unix.Stat_t) (int, func(), error) {
	fd, err := openChildDirNoFollow(parentFD, name)
	if err == nil {
		if expectedSt != nil {
			var openSt unix.Stat_t
			if statErr := unix.Fstat(fd, &openSt); statErr != nil || openSt.Dev != expectedSt.Dev || openSt.Ino != expectedSt.Ino {
				_ = unix.Close(fd)
				if statErr != nil {
					return -1, nil, statErr
				}
				return -1, nil, unix.ELOOP
			}
			origPerm := uint32(expectedSt.Mode) & 0o7777
			if origPerm&0o700 != 0o700 {
				if unix.Fchmod(fd, origPerm|0o700) == nil {
					restored := false
					return fd, func() {
						if !restored {
							restored = true
							_ = unix.Fchmod(fd, origPerm)
						}
					}, nil
				}
			}
		}
		return fd, func() {}, nil
	}
	if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) {
		return -1, nil, err
	}
	return openUnreadableChildDirVerified(parentFD, name, expectedSt)
}

func openRegularAtForRead(parentFD int, name string) (*os.File, unix.Stat_t, func(), error) {
	f, st, err := openRegularAtNoFollow(parentFD, name)
	if err == nil {
		return f, st, func() {}, nil
	}
	if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) {
		return nil, st, nil, err
	}
	return openUnreadableRegularVerified(parentFD, name)
}

func openRegularAtNoFollow(parentFD int, name string) (*os.File, unix.Stat_t, error) {
	var st unix.Stat_t
	if err := validateSingleComponent(name); err != nil {
		return nil, st, err
	}
	// O_NONBLOCK prevents hanging if an attacker replaced a regular file with a FIFO.
	fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, st, err
	}
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, st, err
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, st, fmt.Errorf("not a regular file (mode %#o)", uint32(st.Mode))
	}
	_ = unix.SetNonblock(fd, false)
	f := os.NewFile(uintptr(fd), name)
	if f == nil {
		_ = unix.Close(fd)
		return nil, st, errors.New("invalid file descriptor")
	}
	return f, st, nil
}

func readDirNamesFD(dirFD int) ([]string, error) {
	dupFD, err := unix.Dup(dirFD)
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(dupFD)
	dirFile := os.NewFile(uintptr(dupFD), ".")
	if dirFile == nil {
		_ = unix.Close(dupFD)
		return nil, errors.New("invalid dup directory descriptor")
	}
	defer dirFile.Close()
	return dirFile.Readdirnames(-1)
}

func readlinkAtNoFollow(parentFD int, name string) (string, error) {
	if err := validateSingleComponent(name); err != nil {
		return "", err
	}
	size := 256
	for {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(parentFD, name, buf)
		if err != nil {
			return "", err
		}
		if n < len(buf) {
			return string(buf[:n]), nil
		}
		if size >= 65536 {
			return string(buf[:n]), nil
		}
		size *= 2
	}
}

func createStagedTempFileAt(dirFD int) (string, *os.File, error) {
	for range 16 {
		name, err := randomStagingName()
		if err != nil {
			return "", nil, err
		}
		fd, err := unix.Openat(dirFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err != nil {
			if errors.Is(err, unix.EEXIST) {
				continue
			}
			return "", nil, err
		}
		f := os.NewFile(uintptr(fd), name)
		if f == nil {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(dirFD, name, 0)
			return "", nil, errors.New("invalid staged file descriptor")
		}
		return name, f, nil
	}
	return "", nil, errors.New("could not allocate unique staged file name")
}

func createStagedSymlinkAt(dirFD int, linkTarget string) (string, error) {
	for range 16 {
		name, err := randomStagingName()
		if err != nil {
			return "", err
		}
		err = unix.Symlinkat(linkTarget, dirFD, name)
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, unix.EEXIST) {
			return "", err
		}
	}
	return "", errors.New("could not allocate unique staged symlink name")
}

func randomStagingName() (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	return stagingPrefix + hex.EncodeToString(suffix[:]), nil
}

func applyCommittedFDMetadata(fd int, uid, gid, perm uint32) error {
	if err := unix.Fchown(fd, int(uid), int(gid)); err != nil {
		if os.Geteuid() == 0 && !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) {
			return err
		}
	}
	return unix.Fchmod(fd, perm)
}

func fchownatNoFollowBestEffort(dirFD int, name string, uid, gid uint32) error {
	err := unix.Fchownat(dirFD, name, int(uid), int(gid), unix.AT_SYMLINK_NOFOLLOW)
	if err != nil && os.Geteuid() == 0 &&
		!errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) {
		return err
	}
	return nil
}

func withWritableDirFD(dirFD int, fn func() error) error {
	err := fn()
	if err == nil || (!errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM)) {
		return err
	}
	var st unix.Stat_t
	if statErr := unix.Fstat(dirFD, &st); statErr != nil {
		return err
	}
	origPerm := uint32(st.Mode) & 0o7777
	if origPerm&0o300 == 0o300 {
		return err
	}
	if chmodErr := unix.Fchmod(dirFD, origPerm|0o300); chmodErr != nil {
		return err
	}
	defer func() { _ = unix.Fchmod(dirFD, origPerm) }()
	return fn()
}

func withReadableWritableDirFD(dirFD int, fn func() error) error {
	var st unix.Stat_t
	if err := unix.Fstat(dirFD, &st); err == nil {
		origPerm := uint32(st.Mode) & 0o7777
		if origPerm&0o700 != 0o700 {
			if chmodErr := unix.Fchmod(dirFD, origPerm|0o700); chmodErr == nil {
				defer func() { _ = unix.Fchmod(dirFD, origPerm) }()
			}
		}
	}
	return fn()
}

func validateSingleComponent(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return fmt.Errorf("isolation: invalid single path component %q", name)
	}
	return nil
}

func joinPosixRel(dirRel, name string) string {
	if dirRel == "" {
		return name
	}
	return dirRel + "/" + name
}

func statModTime(st *unix.Stat_t) time.Time {
	return time.Unix(int64(st.Mtim.Sec), int64(st.Mtim.Nsec))
}

func fileInfoUIDGID(info os.FileInfo) (int, int, bool) {
	if info == nil {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}
