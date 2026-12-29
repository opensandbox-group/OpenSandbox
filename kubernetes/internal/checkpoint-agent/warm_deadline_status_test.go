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
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A timed-out operation must become Failed using a live API context. Reusing
// the expired work context leaves a real Kubernetes object Pending forever.
func TestWarmDeadlinePersistsFailureWithoutExtendingOperation(t *testing.T) {
	for _, stage := range []string{"publication", "runtime", "expired-reconcile"} {
		t.Run(stage, func(t *testing.T) {
			w, request, store := warmExecutorFixture(t)
			request.CreationTimestamp = metav1.NewTime(time.Now().UTC().Truncate(time.Second).Add(-15*time.Minute + 3*time.Second))
			require.NoError(t, w.Checkpoint.Client.Update(context.Background(), request))
			w.Checkpoint.Now = func() time.Time { return time.Now().UTC() }
			base := w.Checkpoint.Client.(client.WithWatch)
			live := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					return c.Get(ctx, key, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					return c.SubResource(name).Update(ctx, obj, opts...)
				},
			})
			w.Checkpoint.Client, w.Checkpoint.APIReader = live, live
			if stage == "publication" {
				w.MeasureRuntime = func(ctx context.Context, _ string) (WarmRuntimeMeasurement, error) {
					<-ctx.Done()
					return WarmRuntimeMeasurement{}, ctx.Err()
				}
			} else if stage == "runtime" {
				w.Runtime.Importer.Runner = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
			} else {
				claimed, err := w.claimOperation(context.Background(), request)
				require.NoError(t, err)
				request = claimed
				time.Sleep(time.Until(claimed.Status.Deadline.Time) + 10*time.Millisecond)
			}
			deadline := request.CreationTimestamp.Add(15 * time.Minute)
			require.ErrorIs(t, w.ProcessMapping(context.Background(), request), context.DeadlineExceeded)
			failed := executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, failed.Status.Phase)
			require.Equal(t, "WARM_TIMEOUT", failed.Status.ErrorCode)
			require.True(t, failed.Status.Deadline.Time.Equal(deadline), "failure extended the original deadline")
			require.Equal(t, stage != "publication", failed.Status.CleanupPending)
			require.Contains(t, failed.Finalizers, snapshotuse.WarmConsumerFinalizer)
			require.Nil(t, failed.Status.CompletionTime)
			record := executorRecord(t, w, failed)
			require.False(t, record.MutationsFinished)
			require.False(t, record.CleanupStarted)
			if stage == "runtime" {
				require.True(t, record.MutationsStarted)
				require.Len(t, store.images, 1, "timeout replayed or cleaned the pending mutation")
			} else {
				require.False(t, record.MutationsStarted)
				require.Empty(t, store.images)
			}
		})
	}
}

func TestWarmRecoveryRejectsMissingCompletionBeforeContentStreaming(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	_, record := loseWarmCompletionReceipt(t, w, request)
	delete(store.images, warmCompletionRef(record))
	store.reject = "content-read"
	reads := store.contentReadCount
	err := w.Runtime.RecoverCompletion(context.Background(), record)
	require.ErrorContains(t, err, "warm final runtime completion image is missing")
	require.Equal(t, reads, store.contentReadCount, "missing commit proof triggered a full payload read")
}

func TestWarmFailureReportingHonorsParentCancellation(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	live := interceptor.NewClient(w.Checkpoint.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return c.SubResource(name).Update(ctx, obj, opts...)
		},
	})
	w.Checkpoint.Client, w.Checkpoint.APIReader = live, live
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.MeasureRuntime = func(context.Context, string) (WarmRuntimeMeasurement, error) {
		cancel()
		return WarmRuntimeMeasurement{}, ctx.Err()
	}
	require.ErrorIs(t, w.ProcessMapping(ctx, request), context.Canceled)
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhasePending, current.Status.Phase, "failure reporting detached from parent cancellation")
	require.Empty(t, current.Status.ErrorCode)
	require.True(t, executorRecord(t, w, current).PreparationOnly)
}

func TestWarmExpiredStatusDoesNotOverwriteConcurrentOwnerOrReady(t *testing.T) {
	for _, race := range []string{"ready", "other-node"} {
		t.Run(race, func(t *testing.T) {
			w, request, _ := warmExecutorFixture(t)
			var ready sandboxv1alpha1.WarmMappingStatus
			if race == "ready" {
				require.NoError(t, w.ProcessMapping(context.Background(), request))
				request = executorMapping(t, w, client.ObjectKeyFromObject(request))
				ready = *request.Status.DeepCopy()
				request.Status.Phase = sandboxv1alpha1.WarmMappingPhasePending
				require.NoError(t, w.Checkpoint.Client.Status().Update(context.Background(), request))
			}
			w.Checkpoint.Now = func() time.Time { return request.CreationTimestamp.Add(16 * time.Minute) }
			reads := 0
			w.Checkpoint.APIReader = interceptor.NewClient(w.Checkpoint.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*sandboxv1alpha1.WarmMapping); ok {
						reads++
						if reads == 2 {
							latest := &sandboxv1alpha1.WarmMapping{}
							require.NoError(t, c.Get(ctx, key, latest))
							if race == "ready" {
								latest.Status = ready
								require.NoError(t, c.Status().Update(ctx, latest))
							} else {
								latest.Spec.NodeName = "node-other"
								latest.Generation++
								w.Checkpoint.Now = func() time.Time { return request.CreationTimestamp.Time }
								require.NoError(t, c.Update(ctx, latest))
							}
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			require.Error(t, w.ProcessMapping(context.Background(), request))
			current := executorMapping(t, w, client.ObjectKeyFromObject(request))
			if race == "ready" {
				require.Equal(t, ready, current.Status, "expired stale observation overwrote completed Ready")
			} else {
				require.Equal(t, "node-other", current.Spec.NodeName)
				require.Empty(t, current.Status.Phase, "old node wrote failure into a reassigned request")
				require.Empty(t, current.Status.ErrorCode)
			}
		})
	}
}
