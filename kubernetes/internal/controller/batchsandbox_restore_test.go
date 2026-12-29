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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// ---------- helpers ----------

// restoreSnapshotCRName mirrors the server-side build_public_snapshot_name
// (server/opensandbox_server/services/k8s/snapshot_runtime.py): UUID-form ids
// map to their 32-hex form, everything else falls back to sha256[:32]. The
// server stamps this name on SandboxSnapshot CRs and on the
// spec.restoreFromSnapshot marker, so the controller resolves the marker
// directly as the SandboxSnapshot CR name.
func restoreSnapshotCRName(snapshotID string) string {
	normalized := strings.ToLower(strings.ReplaceAll(snapshotID, "-", ""))
	if len(normalized) == 32 && isLowerHex(normalized) {
		return "osb-snap-" + normalized
	}
	sum := sha256.Sum256([]byte(snapshotID))
	return "osb-snap-" + hex.EncodeToString(sum[:])[:32]
}

func restoreTestSnapshot(name string, phase sandboxv1alpha1.SandboxSnapshotPhase, mutating func(*sandboxv1alpha1.SandboxSnapshot)) *sandboxv1alpha1.SandboxSnapshot {
	snapshot := &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  "default",
			UID:        types.UID("snapshot-test-uid"),
			Generation: 1,
		},
		Spec: sandboxv1alpha1.SandboxSnapshotSpec{
			SandboxName:      "source-sbx",
			Policy:           sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot},
			RuntimeClassName: "kata-firecracker",
		},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: phase,
		},
	}
	if mutating != nil {
		mutating(snapshot)
	}
	return snapshot
}

func restoreTestBatchSandbox(name string, snapshotID string) *sandboxv1alpha1.BatchSandbox {
	marker := ""
	if snapshotID != "" {
		marker = restoreSnapshotCRName(snapshotID)
	}
	template := &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "sandbox", Image: "osb-vm-snap/" + restoreSnapshotCRName("snap-vm-001")},
			},
		},
	}
	return &sandboxv1alpha1.BatchSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       "restore-test-uid",
			Annotations: map[string]string{
				AnnotationRestoreSnapshotUID:        "snapshot-test-uid",
				AnnotationRestoreSnapshotGeneration: "1",
			},
		},
		Spec: sandboxv1alpha1.BatchSandboxSpec{
			Replicas:            ptr.To(int32(1)),
			RestoreFromSnapshot: marker,
			Template:            template,
		},
	}
}

// dispatchRestoreForTest drives the restore branch through the same entry the
// reconciler uses.
func dispatchRestoreForTest(t *testing.T, r *BatchSandboxReconciler, bs *sandboxv1alpha1.BatchSandbox) {
	t.Helper()
	_, handled, err := r.dispatchRestore(context.Background(), bs)
	require.NoError(t, err)
	assert.True(t, handled, "restore marker must route to the restore branch")
}

func getBatchSandboxForRestore(t *testing.T, r *BatchSandboxReconciler, name string) *sandboxv1alpha1.BatchSandbox {
	t.Helper()
	bs := &sandboxv1alpha1.BatchSandbox{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, bs))
	return bs
}

// clearRestorePhase models the explicit server retry bridge: the terminal
// phase is cleared so the next reconcile re-arms the restore. Watch-driven
// reconciles alone must never do this.
func clearRestorePhase(t *testing.T, r *BatchSandboxReconciler, name string) {
	t.Helper()
	bs := getBatchSandboxForRestore(t, r, name)
	bs.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePending
	require.NoError(t, r.Status().Update(context.Background(), bs))
}

