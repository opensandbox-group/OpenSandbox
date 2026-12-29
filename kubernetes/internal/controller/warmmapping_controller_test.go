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

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func warmControllerFixture(t *testing.T, claimed bool) (*WarmMappingReconciler, *sandboxv1alpha1.WarmMapping, *sandboxv1alpha1.SandboxSnapshot) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	source := &sandboxv1alpha1.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "warm-test", UID: "snapshot-uid", Generation: 1},
		Spec:   sandboxv1alpha1.SandboxSnapshotSpec{RuntimeClassName: "kata-fc", Policy: sandboxv1alpha1.SnapshotPolicy{Type: sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot}},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{Phase: sandboxv1alpha1.SandboxSnapshotPhaseSucceed, ObservedGeneration: 1, SourceNodeName: "node-221"}}
	mapping := &sandboxv1alpha1.WarmMapping{ObjectMeta: metav1.ObjectMeta{Name: "warm", Namespace: source.Namespace, UID: "warm-uid", Generation: 1, CreationTimestamp: metav1.NewTime(now.Add(-time.Minute))}, Spec: sandboxv1alpha1.WarmMappingSpec{SnapshotName: source.Name, NodeName: "node-221"}}
	if claimed {
		mapping.Finalizers = []string{snapshotuse.WarmConsumerFinalizer}
		mapping.Status = sandboxv1alpha1.WarmMappingStatus{Phase: sandboxv1alpha1.WarmMappingPhaseReady, OperationGeneration: 1, OperationID: "op", AgentPodUID: "agent", NodeName: "node-221", ImageRef: "owned-image", LeaseID: "owned-lease", SizeBytes: 999,
			Binding: &sandboxv1alpha1.WarmSnapshotBinding{SnapshotName: source.Name, SnapshotUID: string(source.UID), SnapshotGeneration: 1, SourceNodeName: "node-221", RuntimeClassName: "kata-fc", ManifestDigest: "sha256:" + strings.Repeat("a", 64), ArtifactDigest: "sha256:" + strings.Repeat("b", 64), ArtifactSizeBytes: 123}}
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-221"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, sandboxv1alpha1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sandboxv1alpha1.WarmMapping{}, &sandboxv1alpha1.SandboxSnapshot{}, &corev1.Node{}).WithObjects(source, mapping, node).Build()
	return &WarmMappingReconciler{Client: c, APIReader: c, Now: func() time.Time { return now }}, mapping, source
}

func getControllerWarm(t *testing.T, r *WarmMappingReconciler, key client.ObjectKey) *sandboxv1alpha1.WarmMapping {
	t.Helper()
	m := &sandboxv1alpha1.WarmMapping{}
	require.NoError(t, r.APIReader.Get(context.Background(), key, m))
	return m
}

func runWarmController(t *testing.T, r *WarmMappingReconciler, mapping *sandboxv1alpha1.WarmMapping) {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mapping)})
	require.NoError(t, err)
}

// Any source read before finalizer persistence breaks the reader below.
func TestWarmMappingControllerPersistsConsumerBeforeSourceRead(t *testing.T) {
	r, m, _ := warmControllerFixture(t, false)
	base := r.Client.(client.WithWatch)
	sourceReads := 0
	r.APIReader = interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok {
			current := &sandboxv1alpha1.WarmMapping{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(m), current))
			require.Contains(t, current.Finalizers, snapshotuse.WarmConsumerFinalizer)
			sourceReads++
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	runWarmController(t, r, m)
	runWarmController(t, r, m)
	require.Positive(t, sourceReads)
	current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
	require.Contains(t, current.Finalizers, snapshotuse.WarmConsumerFinalizer)
	require.Empty(t, current.Status.OperationID, "controller fabricated a node claim")
	require.NotEqual(t, sandboxv1alpha1.WarmMappingPhaseReady, current.Status.Phase)
}

