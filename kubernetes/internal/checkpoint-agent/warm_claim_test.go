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
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func warmClaimFixture(t *testing.T, namespaces ...string) (*WarmAgent, *sandboxv1alpha1.WarmMapping) {
	t.Helper()
	w, _, source, _, _, _ := warmPublicationFixture(t, namespaces...)
	return warmClaimFixtureFromAgent(t, w, source)
}

func warmClaimFixtureWithRuntime(t *testing.T, runtimeConfig PublicationRuntime, namespaces ...string) (*WarmAgent, *sandboxv1alpha1.WarmMapping) {
	t.Helper()
	w, _, source, _, _, _ := warmPublicationFixtureWithRuntime(t, runtimeConfig, namespaces...)
	return warmClaimFixtureFromAgent(t, w, source)
}

func warmClaimFixtureFromAgent(t *testing.T, w *WarmAgent, source *sandboxv1alpha1.SandboxSnapshot) (*WarmAgent, *sandboxv1alpha1.WarmMapping) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	w.Checkpoint.Now = func() time.Time { return now }
	mapping := &sandboxv1alpha1.WarmMapping{ObjectMeta: metav1.ObjectMeta{Name: "warm-a", Namespace: source.Namespace, UID: "warm-uid", Generation: 1, CreationTimestamp: metav1.NewTime(now.Add(-5 * time.Minute))}, Spec: sandboxv1alpha1.WarmMappingSpec{SnapshotName: source.Name, NodeName: "node-221"}}
	require.NoError(t, w.Checkpoint.Client.Create(context.Background(), mapping))
	return w, mapping
}

// Without the persisted consumer-before-source ordering, the authoritative
// snapshot read below fails instead of permitting a claimed operation.
func TestWarmClaimPersistsConsumerAndImmutableBindingBeforeEffects(t *testing.T) {
	w, request := warmClaimFixture(t)
	base := w.Checkpoint.Client.(client.WithWatch)
	w.Checkpoint.APIReader = interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok {
			current := &sandboxv1alpha1.WarmMapping{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(request), current); err != nil {
				return err
			}
			for _, f := range current.Finalizers {
				if f == snapshotuse.WarmConsumerFinalizer {
					return c.Get(ctx, key, obj, opts...)
				}
			}
			return errors.New("source was read before the consumer was persisted")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	claimed, err := w.claimOperation(context.Background(), request)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	current := &sandboxv1alpha1.WarmMapping{}
	require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(request), current))
	require.Contains(t, current.Finalizers, snapshotuse.WarmConsumerFinalizer)
	require.Equal(t, claimed.Status, current.Status)
	require.Equal(t, sandboxv1alpha1.WarmMappingPhasePending, current.Status.Phase)
	require.Equal(t, int64(1), current.Status.OperationGeneration)
	require.Equal(t, "warm-agent", current.Status.AgentPodUID)
	require.Equal(t, "snapshot-uid", current.Status.Binding.SnapshotUID)
	require.Equal(t, "node-221", current.Status.NodeName)
	require.NotEmpty(t, current.Status.OperationID)
	require.True(t, current.Status.Deadline.Time.Equal(request.CreationTimestamp.Add(15*time.Minute)), "claim extended the original request lifetime")
	require.Empty(t, current.Status.ImageRef)
	require.Empty(t, current.Status.LeaseID)
	require.NotEqual(t, request.ResourceVersion, current.ResourceVersion)
	_, err = w.claimOperation(context.Background(), current)
	require.Error(t, err, "an existing operation was silently replaced")
}

