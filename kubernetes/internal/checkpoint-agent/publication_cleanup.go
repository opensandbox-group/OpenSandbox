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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type publicationCleanupPaths map[string][]ownedCleanupPath

func planPublicationCleanup(ctx context.Context, r PublicationRecord) (publicationCleanupPaths, error) {
	paths, err := planPublicationPaths(ctx, r)
	if err != nil {
		return nil, err
	}
	if err := verifyResolverCleanup(ctx, r); err != nil {
		return nil, err
	}
	return paths, nil
}

// planPublicationPaths validates owned roots and trees without reading every
// resolver payload. Cleanup adds its content preflight above; warm publication
// verification instead checks the complete resolver inventory before any write.
func planPublicationPaths(ctx context.Context, r PublicationRecord) (publicationCleanupPaths, error) {
	if err := validatePublicationRecord(r); err != nil {
		return nil, err
	}
	if r.ManifestDigest != "" && r.Owner.ResolverRoot == "" {
		return nil, errors.New("manifest publication has no resolver root")
	}
	paths := publicationOwnedPaths(r)
	uid := r.Owner.Identity.CRUID
	// Validate all roots and complete trees before runtime or filesystem mutation.
	for root, entries := range paths {
		if err := validateRealDirectoryAncestors(root); err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if err := contextError(ctx); err != nil {
				return nil, err
			}
			if err := validateCleanupPath(root, filepath.Join(root, entry.path), entry.directory); err != nil {
				return nil, err
			}
		}
	}
	for _, entry := range []struct {
		ref  *ArtifactRef
		path string
	}{{r.Archive, filepath.Join(r.Owner.ArtifactRoot, uid+".tar.gz")}, {r.OCI, filepath.Join(r.Owner.ArtifactRoot, "oci", uid, "index.json")}} {
		if entry.ref != nil {
			path, err := FileArtifactPath(*entry.ref)
			if err != nil || path != entry.path {
				return nil, errors.New("publication cleanup artifact path does not match its UID")
			}
		}
	}
	return paths, nil
}

func publicationOwnedPaths(r PublicationRecord) publicationCleanupPaths {
	paths := publicationCleanupPaths{}
	add := func(root, path string, directory bool) {
		if root != "" {
			paths[root] = append(paths[root], ownedCleanupPath{path: path, directory: directory})
		}
	}
	uid := r.Owner.Identity.CRUID
	if r.Owner.ArtifactRoot != "" {
		add(r.Owner.ArtifactRoot, uid+".tar.gz", false)
		add(r.Owner.ArtifactRoot, uid+".tar.gz.staging", false)
		add(r.Owner.ArtifactRoot, filepath.Join("oci", uid), true)
		add(r.Owner.ArtifactRoot, filepath.Join(".staging", uid, r.Owner.Identity.OperationID), true)
	}
	add(r.Owner.ScratchRoot, uid, true)
	add(r.Owner.LeaseRoot, uid, true)
	if r.Owner.ResolverRoot != "" {
		add(r.Owner.ResolverRoot, filepath.Join(".staging", uid, r.Owner.Identity.OperationID), true)
		if r.ManifestDigest != "" {
			hex := strings.TrimPrefix(r.ManifestDigest, "sha256:")
			add(r.Owner.ResolverRoot, filepath.Join("restore-manifests", hex), false)
			add(r.Owner.ResolverRoot, filepath.Join("artifacts", hex), true)
		}
	}
	return paths
}

func verifyResolverCleanup(ctx context.Context, r PublicationRecord) error {
	if r.ManifestDigest == "" {
		return nil
	}
	if r.Owner.ResolverRoot == "" {
		return errors.New("manifest cleanup has no resolver root")
	}
	hex := strings.TrimPrefix(r.ManifestDigest, "sha256:")
	dir := filepath.Join(r.Owner.ResolverRoot, "artifacts", hex)
	verifiedManifest := false
	for _, path := range []string{filepath.Join(r.Owner.ResolverRoot, "restore-manifests", hex), filepath.Join(dir, ".manifest")} {
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		raw, err := readPublicationObject(ctx, path, r.ManifestDigest, info.Size(), restoreManifestMaxBytes)
		if err != nil {
			return err
		}
		var manifest RestoreManifest
		if json.Unmarshal(raw, &manifest) != nil || validateRestoreManifest(manifest) != nil {
			return errors.New("cleanup manifest is invalid")
		}
		for _, disk := range manifest.Disks {
			if disk.LeaseID != snapshotLeaseID(r.Owner.Identity.CRUID, disk.SnapshotKey) {
				return errors.New("cleanup manifest lease is not bound to snapshot UID")
			}
		}
		verifiedManifest = true
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !verifiedManifest && !r.CleanupStarted {
		return errors.New("resolver cleanup requires a UID-bound manifest or persisted preflight")
	}
	expected := map[string]RestoreObject{}
	for _, file := range r.Files {
		expected[file.Name] = file
	}
	for _, entry := range entries {
		if entry.Name() == ".manifest" {
			continue
		}
		want, ok := expected[entry.Name()]
		if !ok || entry.IsDir() {
			return errors.New("resolver cleanup contains an unaccounted object")
		}
		got, err := restoreObject(ctx, entry.Name(), filepath.Join(dir, entry.Name()))
		if err != nil {
			return err
		}
		if got != want {
			return errors.New("resolver cleanup object differs from publication inventory")
		}
	}
	return nil
}
