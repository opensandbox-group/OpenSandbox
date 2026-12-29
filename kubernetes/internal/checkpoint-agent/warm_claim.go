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
	"path/filepath"
	"reflect"
	"strings"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// claimOperation persists the consumer before inspecting its source. It only
// claims pristine requests: an existing operation must first be accounted for
// by adoption or cleanup, even when its generation no longer matches spec.
// This method neither imports content nor authorizes a later runtime mutation.
func (w *WarmAgent) claimOperation(ctx context.Context, request *sandboxv1alpha1.WarmMapping) (*sandboxv1alpha1.WarmMapping, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if w == nil || w.Checkpoint == nil || w.Checkpoint.Client == nil || w.Checkpoint.APIReader == nil {
		return nil, errors.New("warm claim requires a client and authoritative API reader")
	}
	a := w.Checkpoint
	if a.NodeName == "" || a.AgentPodUID == "" || a.OCIImporter == nil || a.RestoreLeaseEvidence == nil || a.RestoreLeaseEvidence.Runtime == nil {
		return nil, errors.New("warm claim requires explicit agent identity and import/lease runtime configuration")
	}
	if request == nil || request.UID == "" || request.Generation <= 0 || request.Namespace == "" || request.Name == "" {
		return nil, errors.New("warm request identity is incomplete")
	}
	current := &sandboxv1alpha1.WarmMapping{}
	key := client.ObjectKeyFromObject(request)
	if err := a.APIReader.Get(ctx, key, current); err != nil {
		return nil, err
	}
	if err := w.validateUnclaimed(current, request); err != nil {
		return nil, err
	}
	finalized := false
	for _, finalizer := range current.Finalizers {
		finalized = finalized || finalizer == snapshotuse.WarmConsumerFinalizer
	}
	if !finalized {
		current.Finalizers = append(current.Finalizers, snapshotuse.WarmConsumerFinalizer)
		if err := a.Client.Update(ctx, current); err != nil {
			return nil, err
		}
		if err := a.APIReader.Get(ctx, key, current); err != nil {
			return nil, err
		}
		if err := w.validateUnclaimed(current, request); err != nil {
			return nil, err
		}
	}
	// This source read is deliberately after the persisted consumer finalizer.
	source := &sandboxv1alpha1.SandboxSnapshot{}
	if err := a.APIReader.Get(ctx, client.ObjectKey{Namespace: current.Namespace, Name: current.Spec.SnapshotName}, source); err != nil {
		return nil, err
	}
	if err := snapshotuse.ValidateWarmRequestSource(current, source); err != nil {
		return nil, err
	}
	_, publication, err := a.publicationReadIntent(source, a.ArtifactStore)
	if err != nil {
		return nil, err
	}
	importRuntime, leaseRuntime := publication.Owner.ImportRuntime, publication.Owner.LeaseRuntime
	if importRuntime.Address != leaseRuntime.Address || importRuntime.Namespace != leaseRuntime.Namespace || leaseRuntime.Snapshotter == "" {
		return nil, errors.New("warm import and retention lease runtime contexts differ")
	}
	importRuntime.Snapshotter = leaseRuntime.Snapshotter
	// metav1.Time drops fractional seconds in API JSON. The durable intent
	// must use the same representation before the claim's status round trip.
	start := metav1.NewTime(a.clock().UTC().Truncate(time.Second))
	deadline := metav1.NewTime(current.CreationTimestamp.Add(warmTimeout))
	current.Status = sandboxv1alpha1.WarmMappingStatus{
		Phase:               sandboxv1alpha1.WarmMappingPhasePending,
		OperationGeneration: current.Generation, OperationID: uuid.NewString(), AgentPodUID: a.AgentPodUID,
		NodeName: a.NodeName, StartTime: &start, Deadline: &deadline,
		Binding: &sandboxv1alpha1.WarmSnapshotBinding{
			SnapshotName: source.Name, SnapshotUID: string(source.UID), SnapshotGeneration: source.Generation,
			SourceNodeName: source.Status.SourceNodeName, RuntimeClassName: source.Spec.RuntimeClassName,
			ManifestDigest: source.Status.RestoreManifestDigest, ArtifactDigest: source.Status.ArchiveSha256, ArtifactSizeBytes: source.Status.ArtifactSizeBytes,
		},
	}
	owner, err := warmOwnerFromMapping(current, a.NodeName, a.scratchDir(), importRuntime)
	if err != nil {
		return nil, err
	}
	if _, err := w.readSource(ctx, owner); err != nil {
		return nil, err
	}
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if !a.clock().Before(deadline.Time) {
		return nil, errors.New("warm request absolute deadline expired before claim")
	}
	// Persist no-effects intent before the claim CAS. A lost status response or
	// process exit after success must not leave a claimed operation with no
	// durable evidence that a replacement worker can validate.
	journal := WarmJournal{RootDir: filepath.Join(a.scratchDir(), ".warm-journals")}
	if err := journal.Save(ctx, WarmRecord{Version: 1, Owner: owner, PreparationOnly: true}); err != nil {
		return nil, err
	}
	if _, err := w.readSource(ctx, owner); err != nil {
		return nil, err
	}
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if !a.clock().Before(deadline.Time) {
		return nil, errors.New("warm request absolute deadline expired while persisting intent")
	}
	// Do not retry conflicts over a concurrent claimant or a changed spec. The
	// resource version includes the finalizer write and all authoritative reads.
	if err := a.Client.Status().Update(ctx, current); err != nil {
		return nil, err
	}
	return current, nil
}

func (w *WarmAgent) validateUnclaimed(current, request *sandboxv1alpha1.WarmMapping) error {
	if current.UID != request.UID || current.Generation != request.Generation || current.ResourceVersion == "" || current.Namespace != request.Namespace || current.Name != request.Name || !current.DeletionTimestamp.IsZero() {
		return errors.New("warm request is stale, deleting or missing authoritative identity")
	}
	if current.Spec.NodeName != w.Checkpoint.NodeName || current.Spec.SnapshotName == "" || strings.TrimSpace(current.Spec.SnapshotName) != current.Spec.SnapshotName || w.Checkpoint.Namespace != "" && current.Namespace != w.Checkpoint.Namespace {
		return errors.New("warm request is outside this node or namespace")
	}
	status := current.Status
	if status.Phase == sandboxv1alpha1.WarmMappingPhasePending {
		status.Phase = ""
	}
	if !reflect.DeepEqual(status, sandboxv1alpha1.WarmMappingStatus{}) {
		return errors.New("warm request has existing operation evidence requiring adoption or cleanup")
	}
	now := w.Checkpoint.clock()
	if current.CreationTimestamp.IsZero() || now.Before(current.CreationTimestamp.Time) || !now.Before(current.CreationTimestamp.Add(warmTimeout)) {
		return errors.New("warm request creation time or absolute deadline is invalid")
	}
	return nil
}
