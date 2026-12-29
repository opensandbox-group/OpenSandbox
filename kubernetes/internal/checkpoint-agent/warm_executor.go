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
	"reflect"
	"slices"
	"strings"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var errWarmUncertain = errors.New("warm mutation has no positive completion receipt; cleanup and replay remain blocked")

// ProcessMapping executes a node-local warm operation under a mapping UID lock.
// The manager/controller wiring is deliberately separate. Interrupted runtime
// writes never acquire a fabricated completion receipt merely by waiting.
func (w *WarmAgent) ProcessMapping(ctx context.Context, observed *sandboxv1alpha1.WarmMapping) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if w == nil || w.Checkpoint == nil || w.Checkpoint.Client == nil || w.Checkpoint.APIReader == nil || w.Checkpoint.NodeName == "" || w.Checkpoint.AgentPodUID == "" {
		return errors.New("warm executor requires an authoritative client and node/agent identities")
	}
	if observed == nil || observed.UID == "" || observed.Generation <= 0 {
		return errors.New("warm executor requires a mapping identity")
	}
	a := w.Checkpoint
	current, err := w.currentMapping(ctx, observed)
	if err != nil {
		return err
	}
	node := current.Status.NodeName
	if node == "" {
		node = current.Spec.NodeName
	}
	if node != a.NodeName || a.Namespace != "" && a.Namespace != current.Namespace {
		return nil
	}
	// Lock acquisition, retained validation and cleanup cannot wait forever.
	// New imports instead use the original creation-bounded warm deadline.
	deadline := current.CreationTimestamp.Add(warmTimeout)
	if current.Status.Phase == sandboxv1alpha1.WarmMappingPhaseReady || !current.DeletionTimestamp.IsZero() || current.Status.Phase == sandboxv1alpha1.WarmMappingPhaseFailed || current.Status.OperationID != "" && warmNeedsCleanup(current) {
		deadline = time.Now().Add(warmRevalidationTimeout)
	} else if !a.clock().Before(deadline) {
		return w.failMapping(ctx, current, context.DeadlineExceeded, current.Status.OperationID != "")
	}
	// Status reporting must survive this operation's deadline while retaining
	// the reconciler's cancellation. It never carries runtime write authority.
	statusCtx := ctx
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	ctx, release, err := acquireWarmMappingLock(ctx, a.scratchDir(), string(current.UID))
	if err != nil {
		return err
	}
	defer release()
	current, err = w.currentMapping(ctx, current)
	if err != nil {
		return err
	}
	if current.Status.OperationID == "" {
		if !current.DeletionTimestamp.IsZero() {
			return w.finalizeUnclaimedMapping(ctx, current)
		}
		current, err = w.claimOperation(ctx, current)
		if err != nil {
			return err
		}
	}
	owner, err := w.recordedOwner(current)
	if err != nil {
		return err
	}
	journal := WarmJournal{RootDir: filepath.Join(a.scratchDir(), ".warm-journals")}
	runtime := w.Runtime
	if runtime == nil {
		runtime = &ContainerdWarmRuntime{Importer: a.OCIImporter}
	}
	record, err := journal.Load(ctx, owner.Identity)
	if os.IsNotExist(err) {
		record, err = w.recoverMissingWarmJournal(ctx, current, journal, owner, runtime)
	} else if err == nil && record.CompletionRecovery && !record.MutationsFinished {
		record, err = w.finishWarmReconstruction(ctx, current, journal, record, runtime, false)
	}
	if err != nil {
		// Missing records require independent final-commit proof. Corrupt and
		// historical unmarked records cannot be reconstructed from API alone.
		return w.failMapping(statusCtx, current, err, true)
	}
	if !reflect.DeepEqual(record.Owner, owner) {
		// Older no-effects intents retained subsecond start times that the API
		// discarded. Only cleanup may account for that exact precision loss;
		// never rewrite the audit record or authorize import under it.
		if record.PreparationOnly && (current.Status.Phase == sandboxv1alpha1.WarmMappingPhaseFailed || warmNeedsCleanup(current)) {
			legacyOwner := record.Owner
			legacyOwner.StartedAt = legacyOwner.StartedAt.UTC().Truncate(time.Second)
			if reflect.DeepEqual(legacyOwner, owner) {
				return w.cleanupMapping(ctx, statusCtx, current, journal, record, runtime)
			}
		}
		return w.failMapping(statusCtx, current, errors.New("warm journal differs from the configured runtime or persisted mapping"), true)
	}
	if record.MutationsStarted && !record.MutationsFinished {
		if err := runtime.RecoverCompletion(ctx, record); err != nil {
			return w.failMapping(statusCtx, current, errors.Join(errWarmUncertain, err), true)
		}
		latest, err := w.currentMapping(ctx, current)
		if err != nil || !sameWarmOperation(latest, current) || !slices.Contains(latest.Finalizers, snapshotuse.WarmConsumerFinalizer) {
			return errors.Join(err, errors.New("warm recovery lost its persisted consumer fence"))
		}
		record.MutationsFinished = true
		if err := journal.Save(ctx, record); err != nil {
			return w.failMapping(statusCtx, current, err, true)
		}
	}
	if record.CleanupStarted || current.Status.Phase == sandboxv1alpha1.WarmMappingPhaseFailed || warmNeedsCleanup(current) {
		return w.cleanupMapping(ctx, statusCtx, current, journal, record, runtime)
	}
	if !record.MutationsStarted {
		finish := beginWarmStage(ctx, owner, "publication_initial")
		publication, err := w.verifyPublication(withWarmPublicationDiagnostics(ctx, owner, "initial"), owner)
		finish(err)
		if err != nil {
			return w.failMapping(statusCtx, current, err, false)
		}
		if err := w.checkWarmSpace(ctx, a.scratchDir(), owner.Binding.ArtifactSizeBytes, publication.SizeBytes); err != nil {
			return w.failMapping(statusCtx, current, err, false)
		}
		if record.PreparationOnly {
			record.Content, record.PreparationOnly = publication.Content, false
			record.CompletionFenceVersion = 1
			if err := journal.Save(ctx, record); err != nil {
				return w.failMapping(statusCtx, current, err, false)
			}
		} else if !reflect.DeepEqual(publication.Content, record.Content) {
			return w.failMapping(statusCtx, current, errors.New("warm publication content changed after intent"), false)
		}
		if _, err := w.fenceActiveMapping(ctx, current, true); err != nil {
			return w.failMapping(statusCtx, current, err, false)
		}
		if _, err := w.readSource(ctx, owner); err != nil {
			return w.failMapping(statusCtx, current, err, false)
		}
		record.MutationsStarted = true
		if err := journal.Save(ctx, record); err != nil {
			return w.failMapping(statusCtx, current, err, false)
		}
		finish = beginWarmStage(ctx, owner, "runtime_prepare")
		err = runtime.Prepare(ctx, record, publication.LayoutDir)
		finish(err)
		if err != nil {
			return w.failMapping(statusCtx, current, err, true)
		}
		// Only a positive Prepare return proves all submitted mutations ended.
		record.MutationsFinished = true
		if err := journal.Save(ctx, record); err != nil {
			return w.failMapping(statusCtx, current, err, true)
		}
	}
	retained := current.Status.Phase == sandboxv1alpha1.WarmMappingPhaseReady
	verificationCtx, release := ctx, func() {}
	if retained {
		verificationCtx, release, err = w.beginRetainedRead(ctx, owner)
		if err != nil {
			return err
		}
	}
	// These gates only read sealed publication and runtime evidence. Failure
	// cancels the peer and joins both readers before status or cleanup can proceed.
	err = runWarmPublicationChecks(verificationCtx,
		func(ctx context.Context) error {
			finish := beginWarmStage(ctx, owner, "publication_revalidate")
			publication, err := w.verifyPublicationMode(withWarmPublicationDiagnostics(ctx, owner, "revalidate"), owner, !retained)
			if err == nil && !reflect.DeepEqual(publication.Content, record.Content) {
				err = errors.New("warm runtime receipt differs from the sealed source content inventory")
			}
			finish(err)
			return err
		},
		func(ctx context.Context) error {
			finish := beginWarmStage(ctx, owner, "runtime_verify")
			err := runtime.Verify(ctx, record)
			finish(err)
			return err
		})
	yielded := errors.Is(context.Cause(verificationCtx), errWarmRetainedYield)
	release()
	if yielded {
		// A yield can be the child's first cause even when shutdown or the
		// operation deadline arrives while its readers are still joining.
		if err := ctx.Err(); err != nil {
			return err
		}
		log.FromContext(ctx).Info("warm retained verification yielded", "mappingUID", owner.Identity.CRUID, "operationID", owner.Identity.OperationID, "boundary", "readers_joined")
		return errWarmRetainedYield
	}
	if err != nil {
		return w.failMapping(statusCtx, current, err, true)
	}
	// The check group's context is canceled even on success. Keep the original
	// operation context for authoritative final fences and the Ready CAS.
	finish := beginWarmStage(ctx, owner, "source_final_fence")
	_, err = w.readSourceMode(ctx, owner, !retained)
	finish(err)
	if err != nil {
		return w.failMapping(statusCtx, current, err, true)
	}
	finish = beginWarmStage(ctx, owner, "mapping_final_fence")
	current, err = w.fenceActiveMapping(ctx, current, !retained)
	finish(err)
	if err != nil {
		return err
	}
	previous := current.Status.DeepCopy()
	current.Status.Phase = sandboxv1alpha1.WarmMappingPhaseReady
	current.Status.ObservedGeneration = current.Generation
	current.Status.AgentPodUID = a.AgentPodUID
	current.Status.ImageRef, current.Status.LeaseID = owner.ImageRef, owner.LeaseID
	current.Status.SizeBytes = 0
	for _, descriptor := range record.Content {
		current.Status.SizeBytes += descriptor.SizeBytes
	}
	current.Status.ErrorCode, current.Status.ErrorMessage, current.Status.CleanupPending = "", "", false
	if current.Status.CompletionTime == nil {
		completed := metav1.NewTime(a.clock().UTC())
		current.Status.CompletionTime = &completed
	}
	if reflect.DeepEqual(*previous, current.Status) {
		return nil
	}
	finish = beginWarmStage(ctx, owner, "ready_status_update")
	err = a.Client.Status().Update(ctx, current)
	finish(err)
	return err
}

