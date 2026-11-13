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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// VM snapshot Mock chain contract tests (OSEP-0015 Phase 1 Task 6).
//
// These tests pin the control-plane-only Mock chain against the fake client:
//
//   - SandboxSnapshot CRs accepted for VMSnapshot flow through the public
//     state mapping Pending/Committing -> "Creating" semantics, then settle
//     in Succeed or Failed with the VM snapshot status fields the server
//     translates into artifact/runtimeFingerprint/errorCode.
//   - BatchSandboxes carrying the restore marker reach Succeed (Ready) or
//     Failed through the MockRestoreExecutor, never via containerd/Kata.
//   - The same snapshot template can back multiple independent restores.
//
// The real VM checkpoint execution (containerd, Kata, Firecracker, S3) is
// intentionally NOT exercised; nothing here may emulate it.

// ---------- VM snapshot CR: Creating -> Succeed/Failed ----------

func vmSnapshotCR(name string) *sandboxv1alpha1.SandboxSnapshot {
	return &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName:      "source-sbx",
			Policy:           sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot},
			RuntimeClassName: "kata-firecracker",
		},
	}
}

// TestVMSnapshotCR_PublicCreatingSemantics pins the CR phases that the server
// maps to the public "Creating" state (Pending/Committing) plus the terminal
// phases, and the agent-written VM status fields carried on Succeed/Failed.
func TestVMSnapshotCR_PublicCreatingSemantics(t *testing.T) {
	r := newTestSnapshotReconciler(vmSnapshotCR("osb-snap-vm-creating"))

	// A freshly accepted CR has no phase yet: ackGeneration stamps Pending,
	// the phase the server maps to the public "Creating" state.
	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "osb-snap-vm-creating", Namespace: "default"}, snapshot))
	require.NoError(t, r.ackGeneration(context.Background(), snapshot))

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "osb-snap-vm-creating", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhasePending, updated.Status.Phase,
		"a freshly accepted VM snapshot CR must read as Creating (Pending) before capture starts")

	// The agent-driven VM fields survive a status write: these are the fields
	// the server surfaces as artifact / runtimeFingerprint / errorCode.
	updated.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseCommitting
	updated.Status.ArtifactURI = "s3://opensandbox-vm-snapshots/snap-vm-001"
	updated.Status.ArtifactSizeBytes = 4096
	updated.Status.ArchiveSha256 = "sha256:abc123"
	updated.Status.RuntimeFingerprint = &sandboxv1alpha1.RuntimeFingerprint{
		RuntimeClassName: "kata-firecracker",
		KataCommit:       "approved-bom-1",
	}
	updated.Status.Resources = &sandboxv1alpha1.ResourceSpec{CPU: 2000, Memory: 4096}
	require.NoError(t, r.Status().Update(context.Background(), updated))

	persisted := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "osb-snap-vm-creating", Namespace: "default"}, persisted))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, persisted.Status.Phase,
		"Committing is the in-flight capture phase, also mapped to public Creating")
	assert.Equal(t, "s3://opensandbox-vm-snapshots/snap-vm-001", persisted.Status.ArtifactURI)
	assert.NotNil(t, persisted.Status.RuntimeFingerprint)
	assert.Equal(t, "kata-firecracker", persisted.Status.RuntimeFingerprint.RuntimeClassName)
	assert.NotNil(t, persisted.Status.Resources)
}

func TestVMSnapshotCR_SucceedCarriesArtifactMetadata(t *testing.T) {
	snapshot := vmSnapshotCR("osb-snap-vm-succeed")
	snapshot.Status = sandboxv1alpha1.SandboxSnapshotStatus{
		Phase:             sandboxv1alpha1.SandboxSnapshotPhaseSucceed,
		ArtifactURI:       "s3://opensandbox-vm-snapshots/snap-vm-002",
		ArtifactSizeBytes: 8192,
		ArchiveSha256:     "sha256:def456",
		RuntimeFingerprint: &sandboxv1alpha1.RuntimeFingerprint{
			RuntimeClassName: "kata-firecracker",
			KataCommit:       "approved-bom-1",
		},
	}
	r := newTestSnapshotReconciler(snapshot)

	persisted := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "osb-snap-vm-succeed", Namespace: "default"}, persisted))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, persisted.Status.Phase)
	assert.Equal(t, "s3://opensandbox-vm-snapshots/snap-vm-002", persisted.Status.ArtifactURI)
	assert.Equal(t, int64(8192), persisted.Status.ArtifactSizeBytes)
	assert.Equal(t, "sha256:def456", persisted.Status.ArchiveSha256)
}

