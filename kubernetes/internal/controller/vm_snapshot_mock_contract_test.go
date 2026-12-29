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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// VM snapshot Mock chain contract tests (OSEP-0015 Phase 1 Task 6).
//
// These tests pin the control-plane-only Mock chain against the fake client:
//
//   - SandboxSnapshot CRs accepted for VMSnapshot flow through the public
//     state mapping Pending/Committing -> "Creating" semantics. The
//     controller claims the CR into Committing WITHOUT dispatching a Rootfs
//     commit Job; the §14 committing-timeout backstop settles a silent CR in
//     Failed with the stable CHECKPOINT_TIMEOUT code. Terminal Succeed (and
//     artifact fields) stay agent-written and are only observed.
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

// reconcileSnapshot drives the real Reconcile chain (finalizer, generation
// ack, phase dispatch) so contract tests observe what the controller actually
// does, not what a test seeded.
func reconcileSnapshot(t *testing.T, r *SandboxSnapshotReconciler, name string, rounds int) {
	t.Helper()
	key := types.NamespacedName{Name: name, Namespace: "default"}
	for i := 0; i < rounds; i++ {
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
	}
}

func getSnapshot(t *testing.T, r *SandboxSnapshotReconciler, name string) *sandboxv1alpha1.SandboxSnapshot {
	t.Helper()
	snapshot := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, snapshot))
	return snapshot
}

func listJobs(t *testing.T, r *SandboxSnapshotReconciler) []batchv1.Job {
	t.Helper()
	jobs := &batchv1.JobList{}
	require.NoError(t, r.List(context.Background(), jobs))
	return jobs.Items
}

// TestVMSnapshotCR_ReconcileClaimsIntoCommittingWithoutCommitJob is the I-1
// load-bearing contract: a VMSnapshot CR driven through the REAL Reconcile
// chain (finalizer -> generation ack -> phase dispatch) must never enter the
// Rootfs commit-job pipeline. The controller claims the CR into Committing
// (the public "Creating" state) using control-plane state only: no Job, no
// source-pod resolution, no registry requirement. The checkpoint itself is
// agent territory in a later phase; the controller must not fake it.
func TestVMSnapshotCR_ReconcileClaimsIntoCommittingWithoutCommitJob(t *testing.T) {
	// A running source pod and a configured registry exist on purpose: they
	// make the Rootfs commit-job path fully reachable, so a regression that
	// routes VM CRs into handlePending would create a Job and fail this test.
	bs := &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "source-sbx", Namespace: "default"},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "source-sbx-pod",
			Namespace: "default",
			Labels:    map[string]string{labelBatchSandboxNameKey: bs.Name},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	r := newTestSnapshotReconciler(vmSnapshotCR("osb-snap-vm-claim"), bs, pod)
	r.SnapshotRegistry = "registry.example.com/snapshots"

	reconcileSnapshot(t, r, "osb-snap-vm-claim", 3)

	claimed := getSnapshot(t, r, "osb-snap-vm-claim")
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, claimed.Status.Phase,
		"the controller must claim an accepted VM snapshot CR into Committing (public Creating)")
	assert.Empty(t, claimed.Status.SourcePodName,
		"VM capture is agent-driven; the controller must not resolve the source pod for it")

	jobs := listJobs(t, r)
	assert.Empty(t, jobs, "VMSnapshot reconcile must not dispatch Rootfs commit Jobs; the checkpoint agent lands in a later phase")
}

// TestVMSnapshotCR_CommittingTimeoutBackstop pins the §14 guard: a Committing
// VM CR that goes silent (agent never reports) is settled by the controller
// into Failed with the stable CHECKPOINT_TIMEOUT error code, so the CR can
// never wedge in the public "Creating" state forever.
func TestVMSnapshotCR_CommittingTimeoutBackstop(t *testing.T) {
	snapshot := vmSnapshotCR("osb-snap-vm-timeout")
	snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseCommitting
	snapshot.Status.ObservedGeneration = 1
	snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
	// CreationTimestamp older than the committing timeout window.
	snapshot.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * DefaultVMCommittingTimeout))

	r := newTestSnapshotReconciler(snapshot)

	reconcileSnapshot(t, r, "osb-snap-vm-timeout", 1)

	timedOut := getSnapshot(t, r, "osb-snap-vm-timeout")
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, timedOut.Status.Phase)
	assert.Equal(t, VMErrorCodeCheckpointTimeout, timedOut.Status.ErrorCode,
		"the timeout backstop must surface the stable public error code")
	assert.Empty(t, listJobs(t, r), "the timeout backstop must not dispatch any Job")
}

// TestVMSnapshotCR_CommittingWithinTimeoutStaysCreating pins that a fresh
// Committing CR is left alone: the backstop only fires past the §14 window.
func TestVMSnapshotCR_CommittingWithinTimeoutStaysCreating(t *testing.T) {
	snapshot := vmSnapshotCR("osb-snap-vm-fresh")
	snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseCommitting
	snapshot.Status.ObservedGeneration = 1
	snapshot.Finalizers = []string{sandboxSnapshotFinalizer}

	r := newTestSnapshotReconciler(snapshot)

	reconcileSnapshot(t, r, "osb-snap-vm-fresh", 1)

	stillCreating := getSnapshot(t, r, "osb-snap-vm-fresh")
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseCommitting, stillCreating.Status.Phase)
	assert.Empty(t, stillCreating.Status.ErrorCode)
	assert.Empty(t, listJobs(t, r))
}