func (w *WarmAgent) currentMapping(ctx context.Context, expected *sandboxv1alpha1.WarmMapping) (*sandboxv1alpha1.WarmMapping, error) {
	current := &sandboxv1alpha1.WarmMapping{}
	if err := w.Checkpoint.APIReader.Get(ctx, client.ObjectKeyFromObject(expected), current); err != nil {
		return nil, err
	}
	if current.UID != expected.UID || current.ResourceVersion == "" || current.Namespace != expected.Namespace || current.Name != expected.Name {
		return nil, errors.New("warm mapping was replaced or lost authoritative identity")
	}
	return current, nil
}

func sameWarmOperation(current, expected *sandboxv1alpha1.WarmMapping) bool {
	return current.Status.OperationID == expected.Status.OperationID && current.Status.OperationGeneration == expected.Status.OperationGeneration &&
		current.Status.AgentPodUID == expected.Status.AgentPodUID && current.Status.NodeName == expected.Status.NodeName && reflect.DeepEqual(current.Status.Binding, expected.Status.Binding) &&
		reflect.DeepEqual(current.Status.StartTime, expected.Status.StartTime) && reflect.DeepEqual(current.Status.Deadline, expected.Status.Deadline)
}

func (w *WarmAgent) fenceActiveMapping(ctx context.Context, expected *sandboxv1alpha1.WarmMapping, enforceDeadline bool) (*sandboxv1alpha1.WarmMapping, error) {
	current, err := w.currentMapping(ctx, expected)
	if err != nil {
		return nil, err
	}
	if !sameWarmOperation(current, expected) || warmNeedsCleanup(current) || current.Status.Phase == sandboxv1alpha1.WarmMappingPhaseFailed ||
		!slices.Contains(current.Finalizers, snapshotuse.WarmConsumerFinalizer) || current.Status.CleanupPending {
		return nil, errors.New("warm mapping changed or lost its active consumer fence")
	}
	if enforceDeadline && current.Status.Deadline == nil {
		return nil, errors.New("warm operation absolute deadline expired")
	}
	if enforceDeadline && !w.Checkpoint.clock().Before(current.Status.Deadline.Time) {
		return nil, fmt.Errorf("warm operation absolute deadline expired: %w", context.DeadlineExceeded)
	}
	return current, nil
}