func TestRestoreStatusRejectsChangedRequest(t *testing.T) {
	for name, change := range map[string]func(*sandboxv1alpha1.BatchSandbox){
		"replacement UID":             func(bs *sandboxv1alpha1.BatchSandbox) { bs.UID = "replacement-uid" },
		"new generation":              func(bs *sandboxv1alpha1.BatchSandbox) { bs.Generation++ },
		"different snapshot":          func(bs *sandboxv1alpha1.BatchSandbox) { bs.Spec.RestoreFromSnapshot = "other-snapshot" },
		"different pinned UID":        func(bs *sandboxv1alpha1.BatchSandbox) { bs.Annotations[AnnotationRestoreSnapshotUID] = "other-uid" },
		"different pinned generation": func(bs *sandboxv1alpha1.BatchSandbox) { bs.Annotations[AnnotationRestoreSnapshotGeneration] = "2" },
		"deletion started": func(bs *sandboxv1alpha1.BatchSandbox) {
			now := metav1.Now()
			bs.DeletionTimestamp = &now
			bs.Finalizers = []string{"test/hold"}
		},
	} {
		for _, phase := range []sandboxv1alpha1.BatchSandboxPhase{sandboxv1alpha1.BatchSandboxPhaseSucceed, sandboxv1alpha1.BatchSandboxPhaseFailed} {
			t.Run(name+"/"+string(phase), func(t *testing.T) {
				observed := restoreTestBatchSandbox("restore", "snapshot")
				current := observed.DeepCopy()
				change(current)
				r := newTestReconciler(current)
				before := getBatchSandboxForRestore(t, r, current.Name)
				err := r.updateRestoreStatus(context.Background(), observed, phase, "old-reason")
				require.Error(t, err, "stale restore result must stop before status mutation")
				after := getBatchSandboxForRestore(t, r, current.Name)
				require.Equal(t, before.Status, after.Status)
				require.Equal(t, before.ResourceVersion, after.ResourceVersion)
			})
		}
	}
}

func TestRestoreStatusPreservesConcurrentTerminalResult(t *testing.T) {
	for _, terminal := range []sandboxv1alpha1.BatchSandboxPhase{sandboxv1alpha1.BatchSandboxPhaseFailed, sandboxv1alpha1.BatchSandboxPhaseSucceed} {
		for _, late := range []sandboxv1alpha1.BatchSandboxPhase{sandboxv1alpha1.BatchSandboxPhasePending, sandboxv1alpha1.BatchSandboxPhaseFailed, sandboxv1alpha1.BatchSandboxPhaseSucceed} {
			t.Run(string(terminal)+"/late-"+string(late), func(t *testing.T) {
				observed := restoreTestBatchSandbox("restore", "snapshot")
				observed.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePending
				current := observed.DeepCopy()
				current.Status.Phase = terminal
				applyBatchSandboxPhaseConditions(&current.Status)
				if terminal == sandboxv1alpha1.BatchSandboxPhaseFailed {
					setConditionInStatus(&current.Status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionTrue, "first-failure", "keep this failure")
				}
				r := newTestReconciler(current)
				before := getBatchSandboxForRestore(t, r, current.Name)
				require.NoError(t, r.updateRestoreStatus(context.Background(), observed, late, "late-failure"))
				after := getBatchSandboxForRestore(t, r, current.Name)
				require.Equal(t, before.Status, after.Status, "late results must preserve the terminal phase and original reason")
				require.Equal(t, before.ResourceVersion, after.ResourceVersion)
				require.Equal(t, after.Status, observed.Status, "the caller must observe the winning terminal result")
			})
		}
	}
}

func TestRestoreStatusPreservesTerminalResultAfterConflict(t *testing.T) {
	ctx := context.Background()
	observed := restoreTestBatchSandbox("restore", "snapshot")
	observed.Status.Phase = sandboxv1alpha1.BatchSandboxPhasePending
	r := newTestReconciler(observed)
	changed := false
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !changed {
				changed = true
				current := &sandboxv1alpha1.BatchSandbox{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(observed), current))
				current.Status.Phase = sandboxv1alpha1.BatchSandboxPhaseFailed
				setConditionInStatus(&current.Status, sandboxv1alpha1.BatchSandboxConditionPodFailed, sandboxv1alpha1.ConditionTrue, "first-failure", "keep this failure")
				require.NoError(t, c.Status().Update(ctx, current))
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	require.NoError(t, r.updateRestoreStatus(ctx, observed, sandboxv1alpha1.BatchSandboxPhaseSucceed, ""))
	current := getBatchSandboxForRestore(t, r, observed.Name)
	require.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, current.Status.Phase)
	require.Equal(t, "first-failure", current.Status.Conditions[0].Reason)
	require.Equal(t, current.Status, observed.Status)
}

