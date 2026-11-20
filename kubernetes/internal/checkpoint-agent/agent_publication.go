package checkpointagent

import (
	"errors"
	"path/filepath"
	"strings"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

func (a *Agent) publicationIntent(snapshot *sandboxv1alpha1.SandboxSnapshot, store ArtifactStore) (PublicationJournal, PublicationRecord, error) {
	owner := PublicationOwner{
		Identity:  OperationIdentity{CRUID: string(snapshot.UID), Generation: snapshot.Generation, Operation: OperationCheckpoint, OperationID: snapshot.Annotations[ClaimOperationAnnotation]},
		Namespace: snapshot.Namespace, SnapshotName: snapshot.Name, NodeName: a.NodeName,
	}
	if snapshot.Annotations[ClaimNodeAnnotation] != a.NodeName {
		return PublicationJournal{}, PublicationRecord{}, errors.New("publication claim node does not match")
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
		prefix := strings.TrimSuffix(strings.TrimSpace(a.OCIImageRefPrefix), "/")
		if prefix == "" {
			prefix = "osb-vm-snap"
		}
		owner.ImageRef = prefix + "/" + string(snapshot.UID)
		if !imageReferencePattern.MatchString(owner.ImageRef) {
			return PublicationJournal{}, PublicationRecord{}, errors.New("publication image reference is invalid")
		}
		if owner.ResolverRoot != "" {
			restorePrefix := strings.TrimSuffix(strings.TrimSpace(a.RestoreImageRefPrefix), "/")
			if restorePrefix == "" {
				restorePrefix = "osb-vm-snap"
			}
			if restorePrefix+"/"+string(snapshot.UID) != owner.ImageRef {
				return PublicationJournal{}, PublicationRecord{}, errors.New("import and restore image references must match")
			}
		}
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