// The recorded source node is provenance, not the execution node. An unclaimed
// request may name any Ready pool node, including one that is not the source.
func TestWarmMappingControllerAcceptsNonSourceTargetNode(t *testing.T) {
	r, m, _ := warmControllerFixture(t, false)
	target := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-219"},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	require.NoError(t, r.Client.Create(context.Background(), target))
	m.Spec.NodeName = "node-219"
	require.NoError(t, r.Client.Update(context.Background(), m))
	runWarmController(t, r, m)
	runWarmController(t, r, m)
	current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
	require.Contains(t, current.Finalizers, snapshotuse.WarmConsumerFinalizer)
	require.Empty(t, current.Status.OperationID, "controller fabricated a node claim")
	require.NotEqual(t, sandboxv1alpha1.WarmMappingPhaseFailed, current.Status.Phase)
}

func TestWarmMappingControllerTimesOutUnclaimedWithoutInventingEffects(t *testing.T) {
	r, m, _ := warmControllerFixture(t, false)
	r.Now = func() time.Time { return m.CreationTimestamp.Add(16 * time.Minute) }
	runWarmController(t, r, m)
	runWarmController(t, r, m)
	current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, current.Status.Phase)
	require.Equal(t, "WARM_TIMEOUT", current.Status.ErrorCode)
	require.Empty(t, current.Status.OperationID)
	require.Nil(t, current.Status.Binding)
	require.False(t, current.Status.CleanupPending)
	require.NoError(t, r.Client.Delete(context.Background(), current))
	runWarmController(t, r, current)
	err := r.APIReader.Get(context.Background(), client.ObjectKeyFromObject(m), &sandboxv1alpha1.WarmMapping{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestWarmMappingControllerRetainsClaimedDeletionAndMissingNodeEvidence(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleting", true: "missing-node"}[missing], func(t *testing.T) {
			r, m, _ := warmControllerFixture(t, true)
			if missing {
				node := &corev1.Node{}
				require.NoError(t, r.Client.Get(context.Background(), client.ObjectKey{Name: "node-221"}, node))
				require.NoError(t, r.Client.Delete(context.Background(), node))
			} else {
				require.NoError(t, r.Client.Delete(context.Background(), m))
			}
			runWarmController(t, r, m)
			current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
			require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, current.Status.Phase)
			require.True(t, current.Status.CleanupPending)
			require.Contains(t, current.Finalizers, snapshotuse.WarmConsumerFinalizer)
			require.Equal(t, m.Status.Binding, current.Status.Binding)
			require.Equal(t, m.Status.OperationID, current.Status.OperationID)
			require.Equal(t, m.Status.ImageRef, current.Status.ImageRef)
		})
	}
}

func TestWarmMappingControllerReadErrorsRetainConsumerAndReadyEvidence(t *testing.T) {
	r, m, _ := warmControllerFixture(t, true)
	r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Node); ok {
			return errors.New("node API unavailable")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
	require.Error(t, err)
	current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
	require.Contains(t, current.Finalizers, snapshotuse.WarmConsumerFinalizer)
	require.Equal(t, m.Status, current.Status, "API failure overwrote node-owned operation evidence")
}

func TestWarmMappingControllerFinalizerReleaseConflictsWithConcurrentClaim(t *testing.T) {
	r, m, _ := warmControllerFixture(t, false)
	m.Finalizers = []string{snapshotuse.WarmConsumerFinalizer}
	require.NoError(t, r.Client.Update(context.Background(), m))
	require.NoError(t, r.Client.Delete(context.Background(), m))
	base := r.Client.(client.WithWatch)
	r.Client = interceptor.NewClient(base, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if next, ok := obj.(*sandboxv1alpha1.WarmMapping); ok && len(next.Finalizers) == 0 {
			current := &sandboxv1alpha1.WarmMapping{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(m), current))
			current.Status.OperationID = "late-claim"
			require.NoError(t, c.Status().Update(ctx, current))
		}
		return c.Update(ctx, obj, opts...)
	}})
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
	require.True(t, apierrors.IsConflict(err), "%v", err)
	current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
	require.Contains(t, current.Finalizers, snapshotuse.WarmConsumerFinalizer)
	require.Equal(t, "late-claim", current.Status.OperationID)
}

