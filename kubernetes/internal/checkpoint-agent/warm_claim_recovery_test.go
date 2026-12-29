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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A crash immediately after status CAS must leave the exact no-effects intent,
// rather than an operation that a replacement can never safely account for.
func TestWarmClaimPreparationIntentPrecedesStatusCAS(t *testing.T) {
	w, request := warmClaimFixture(t)
	base := w.Checkpoint.Client.(client.WithWatch)
	w.Checkpoint.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, resource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if resource == "status" {
			mapping := obj.(*sandboxv1alpha1.WarmMapping)
			r := executorRecord(t, w, mapping)
			require.True(t, r.PreparationOnly)
			require.False(t, r.MutationsStarted)
			require.Equal(t, string(mapping.UID), r.Owner.Identity.CRUID)
			require.Equal(t, mapping.Status.OperationID, r.Owner.Identity.OperationID)
			require.Equal(t, "snapshot-uid", r.Owner.Binding.SnapshotUID)
		}
		return c.SubResource(resource).Update(ctx, obj, opts...)
	}})
	_, err := w.claimOperation(context.Background(), request)
	require.NoError(t, err)
}

func TestWarmClaimPreparationFailurePreventsStatusClaim(t *testing.T) {
	w, request := warmClaimFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals"), []byte("not a directory"), 0o600))
	claimed, err := w.claimOperation(context.Background(), request)
	require.Error(t, err)
	require.Nil(t, claimed)
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Empty(t, current.Status.OperationID)
	require.Contains(t, current.Finalizers, snapshotuse.WarmConsumerFinalizer)
}

func TestWarmExecutorResumesPreparedClaimAfterLostStatusResponse(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	base := w.Checkpoint.Client.(client.WithWatch)
	lost := errors.New("status response lost after successful CAS")
	w.Checkpoint.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, resource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		err := c.SubResource(resource).Update(ctx, obj, opts...)
		if err == nil && resource == "status" {
			return lost
		}
		return err
	}})
	require.ErrorIs(t, w.ProcessMapping(context.Background(), request), lost)
	claimed := executorMapping(t, w, client.ObjectKeyFromObject(request))
	r := executorRecord(t, w, claimed)
	require.True(t, r.PreparationOnly)
	require.False(t, r.MutationsStarted)
	require.Empty(t, store.images)
	require.Len(t, store.leases, 1)
	w.Checkpoint.Client = base
	w.Checkpoint.AgentPodUID = "replacement-agent"
	require.NoError(t, w.ProcessMapping(context.Background(), claimed))
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
	require.Equal(t, claimed.Status.OperationID, ready.Status.OperationID)
	require.Equal(t, "replacement-agent", ready.Status.AgentPodUID)
	require.Len(t, store.images, 2)
}

func unclaimedWarmPreparation(t *testing.T) (*WarmAgent, *sandboxv1alpha1.WarmMapping, WarmRecord, *warmRuntimeStore) {
	t.Helper()
	w, request, store := warmExecutorFixture(t)
	base := w.Checkpoint.Client.(client.WithWatch)
	var record WarmRecord
	w.Checkpoint.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, resource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if resource == "status" {
			record = executorRecord(t, w, obj.(*sandboxv1alpha1.WarmMapping))
			return apierrors.NewConflict(schema.GroupResource{Group: "sandbox.opensandbox.io", Resource: "warmmappings"}, request.Name, errors.New("claim was not applied"))
		}
		return c.SubResource(resource).Update(ctx, obj, opts...)
	}})
	require.Error(t, w.ProcessMapping(context.Background(), request))
	w.Checkpoint.Client = base
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Empty(t, current.Status.OperationID)
	require.True(t, record.PreparationOnly)
	return w, current, record, store
}

func TestWarmUnclaimedDeleteAcceptsOnlyOwnedPreparationIntents(t *testing.T) {
	w, current, record, store := unclaimedWarmPreparation(t)
	require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), current))
	require.NoError(t, w.ProcessMapping(context.Background(), current))
	got := &sandboxv1alpha1.WarmMapping{}
	err := w.Checkpoint.APIReader.Get(context.Background(), client.ObjectKeyFromObject(current), got)
	require.True(t, apierrors.IsNotFound(err))
	require.Empty(t, store.images)
	require.Len(t, store.leases, 1)
	journal := WarmJournal{RootDir: filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals")}
	retained, err := journal.Load(context.Background(), record.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, record, retained, "no-effects audit evidence should be retained")
}

func TestWarmUnclaimedDeleteAcceptsCompletedOldGenerationCleanup(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	current.Generation++
	current.Spec.SnapshotName = "new-source"
	require.NoError(t, w.Checkpoint.Client.Update(context.Background(), current))
	require.NoError(t, w.ProcessMapping(context.Background(), current))
	current = executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Empty(t, current.Status.OperationID)
	require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), current))
	require.NoError(t, w.ProcessMapping(context.Background(), current))
	got := &sandboxv1alpha1.WarmMapping{}
	require.True(t, apierrors.IsNotFound(w.Checkpoint.APIReader.Get(context.Background(), client.ObjectKeyFromObject(current), got)))
	require.Empty(t, store.images)
	require.Len(t, store.leases, 1)
}