func TestRestoreStatusRechecksRequestAfterConflict(t *testing.T) {
	ctx := context.Background()
	observed := restoreTestBatchSandbox("restore", "snapshot")
	r := newTestReconciler(observed)
	changed := false
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !changed {
				changed = true
				current := &sandboxv1alpha1.BatchSandbox{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(observed), current))
				current.Annotations[AnnotationRestoreSnapshotUID] = "replacement-snapshot"
				require.NoError(t, c.Update(ctx, current))
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	err := r.updateRestoreStatus(ctx, observed, sandboxv1alpha1.BatchSandboxPhaseFailed, "stale-failure")
	require.ErrorContains(t, err, "restore request changed")
	current := getBatchSandboxForRestore(t, r, observed.Name)
	require.Equal(t, "replacement-snapshot", current.Annotations[AnnotationRestoreSnapshotUID])
	require.Equal(t, observed.Status, current.Status, "conflict retries must not write the stale result")
}

// ---------- cross-layer naming contract ----------

func TestDispatchRestore_MarkerUsesPublicSnapshotCRName(t *testing.T) {
	// Pinned vector shared with the server contract test
	// (test_create_workload_vm_restore_marker_matches_snapshot_runtime_public_cr_name
	// in server/tests/k8s/test_batchsandbox_provider.py): the marker written by
	// the server for snapshot id "snap-vm-001" must equal the SandboxSnapshot
	// CR name the controller resolves here.
	assert.Equal(t, "osb-snap-0fded8723191685b4f9b452c578723b0", restoreSnapshotCRName("snap-vm-001"))
	// UUID-form ids map to their hex form, mirroring Python UUID(...).hex.
	assert.Equal(t, "osb-snap-01986f0e7f7d7b2f8a3c4d5e6f708192", restoreSnapshotCRName("01986f0e-7f7d-7b2f-8a3c-4d5e6f708192"))
}

func TestDispatchRestore_MarkerRoutesToRestoreBranch(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil))
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	_, handled, err := r.dispatchRestore(context.Background(), bs)
	require.NoError(t, err)
	assert.True(t, handled)
}

func TestDispatchRestore_NoMarkerFallsThrough(t *testing.T) {
	bs := restoreTestBatchSandbox("normal-bs", "")
	r := newTestReconciler(bs)

	_, handled, err := r.dispatchRestore(context.Background(), bs)
	require.NoError(t, err)
	assert.False(t, handled, "sandboxes without the marker must go through normal reconciliation")
}

func TestReconcile_RestoreOnlyDeletionDoesNotReexecuteRestore(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-deleting", "snap-vm-001")
	bs.Finalizers = []string{"restore-test/finalizer"}
	snapshot := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil)
	r := newTestReconciler(bs, snapshot)
	executor := NewMockRestoreExecutor(RestoreOutcomeSucceed)
	r.RestoreExecutor = executor

	require.NoError(t, r.Client.Delete(context.Background(), bs))
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: bs.Namespace,
		Name:      bs.Name,
	}})
	require.NoError(t, err)
	assert.Zero(t, executor.Attempts, "deleting restore-only workloads must not re-execute restore")

	deleting := getBatchSandboxForRestore(t, r, bs.Name)
	assert.NotNil(t, deleting.DeletionTimestamp)
}

// ---------- snapshot state gating ----------

func TestDispatchRestore_ActivePendingPollInterval(t *testing.T) {
	for _, tc := range []struct {
		name           string
		interval, want time.Duration
	}{
		{name: "default", want: 200 * time.Millisecond},
		{name: "explicit default", interval: 200 * time.Millisecond, want: 200 * time.Millisecond},
		{name: "fast", interval: 200 * time.Millisecond, want: 200 * time.Millisecond},
		{name: "slow", interval: time.Second, want: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bs, snapshot, _ := restoreExecutorObjects(t, nil)
			r := newTestReconciler(bs, snapshot)
			r.RestorePollInterval = tc.interval
			r.RestoreExecutor = &KubernetesRestoreExecutor{Client: r.Client, RuntimeInfoVerifier: restoreFixtureRuntimeInfo}

			result, handled, err := r.dispatchRestore(ctx, bs)
			require.NoError(t, err)
			require.True(t, handled)
			require.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, bs.Status.Phase)
			pod := &corev1.Pod{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, pod))
			require.NotEmpty(t, pod.Spec.SchedulingGates, "first reconcile must leave the Pod gated")
			require.Equal(t, ctrl.Result{RequeueAfter: tc.want}, result)
		})
	}
}

