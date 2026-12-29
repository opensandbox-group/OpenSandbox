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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
)

// PublicationOwner fixes the authority and configured roots for one checkpoint
// operation. No guest initialization tokens or checkpoint payload is recorded.
type PublicationOwner struct {
	Identity      OperationIdentity  `json:"identity"`
	Namespace     string             `json:"namespace"`
	SnapshotName  string             `json:"snapshotName"`
	NodeName      string             `json:"nodeName"`
	ScratchRoot   string             `json:"scratchRoot"`
	ArtifactRoot  string             `json:"artifactRoot,omitempty"`
	ResolverRoot  string             `json:"resolverRoot,omitempty"`
	LeaseRoot     string             `json:"leaseRoot,omitempty"`
	ImageRef      string             `json:"imageRef,omitempty"`
	ImportRuntime PublicationRuntime `json:"importRuntime"`
	LeaseRuntime  PublicationRuntime `json:"leaseRuntime"`
	Staging       PublicationStaging `json:"staging"`
}

type PublicationRuntime struct {
	Address     string `json:"address,omitempty"`
	Namespace   string `json:"namespace,omitempty"`
	Snapshotter string `json:"snapshotter,omitempty"`
}

type PublicationStaging struct {
	Archive  string `json:"archive,omitempty"`
	OCI      string `json:"oci,omitempty"`
	Import   string `json:"import,omitempty"`
	Resolver string `json:"resolver,omitempty"`
}

type PublicationRecord struct {
	Version           int              `json:"version"`
	Owner             PublicationOwner `json:"owner"`
	Files             []RestoreObject  `json:"files,omitempty"`
	Archive           *ArtifactRef     `json:"archive,omitempty"`
	OCI               *ArtifactRef     `json:"oci,omitempty"`
	ManifestDigest    string           `json:"manifestDigest,omitempty"`
	PublisherFinished bool             `json:"publisherFinished,omitempty"`
	CleanupStarted    bool             `json:"cleanupStarted,omitempty"`
	CleanupComplete   bool             `json:"cleanupComplete,omitempty"`
}

// PublicationJournal is node-local ownership evidence, not a cleanup
// authorization. Consumers still need the live CR identity and reference fence.
type PublicationJournal struct{ RootDir string }

// Kubernetes claims fence cross-process writers. This lock also serializes
// local callers sharing an operation while the atomic file is replaced.
var publicationJournalMu sync.Mutex

const publicationRecordMaxBytes = 1024 * 1024

func (j PublicationJournal) recordPath(identity OperationIdentity) (string, error) {
	if err := ValidateOperationIdentity(identity); err != nil {
		return "", err
	}
	if identity.Operation != OperationCheckpoint || !artifactKeyPattern.MatchString(identity.CRUID) || !artifactKeyPattern.MatchString(identity.OperationID) || identity.CRUID == "." || identity.CRUID == ".." {
		return "", errors.New("invalid publication journal operation")
	}
	if strings.TrimSpace(j.RootDir) == "" {
		return "", errors.New("publication journal root is required")
	}
	root, err := filepath.Abs(j.RootDir)
	if err != nil {
		return "", err
	}
	if err := validateRealDirectoryAncestors(root); err != nil {
		return "", err
	}
	path := filepath.Join(root, identity.CRUID, identity.OperationID+".json")
	if err := validateCleanupPath(root, path, false); err != nil {
		return "", err
	}
	return path, nil
}

func (j PublicationJournal) Load(ctx context.Context, identity OperationIdentity) (PublicationRecord, error) {
	if err := contextError(ctx); err != nil {
		return PublicationRecord{}, err
	}
	path, err := j.recordPath(identity)
	if err != nil {
		return PublicationRecord{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return PublicationRecord{}, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, publicationRecordMaxBytes+1))
	if err != nil {
		return PublicationRecord{}, err
	}
	if len(raw) > publicationRecordMaxBytes {
		return PublicationRecord{}, errors.New("publication journal exceeds size limit")
	}
	var record PublicationRecord
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return PublicationRecord{}, errors.New("invalid publication journal")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return PublicationRecord{}, errors.New("publication journal has trailing data")
	}
	if err := validatePublicationRecord(record); err != nil {
		return PublicationRecord{}, err
	}
	if record.Owner.Identity != identity {
		return PublicationRecord{}, errors.New("publication journal identity does not match")
	}
	return record, nil
}

