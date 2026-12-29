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
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0

package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
)

// Old reconciles must not ACK or write results into a replacement CR, a newer
// spec generation, or an object whose deletion has begun.
func TestSnapshotStatusWritersRejectChangedIdentity(t *testing.T) {
	writers := map[string]func(context.Context, *SandboxSnapshotReconciler, *sandboxv1alpha1.SandboxSnapshot) error{
		"generation ACK": func(ctx context.Context, r *SandboxSnapshotReconciler, observed *sandboxv1alpha1.SandboxSnapshot) error {
			return r.ackGeneration(ctx, observed)
		},
		"source binding": func(ctx context.Context, r *SandboxSnapshotReconciler, observed *sandboxv1alpha1.SandboxSnapshot) error {
			return r.persistResolvedData(ctx, observed, "old-pod", "old-node", "old-uid", []sandboxv1alpha1.ContainerSnapshot{{ContainerName: "old-container", ImageURI: "old-image"}}, nil)
		},
		"phase result": func(ctx context.Context, r *SandboxSnapshotReconciler, observed *sandboxv1alpha1.SandboxSnapshot) error {
			return r.updateSnapshotStatus(ctx, observed, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "OldFailure", "old operation")
		},
		"commit result": func(ctx context.Context, r *SandboxSnapshotReconciler, observed *sandboxv1alpha1.SandboxSnapshot) error {
			return r.updateSnapshotStatusFromSucceededCommitJob(ctx, observed, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "old-job", Namespace: "default"}})
		},
		"VM timeout": func(ctx context.Context, r *SandboxSnapshotReconciler, observed *sandboxv1alpha1.SandboxSnapshot) error {
			observed = observed.DeepCopy()
			observed.Spec.Policy.Type = sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot
			observed.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * DefaultVMCommittingTimeout))
			_, err := r.handleCommittingVMSnapshot(ctx, observed)
			return err
		},
	}
	changes := map[string]func(*sandboxv1alpha1.SandboxSnapshot){
		"recreated UID":  func(current *sandboxv1alpha1.SandboxSnapshot) { current.UID = "replacement-uid" },
		"new generation": func(current *sandboxv1alpha1.SandboxSnapshot) { current.Generation++ },
		"deleting": func(current *sandboxv1alpha1.SandboxSnapshot) {
			now := metav1.Now()
			current.DeletionTimestamp = &now
			current.Finalizers = []string{sandboxSnapshotFinalizer}
		},
	}
	for writerName, write := range writers {
		for changeName, change := range changes {
			t.Run(writerName+"/"+changeName, func(t *testing.T) {
				observed := identitySnapshot()
				current := observed.DeepCopy()
				change(current)
				r := newTestSnapshotReconciler(current)
				before := &sandboxv1alpha1.SandboxSnapshot{}
				key := types.NamespacedName{Namespace: "default", Name: current.Name}
				require.NoError(t, r.Get(context.Background(), key, before))

				err := write(context.Background(), r, observed)
				require.Error(t, err, "stale work must stop before downstream actions")
				after := &sandboxv1alpha1.SandboxSnapshot{}
				require.NoError(t, r.Get(context.Background(), key, after))
				require.Equal(t, before.Status, after.Status)
				require.Equal(t, before.ResourceVersion, after.ResourceVersion)
			})
		}
	}
}

func TestVMTimeoutCannotOverwriteExistingFailure(t *testing.T) {
	observed := identitySnapshot()
	observed.Spec.Policy.Type = sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot
	observed.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * DefaultVMCommittingTimeout))
	current := observed.DeepCopy()
	current.Status.Phase = sandboxv1alpha1.SandboxSnapshotPhaseFailed
	current.Status.ErrorCode = "RUNTIME_INCOMPATIBLE"
	current.Status.Conditions = []sandboxv1alpha1.SandboxSnapshotCondition{{
		Type: sandboxv1alpha1.SandboxSnapshotConditionFailed, Status: "True",
		Reason: "RUNTIME_INCOMPATIBLE", Message: "the actual runtime failure",
	}}
	r := newTestSnapshotReconciler(current)
	_, err := r.handleCommittingVMSnapshot(context.Background(), observed)
	require.NoError(t, err)
	after := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: current.Namespace, Name: current.Name}, after))
	require.Equal(t, current.Status, after.Status)
}