func TestDispatchRestore_FastPollRespectsDeadline(t *testing.T) {
	for _, tc := range []struct {
		name              string
		interval          time.Duration
		expireDuringProbe bool
	}{
		{name: "clamps to remaining time", interval: 200 * time.Millisecond},
		{name: "configured slow interval clamps to deadline", interval: time.Second},
		{name: "deadline elapsed during probe", interval: 200 * time.Millisecond, expireDuringProbe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bs, snapshot, _ := restoreExecutorObjects(t, nil)
			r := newTestReconciler(bs, snapshot)
			executor := &KubernetesRestoreExecutor{Client: r.Client, RuntimeInfoVerifier: restoreFixtureRuntimeInfo}
			r.RestoreExecutor = executor
			r.RestorePollInterval = tc.interval
			// Create and activate before shortening the deadline to test the health wait.
			dispatchRestoreForTest(t, r, bs)
			dispatchRestoreForTest(t, r, getBatchSandboxForRestore(t, r, bs.Name))
			pod := &corev1.Pod{}
			require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: bs.Namespace, Name: "restore-0"}, pod))
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.250.0.42", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			require.NoError(t, r.Status().Update(ctx, pod))
			bs = getBatchSandboxForRestore(t, r, bs.Name)
			deadline := time.Now().Add(time.Second)
			bs.Annotations[AnnotationRestoreDeadline] = deadline.Format(time.RFC3339Nano)
			require.NoError(t, r.Update(ctx, bs))
			executor.HealthProbe = func(ctx context.Context, _ *corev1.Pod) error {
				if tc.expireDuringProbe {
					<-ctx.Done()
					return ctx.Err()
				}
				// Leave a short window, without assuming how quickly the fake API runs.
				timer := time.NewTimer(time.Until(deadline.Add(-50 * time.Millisecond)))
				defer timer.Stop()
				<-timer.C
				return errors.New("execd not ready yet")
			}
			result, handled, err := r.dispatchRestore(ctx, bs)
			require.NoError(t, err)
			require.True(t, handled)
			require.Positive(t, result.RequeueAfter)
			require.LessOrEqual(t, result.RequeueAfter, tc.interval)
			if tc.expireDuringProbe {
				result, handled, err = r.dispatchRestore(ctx, getBatchSandboxForRestore(t, r, bs.Name))
				require.NoError(t, err)
				require.True(t, handled)
				require.Empty(t, result, "terminal timeout must not poll")
				require.True(t, restoreTimedOut(getBatchSandboxForRestore(t, r, bs.Name)))
			}
		})
	}
}

func TestDispatchRestore_AuthoritativeSnapshotStillPublishingUsesSlowPoll(t *testing.T) {
	bs, snapshot, _ := restoreExecutorObjects(t, nil)
	r := newTestReconciler(bs, snapshot)
	r.RestorePollInterval = 200 * time.Millisecond
	reader := interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if snapshot, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok {
				snapshot.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseCommitting
			}
			return nil
		},
	})
	r.RestoreExecutor = &KubernetesRestoreExecutor{Client: r.Client, APIReader: reader, RuntimeInfoVerifier: restoreFixtureRuntimeInfo}
	result, handled, err := r.dispatchRestore(context.Background(), bs)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, ctrl.Result{RequeueAfter: time.Second}, result)
}