func warmNeedsCleanup(m *sandboxv1alpha1.WarmMapping) bool {
	b := m.Status.Binding
	return !m.DeletionTimestamp.IsZero() || b == nil || m.Generation != m.Status.OperationGeneration || m.Spec.SnapshotName != b.SnapshotName || m.Spec.NodeName != m.Status.NodeName
}

func (w *WarmAgent) recordedOwner(m *sandboxv1alpha1.WarmMapping) (WarmOwner, error) {
	a := w.Checkpoint
	if m.Status.Binding == nil || m.Status.Deadline == nil || m.CreationTimestamp.IsZero() || !m.Status.Deadline.Time.Equal(m.CreationTimestamp.Add(warmTimeout)) ||
		a.OCIImporter == nil || a.RestoreLeaseEvidence == nil || a.RestoreLeaseEvidence.Runtime == nil {
		return WarmOwner{}, errors.New("warm operation has incomplete binding, absolute deadline or runtime configuration")
	}
	copy := m.DeepCopy()
	copy.DeletionTimestamp = nil
	copy.Generation = m.Status.OperationGeneration
	copy.Spec.SnapshotName, copy.Spec.NodeName = m.Status.Binding.SnapshotName, m.Status.NodeName
	address := strings.TrimPrefix(strings.TrimSpace(a.OCIImporter.Address), "unix://")
	if address == "" {
		address = DefaultContainerdSocket
	}
	lease := a.RestoreLeaseEvidence.Runtime
	leaseAddress := strings.TrimPrefix(strings.TrimSpace(lease.Address), "unix://")
	if leaseAddress == "" {
		leaseAddress = DefaultContainerdSocket
	}
	if address != leaseAddress || a.OCIImporter.Namespace != lease.Namespace {
		return WarmOwner{}, errors.New("warm import and source lease runtime configuration differs")
	}
	return warmOwnerFromMapping(copy, a.NodeName, a.scratchDir(), PublicationRuntime{Address: address, Namespace: a.OCIImporter.Namespace, Snapshotter: lease.Snapshotter})
}