func TestVMTimeoutRejectsRecreatedSnapshot(t *testing.T) {
	observed := identitySnapshot()
	observed.Spec.Policy.Type = sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot
	observed.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * DefaultVMCommittingTimeout))
	current := observed.DeepCopy()
	current.UID = "replacement-uid"
	current.CreationTimestamp = metav1.Now()
	r := newTestSnapshotReconciler(current)
	_, err := r.handleCommittingVMSnapshot(context.Background(), observed)
	require.Error(t, err)
	after := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: current.Namespace, Name: current.Name}, after))
	require.Equal(t, current.Status, after.Status)
}

func TestSnapshotStatusRetryRechecksGeneration(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		for _, changedGeneration := range []bool{false, true} {
			t.Run(fmt.Sprintf("timeout=%t/generationChanged=%t", timeout, changedGeneration), func(t *testing.T) {
				observed := identitySnapshot()
				observed.Spec.Policy.Type = sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot
				observed.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * DefaultVMCommittingTimeout))
				r := newTestSnapshotReconciler()
				attempts := 0
				r.Client = fake.NewClientBuilder().WithScheme(r.Scheme).
					WithStatusSubresource(&sandboxv1alpha1.SandboxSnapshot{}).WithObjects(observed).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
							attempts++
							if attempts == 1 {
								if changedGeneration {
									current := &sandboxv1alpha1.SandboxSnapshot{}
									require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(observed), current))
									current.Generation++
									current.Spec.SandboxName = "new-source"
									require.NoError(t, c.Update(ctx, current))
								}
								return apierrors.NewConflict(schema.GroupResource{Group: "sandbox.opensandbox.io", Resource: "sandboxsnapshots"}, obj.GetName(), fmt.Errorf("concurrent update"))
							}
							return c.SubResource(sub).Update(ctx, obj, opts...)
						},
					}).Build()
				var err error
				if timeout {
					_, err = r.handleCommittingVMSnapshot(context.Background(), observed)
				} else {
					err = r.updateSnapshotStatus(context.Background(), observed, sandboxv1alpha1.SandboxSnapshotPhaseFailed, "Failure", "failure")
				}
				after := getSnapshot(t, r, observed.Name)
				if changedGeneration {
					require.Error(t, err)
					require.Equal(t, observed.Status, after.Status)
					require.Equal(t, 1, attempts)
				} else {
					require.NoError(t, err)
					require.Equal(t, 2, attempts)
					require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, after.Status.Phase)
				}
			})
		}
	}
}

func TestVMTimeoutWritesFailureAtomically(t *testing.T) {
	observed := identitySnapshot()
	observed.Spec.Policy.Type = sandboxv1alpha1.SnapshotPolicyTypeVMSnapshot
	observed.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * DefaultVMCommittingTimeout))
	r := newTestSnapshotReconciler()
	updates := 0
	r.Client = fake.NewClientBuilder().WithScheme(r.Scheme).
		WithStatusSubresource(&sandboxv1alpha1.SandboxSnapshot{}).WithObjects(observed).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				updates++
				status := obj.(*sandboxv1alpha1.SandboxSnapshot).Status
				require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, status.Phase)
				require.Equal(t, VMErrorCodeCheckpointTimeout, status.ErrorCode, "Failed must never be visible before its stable code")
				require.Len(t, status.Conditions, 1)
				require.Equal(t, VMErrorCodeCheckpointTimeout, status.Conditions[0].Reason)
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).Build()
	_, err := r.handleCommittingVMSnapshot(context.Background(), observed)
	require.NoError(t, err)
	require.Equal(t, 1, updates)
	after := getSnapshot(t, r, observed.Name)
	require.Equal(t, sandboxv1alpha1.SandboxSnapshotPhaseFailed, after.Status.Phase)
	require.Equal(t, VMErrorCodeCheckpointTimeout, after.Status.ErrorCode)
}

func identitySnapshot() *sandboxv1alpha1.SandboxSnapshot {
	return &sandboxv1alpha1.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "same-name", Namespace: "default", UID: "original-uid", Generation: 1},
		Spec:       sandboxv1alpha1.SandboxSnapshotSpec{SandboxName: "source"},
		Status: sandboxv1alpha1.SandboxSnapshotStatus{
			Phase: sandboxv1alpha1.SandboxSnapshotPhaseCommitting, ObservedGeneration: 1,
			SourcePodName: "current-pod", SourceNodeName: "current-node",
			Containers: []sandboxv1alpha1.ContainerSnapshot{{ContainerName: "current-container", ImageURI: "current-image"}},
		},
	}
}