func TestDispatchRestore_ExecutorErrorDoesNotPoll(t *testing.T) {
	bs, snapshot, _ := restoreExecutorObjects(t, nil)
	r := newTestReconciler(bs, snapshot)
	r.RestorePollInterval = 200 * time.Millisecond
	failure := errors.New("runtime info read failed")
	r.RestoreExecutor = &KubernetesRestoreExecutor{Client: r.Client, RuntimeInfoVerifier: func(context.Context, string, *sandboxv1alpha1.RuntimeFingerprint, time.Time) error {
		return failure
	}}
	result, handled, err := r.dispatchRestore(context.Background(), bs)
	require.ErrorIs(t, err, failure)
	require.True(t, handled)
	require.Empty(t, result, "errors keep controller-runtime's normal rate-limited retry")
}

func TestDispatchRestore_SnapshotStillPendingKeepsBatchSandboxPending(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	bs.Annotations[AnnotationRestoreDeadline] = time.Now().Add(-time.Minute).Format(time.RFC3339Nano)
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseCommitting, nil))
	r.RestorePollInterval = 200 * time.Millisecond
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	result, handled, err := r.dispatchRestore(context.Background(), bs)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, ctrl.Result{RequeueAfter: time.Second}, result, "snapshot publication keeps the slow poll even past the deadline")

	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhasePending, updated.Status.Phase)
}

func TestDispatchRestore_FailedSnapshotFailsBatchSandbox(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	failed := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseFailed, func(s *sandboxv1alpha1.SandboxSnapshot) {
		s.Status.ErrorCode = "CHECKPOINT_FAILED"
	})
	r := newTestReconciler(bs, failed)
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	result, handled, err := r.dispatchRestore(context.Background(), bs)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, time.Duration(0), result.RequeueAfter, "terminal failure does not requeue")

	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	requireCondTrue(t, updated, sandboxv1alpha1.BatchSandboxConditionPodFailed)
}

func TestDispatchRestore_MissingSnapshotFailsBatchSandbox(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-gone")
	r := newTestReconciler(bs)
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	_, handled, err := r.dispatchRestore(context.Background(), bs)
	require.NoError(t, err)
	assert.True(t, handled)

	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	requireCondTrue(t, updated, sandboxv1alpha1.BatchSandboxConditionPodFailed)
}

func TestDispatchRestore_DeletingSnapshotFailsBatchSandbox(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	// The fake client refuses a deletionTimestamp without a finalizer; the
	// VM-snapshot artifact-cleanup finalizer (OSEP-0015 §11) is exactly what a
	// deleting snapshot carries, so model it.
	deleting := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, func(s *sandboxv1alpha1.SandboxSnapshot) {
		now := metav1.Now()
		s.ObjectMeta.DeletionTimestamp = &now
		s.ObjectMeta.Finalizers = []string{"sandbox.opensandbox.io/vm-snapshot-artifact-cleanup"}
	})
	r := newTestReconciler(bs, deleting)
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	_, handled, err := r.dispatchRestore(context.Background(), bs)
	require.NoError(t, err)
	assert.True(t, handled)

	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	requireCondTrue(t, updated, sandboxv1alpha1.BatchSandboxConditionPodFailed)
}

func TestDispatchRestore_RejectsReplacementSnapshotIdentity(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	bs.Annotations[AnnotationRestoreSnapshotUID] = "replacement-uid"
	snapshot := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil)
	r := newTestReconciler(bs, snapshot)
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	dispatchRestoreForTest(t, r, bs)
	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.BatchSandboxConditionPodFailed && cond.Status == sandboxv1alpha1.ConditionTrue {
			assert.Equal(t, ReasonSnapshotIdentityMismatch, cond.Reason)
			return
		}
	}
	t.Fatal("identity mismatch condition not found")
}

func TestDispatchRestore_RequiresPinnedSnapshotIdentity(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	delete(bs.Annotations, AnnotationRestoreSnapshotUID)
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil))
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	dispatchRestoreForTest(t, r, bs)
	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.BatchSandboxConditionPodFailed && cond.Status == sandboxv1alpha1.ConditionTrue {
			assert.Equal(t, ReasonSnapshotIdentityMismatch, cond.Reason)
			return
		}
	}
	t.Fatal("missing identity condition not found")
}