func (j PublicationJournal) Save(ctx context.Context, record PublicationRecord) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := validatePublicationRecord(record); err != nil {
		return err
	}
	publicationJournalMu.Lock()
	defer publicationJournalMu.Unlock()
	path, err := j.recordPath(record.Owner.Identity)
	if err != nil {
		return err
	}
	previous, err := j.Load(ctx, record.Owner.Identity)
	if err == nil {
		if previous.Owner != record.Owner || previous.Version != record.Version ||
			previous.PublisherFinished && !record.PublisherFinished ||
			previous.CleanupStarted && !record.CleanupStarted ||
			previous.CleanupComplete && !record.CleanupComplete ||
			previous.ManifestDigest != "" && previous.ManifestDigest != record.ManifestDigest ||
			len(previous.Files) != 0 && !reflect.DeepEqual(previous.Files, record.Files) ||
			previous.Archive != nil && !reflect.DeepEqual(previous.Archive, record.Archive) ||
			previous.OCI != nil && !reflect.DeepEqual(previous.OCI, record.OCI) {
			return errors.New("publication journal owner or sealed binding changed")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(raw) > publicationRecordMaxBytes {
		return errors.New("publication journal exceeds size limit")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// Temp files are inside the exact UID directory, so an interrupted update
	// remains attributable without scanning historical random staging paths.
	tmp, err := os.CreateTemp(filepath.Dir(path), record.Owner.Identity.OperationID+".journal-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncPublicationDirectories(filepath.Dir(path))
}

func validatePublicationRecord(record PublicationRecord) error {
	o := record.Owner
	if record.CleanupStarted && !record.PublisherFinished || record.CleanupComplete && !record.CleanupStarted {
		return errors.New("publication cleanup state has no completed publisher or preflight")
	}
	if record.Version != 1 || ValidateOperationIdentity(o.Identity) != nil || o.Namespace == "" || o.SnapshotName == "" || o.NodeName == "" || !filepath.IsAbs(o.ScratchRoot) {
		return errors.New("publication journal ownership is incomplete")
	}
	for _, root := range []string{o.ScratchRoot, o.ArtifactRoot, o.ResolverRoot, o.LeaseRoot} {
		if root != "" && (!filepath.IsAbs(root) || filepath.Clean(root) != root) {
			return errors.New("publication roots must be absolute and canonical")
		}
	}
	for _, runtime := range []PublicationRuntime{o.ImportRuntime, o.LeaseRuntime} {
		if runtime != (PublicationRuntime{}) && (runtime.Address == "" || runtime.Namespace == "" || !strings.HasPrefix(runtime.Address, "/") || strings.TrimSpace(runtime.Namespace) != runtime.Namespace) {
			return errors.New("publication runtime context is incomplete")
		}
	}
	for _, staged := range []struct{ path, root, kind string }{{o.Staging.Archive, o.ArtifactRoot, "archive"}, {o.Staging.OCI, o.ArtifactRoot, "oci"}, {o.Staging.Import, o.ArtifactRoot, "import"}, {o.Staging.Resolver, o.ResolverRoot, "resolver"}} {
		if staged.path != "" && (staged.root == "" || staged.path != filepath.Join(staged.root, ".staging", o.Identity.CRUID, o.Identity.OperationID, staged.kind)) {
			return errors.New("publication staging path is outside the operation")
		}
	}
	if o.ImageRef != "" && !imageReferencePattern.MatchString(o.ImageRef) {
		return errors.New("invalid publication image reference")
	}
	if record.ManifestDigest != "" && !restoreDigestRE.MatchString(record.ManifestDigest) {
		return errors.New("invalid publication manifest digest")
	}
	for _, ref := range []*ArtifactRef{record.Archive, record.OCI} {
		if ref != nil {
			if err := ValidateArtifact(*ref); err != nil {
				return err
			}
			path, err := FileArtifactPath(*ref)
			if err != nil || o.ArtifactRoot == "" || !pathWithinRoot(path, o.ArtifactRoot) {
				return errors.New("publication artifact is outside its configured root")
			}
		}
	}
	return validateCheckpointInventory(record.Files)
}

func validateCheckpointInventory(objects []RestoreObject) error {
	if len(objects) > 4096 {
		return errors.New("checkpoint inventory has too many files")
	}
	seen := map[string]bool{}
	for _, object := range objects {
		name, err := safeArchivePath(object.Name)
		if err != nil || name != object.Name || seen[name] || !restoreDigestRE.MatchString(object.Digest) {
			return errors.New("invalid checkpoint file inventory")
		}
		seen[name] = true
	}
	return nil
}

func BuildCheckpointInventory(ctx context.Context, root string) ([]RestoreObject, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("checkpoint inventory root is required")
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := validateRealDirectoryAncestors(absoluteRoot); err != nil {
		return nil, err
	}
	var objects []RestoreObject
	err = filepath.WalkDir(absoluteRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := contextError(ctx); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		name, err := filepath.Rel(absoluteRoot, path)
		if err != nil {
			return err
		}
		object, err := restoreObject(ctx, filepath.ToSlash(name), path)
		if err != nil {
			return err
		}
		objects = append(objects, object)
		if len(objects) > 4096 {
			return errors.New("checkpoint inventory has too many files")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Name < objects[j].Name })
	if len(objects) == 0 {
		return nil, errors.New("checkpoint inventory is empty")
	}
	return objects, validateCheckpointInventory(objects)
}

func VerifyCheckpointInventory(ctx context.Context, root string, expected []RestoreObject) error {
	if err := validateCheckpointInventory(expected); err != nil {
		return err
	}
	actual, err := BuildCheckpointInventory(ctx, root)
	if err != nil {
		return err
	}
	// Callers may deserialize a legitimate inventory in a different order.
	want := append([]RestoreObject(nil), expected...)
	sort.Slice(want, func(i, j int) bool { return want[i].Name < want[j].Name })
	if !reflect.DeepEqual(actual, want) {
		return fmt.Errorf("checkpoint files differ from publication inventory")
	}
	return nil
}
