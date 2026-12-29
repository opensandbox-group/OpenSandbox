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
	"slices"
	"strings"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var errSnapshotCleanupPending = errors.New("snapshot cleanup is waiting for checkpoint completion or consumers")

const nodeSnapshotCleanupFinalizer = "sandboxsnapshot.sandbox.opensandbox.io/cleanup"

func (a *Agent) cleanupSnapshot(ctx context.Context, observed *sandboxv1alpha1.SandboxSnapshot) error {
	if a.Client == nil {
		return errors.New("cleanup requires a Kubernetes client")
	}
	if err := contextError(ctx); err != nil {
		return err
	}
	current := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.readClient().Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !a.sameCleanupRequest(current, observed) || !a.acceptsSnapshot(current) || current.Annotations[ClaimNodeAnnotation] != a.NodeName {
		return nil
	}
	if !snapshotuse.RequiresNodeCleanup(current) || snapshotuse.CleanupAcknowledged(current, a.clock()) {
		return nil
	}
	deadline, err := time.Parse(time.RFC3339Nano, current.Annotations[ClaimDeadlineAnnotation])
	if err != nil || deadline.IsZero() {
		return errors.New("cleanup claim has no valid checkpoint deadline")
	}
	if a.clock().Before(deadline) {
		return errSnapshotCleanupPending
	}
	unlock, err := acquireCleanupLock(ctx, a.scratchDir(), string(current.UID))
	if err != nil {
		return err
	}
	defer unlock()
	store := a.ArtifactStore
	if store == nil {
		store = NewFileArtifactStore(a.scratchDir())
	}
	capture, err := snapshotForPublicationCleanup(current)
	if err != nil {
		return err
	}
	journal, intent, err := a.publicationIntent(capture, store)
	if err != nil {
		return err
	}
	record, err := journal.Load(ctx, intent.Owner.Identity)
	if err != nil {
		return fmt.Errorf("cleanup publication ownership unavailable: %w", err)
	}
	if !a.matchesPublicationOwner(record.Owner, intent.Owner) {
		return errors.New("cleanup publication roots or runtime context changed")
	}
	artifact := record.Archive
	if record.OCI != nil {
		artifact = record.OCI
	}
	if current.Status.ArtifactURI != "" && (artifact == nil || current.Status.ArtifactURI != artifact.URI || current.Status.ArchiveSha256 != artifact.Digest || current.Status.ArtifactSizeBytes != artifact.SizeBytes) {
		return errors.New("cleanup status artifact differs from publication")
	}
	if current.Status.SourceNodeName != "" && current.Status.SourceNodeName != a.NodeName || current.Status.RestoreManifestDigest != "" && current.Status.RestoreManifestDigest != record.ManifestDigest || current.Status.RestoreImageRef != "" && current.Status.RestoreImageRef != record.Owner.ImageRef {
		return errors.New("cleanup status differs from publication identity")
	}
	if a.ImageCleaner != nil && record.Owner.ImageRef != "" && record.OCI != nil {
		address := strings.TrimPrefix(strings.TrimSpace(a.ImageCleaner.Address), "unix://")
		if address == "" {
			address = DefaultContainerdSocket
		}
		if address != record.Owner.ImportRuntime.Address || a.ImageCleaner.Namespace != record.Owner.ImportRuntime.Namespace {
			return errors.New("image cleanup runtime differs from publication")
		}
	}
	if err := a.requireUnusedCleanupRequest(ctx, current); err != nil {
		return err
	}
	if !record.PublisherFinished {
		if err := a.recoverSuccessfulPublication(ctx, current, journal, &record); err != nil {
			return err
		}
	}
	if !record.CleanupComplete {
		paths, err := planPublicationCleanup(ctx, record)
		if err != nil {
			return err
		}
		if err := a.requireUnusedCleanupRequest(ctx, current); err != nil {
			return err
		}
		record.CleanupStarted = true
		if err := journal.Save(ctx, record); err != nil {
			return err
		}
		if record.Owner.ImageRef != "" && record.OCI != nil {
			cleaner := a.ImageCleaner
			if cleaner == nil {
				cleaner = &ContainerdImageCleaner{Address: record.Owner.ImportRuntime.Address, Namespace: record.Owner.ImportRuntime.Namespace}
			}
			if err := cleaner.Delete(ctx, record.Owner.ImageRef, *record.OCI); err != nil {
				return err
			}
		}
		// Keep checkpoint/lease evidence until runtime lease release succeeds.
		for root, entries := range paths {
			if root == record.Owner.ScratchRoot || root == record.Owner.LeaseRoot {
				continue
			}
			if err := removeOwnedPathsWithSync(ctx, root, entries, a.cleanupSync); err != nil {
				return err
			}
		}
		if record.Owner.LeaseRuntime != (PublicationRuntime{}) {
			if a.RestoreLeaseEvidence == nil || a.RestoreLeaseEvidence.Runtime == nil {
				return errors.New("cleanup lease runtime is unavailable")
			}
			if err := a.RestoreLeaseEvidence.Runtime.DeleteSnapshot(ctx, string(current.UID)); err != nil {
				return err
			}
		}
		for root, entries := range paths {
			if root != record.Owner.ScratchRoot && root != record.Owner.LeaseRoot {
				continue
			}
			if err := removeOwnedPathsWithSync(ctx, root, entries, a.cleanupSync); err != nil {
				return err
			}
		}
		record.CleanupComplete = true
		if err := journal.Save(ctx, record); err != nil {
			return err
		}
	}
	if err := a.requireUnusedCleanupRequest(ctx, current); err != nil {
		return err
	}
	latest := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.readClient().Get(ctx, client.ObjectKeyFromObject(current), latest); err != nil {
		return err
	}
	if !a.sameCleanupRequest(latest, current) {
		return errors.New("cleanup request changed before acknowledgment")
	}
	base := latest.DeepCopy()
	ack := snapshotuse.CleanupAcknowledgment{SnapshotUID: string(current.UID), Generation: current.Generation, NodeName: a.NodeName, OperationID: record.Owner.Identity.OperationID}
	raw, err := json.Marshal(ack)
	if err != nil {
		return err
	}
	if latest.Annotations == nil {
		latest.Annotations = map[string]string{}
	}
	latest.Annotations[snapshotuse.CleanupAckAnnotation] = string(raw)
	return a.Client.Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (a *Agent) sameCleanupRequest(current, observed *sandboxv1alpha1.SandboxSnapshot) bool {
	return current.UID != "" && current.UID == observed.UID && current.Generation == observed.Generation && !current.DeletionTimestamp.IsZero() && current.Spec.Policy.Type == sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot && slices.Contains(current.Finalizers, nodeSnapshotCleanupFinalizer) && current.Annotations[ClaimNodeAnnotation] == observed.Annotations[ClaimNodeAnnotation] && current.Annotations[ClaimOperationAnnotation] != "" && current.Annotations[ClaimOperationAnnotation] == observed.Annotations[ClaimOperationAnnotation] && current.Annotations[ClaimDeadlineAnnotation] == observed.Annotations[ClaimDeadlineAnnotation]
}

func (a *Agent) requireUnusedCleanupRequest(ctx context.Context, observed *sandboxv1alpha1.SandboxSnapshot) error {
	current := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.readClient().Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		return err
	}
	if !a.sameCleanupRequest(current, observed) {
		return errors.New("cleanup request identity changed")
	}
	used, err := snapshotuse.HasConsumers(ctx, a.readClient(), current)
	if err != nil {
		return err
	}
	if used {
		return errSnapshotCleanupPending
	}
	return nil
}