func TestDispatchRestore_RejectsSnapshotWithoutServerIdentity(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	snapshot := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, func(s *sandboxv1alpha1.SandboxSnapshot) {
		s.UID = ""
		s.Generation = 0
	})
	r := newTestReconciler(bs, snapshot)
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	dispatchRestoreForTest(t, r, bs)
	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.BatchSandboxConditionPodFailed && cond.Status == sandboxv1alpha1.ConditionTrue {
			assert.Equal(t, ReasonSnapshotIdentityMismatch, cond.Reason)
			return
		}
	}
	t.Fatal("invalid snapshot identity condition not found")
}

// ---------- runtime fingerprint gate ----------

func TestDispatchRestore_FingerprintMismatchFailsWithRuntimeIncompatible(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	// BatchSandbox template pins a different runtime class than the snapshot.
	bs.Spec.Template.Spec.RuntimeClassName = ptr.To("kata-qemu")
	snapshot := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, func(s *sandboxv1alpha1.SandboxSnapshot) {
		s.Status.RuntimeFingerprint = &sandboxv1alpha1.RuntimeFingerprint{
			RuntimeClassName: "kata-firecracker",
			KataCommit:       "approved-bom-1",
		}
	})
	r := newTestReconciler(bs, snapshot)
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	_, handled, err := r.dispatchRestore(context.Background(), bs)
	require.NoError(t, err)
	assert.True(t, handled)

	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	requireCondTrue(t, updated, sandboxv1alpha1.BatchSandboxConditionPodFailed)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.BatchSandboxConditionPodFailed && cond.Status == sandboxv1alpha1.ConditionTrue {
			assert.Equal(t, ReasonRuntimeIncompatible, cond.Reason)
		}
	}
}

// ---------- Mock executor state skeleton ----------

func TestDispatchRestore_MockSuccessAdvancesToSucceed(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil))
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	dispatchRestoreForTest(t, r, bs)

	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, updated.Status.Phase)
}

func TestDispatchRestore_MockFailureAdvancesToFailed(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil))
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeFail)

	dispatchRestoreForTest(t, r, bs)

	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	requireCondTrue(t, updated, sandboxv1alpha1.BatchSandboxConditionPodFailed)
}

func TestDispatchRestore_MockTimeoutAdvancesToFailed(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	bs.CreationTimestamp = metav1.NewTime(time.Now().Add(-10 * time.Minute))
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil))
	executor := NewMockRestoreExecutor(RestoreOutcomeTimeout)
	executor.Timeout = 300 * time.Second
	r.RestoreExecutor = executor

	dispatchRestoreForTest(t, r, bs)

	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	requireCondTrue(t, updated, sandboxv1alpha1.BatchSandboxConditionPodFailed)
}

func TestDispatchRestore_DefaultExecutorFailsClosedWhenRuntimeAdapterMissing(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil))

	// No RestoreExecutor is injected. A production controller must not leave a
	// restore Pending behind the Phase 1 mock timeout when the runtime adapter
	// is absent; it must publish a stable capability failure instead.
	dispatchRestoreForTest(t, r, bs)

	updated := getBatchSandboxForRestore(t, r, "restore-bs")
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, updated.Status.Phase)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == sandboxv1alpha1.BatchSandboxConditionPodFailed && cond.Status == sandboxv1alpha1.ConditionTrue {
			assert.Equal(t, ReasonCapabilityNotSupported, cond.Reason)
			return
		}
	}
	t.Fatal("default restore executor must fail closed with capability-not-supported")
}