// TestVMSnapshotCR_AgentWrittenSucceedFieldsSurviveStatusWrites pins that the
// agent-written VM fields (artifact, fingerprint, resources) survive status
// writes: these are the fields the server surfaces as artifact /
// runtimeFingerprint. The terminal Succeed phase itself is agent-written and
// only observed here (Phase 1 has no real agent).
func TestVMSnapshotCR_AgentWrittenSucceedFieldsSurviveStatusWrites(t *testing.T) {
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
		Resources: &sandboxv1alpha1.ResourceSpec{CPU: 2000, Memory: 4096},
	}
	snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
	r := newTestSnapshotReconciler(snapshot)

	// A Succeed CR is terminal: the reconciler must be a no-op that neither
	// demotes the phase nor clobbers the agent-written fields, and must not
	// dispatch anything.
	reconcileSnapshot(t, r, "osb-snap-vm-succeed", 2)

	persisted := getSnapshot(t, r, "osb-snap-vm-succeed")
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseSucceed, persisted.Status.Phase)
	assert.Equal(t, "s3://opensandbox-vm-snapshots/snap-vm-002", persisted.Status.ArtifactURI)
	assert.Equal(t, int64(8192), persisted.Status.ArtifactSizeBytes)
	assert.Equal(t, "sha256:def456", persisted.Status.ArchiveSha256)
	assert.NotNil(t, persisted.Status.RuntimeFingerprint)
	assert.Equal(t, "kata-firecracker", persisted.Status.RuntimeFingerprint.RuntimeClassName)
	assert.NotNil(t, persisted.Status.Resources)
	assert.Empty(t, listJobs(t, r), "a terminal Succeed VM snapshot must not dispatch Jobs")
}

// TestVMSnapshotCR_FailedConditionMirrorsAgentErrorCode pins that the stable
// error code the agent stamps on status.errorCode is mirrored onto the Failed
// condition reason by the status writer: the server's failure-reason fallback
// (_failure_reason_and_message) reads that condition, so the two must agree.
func TestVMSnapshotCR_FailedConditionMirrorsAgentErrorCode(t *testing.T) {
	snapshot := vmSnapshotCR("osb-snap-vm-failed")
	snapshot.Status = sandboxv1alpha1.SandboxSnapshotStatus{
		Phase:     sandboxv1alpha1.SandboxSnapshotPhaseFailed,
		ErrorCode: "CHECKPOINT_TIMEOUT",
	}
	r := newTestSnapshotReconciler(snapshot)

	require.NoError(t, r.updateSnapshotStatus(context.Background(), snapshot,
		sandboxv1alpha1.SandboxSnapshotPhaseFailed, "CHECKPOINT_TIMEOUT", "checkpoint timed out after 15m"))

	persisted := getSnapshot(t, r, "osb-snap-vm-failed")
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, persisted.Status.Phase)
	assert.Equal(t, "CHECKPOINT_TIMEOUT", persisted.Status.ErrorCode)
	foundFailedCond := false
	for _, cond := range persisted.Status.Conditions {
		if cond.Type == sandboxv1alpha1.SandboxSnapshotConditionFailed && cond.Status == sandboxv1alpha1.ConditionTrue {
			foundFailedCond = true
			assert.Equal(t, "CHECKPOINT_TIMEOUT", cond.Reason)
		}
	}
	assert.True(t, foundFailedCond, "Failed condition=True must be present with the stable code as reason")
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

	updated := getSnapshot(t, r, "osb-snap-rootfs")
	assert.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, updated.Status.Phase)
	assert.Empty(t, updated.Status.ArtifactURI, "Rootfs snapshots must not require a VM artifact URI")

	// The legacy fail-fast reason must survive on the Failed condition; the
	// server surfaces it as the machine-readable reason when no errorCode
	// exists.
	foundFailedCond := false
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.SandboxSnapshotConditionFailed && cond.Status == sandboxv1alpha1.ConditionTrue {
			foundFailedCond = true
			assert.Equal(t, "RegistryNotConfigured", cond.Reason)
		}
	}
	assert.True(t, foundFailedCond, "Rootfs fail-fast must set the legacy RegistryNotConfigured reason")
}

// ---------- restore marker -> Mock Ready/Failed (fake client chain) ----------

func TestVMRestoreChain_MockReadyAndFailed(t *testing.T) {
	// restoreTestSnapshot already stamps the VMSnapshot policy (the only
	// representation the restore chain accepts in Phase 1).
	snapshot := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil)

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
// BatchSandbox with its own name, marker, and terminal state; a reconcile of
// one restore never disturbs the other's status.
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

	// Re-reconciling one restore must not touch the other: the executor
	// claims restores per-BatchSandbox, keyed by their own marker+resource.
	dispatchRestoreForTest(t, r, b)
	aAfter := getBatchSandboxForRestore(t, r, "restore-a")
	assert.Equal(t, a.Status.Phase, aAfter.Status.Phase, "restoring restore-b must not disturb restore-a")
	assert.Equal(t, a.UID, aAfter.UID, "restoring restore-b must not rewrite restore-a")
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