func (w *WarmAgent) failMapping(ctx context.Context, expected *sandboxv1alpha1.WarmMapping, cause error, pending bool) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	current, err := w.currentMapping(ctx, expected)
	if err != nil {
		return errors.Join(cause, err)
	}
	if !sameWarmOperation(current, expected) || current.Generation != expected.Generation ||
		!reflect.DeepEqual(current.Spec, expected.Spec) || current.Status.Phase != expected.Status.Phase || !w.ownsMapping(current) {
		return errors.Join(cause, errors.New("warm failure belongs to a replaced operation"))
	}
	current.Status.Phase = sandboxv1alpha1.WarmMappingPhaseFailed
	current.Status.ErrorCode = "WARM_FAILED"
	// Error details can include command/file data. Persist only a fixed public
	// message; return the actual error to the agent's diagnostic boundary.
	current.Status.ErrorMessage = "Snapshot preparation failed; node ownership evidence requires verification."
	switch {
	case errors.Is(cause, errWarmUncertain):
		current.Status.ErrorCode = "WARM_OPERATION_UNCERTAIN"
	case errors.Is(cause, context.DeadlineExceeded) || status.Code(cause) == codes.DeadlineExceeded:
		current.Status.ErrorCode = "WARM_TIMEOUT"
		current.Status.ErrorMessage = "Snapshot preparation exceeded its absolute deadline."
	case errors.Is(cause, errWarmDiskSpace):
		current.Status.ErrorMessage = "Snapshot preparation failed: checkpoint disk space is insufficient or unavailable."
	}
	current.Status.CleanupPending = pending
	return errors.Join(cause, w.Checkpoint.Client.Status().Update(ctx, current))
}