func TestSnapshotWarmCascadePersistsConsumerAndUsesDeletePreconditions(t *testing.T) {
	r, mapping, snapshot := warmControllerFixture(t, false)
	snapshot.Finalizers = []string{sandboxSnapshotFinalizer}
	require.NoError(t, r.Client.Update(context.Background(), snapshot))
	require.NoError(t, r.Client.Delete(context.Background(), snapshot))
	current := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), current))
	base := r.Client.(client.WithWatch)
	deletes := 0
	writer := interceptor.NewClient(base, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if m, ok := obj.(*sandboxv1alpha1.WarmMapping); ok {
			options := &client.DeleteOptions{}
			for _, opt := range opts {
				opt.ApplyToDelete(options)
			}
			require.NotNil(t, options.Preconditions)
			require.Equal(t, types.UID("warm-uid"), *options.Preconditions.UID)
			require.Equal(t, m.ResourceVersion, *options.Preconditions.ResourceVersion)
			require.Contains(t, m.Finalizers, snapshotuse.WarmConsumerFinalizer)
			deletes++
		}
		return c.Delete(ctx, obj, opts...)
	}})
	sr := &SandboxSnapshotReconciler{Client: writer, APIReader: base}
	result, err := sr.handleVMSnapshotDeletion(context.Background(), current)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Equal(t, 1, deletes)
	deleting := getControllerWarm(t, r, client.ObjectKeyFromObject(mapping))
	require.False(t, deleting.DeletionTimestamp.IsZero())
	require.Contains(t, deleting.Finalizers, snapshotuse.WarmConsumerFinalizer)
	// The control plane can finalize this never-claimed consumer without a node.
	runWarmController(t, r, deleting)
	_, err = sr.handleVMSnapshotDeletion(context.Background(), current)
	require.NoError(t, err)
	retained := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Client.Get(context.Background(), client.ObjectKeyFromObject(snapshot), retained))
	require.Contains(t, retained.Finalizers, sandboxSnapshotFinalizer, "removing a warm consumer cannot acknowledge source-publication cleanup")
}

func TestWarmMappingControllerReadyDoesNotExpireOrRewriteNodeReceipt(t *testing.T) {
	r, m, source := warmControllerFixture(t, true)
	source.Status.RestoreManifestDigest = m.Status.Binding.ManifestDigest
	source.Status.ArchiveSha256 = m.Status.Binding.ArtifactDigest
	source.Status.ArtifactSizeBytes = m.Status.Binding.ArtifactSizeBytes
	require.NoError(t, r.Client.Status().Update(context.Background(), source))
	r.Now = func() time.Time { return m.CreationTimestamp.Add(time.Hour) }
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Equal(t, m.Status, getControllerWarm(t, r, client.ObjectKeyFromObject(m)).Status)
}

func TestWarmMappingControllerChangedSpecKeepsOriginalNodeBinding(t *testing.T) {
	r, m, _ := warmControllerFixture(t, true)
	m.Spec.NodeName, m.Spec.SnapshotName, m.Generation = "other-node", "other-snapshot", 2
	require.NoError(t, r.Client.Update(context.Background(), m))
	runWarmController(t, r, m)
	current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
	require.True(t, current.Status.CleanupPending)
	require.Equal(t, m.Status.Binding, current.Status.Binding)
	require.Equal(t, "node-221", current.Status.NodeName)
	require.Equal(t, "WARM_SPEC_CHANGED", current.Status.ErrorCode)
}

func TestWarmMappingControllerUsesClaimDeadlineAndKeepsTimeoutEvidence(t *testing.T) {
	r, m, _ := warmControllerFixture(t, true)
	m.Status.Phase = sandboxv1alpha1.WarmMappingPhasePending
	require.NoError(t, r.Client.Status().Update(context.Background(), m))
	r.Now = func() time.Time { return m.CreationTimestamp.Add(15 * time.Minute) }
	runWarmController(t, r, m)
	current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
	require.Equal(t, "WARM_TIMEOUT", current.Status.ErrorCode)
	require.True(t, current.Status.CleanupPending)
	require.Equal(t, m.Status.Binding, current.Status.Binding)
	require.Equal(t, m.Status.OperationID, current.Status.OperationID)
}