func TestVMSnapshotCR_FailedCarriesStableErrorCode(t *testing.T) {
	snapshot := vmSnapshotCR("osb-snap-vm-failed")
	snapshot.Status = sandboxv1alpha1.SandboxSnapshotStatus{
		Phase:     sandboxv1alpha1.SandboxSnapshotPhaseFailed,
		ErrorCode: "CHECKPOINT_TIMEOUT",
	}
	r := newTestSnapshotReconciler(snapshot)

	// The reconciler's Failed transition must surface the stable error code
	// on the Failed condition, mirroring what the public API reports.
	require.NoError(t, r.updateSnapshotStatus(context.Background(), snapshot,
		sandboxv1alpha1.SandboxSnapshotPhaseFailed, "CHECKPOINT_TIMEOUT", "checkpoint timed out after 15m"))

	persisted := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "osb-snap-vm-failed", Namespace: "default"}, persisted))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, persisted.Status.Phase)
	assert.Equal(t, "CHECKPOINT_TIMEOUT", persisted.Status.ErrorCode)
	for _, cond := range persisted.Status.Conditions {
		if cond.Type == sandboxv1alpha1.SandboxSnapshotConditionFailed {
			assert.Equal(t, "CHECKPOINT_TIMEOUT", cond.Reason)
		}
	}
}

// TestVMSnapshotCR_RootfsPolicyStaysOnSyncPath guards the split: a Rootfs CR
// keeps the commit-job pipeline; the VM fields must not be required on it.
func TestVMSnapshotCR_RootfsPolicyStaysOnSyncPath(t *testing.T) {
	snapshot := vmSnapshotCR("osb-snap-rootfs")
	snapshot.Spec.Policy = sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeRootfs}
	r := newTestSnapshotReconciler(snapshot)

	// No registry configured: Rootfs CRs fail fast with the legacy reason,
	// unchanged from the pre-VM behavior.
	_, err := r.handlePending(context.Background(), snapshot)
	require.NoError(t, err)

	updated := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "osb-snap-rootfs", Namespace: "default"}, updated))
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	assert.Empty(t, updated.Status.ArtifactURI, "Rootfs snapshots must not require a VM artifact URI")
}

// ---------- restore marker -> Mock Ready/Failed (fake client chain) ----------

func TestVMRestoreChain_MockReadyAndFailed(t *testing.T) {
	snapshot := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, func(s *sandboxv1alpha1.SandboxSnapshot) {
		s.Spec.Policy = sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot}
	})

	// Ready: Mock executor drives the marker to Succeed.
	ready := restoreTestBatchSandbox("restore-ready", "snap-vm-001")
	rReady := newTestReconciler(ready, snapshot)
	rReady.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)
	dispatchRestoreForTest(t, rReady, ready)
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed,
		getBatchSandboxForRestore(t, rReady, "restore-ready").Status.Phase)

	// Failed: Mock executor drives the marker to Failed with a stable reason.
	failed := restoreTestBatchSandbox("restore-failed", "snap-vm-001")
	rFailed := newTestReconciler(failed, snapshot.DeepCopy())
	rFailed.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeFail)
	dispatchRestoreForTest(t, rFailed, failed)
	updated := getBatchSandboxForRestore(t, rFailed, "restore-failed")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	requireCondTrue(t, updated, sandboxv1alpha1.BatchSandboxConditionPodFailed)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.BatchSandboxConditionPodFailed && cond.Status == sandboxv1alpha1.ConditionTrue {
			assert.Equal(t, ReasonRestoreFailed, cond.Reason)
		}
	}
}

// TestVMRestoreChain_MultipleIndependentRestoresOfSameTemplate pins that one
// template backs many concurrent restores: each restore gets its own
// BatchSandbox with its own name, marker, and terminal state; restoring one
// never disturbs the other.
func TestVMRestoreChain_MultipleIndependentRestoresOfSameTemplate(t *testing.T) {
	template := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-multi"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil)

	first := restoreTestBatchSandbox("restore-a", "snap-vm-multi")
	first.UID = "restore-uid-a"
	second := restoreTestBatchSandbox("restore-b", "snap-vm-multi")
	second.UID = "restore-uid-b"
	r := newTestReconciler(first, second, template)
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	dispatchRestoreForTest(t, r, first)
	dispatchRestoreForTest(t, r, second)

	a := getBatchSandboxForRestore(t, r, "restore-a")
	b := getBatchSandboxForRestore(t, r, "restore-b")
	assert.NotEqual(t, a.UID, b.UID, "restores of one template must stay independent resources")
	assert.Equal(t, a.Spec.RestoreFromSnapshot, b.Spec.RestoreFromSnapshot,
		"both restores point at the same template marker")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, a.Status.Phase)
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, b.Status.Phase)
}

// TestVMRestoreChain_MockRestoreCreatesNoWorkloadJobs pins the Phase 1
// boundary: the Mock restore must not dispatch any commit/commit-adjacent
// Jobs; real restore execution lands in a later phase.
func TestVMRestoreChain_MockRestoreCreatesNoWorkloadJobs(t *testing.T) {
	snapshot := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil)
	bs := restoreTestBatchSandbox("restore-no-jobs", "snap-vm-001")
	r := newTestReconciler(bs, snapshot)
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	dispatchRestoreForTest(t, r, bs)

	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(context.Background(), jobs))
	assert.Empty(t, jobs.Items, "Mock restore must not create Jobs; real RestoreTask lands in a later phase")
}
