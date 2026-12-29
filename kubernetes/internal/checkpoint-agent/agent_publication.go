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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/distribution/reference"
)

func (a *Agent) legacyPublicationImageRef(uid string, restore bool) (string, error) {
	name := func(prefix string) string {
		prefix = strings.TrimSuffix(strings.TrimSpace(prefix), "/")
		if prefix == "" {
			prefix = "osb-vm-snap"
		}
		return prefix + "/" + uid
	}
	ref := name(a.OCIImageRefPrefix)
	if restore && name(a.RestoreImageRefPrefix) != ref {
		return "", errors.New("import and restore image references must match")
	}
	return ref, nil
}

// Old journals remain immutable. For an existing publication, admit only the
// exact pre-normalization name derived from the current configuration and UID.
// Every other ownership field must still match; readers use the recorded name.
func (a *Agent) matchesPublicationOwner(recorded, expected PublicationOwner) bool {
	if recorded == expected {
		return true
	}
	if expected.ImageRef == "" {
		return false
	}
	ref, err := a.legacyPublicationImageRef(expected.Identity.CRUID, expected.ResolverRoot != "")
	if err != nil {
		return false
	}
	expected.ImageRef = ref
	return recorded == expected
}

func (a *Agent) publicationIntent(snapshot *sandboxv1alpha1.SandboxSnapshot, store ArtifactStore) (PublicationJournal, PublicationRecord, error) {
	if snapshot.Annotations[ClaimNodeAnnotation] != a.NodeName {
		return PublicationJournal{}, PublicationRecord{}, errors.New("publication claim node does not match")
	}
	return a.publicationIntentForNode(snapshot, store, a.NodeName)
}

// publicationReadIntent describes a sealed publication as recorded by its
// publishing node. Warm may execute on another node and must not claim the
// source identity; it only reads the source-owned journal and artifacts.
func (a *Agent) publicationReadIntent(snapshot *sandboxv1alpha1.SandboxSnapshot, store ArtifactStore) (PublicationJournal, PublicationRecord, error) {
	sourceNode := strings.TrimSpace(snapshot.Status.SourceNodeName)
	if sourceNode == "" {
		return PublicationJournal{}, PublicationRecord{}, errors.New("publication source node is not recorded")
	}
	if snapshot.Annotations[ClaimNodeAnnotation] != sourceNode {
		return PublicationJournal{}, PublicationRecord{}, errors.New("publication claim node differs from its recorded source")
	}
	return a.publicationIntentForNode(snapshot, store, sourceNode)
}