func TestWarmClaimRejectsForeignStalePartialAndExpiredRequests(t *testing.T) {
	for _, mode := range []string{"uid", "generation", "deleting", "partial-operation", "partial-binding", "partial-cleanup", "ready-without-binding", "expired", "future-creation", "missing-agent", "missing-reader", "missing-import-runtime", "missing-lease-runtime", "source-deleting", "source-read-error", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			w, request := warmClaimFixture(t)
			original := request.DeepCopy()
			switch mode {
			case "uid":
				request.UID = "stale-uid"
			case "generation":
				request.Generation++
			case "deleting":
				now := metav1.Now()
				request.DeletionTimestamp = &now
			case "partial-operation":
				request.Status.OperationID = "previous"
			case "partial-binding":
				request.Status.Binding = &sandboxv1alpha1.WarmSnapshotBinding{SnapshotUID: "previous"}
			case "partial-cleanup":
				request.Status.CleanupPending = true
			case "ready-without-binding":
				request.Status.Phase = sandboxv1alpha1.WarmMappingPhaseReady
			case "expired":
				w.Checkpoint.Now = func() time.Time { return request.CreationTimestamp.Add(warmTimeout) }
			case "future-creation":
				w.Checkpoint.Now = func() time.Time { return request.CreationTimestamp.Add(-time.Second) }
			case "missing-agent":
				w.Checkpoint.AgentPodUID = ""
			case "missing-reader":
				w.Checkpoint.APIReader = nil
			case "missing-import-runtime":
				w.Checkpoint.OCIImporter = nil
			case "missing-lease-runtime":
				w.Checkpoint.RestoreLeaseEvidence = nil
			}
			base := w.Checkpoint.Client.(client.WithWatch)
			if mode != "missing-reader" {
				w.Checkpoint.APIReader = interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if current, ok := obj.(*sandboxv1alpha1.WarmMapping); ok {
						switch mode {
						case "uid", "generation", "deleting", "partial-operation", "partial-binding", "partial-cleanup", "ready-without-binding":
							request.DeepCopyInto(current)
							return nil
						}
					}
					if current, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok {
						if mode == "source-read-error" {
							return errors.New("authoritative source unavailable")
						}
						if err := c.Get(ctx, key, current, opts...); err != nil {
							return err
						}
						if mode == "source-deleting" {
							now := metav1.Now()
							current.DeletionTimestamp = &now
						}
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				}})
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			claimed, err := w.claimOperation(ctx, original)
			require.Error(t, err)
			require.Nil(t, claimed)
			current := &sandboxv1alpha1.WarmMapping{}
			require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(original), current))
			require.Empty(t, current.Status.OperationID, "a rejected request acquired ownership")
		})
	}
}

func TestWarmClaimCASDoesNotOverwriteConcurrentOwner(t *testing.T) {
	w, request := warmClaimFixture(t)
	base := w.Checkpoint.Client.(client.WithWatch)
	w.Checkpoint.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, resource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if resource == "status" {
			current := &sandboxv1alpha1.WarmMapping{}
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(request), current))
			current.Status.OperationID = "concurrent-owner"
			require.NoError(t, base.Status().Update(ctx, current))
			return apierrors.NewConflict(schema.GroupResource{Group: "sandbox.opensandbox.io", Resource: "warmmappings"}, request.Name, errors.New("concurrent claim"))
		}
		return c.SubResource(resource).Update(ctx, obj, opts...)
	}})
	claimed, err := w.claimOperation(context.Background(), request)
	require.Error(t, err)
	require.True(t, apierrors.IsConflict(err))
	require.Nil(t, claimed)
	current := &sandboxv1alpha1.WarmMapping{}
	require.NoError(t, base.Get(context.Background(), client.ObjectKeyFromObject(request), current))
	require.Equal(t, "concurrent-owner", current.Status.OperationID)
}

// A public request must not bind a replacement source between HTTP admission and claim.
func TestWarmClaimRejectsPublicSourceReplacement(t *testing.T) {
	for _, mode := range []string{"uid", "generation", "partial"} {
		t.Run(mode, func(t *testing.T) {
			w, request := warmClaimFixture(t)
			request.Annotations = map[string]string{"sandbox.opensandbox.io/warm-snapshot-uid": "snapshot-uid", "sandbox.opensandbox.io/warm-snapshot-generation": "1"}
			switch mode {
			case "uid":
				request.Annotations["sandbox.opensandbox.io/warm-snapshot-uid"] = "replaced"
			case "generation":
				request.Annotations["sandbox.opensandbox.io/warm-snapshot-generation"] = "2"
			case "partial":
				delete(request.Annotations, "sandbox.opensandbox.io/warm-snapshot-uid")
			}
			require.NoError(t, w.Checkpoint.Client.Update(context.Background(), request))
			claimed, err := w.claimOperation(context.Background(), request)
			require.Error(t, err)
			require.Nil(t, claimed)
			current := &sandboxv1alpha1.WarmMapping{}
			require.NoError(t, w.Checkpoint.Client.Get(context.Background(), client.ObjectKeyFromObject(request), current))
			require.Empty(t, current.Status.OperationID)
		})
	}
}