func (w *WarmAgent) cleanupMapping(ctx, statusCtx context.Context, current *sandboxv1alpha1.WarmMapping, journal WarmJournal, record WarmRecord, runtime *ContainerdWarmRuntime) error {
	if record.MutationsStarted && !record.MutationsFinished {
		return w.failMapping(statusCtx, current, errWarmUncertain, true)
	}
	if record.MutationsStarted && !record.CleanupComplete {
		if !record.CleanupStarted {
			record.CleanupStarted = true
			if err := journal.Save(ctx, record); err != nil {
				return w.failMapping(statusCtx, current, err, true)
			}
		}
		latest, err := w.currentMapping(ctx, current)
		if err != nil || !sameWarmOperation(latest, current) || !slices.Contains(latest.Finalizers, snapshotuse.WarmConsumerFinalizer) {
			return errors.Join(err, errors.New("warm cleanup lost its persisted consumer fence"))
		}
		if err := runtime.Cleanup(ctx, record); err != nil {
			return w.failMapping(statusCtx, current, err, true)
		}
		record.CleanupComplete = true
		if err := journal.Save(ctx, record); err != nil {
			return w.failMapping(statusCtx, current, err, true)
		}
	}
	latest, err := w.currentMapping(ctx, current)
	if err != nil {
		return err
	}
	if !sameWarmOperation(latest, current) || !slices.Contains(latest.Finalizers, snapshotuse.WarmConsumerFinalizer) {
		return errors.New("warm cleanup acknowledgment belongs to a replaced operation")
	}
	if !latest.DeletionTimestamp.IsZero() {
		latest.Finalizers = slices.DeleteFunc(latest.Finalizers, func(s string) bool { return s == snapshotuse.WarmConsumerFinalizer })
		return w.Checkpoint.Client.Update(ctx, latest)
	}
	previous := latest.Status.DeepCopy()
	if warmNeedsCleanup(latest) {
		latest.Status = sandboxv1alpha1.WarmMappingStatus{Phase: sandboxv1alpha1.WarmMappingPhasePending}
	} else {
		latest.Status.Phase = sandboxv1alpha1.WarmMappingPhaseFailed
		latest.Status.ImageRef, latest.Status.LeaseID = "", ""
		latest.Status.SizeBytes, latest.Status.CleanupPending = 0, false
	}
	if reflect.DeepEqual(*previous, latest.Status) {
		return nil
	}
	return w.Checkpoint.Client.Status().Update(ctx, latest)
}

func (w *WarmAgent) finalizeUnclaimedMapping(ctx context.Context, m *sandboxv1alpha1.WarmMapping) error {
	status := m.Status
	if status.Phase == sandboxv1alpha1.WarmMappingPhasePending {
		status.Phase = ""
	}
	if !reflect.DeepEqual(status, sandboxv1alpha1.WarmMappingStatus{}) {
		return errors.New("unclaimed warm deletion has ambiguous operation evidence")
	}
	if err := w.verifyUnclaimedWarmJournals(ctx, m); err != nil {
		return err
	}
	if !slices.Contains(m.Finalizers, snapshotuse.WarmConsumerFinalizer) {
		return nil
	}
	m.Finalizers = slices.DeleteFunc(m.Finalizers, func(s string) bool { return s == snapshotuse.WarmConsumerFinalizer })
	return w.Checkpoint.Client.Update(ctx, m)
}

// Retained verification can hash multi-GiB publications. Bound each invocation
// without treating the original import deadline as an expiry of a valid lease.
// Lock acquisition has its own shorter bound in acquireWarmMappingLock.
const warmRevalidationTimeout = warmTimeout