func (a *Agent) publicationIntentForNode(snapshot *sandboxv1alpha1.SandboxSnapshot, store ArtifactStore, nodeName string) (PublicationJournal, PublicationRecord, error) {
	owner := PublicationOwner{
		Identity:  OperationIdentity{CRUID: string(snapshot.UID), Generation: snapshot.Generation, Operation: OperationCheckpoint, OperationID: snapshot.Annotations[ClaimOperationAnnotation]},
		Namespace: snapshot.Namespace, SnapshotName: snapshot.Name, NodeName: nodeName,
	}
	roots := []struct {
		target *string
		value  string
	}{{&owner.ScratchRoot, a.scratchDir()}, {&owner.ResolverRoot, a.RestoreArtifactRoot}}
	switch local := store.(type) {
	case *FileArtifactStore:
		if local == nil {
			return PublicationJournal{}, PublicationRecord{}, errors.New("artifact store is nil")
		}
		roots = append(roots, struct {
			target *string
			value  string
		}{&owner.ArtifactRoot, local.RootDir})
	case *OCIFileArtifactStore:
		if local == nil || local.FileArtifactStore == nil {
			return PublicationJournal{}, PublicationRecord{}, errors.New("OCI artifact store is nil")
		}
		roots = append(roots, struct {
			target *string
			value  string
		}{&owner.ArtifactRoot, local.RootDir})
	}
	if a.RestoreLeaseEvidence != nil {
		roots = append(roots, struct {
			target *string
			value  string
		}{&owner.LeaseRoot, a.RestoreLeaseEvidence.LeaseRoot})
	}
	for _, root := range roots {
		if strings.TrimSpace(root.value) == "" {
			continue
		}
		absolute, err := filepath.Abs(root.value)
		if err != nil {
			return PublicationJournal{}, PublicationRecord{}, err
		}
		if err := validateRealDirectoryAncestors(absolute); err != nil {
			return PublicationJournal{}, PublicationRecord{}, err
		}
		*root.target = absolute
	}
	if a.OCIImporter != nil {
		legacyRef, err := a.legacyPublicationImageRef(owner.Identity.CRUID, owner.ResolverRoot != "")
		if err != nil {
			return PublicationJournal{}, PublicationRecord{}, err
		}
		ref, err := reference.ParseDockerRef(legacyRef)
		if err != nil || !imageReferencePattern.MatchString(ref.String()) {
			return PublicationJournal{}, PublicationRecord{}, errors.New("publication image reference is invalid")
		}
		owner.ImageRef = ref.String()
		address := strings.TrimPrefix(strings.TrimSpace(a.OCIImporter.Address), "unix://")
		if address == "" {
			address = DefaultContainerdSocket
		}
		owner.ImportRuntime = PublicationRuntime{Address: address, Namespace: a.OCIImporter.Namespace}
	}
	if a.RestoreLeaseEvidence != nil {
		if a.RestoreLeaseEvidence.Runtime == nil {
			return PublicationJournal{}, PublicationRecord{}, errors.New("retention lease runtime context is required")
		}
		runtime := a.RestoreLeaseEvidence.Runtime
		address := strings.TrimPrefix(strings.TrimSpace(runtime.Address), "unix://")
		if address == "" {
			address = DefaultContainerdSocket
		}
		if strings.TrimSpace(runtime.Snapshotter) == "" {
			return PublicationJournal{}, PublicationRecord{}, errors.New("retention lease snapshotter is required")
		}
		owner.LeaseRuntime = PublicationRuntime{Address: address, Namespace: runtime.namespace(), Snapshotter: runtime.Snapshotter}
	}
	if owner.ArtifactRoot != "" {
		base := filepath.Join(owner.ArtifactRoot, ".staging", owner.Identity.CRUID, owner.Identity.OperationID)
		owner.Staging.Archive = filepath.Join(base, "archive")
		if _, ok := store.(OCIArtifactPublisher); ok {
			owner.Staging.OCI = filepath.Join(base, "oci")
		}
		if a.OCIImporter != nil {
			owner.Staging.Import = filepath.Join(base, "import")
		}
	}
	if owner.ResolverRoot != "" {
		owner.Staging.Resolver = filepath.Join(owner.ResolverRoot, ".staging", owner.Identity.CRUID, owner.Identity.OperationID, "resolver")
	}
	return PublicationJournal{RootDir: filepath.Join(owner.ScratchRoot, ".publications")}, PublicationRecord{Version: 1, Owner: owner}, nil
}

// A new claim may finish the local writer and authorize cleanup of these paths.
// UID naming alone cannot prove that any preexisting output belongs to it.
func requireUnusedPublicationPaths(record PublicationRecord) error {
	for root, entries := range publicationOwnedPaths(record) {
		for _, entry := range entries {
			path := filepath.Join(root, entry.path)
			if err := validateRealDirectoryAncestors(filepath.Dir(path)); err != nil {
				return err
			}
			if _, err := os.Lstat(path); err == nil {
				return fmt.Errorf("publication output already exists: %s", path)
			} else if !os.IsNotExist(err) {
				return fmt.Errorf("inspect publication output: %w", err)
			}
		}
	}
	return nil
}

func publicationStore(store ArtifactStore, owner PublicationOwner) ArtifactStore {
	switch local := store.(type) {
	case *FileArtifactStore:
		copy := *local
		copy.stagingDir = owner.Staging.Archive
		return &copy
	case *OCIFileArtifactStore:
		base := *local.FileArtifactStore
		base.stagingDir = owner.Staging.Archive
		return &OCIFileArtifactStore{FileArtifactStore: &base, stagingDir: owner.Staging.OCI}
	default:
		return store
	}
}

// A Kubernetes DELETE that leaves a finalizer bumps metadata.generation once
// without changing spec. Look up the journal of exactly that preceding capture,
// but leave the live object (and consequently the deletion CAS and ack) intact.
// No broader generation gap can authorize cleanup of a previous publication.
func snapshotForPublicationCleanup(current *sandboxv1alpha1.SandboxSnapshot) (*sandboxv1alpha1.SandboxSnapshot, error) {
	if current.DeletionTimestamp.IsZero() || current.UID == "" || current.Generation < 1 {
		return nil, errors.New("checkpoint publication cleanup requires a terminating snapshot identity")
	}
	op := current.Annotations[ClaimOperationAnnotation]
	if op == fmt.Sprintf("%s-%d", current.UID, current.Generation) {
		return current, nil
	}
	if current.Generation > 1 && op == fmt.Sprintf("%s-%d", current.UID, current.Generation-1) {
		capture := current.DeepCopy()
		capture.Generation--
		return capture, nil
	}
	return nil, errors.New("checkpoint operation is not bound to the deleting snapshot generation")
}