// TestDispatchRestore_FailedRestoreIsTerminalUntilExplicitRetry pins the
// terminal guard: a Failed restore must not re-execute the executor or
// rewrite status on watch-driven reconciles; only an explicit retry (the
// server retry bridge clearing the phase) re-arms it.
func TestDispatchRestore_FailedRestoreIsTerminalUntilExplicitRetry(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil))
	executor := NewMockRestoreExecutor(RestoreOutcomeFail)
	r.RestoreExecutor = executor

	dispatchRestoreForTest(t, r, bs)
	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseFailed, getBatchSandboxForRestore(t, r, "restore-bs").Status.Phase)

	// Watch-driven re-reconciles: no executor re-run, no status churn.
	failedRV := getBatchSandboxForRestore(t, r, "restore-bs").ResourceVersion
	for i := 0; i < 3; i++ {
		fresh := getBatchSandboxForRestore(t, r, "restore-bs")
		result, handled, err := r.dispatchRestore(context.Background(), fresh)
		require.NoError(t, err)
		assert.True(t, handled)
		assert.Equal(t, time.Duration(0), result.RequeueAfter, "terminal failure must not requeue")
	}
	assert.Equal(t, 1, executor.Attempts, "Failed restore must not re-execute the executor on watch events")
	assert.Equal(t, failedRV, getBatchSandboxForRestore(t, r, "restore-bs").ResourceVersion,
		"Failed restore must not rewrite status on watch events")

	// Explicit retry: the server retry bridge clears the terminal phase, the
	// next reconcile re-arms the restore under a recovering executor.
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)
	clearRestorePhase(t, r, "restore-bs")
	fresh := getBatchSandboxForRestore(t, r, "restore-bs")
	dispatchRestoreForTest(t, r, fresh)

	assert.Equal(t, sandboxv1alpha1.BatchSandboxPhaseSucceed, getBatchSandboxForRestore(t, r, "restore-bs").Status.Phase)
}

func TestDispatchRestore_FailedSnapshotFailureIsAlsoIdempotent(t *testing.T) {
	// Snapshot-state failures are terminal too: repeated reconciles must not
	// rewrite status (they would re-add the PodFailed condition with a fresh
	// transition time and hot-loop the watch).
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	failed := restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseFailed, func(s *sandboxv1alpha1.SandboxSnapshot) {
		s.Status.ErrorCode = "CHECKPOINT_FAILED"
	})
	r := newTestReconciler(bs, failed)
	executor := NewMockRestoreExecutor(RestoreOutcomeSucceed)
	r.RestoreExecutor = executor

	dispatchRestoreForTest(t, r, bs)
	failedRV := getBatchSandboxForRestore(t, r, "restore-bs").ResourceVersion

	fresh := getBatchSandboxForRestore(t, r, "restore-bs")
	dispatchRestoreForTest(t, r, fresh)

	assert.Equal(t, failedRV, getBatchSandboxForRestore(t, r, "restore-bs").ResourceVersion)
	assert.Equal(t, 0, executor.Attempts, "a failed snapshot must never reach the executor")
}

func TestDispatchRestore_MockExecutorRecordsAttempts(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil))
	executor := NewMockRestoreExecutor(RestoreOutcomeSucceed)
	r.RestoreExecutor = executor

	dispatchRestoreForTest(t, r, bs)
	// Second reconcile on an already-Succeed sandbox is a no-op.
	dispatchRestoreForTest(t, r, bs)

	assert.Equal(t, 1, executor.Attempts)
}

// ---------- no containerd/Kata invocation ----------

func TestDispatchRestore_DoesNotCreatePods(t *testing.T) {
	bs := restoreTestBatchSandbox("restore-bs", "snap-vm-001")
	r := newTestReconciler(bs, restoreTestSnapshot(restoreSnapshotCRName("snap-vm-001"), sandboxv1alpha1.SandboxSnapshotPhaseSucceed, nil))
	r.RestoreExecutor = NewMockRestoreExecutor(RestoreOutcomeSucceed)

	dispatchRestoreForTest(t, r, bs)

	pods := &corev1.PodList{}
	require.NoError(t, r.List(context.Background(), pods, client.InNamespace("default")))
	assert.Empty(t, pods.Items, "Mock restore must not create pods; the real RestoreTask lands in a later phase")
}

// ---------- shared assertion helper ----------

func requireCondTrue(t *testing.T, bs *sandboxv1alpha1.BatchSandbox, condType sandboxv1alpha1.BatchSandboxConditionType) {
	t.Helper()
	for _, cond := range bs.Status.Conditions {
		if cond.Type == condType && cond.Status == sandboxv1alpha1.ConditionTrue {
			return
		}
	}
	t.Fatalf("condition %s=True not found in %+v", condType, bs.Status.Conditions)
}
