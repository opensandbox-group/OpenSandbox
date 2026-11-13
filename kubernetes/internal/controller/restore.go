// Copyright 2026 Alibaba Group Holding Ltd.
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

package controller

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// Stable failure reasons surfaced on BatchSandbox conditions (OSEP-0015 §13).
const (
	// ReasonRuntimeIncompatible marks restore rejections caused by runtime
	// fingerprint or frozen-resource mismatches; they are not retried.
	ReasonRuntimeIncompatible = "RUNTIME_INCOMPATIBLE"
	// ReasonSnapshotNotReady marks restores waiting on an in-flight snapshot.
	ReasonSnapshotNotReady = "SNAPSHOT_NOT_READY"
	// ReasonSnapshotNotFound marks restores referencing a missing snapshot.
	ReasonSnapshotNotFound = "SNAPSHOT_NOT_FOUND"
	// ReasonRestoreFailed marks restore executions that failed; retryable.
	ReasonRestoreFailed = "RESTORE_FAILED"
	// ReasonRestoreTimeout marks restores that exceeded their deadline; retryable.
	ReasonRestoreTimeout = "RESTORE_TIMEOUT"
)

// RestoreOutcome is the terminal result of one Mock restore execution.
type RestoreOutcome string

const (
	RestoreOutcomeSucceed RestoreOutcome = "Succeed"
	RestoreOutcomeFail    RestoreOutcome = "Fail"
	RestoreOutcomeTimeout RestoreOutcome = "Timeout"
)

// RestoreExecutor drives one restore attempt to a terminal outcome.
//
// Phase 1 ships only the Mock implementation below. The real executor —
// containerd checkpoint import, Kata/Firecracker RestoreTask, S3/GCS archive
// download, execd health check, and WarmMapping-based affinity — lands in a
// later phase behind this same seam; nothing in this file may emulate it.
type RestoreExecutor interface {
	// Execute advances the restore for the given BatchSandbox one step and
	// reports the resulting phase and failure reason. It must be idempotent:
	// a restore already in a terminal state is reported without side effects.
	Execute(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (phase sandboxv1alpha1.BatchSandboxPhase, reason string, err error)
}

// MockRestoreExecutor is the injectable state-machine skeleton.
type MockRestoreExecutor struct {
	Outcome RestoreOutcome
	// Timeout bounds a restore attempt; exceeded attempts fail with
	// ReasonRestoreTimeout. Defaults to 15 minutes (OSEP-0015 §14).
	Timeout time.Duration
	// Attempts counts how many restores this executor has claimed.
	Attempts int
}

// NewMockRestoreExecutor builds a Mock executor with the default timeout.
func NewMockRestoreExecutor(outcome RestoreOutcome) *MockRestoreExecutor {
	return &MockRestoreExecutor{
		Outcome: outcome,
		Timeout: 15 * time.Minute,
	}
}

// Execute implements RestoreExecutor. It never touches containerd, Kata, or
// Firecracker: it derives the terminal phase purely from the configured
// outcome and the elapsed time since the BatchSandbox was created.
func (m *MockRestoreExecutor) Execute(_ context.Context, bs *sandboxv1alpha1.BatchSandbox) (sandboxv1alpha1.BatchSandboxPhase, string, error) {
	m.Attempts++
	switch m.Outcome {
	case RestoreOutcomeSucceed:
		return sandboxv1alpha1.BatchSandboxPhaseSucceed, "", nil
	case RestoreOutcomeTimeout:
		if time.Since(bs.CreationTimestamp.Time) >= m.Timeout {
			return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreTimeout, nil
		}
		// Deadline not yet reached: keep Pending and requeue until it is.
		return sandboxv1alpha1.BatchSandboxPhasePending, "", nil
	default: // RestoreOutcomeFail
		return sandboxv1alpha1.BatchSandboxPhaseFailed, ReasonRestoreFailed, nil
	}
}

// dispatchRestore routes BatchSandboxes carrying spec.restoreFromSnapshot to
// the restore branch before any other reconciliation. It mirrors
// dispatchPauseResume: returns (result, handled, err); handled=true means the
// caller must return immediately.
func (r *BatchSandboxReconciler) dispatchRestore(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) (ctrl.Result, bool, error) {
	if bs.Spec.RestoreFromSnapshot == "" {
		return ctrl.Result{}, false, nil
	}
	log := logf.FromContext(ctx)
	log.Info("Dispatch: restore marker present", "restoreFromSnapshot", bs.Spec.RestoreFromSnapshot)

	if err := r.reconcileRestore(ctx, bs); err != nil {
		return ctrl.Result{}, true, err
	}

	// Terminal phases stop requeueing; in-flight ones poll.
	switch bs.Status.Phase {
	case sandboxv1alpha1.BatchSandboxPhaseSucceed, sandboxv1alpha1.BatchSandboxPhaseFailed:
		return ctrl.Result{}, true, nil
	default:
		return ctrl.Result{RequeueAfter: time.Second}, true, nil
	}
}

// reconcileRestore validates the referenced SandboxSnapshot against the
// restore contract, then drives the restore executor to advance the
// BatchSandbox.
//
// Both terminal phases short-circuit: a Succeed restore is complete, and a
// Failed restore stays failed until an explicit retry clears the phase (the
// server retry bridge). Without the Failed guard every watch event would
// re-execute the executor and rewrite status, hot-looping the reconcile.
func (r *BatchSandboxReconciler) reconcileRestore(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox) error {
	// Terminal phases are observed as-is; no executor run, no status write.
	switch bs.Status.Phase {
	case sandboxv1alpha1.BatchSandboxPhaseSucceed, sandboxv1alpha1.BatchSandboxPhaseFailed:
		return nil
	}

	log := logf.FromContext(ctx)

	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	snapshotName := bs.Spec.RestoreFromSnapshot
	err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: snapshotName}, snapshot)
	switch {
	case errors.IsNotFound(err):
		log.Info("Restore references a missing SandboxSnapshot", "snapshot", snapshotName)
		return r.failRestore(ctx, bs, ReasonSnapshotNotFound, "SandboxSnapshot "+snapshotName+" not found")
	case err != nil:
		return err
	case snapshot.DeletionTimestamp != nil:
		return r.failRestore(ctx, bs, ReasonSnapshotNotFound, "SandboxSnapshot "+snapshotName+" is being deleted")
	case snapshot.Status.Phase == sandboxv1alpha1.SandboxSnapshotPhaseFailed:
		reason := snapshot.Status.ErrorCode
		if reason == "" {
			reason = ReasonSnapshotNotReady
		}
		return r.failRestore(ctx, bs, reason, "SandboxSnapshot "+snapshotName+" failed")
	case snapshot.Status.Phase != sandboxv1alpha1.SandboxSnapshotPhaseSucceed:
		// Pending/Committing: keep the sandbox Pending and wait.
		if bs.Status.Phase != sandboxv1alpha1.BatchSandboxPhasePending {
			return r.updateRestoreStatus(ctx, bs, sandboxv1alpha1.BatchSandboxPhasePending, "")
		}
		return nil
	}

	if mismatch := restoreFingerprintMismatch(bs, snapshot); mismatch != "" {
		return r.failRestore(ctx, bs, ReasonRuntimeIncompatible, mismatch)
	}

	executor := r.RestoreExecutor
	if executor == nil {
		executor = r.defaultRestoreExecutor()
	}
	phase, reason, err := executor.Execute(ctx, bs)
	if err != nil {
		return err
	}
	switch phase {
	case sandboxv1alpha1.BatchSandboxPhaseFailed:
		return r.failRestore(ctx, bs, reason, "restore execution failed")
	case sandboxv1alpha1.BatchSandboxPhaseSucceed:
		return r.updateRestoreStatus(ctx, bs, sandboxv1alpha1.BatchSandboxPhaseSucceed, "")
	default:
		if bs.Status.Phase != sandboxv1alpha1.BatchSandboxPhasePending {
			return r.updateRestoreStatus(ctx, bs, sandboxv1alpha1.BatchSandboxPhasePending, "")
		}
		return nil
	}
}