// Removing any of these fences could release an unknown runtime operation.
func TestWarmUnclaimedDeleteRejectsAmbiguousPreparationEvidence(t *testing.T) {
	for _, mode := range []string{"sealed", "started", "foreign-namespace", "foreign-name", "foreign-node", "foreign-root", "deadline", "corrupt", "extra-file", "future-generation"} {
		t.Run(mode, func(t *testing.T) {
			w, current, record, store := unclaimedWarmPreparation(t)
			journal := WarmJournal{RootDir: filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals")}
			path, err := journal.recordPath(record.Owner.Identity)
			require.NoError(t, err)
			switch mode {
			case "sealed", "started":
				publication, err := w.verifyPublication(context.Background(), record.Owner)
				require.NoError(t, err)
				record.Content, record.PreparationOnly = publication.Content, false
				record.MutationsStarted = mode == "started"
			case "foreign-namespace":
				record.Owner.Namespace = "other-namespace"
			case "foreign-name":
				record.Owner.MappingName = "other-mapping"
			case "foreign-node":
				record.Owner.NodeName = "other-node"
				record.Owner.Binding.SourceNodeName = "other-node"
			case "foreign-root":
				record.Owner.WorkRoot = t.TempDir()
			case "deadline":
				record.Owner.StartedAt = record.Owner.StartedAt.Add(time.Minute)
				record.Owner.Deadline = record.Owner.Deadline.Add(time.Minute)
			case "extra-file":
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "unknown.tmp"), []byte("unknown"), 0o600))
			case "future-generation":
				require.NoError(t, os.Mkdir(filepath.Join(journal.RootDir, string(current.UID), "2"), 0o700))
			}
			raw, err := json.Marshal(record)
			require.NoError(t, err)
			if mode == "corrupt" {
				raw = []byte("{")
			}
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), current))
			require.Error(t, w.ProcessMapping(context.Background(), current))
			retained := executorMapping(t, w, client.ObjectKeyFromObject(current))
			require.Contains(t, retained.Finalizers, snapshotuse.WarmConsumerFinalizer)
			require.Empty(t, store.images)
			require.Len(t, store.leases, 1)
		})
	}
}

func TestWarmClaimRechecksSourceAndDeadlineAfterIntentPersistence(t *testing.T) {
	for _, mode := range []string{"source", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			w, request := warmClaimFixture(t)
			root := filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals", string(request.UID))
			persisted := func() bool { _, err := os.Stat(root); return err == nil }
			if mode == "deadline" {
				before := w.Checkpoint.clock()
				w.Checkpoint.Now = func() time.Time {
					if persisted() {
						return request.CreationTimestamp.Add(16 * time.Minute)
					}
					return before
				}
			} else {
				base := w.Checkpoint.Client.(client.WithWatch)
				w.Checkpoint.APIReader = interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*sandboxv1alpha1.SandboxSnapshot); ok && persisted() {
						source := &sandboxv1alpha1.SandboxSnapshot{}
						require.NoError(t, c.Get(ctx, key, source))
						source.Generation++
						require.NoError(t, c.Update(ctx, source))
					}
					return c.Get(ctx, key, obj, opts...)
				}})
			}
			claimed, err := w.claimOperation(context.Background(), request)
			require.Error(t, err)
			require.Nil(t, claimed)
			require.Empty(t, executorMapping(t, w, client.ObjectKeyFromObject(request)).Status.OperationID)
		})
	}
}

func TestWarmMissingClaimJournalRetainsConsumerAndDoesNotReconstruct(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	claimed, err := w.claimOperation(context.Background(), request)
	require.NoError(t, err)
	journal := WarmJournal{RootDir: filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals")}
	path, err := journal.recordPath(OperationIdentity{CRUID: string(claimed.UID), Generation: claimed.Generation, Operation: OperationWarm, OperationID: claimed.Status.OperationID})
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	require.Error(t, w.ProcessMapping(context.Background(), claimed))
	failed := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.True(t, failed.Status.CleanupPending)
	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err))
	require.Empty(t, store.images)
	require.Len(t, store.leases, 1)
}

func TestWarmExecutorDoesNotReconstructFreshClaimWithLostIntent(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	base := w.Checkpoint.Client.(client.WithWatch)
	removed := ""
	w.Checkpoint.Client = interceptor.NewClient(base, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, resource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		err := c.SubResource(resource).Update(ctx, obj, opts...)
		if err == nil && resource == "status" && removed == "" {
			mapping := obj.(*sandboxv1alpha1.WarmMapping)
			journal := WarmJournal{RootDir: filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals")}
			removed, err = journal.recordPath(OperationIdentity{CRUID: string(mapping.UID), Generation: mapping.Generation, Operation: OperationWarm, OperationID: mapping.Status.OperationID})
			require.NoError(t, err)
			require.NoError(t, os.Remove(removed))
		}
		return err
	}})
	require.Error(t, w.ProcessMapping(context.Background(), request))
	failed := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.True(t, failed.Status.CleanupPending)
	_, err := os.Stat(removed)
	require.True(t, os.IsNotExist(err))
	require.Empty(t, store.images)
	require.Len(t, store.leases, 1)
}

func TestWarmUnclaimedDeleteCASRetainsLateClaimConsumer(t *testing.T) {
	w, current, record, store := unclaimedWarmPreparation(t)
	require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), current))
	base := w.Checkpoint.Client.(client.WithWatch)
	w.Checkpoint.Client = interceptor.NewClient(base, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		latest := &sandboxv1alpha1.WarmMapping{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(current), latest))
		latest.Status.OperationID = record.Owner.Identity.OperationID
		require.NoError(t, c.Status().Update(ctx, latest))
		return c.Update(ctx, obj, opts...)
	}})
	require.Error(t, w.ProcessMapping(context.Background(), current))
	retained := executorMapping(t, w, client.ObjectKeyFromObject(current))
	require.Contains(t, retained.Finalizers, snapshotuse.WarmConsumerFinalizer)
	require.Equal(t, record.Owner.Identity.OperationID, retained.Status.OperationID)
	require.Empty(t, store.images)
	require.Len(t, store.leases, 1)
}