func TestWarmMappingControllerWatchRoutesOldAndRequestedSourcesAndNodes(t *testing.T) {
	r, m, source := warmControllerFixture(t, true)
	m.Spec.NodeName, m.Spec.SnapshotName, m.Generation = "new-node", "new-source", 2
	require.NoError(t, r.Client.Update(context.Background(), m))
	want := []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(m)}}
	require.Equal(t, want, r.requestsForSnapshot(context.Background(), source))
	source.Name = "new-source"
	require.Equal(t, want, r.requestsForSnapshot(context.Background(), source))
	source.Name = "unrelated"
	require.Empty(t, r.requestsForSnapshot(context.Background(), source))
	for _, name := range []string{"node-221", "new-node"} {
		require.Equal(t, want, r.requestsForNode(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	require.Empty(t, r.requestsForNode(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "unrelated"}}))
}

func TestWarmMappingControllerPreservesSettledAgentFailure(t *testing.T) {
	r, m, _ := warmControllerFixture(t, true)
	m.Status.Phase = sandboxv1alpha1.WarmMappingPhaseFailed
	m.Status.ObservedGeneration = m.Generation
	m.Status.CleanupPending = false
	m.Status.ImageRef, m.Status.LeaseID, m.Status.SizeBytes = "", "", 0
	m.Status.ErrorCode = "WARM_FAILED"
	require.NoError(t, r.Client.Status().Update(context.Background(), m))
	r.Now = func() time.Time { return m.CreationTimestamp.Add(time.Hour) }
	runWarmController(t, r, m)
	current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
	require.Equal(t, m.Status, current.Status, "controller reopens node cleanup that has already settled")
	require.Equal(t, m.ResourceVersion, current.ResourceVersion)
}

func TestWarmMappingControllerCanReconsiderChangedUnclaimedRequest(t *testing.T) {
	r, m, _ := warmControllerFixture(t, false)
	m.Finalizers = []string{snapshotuse.WarmConsumerFinalizer}
	require.NoError(t, r.Client.Update(context.Background(), m))
	m.Status = sandboxv1alpha1.WarmMappingStatus{Phase: sandboxv1alpha1.WarmMappingPhaseFailed, ObservedGeneration: 1, ErrorCode: "WARM_SOURCE_UNAVAILABLE"}
	require.NoError(t, r.Client.Status().Update(context.Background(), m))
	m.Generation = 2
	require.NoError(t, r.Client.Update(context.Background(), m))
	runWarmController(t, r, m)
	current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
	require.Equal(t, sandboxv1alpha1.WarmMappingStatus{Phase: sandboxv1alpha1.WarmMappingPhasePending}, current.Status)
}

func TestWarmMappingControllerRejectsPublicSourceReplacement(t *testing.T) {
	for _, mode := range []string{"uid", "generation", "partial"} {
		t.Run(mode, func(t *testing.T) {
			r, m, _ := warmControllerFixture(t, false)
			m.Annotations = map[string]string{"sandbox.opensandbox.io/warm-snapshot-uid": "snapshot-uid", "sandbox.opensandbox.io/warm-snapshot-generation": "1"}
			switch mode {
			case "uid":
				m.Annotations["sandbox.opensandbox.io/warm-snapshot-uid"] = "replaced"
			case "generation":
				m.Annotations["sandbox.opensandbox.io/warm-snapshot-generation"] = "2"
			case "partial":
				delete(m.Annotations, "sandbox.opensandbox.io/warm-snapshot-generation")
			}
			require.NoError(t, r.Client.Update(context.Background(), m))
			runWarmController(t, r, m)
			runWarmController(t, r, m)
			current := getControllerWarm(t, r, client.ObjectKeyFromObject(m))
			require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, current.Status.Phase)
			require.Empty(t, current.Status.OperationID)
		})
	}
}
