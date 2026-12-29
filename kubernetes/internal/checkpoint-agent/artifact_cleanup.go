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

package checkpointagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SnapshotArtifactCleaner removes publications by their immutable owner, even
// when a failed publisher never recorded an ArtifactRef in snapshot status.
// Implementations must not remove source checkpoints or other owners' data.
type SnapshotArtifactCleaner interface {
	DeleteSnapshot(context.Context, string) error
}

func (s *FileArtifactStore) DeleteSnapshot(ctx context.Context, uid string) error {
	if s == nil {
		return errors.New("artifact store is required")
	}
	return deleteSnapshotFiles(ctx, s.RootDir, uid, false)
}

func (s *OCIFileArtifactStore) DeleteSnapshot(ctx context.Context, uid string) error {
	if s == nil || s.FileArtifactStore == nil {
		return errors.New("artifact store is required")
	}
	return deleteSnapshotFiles(ctx, s.RootDir, uid, true)
}

type ownedCleanupPath struct {
	path      string
	directory bool
}

func deleteSnapshotFiles(ctx context.Context, root, uid string, oci bool) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if !artifactKeyPattern.MatchString(uid) {
		return errors.New("invalid snapshot UID for artifact cleanup")
	}
	paths := []ownedCleanupPath{{path: uid + ".tar.gz"}, {path: uid + ".tar.gz.staging"}}
	if oci {
		paths = append(paths, ownedCleanupPath{path: filepath.Join("oci", uid), directory: true})
	}
	return removeOwnedPaths(ctx, root, paths)
}

// Preflight every target before any deletion. In particular, a symlink in an
// OCI parent must not cause archive removal followed by an unsafe layout walk.
// These paths are in agent-owned directories; no caller-supplied URI is used.
func removeOwnedPaths(ctx context.Context, root string, paths []ownedCleanupPath) error {
	return removeOwnedPathsWithSync(ctx, root, paths, syncPublicationDirectories)
}

func removeOwnedPathsWithSync(ctx context.Context, root string, paths []ownedCleanupPath, syncDirectories func(string) error) error {
	if syncDirectories == nil {
		syncDirectories = syncPublicationDirectories
	}
	if strings.TrimSpace(root) == "" {
		return errors.New("cleanup root is required")
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve cleanup root: %w", err)
	}
	if err := validateRealDirectoryAncestors(absoluteRoot); err != nil {
		return err
	}
	for i := range paths {
		if err := contextError(ctx); err != nil {
			return err
		}
		target := filepath.Join(absoluteRoot, paths[i].path)
		if target == absoluteRoot || !pathWithinRoot(target, absoluteRoot) || filepath.IsAbs(paths[i].path) {
			return errors.New("cleanup target is outside its ownership root")
		}
		if err := validateCleanupPath(absoluteRoot, target, paths[i].directory); err != nil {
			return err
		}
		paths[i].path = target
	}
	for _, target := range paths {
		if err := contextError(ctx); err != nil {
			return err
		}
		if target.directory {
			err = os.RemoveAll(target.path)
		} else {
			err = os.Remove(target.path)
		}
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove owned artifact: %w", err)
		}
		// A durable journal on another filesystem must not acknowledge an
		// unlink that can reappear after a crash. Sync the surviving parent,
		// including retries where the target or intermediate parents are gone.
		parent := filepath.Dir(target.path)
		for {
			_, err := os.Stat(parent)
			if err == nil {
				break
			}
			if !os.IsNotExist(err) || filepath.Dir(parent) == parent {
				return fmt.Errorf("inspect cleanup parent: %w", err)
			}
			parent = filepath.Dir(parent)
		}
		if err := contextError(ctx); err != nil {
			return err
		}
		if err := syncDirectories(parent); err != nil {
			return fmt.Errorf("persist owned artifact removal: %w", err)
		}
	}
	return nil
}

// Lstat(root) follows symlinks in its parent components. Inspect every
// ancestor explicitly, including when the configured root is absent.
func validateRealDirectoryAncestors(root string) error {
	for current := root; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("inspect storage root: %w", err)
		}
		if err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
			return errors.New("storage root and its ancestors must be real directories")
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

func validateCleanupPath(root, target string, directory bool) error {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return err
	}
	current := root
	parts := append([]string{""}, strings.Split(rel, string(filepath.Separator))...)
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect cleanup path: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("symlink is not allowed in cleanup path")
		}
		if i < len(parts)-1 || directory {
			if !info.IsDir() {
				return errors.New("cleanup directory is not a directory")
			}
		} else if !info.Mode().IsRegular() {
			return errors.New("cleanup file is not a regular file")
		}
	}
	if !directory {
		return nil
	}
	return filepath.WalkDir(target, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() && !entry.Type().IsRegular() {
			return fmt.Errorf("unsupported entry in cleanup tree: %s", path)
		}
		return nil
	})
}
