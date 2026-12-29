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
	"os"
	"path/filepath"
	"reflect"
	"strings"

	images "github.com/containerd/containerd/api/services/images/v1"
	"google.golang.org/grpc/metadata"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
)

// recoverSuccessfulPublication only fills a missing completion receipt for an
// already sealed successful publication. A failed/expired RPC is not evidence
// that its side effects stopped, so failed and incomplete publishers stay fenced.
func (a *Agent) recoverSuccessfulPublication(ctx context.Context, snapshot *sandboxv1alpha1.SandboxSnapshot, journal PublicationJournal, record *PublicationRecord) error {
	s := snapshot.Status
	if s.Phase != sandboxv1alpha1.SandboxSnapshotPhaseSucceed || s.ObservedGeneration != record.Owner.Identity.Generation || record.Archive == nil || record.OCI == nil || len(record.Files) == 0 || record.ManifestDigest == "" || record.Owner.ImageRef == "" || record.Owner.ResolverRoot == "" || record.Owner.LeaseRuntime.Snapshotter == "" {
		return fmt.Errorf("%w: successful sealed publication evidence is incomplete", errSnapshotCleanupPending)
	}
	if s.ArtifactURI != record.OCI.URI || s.ArchiveSha256 != record.OCI.Digest || s.ArtifactSizeBytes != record.OCI.SizeBytes || s.ArtifactMediaType != record.OCI.MediaType || s.RestoreManifestDigest != record.ManifestDigest || s.RestoreImageRef != record.Owner.ImageRef || s.SourceNodeName != record.Owner.NodeName || s.SourcePodName == "" || s.SourcePodName != snapshot.Annotations[ClaimSourcePodAnnotation] || s.SourcePodUID == "" || s.SourcePodUID != snapshot.Annotations[ClaimSourceUIDAnnotation] {
		return errors.New("successful publication status differs from sealed ownership")
	}
	fp := s.RuntimeFingerprint
	if fp == nil || fp.RuntimeClassName == "" || fp.RuntimeClassName != snapshot.Spec.RuntimeClassName || fp.RuntimeHandler == "" || fp.ContainerdNamespace != record.Owner.ImportRuntime.Namespace || fp.ContainerdNamespace != record.Owner.LeaseRuntime.Namespace || fp.RuntimeSnapshotter != record.Owner.LeaseRuntime.Snapshotter {
		return errors.New("successful publication runtime differs from sealed ownership")
	}
	if err := a.requireUnusedCleanupRequest(ctx, snapshot); err != nil {
		return err
	}
	// Preflight every owned root and path before reading payloads or runtime
	// metadata. This also rejects extra resolver files and changed manifest bytes.
	if _, err := planPublicationCleanup(ctx, *record); err != nil {
		return err
	}
	if err := VerifyArchiveInventory(ctx, *record.Archive, record.Files); err != nil {
		return fmt.Errorf("verify successful archive: %w", err)
	}
	if err := VerifyOCIInventory(ctx, *record.OCI, record.Files); err != nil {
		return fmt.Errorf("verify successful OCI: %w", err)
	}
	manifest, err := verifyCompleteResolverPublication(ctx, *record)
	if err != nil {
		return err
	}
	logicalTemplate := strings.TrimSpace(a.RestoreLogicalTemplate)
	if logicalTemplate == "" {
		logicalTemplate = fp.RuntimeClassName
	}
	if manifest.Source.Workload.GuestID != snapshot.Annotations[ClaimSourceTaskAnnotation] || manifest.LogicalTemplate != logicalTemplate {
		return errors.New("successful publication manifest differs from source task or logical template")
	}
	if a.RestoreLeaseEvidence == nil || a.RestoreLeaseEvidence.Runtime == nil {
		return errors.New("successful publication retention lease runtime is unavailable")
	}
	for _, disk := range manifest.Disks {
		if err := a.RestoreLeaseEvidence.Runtime.VerifyOwned(ctx, string(snapshot.UID), disk.SnapshotKey); err != nil {
			return fmt.Errorf("verify successful disk retention lease: %w", err)
		}
	}
	cleaner := a.ImageCleaner
	if cleaner == nil {
		cleaner = &ContainerdImageCleaner{Address: record.Owner.ImportRuntime.Address, Namespace: record.Owner.ImportRuntime.Namespace}
	}
	if err := verifyImportedPublication(ctx, *cleaner, *record); err != nil {
		return err
	}
	// Hashing can outlive a status change or a newly persisted consumer. Re-read
	// both from the uncached API before adding any cleanup authority to the log.
	latest := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.readClient().Get(ctx, client.ObjectKeyFromObject(snapshot), latest); err != nil {
		return err
	}
	if !a.sameCleanupRequest(latest, snapshot) || !reflect.DeepEqual(latest.Status, snapshot.Status) || latest.Spec.RuntimeClassName != snapshot.Spec.RuntimeClassName {
		return errors.New("successful publication request changed during verification")
	}
	for _, key := range []string{ClaimSourcePodAnnotation, ClaimSourceUIDAnnotation, ClaimSourceTaskAnnotation} {
		if latest.Annotations[key] != snapshot.Annotations[key] {
			return errors.New("successful publication source claim changed during verification")
		}
	}
	used, err := snapshotuse.HasConsumers(ctx, a.readClient(), latest)
	if err != nil {
		return err
	}
	if used {
		return errSnapshotCleanupPending
	}
	record.PublisherFinished = true
	return journal.Save(ctx, *record)
}