// defaultRestoreExecutor is the Phase 1 default: a Mock executor that keeps
// restores Pending. Real deployments inject the runtime-backed executor.
func (r *BatchSandboxReconciler) defaultRestoreExecutor() RestoreExecutor {
	if r.DefaultRestoreExecutor != nil {
		return r.DefaultRestoreExecutor
	}
	return &MockRestoreExecutor{Outcome: RestoreOutcomeTimeout, Timeout: 15 * time.Minute}
}

// restoreFingerprintMismatch returns a non-empty message when the restore
// target's pinned runtime cannot satisfy the snapshot's frozen fingerprint.
// The runtimeClassName check is the Alpha seam: full field-for-field
// fingerprint equality against node-reported fingerprints lands with the
// agent heartbeat integration (OSEP-0015 §10).
func restoreFingerprintMismatch(bs *sandboxv1alpha1.BatchSandbox, snapshot *sandboxv1alpha1.SandboxSnapshot) string {
	if snapshot.Status.RuntimeFingerprint == nil || snapshot.Status.RuntimeFingerprint.RuntimeClassName == "" {
		return ""
	}
	expected := snapshot.Status.RuntimeFingerprint.RuntimeClassName
	if bs.Spec.Template != nil && bs.Spec.Template.Spec.RuntimeClassName != nil {
		if *bs.Spec.Template.Spec.RuntimeClassName != expected {
			return "restore target runtimeClassName " + *bs.Spec.Template.Spec.RuntimeClassName +
				" does not match snapshot runtimeClassName " + expected
		}
	}
	return ""
}

// failRestore records a terminal restore failure. It does not block deletion:
// the caller may still delete the BatchSandbox to clean up, and a retry clears
// the phase so the next reconcile re-arms the restore.
func (r *BatchSandboxReconciler) failRestore(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, reason, message string) error {
	if err := r.updateRestoreStatus(ctx, bs, sandboxv1alpha1.BatchSandboxPhaseFailed, reason); err != nil {
		return err
	}
	return r.setCondition(ctx, bs, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionTrue, reason, message)
}

// updateRestoreStatus persists the restore-owned phase transition.
func (r *BatchSandboxReconciler) updateRestoreStatus(ctx context.Context, bs *sandboxv1alpha1.BatchSandbox, phase sandboxv1alpha1.BatchSandboxPhase, reason string) error {
	var latest *sandboxv1alpha1.BatchSandbox
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest = &sandboxv1alpha1.BatchSandbox{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: bs.Namespace, Name: bs.Name}, latest); err != nil {
			return err
		}
		latest.Status.Phase = phase
		applyBatchSandboxPhaseConditions(&latest.Status)
		return r.Status().Update(ctx, latest)
	}); err != nil {
		return err
	}
	r.StatusRVExpectation.Expect(latest)
	bs.Status.Phase = phase
	applyBatchSandboxPhaseConditions(&bs.Status)
	return nil
}