func verifyCompleteResolverPublication(ctx context.Context, record PublicationRecord) (RestoreManifest, error) {
	hex := strings.TrimPrefix(record.ManifestDigest, "sha256:")
	path := filepath.Join(record.Owner.ResolverRoot, "restore-manifests", hex)
	info, err := os.Stat(path)
	if err != nil {
		return RestoreManifest{}, err
	}
	raw, err := readPublicationObject(ctx, path, record.ManifestDigest, info.Size(), restoreManifestMaxBytes)
	if err != nil {
		return RestoreManifest{}, err
	}
	var manifest RestoreManifest
	if json.Unmarshal(raw, &manifest) != nil || validateRestoreManifest(manifest) != nil {
		return RestoreManifest{}, errors.New("successful publication manifest is invalid")
	}
	dir := filepath.Join(record.Owner.ResolverRoot, "artifacts", hex)
	drives, err := restoreDriveFiles(filepath.Join(dir, "config.dump"), manifest)
	if err != nil {
		return RestoreManifest{}, err
	}
	wanted := []string{"memory", "state", "config.dump"}
	wanted = append(wanted, drives...)
	objects := []RestoreObject{{Name: ".manifest", Digest: record.ManifestDigest, Size: uint64(len(raw))}}
	for _, name := range wanted {
		found := false
		for _, file := range record.Files {
			if file.Name == name {
				objects = append(objects, file)
				found = true
				if name == "memory" && file != manifest.Memory || name == "state" && file != manifest.State {
					return RestoreManifest{}, errors.New("successful manifest differs from checkpoint inventory")
				}
				break
			}
		}
		if !found {
			return RestoreManifest{}, errors.New("successful resolver object is absent from checkpoint inventory")
		}
	}
	if err := verifyRestoreObjects(ctx, dir, objects); err != nil {
		return RestoreManifest{}, err
	}
	return manifest, nil
}

func verifyImportedPublication(ctx context.Context, cleaner ContainerdImageCleaner, record PublicationRecord) error {
	rpc, closeClient, err := cleaner.client(ctx)
	if err != nil {
		return err
	}
	defer closeClient()
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", cleaner.Namespace)
	response, err := rpc.Get(ctx, &images.GetImageRequest{Name: record.Owner.ImageRef})
	if err != nil {
		return fmt.Errorf("verify successful imported image: %w", err)
	}
	target := response.GetImage().GetTarget()
	if response.GetImage().GetName() != record.Owner.ImageRef || target == nil || target.Digest != record.OCI.Digest || target.Size != record.OCI.SizeBytes || target.MediaType != record.OCI.MediaType {
		return errors.New("successful imported image differs from sealed OCI descriptor")
	}
	return nil
}
