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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func warmExecutorFixture(t *testing.T) (*WarmAgent, *sandboxv1alpha1.WarmMapping, *warmRuntimeStore) {
	t.Helper()
	w, request := warmClaimFixture(t)
	x, store := warmRuntimeClientFixture(t, PublicationRuntime{Address: DefaultContainerdSocket, Namespace: "cleanup-test", Snapshotter: "devmapper"})
	w.Checkpoint.OCIImporter = x.Importer
	w.Runtime = x
	return w, request, store
}

func executorMapping(t *testing.T, w *WarmAgent, key client.ObjectKey) *sandboxv1alpha1.WarmMapping {
	t.Helper()
	got := &sandboxv1alpha1.WarmMapping{}
	require.NoError(t, w.Checkpoint.APIReader.Get(context.Background(), key, got))
	return got
}

func executorRecord(t *testing.T, w *WarmAgent, m *sandboxv1alpha1.WarmMapping) WarmRecord {
	t.Helper()
	r, err := (WarmJournal{RootDir: filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals")}).Load(context.Background(), OperationIdentity{CRUID: string(m.UID), Generation: m.Status.OperationGeneration, Operation: OperationWarm, OperationID: m.Status.OperationID})
	require.NoError(t, err)
	return r
}

// Omitting durable start, finalizer, mapping lock or the final Ready CAS must
// break this path. Actual temporary publications and runtime RPC state are used.
func TestWarmExecutorPublishesVerifiedReadyWithDurableOwnership(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	key := client.ObjectKeyFromObject(request)
	runner := w.Runtime.Importer.Runner
	w.Runtime.Importer.Runner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		current := executorMapping(t, w, key)
		require.Contains(t, current.Finalizers, snapshotuse.WarmConsumerFinalizer)
		require.Equal(t, sandboxv1alpha1.WarmMappingPhasePending, current.Status.Phase)
		require.NotNil(t, ctx.Value(warmMappingLockKey{}), "import runs outside the UID lock")
		r := executorRecord(t, w, current)
		require.True(t, r.MutationsStarted)
		require.False(t, r.MutationsFinished)
		return runner(ctx, name, args...)
	}
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	ready := executorMapping(t, w, key)
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
	require.Equal(t, ready.Generation, ready.Status.ObservedGeneration)
	require.False(t, ready.Status.CleanupPending)
	require.NotNil(t, ready.Status.CompletionTime)
	require.NotEmpty(t, ready.Status.ImageRef)
	require.NotEmpty(t, ready.Status.LeaseID)
	require.Greater(t, ready.Status.SizeBytes, int64(8192))
	require.Len(t, store.images, 2)
	r := executorRecord(t, w, ready)
	require.True(t, r.MutationsFinished)
	require.False(t, r.CleanupStarted)
	require.Equal(t, r.Owner.ImageRef, ready.Status.ImageRef)
	require.Equal(t, r.Owner.LeaseID, ready.Status.LeaseID)
	require.NoError(t, w.Runtime.Verify(context.Background(), r))
	// Ready mappings retain their original deadline; it is not a lease expiry.
	w.Checkpoint.Now = func() time.Time { return request.CreationTimestamp.Add(time.Hour) }
	w.Runtime.Importer.Runner = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("Ready validation must not re-import")
	}
	require.NoError(t, w.ProcessMapping(context.Background(), ready))
	got := executorMapping(t, w, key)
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, got.Status.Phase)
	require.Equal(t, ready.Status.Deadline, got.Status.Deadline)
}

func TestWarmExecutorRejectsLateSourceAndMappingChanges(t *testing.T) {
	for _, mode := range []string{"source-deleting", "source-generation", "mapping-generation", "mapping-deleting", "agent-replaced", "lost-finalizer", "ready-cas-conflict"} {
		t.Run(mode, func(t *testing.T) {
			w, request, store := warmExecutorFixture(t)
			key := client.ObjectKeyFromObject(request)
			runner := w.Runtime.Importer.Runner
			w.Runtime.Importer.Runner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				output, err := runner(ctx, name, args...)
				if err != nil {
					return output, err
				}
				base := w.Checkpoint.Client
				if mode == "source-deleting" || mode == "source-generation" {
					source := &sandboxv1alpha1.SandboxSnapshot{}
					require.NoError(t, base.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.SnapshotName}, source))
					if mode == "source-deleting" {
						source.Finalizers = append(source.Finalizers, "test/preserve")
						require.NoError(t, base.Update(ctx, source))
						require.NoError(t, base.Delete(ctx, source))
					} else {
						source.Generation++
						require.NoError(t, base.Update(ctx, source))
					}
				} else {
					m := executorMapping(t, w, key)
					switch mode {
					case "mapping-generation":
						m.Generation++
						m.Spec.SnapshotName = "another-snapshot"
						require.NoError(t, base.Update(ctx, m))
					case "mapping-deleting":
						require.NoError(t, base.Delete(ctx, m))
					case "agent-replaced":
						m.Status.AgentPodUID = "another-agent"
						require.NoError(t, base.Status().Update(ctx, m))
					case "lost-finalizer":
						m.Finalizers = nil
						require.NoError(t, base.Update(ctx, m))
					case "ready-cas-conflict":
						w.Checkpoint.Client = interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
							if m, ok := obj.(*sandboxv1alpha1.WarmMapping); ok && sub == "status" && m.Status.Phase == sandboxv1alpha1.WarmMappingPhaseReady {
								return errors.New("injected Ready CAS conflict")
							}
							return c.SubResource(sub).Update(ctx, obj, opts...)
						}})
					}
				}
				return output, nil
			}
			require.Error(t, w.ProcessMapping(context.Background(), request))
			got := executorMapping(t, w, key)
			require.NotEqual(t, sandboxv1alpha1.WarmMappingPhaseReady, got.Status.Phase)
			require.Equal(t, "snapshot-uid", got.Status.Binding.SnapshotUID)
			r := executorRecord(t, w, got)
			require.True(t, r.MutationsFinished, "a positive Prepare completion was lost")
			require.False(t, r.CleanupComplete)
			require.Len(t, store.images, 2, "late result silently removed ownership evidence")
		})
	}
}

// A lost/failed RPC is not positive proof that the runtime stopped. Retrying
// must not stamp a finished receipt or remove assets under the old operation.
func TestWarmExecutorRetainsUncertainMutationAndRejectsBlindReplay(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	store.reject = "import"
	require.Error(t, w.ProcessMapping(context.Background(), request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, current.Status.Phase)
	require.True(t, current.Status.CleanupPending)
	r := executorRecord(t, w, current)
	require.True(t, r.MutationsStarted)
	require.False(t, r.MutationsFinished)
	require.Len(t, store.images, 1)
	store.reject = ""
	require.Error(t, w.ProcessMapping(context.Background(), current))
	require.Equal(t, r, executorRecord(t, w, current))
	require.Empty(t, store.blobs)
	require.Len(t, store.images, 1)
	require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), current))
	deleting := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Error(t, w.ProcessMapping(context.Background(), deleting))
	require.Contains(t, executorMapping(t, w, client.ObjectKeyFromObject(request)).Finalizers, snapshotuse.WarmConsumerFinalizer)
}

func TestWarmExecutorInvalidatesReadyAndRetriesOwnedCleanup(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	r := executorRecord(t, w, current)
	delete(store.blobs, r.Content[0].Digest)
	require.Error(t, w.ProcessMapping(context.Background(), current))
	failed := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, failed.Status.Phase)
	require.True(t, failed.Status.CleanupPending)
	require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), failed))
	deleting := executorMapping(t, w, client.ObjectKeyFromObject(request))
	store.reject = "lease-delete"
	require.Error(t, w.ProcessMapping(context.Background(), deleting))
	retained := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Contains(t, retained.Finalizers, snapshotuse.WarmConsumerFinalizer)
	require.True(t, retained.Status.CleanupPending)
	require.True(t, executorRecord(t, w, retained).CleanupStarted)
	store.reject = ""
	require.NoError(t, w.ProcessMapping(context.Background(), retained))
	got := &sandboxv1alpha1.WarmMapping{}
	require.True(t, client.IgnoreNotFound(w.Checkpoint.APIReader.Get(context.Background(), client.ObjectKeyFromObject(request), got)) == nil)
	require.NotContains(t, got.Finalizers, snapshotuse.WarmConsumerFinalizer)
	require.Empty(t, store.images)
	require.Len(t, store.leases, 1, "source-retention lease was removed")
	require.Equal(t, "source-retention", store.leases["source-retention"].ID)
	completed, err := (WarmJournal{RootDir: filepath.Join(r.Owner.WorkRoot, ".warm-journals")}).Load(context.Background(), r.Owner.Identity)
	require.NoError(t, err)
	require.True(t, completed.CleanupComplete)
}

func TestWarmExecutorPreflightFailureCreatesNoRuntimeObjects(t *testing.T) {
	for _, mode := range []string{"corrupt-publication", "expired", "foreign-node", "stale-uid", "canceled", "corrupt-warm-journal"} {
		t.Run(mode, func(t *testing.T) {
			w, request, store := warmExecutorFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "corrupt-publication":
				source := &sandboxv1alpha1.SandboxSnapshot{}
				require.NoError(t, w.Checkpoint.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.SnapshotName}, source))
				path, err := FileArtifactPath(ArtifactRef{URI: source.Status.ArtifactURI, Digest: source.Status.ArchiveSha256, SizeBytes: source.Status.ArtifactSizeBytes, MediaType: source.Status.ArtifactMediaType})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, []byte("corrupt"), 0o600))
			case "expired":
				w.Checkpoint.Now = func() time.Time { return request.CreationTimestamp.Add(16 * time.Minute) }
			case "foreign-node":
				w.Checkpoint.NodeName = "other-node"
			case "stale-uid":
				request.UID = "replaced"
			case "canceled":
				cancel()
			case "corrupt-warm-journal":
				claimed, err := w.claimOperation(ctx, request)
				require.NoError(t, err)
				request = claimed
				path := filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals", string(request.UID), "1", request.Status.OperationID+".json")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte("broken"), 0o600))
			}
			err := w.ProcessMapping(ctx, request)
			if mode == "foreign-node" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Empty(t, store.images)
			require.Len(t, store.leases, 1)
			require.Empty(t, store.blobs)
		})
	}
}

// A new generation cannot discard the old binding or recreate runtime state
// until the old operation's completed cleanup has been durably recorded.
func TestWarmExecutorSpecChangeCleansOldBindingBeforeNewClaim(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	old := executorMapping(t, w, client.ObjectKeyFromObject(request))
	r := executorRecord(t, w, old)
	changed := old.DeepCopy()
	changed.Generation++
	changed.Spec.SnapshotName = "new-source"
	require.NoError(t, w.Checkpoint.Client.Update(context.Background(), changed))
	store.reject = "lease-delete"
	require.Error(t, w.ProcessMapping(context.Background(), changed))
	retained := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, old.Status.Binding, retained.Status.Binding)
	require.Equal(t, old.Status.OperationID, retained.Status.OperationID)
	store.reject = ""
	require.NoError(t, w.ProcessMapping(context.Background(), retained))
	clean := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Empty(t, clean.Status.OperationID)
	require.Nil(t, clean.Status.Binding)
	require.Equal(t, sandboxv1alpha1.WarmMappingPhasePending, clean.Status.Phase)
	require.Empty(t, store.images)
	complete, err := (WarmJournal{RootDir: filepath.Join(r.Owner.WorkRoot, ".warm-journals")}).Load(context.Background(), r.Owner.Identity)
	require.NoError(t, err)
	require.True(t, complete.CleanupComplete)
}

// Runtime metadata can be internally consistent with a different blob set.
// Ready must compare that receipt with the independently sealed publication.
func TestWarmExecutorRejectsResealedConflictingReceipt(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	require.NoError(t, w.ProcessMapping(context.Background(), request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	r := executorRecord(t, w, current)
	newBytes := []byte("foreign checkpoint payload")
	newDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(newBytes))
	for i, d := range r.Content {
		if d.MediaType == MediaTypeContainerdCheckpoint {
			store.blobs[newDigest] = newBytes
			for _, resource := range store.resources[r.Owner.LeaseID] {
				if resource.ID == d.Digest {
					resource.ID = newDigest
				}
			}
			r.Content[i].Digest, r.Content[i].SizeBytes = newDigest, int64(len(newBytes))
		}
	}
	slices.SortFunc(r.Content, func(a, b WarmContent) int { return strings.Compare(a.Digest, b.Digest) })
	raw, err := json.Marshal(r)
	require.NoError(t, err)
	j := WarmJournal{RootDir: filepath.Join(r.Owner.WorkRoot, ".warm-journals")}
	path, err := j.recordPath(r.Owner.Identity)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	labels, err := warmCompletionLabels(r)
	require.NoError(t, err)
	store.images[warmCompletionRef(r)].Labels = labels
	require.NoError(t, w.Runtime.Verify(context.Background(), r), "fixture runtime must agree with the altered receipt")
	gate := newWarmReadyGate(t, nil, true)
	w.Runtime.Content = &warmReadyContentClient{ContentClient: w.Runtime.Content, before: gate.run}
	measure := w.MeasureRuntime
	w.MeasureRuntime = func(ctx context.Context, class string) (WarmRuntimeMeasurement, error) {
		select {
		case <-gate.entered:
			return measure(ctx, class)
		case <-ctx.Done():
			return WarmRuntimeMeasurement{}, ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() { defer close(finished); done <- w.ProcessMapping(ctx, current) }()
	defer func() { gate.unblock(); cancel(); <-finished }()
	awaitWarmReady(t, gate.canceled, "inventory mismatch canceling runtime reader")
	select {
	case err := <-done:
		t.Fatalf("inventory mismatch returned before runtime reader exited: %v", err)
	default:
	}
	gate.unblock()
	require.ErrorContains(t, awaitWarmReady(t, done, "inventory mismatch result"), "differs from the sealed source content inventory")
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, executorMapping(t, w, client.ObjectKeyFromObject(request)).Status.Phase)
}

// Failed byte preflight has no runtime effects. Its deletion must not wait
// forever for completion of an import that was never allowed to start.
func TestWarmExecutorPreflightFailureCanFinalizeWithoutRuntime(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	source := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, w.Checkpoint.Client.Get(context.Background(), client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.SnapshotName}, source))
	path, err := FileArtifactPath(ArtifactRef{URI: source.Status.ArtifactURI, Digest: source.Status.ArchiveSha256, SizeBytes: source.Status.ArtifactSizeBytes, MediaType: source.Status.ArtifactMediaType})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("corrupt"), 0o600))
	require.Error(t, w.ProcessMapping(context.Background(), request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	r := executorRecord(t, w, current)
	require.True(t, r.PreparationOnly)
	require.False(t, r.MutationsStarted)
	require.Empty(t, store.images)
	require.Len(t, store.leases, 1)
	require.NoError(t, w.Checkpoint.Client.Delete(context.Background(), current))
	deleting := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.NoError(t, w.ProcessMapping(context.Background(), deleting))
	got := &sandboxv1alpha1.WarmMapping{}
	err = w.Checkpoint.APIReader.Get(context.Background(), client.ObjectKeyFromObject(request), got)
	require.Error(t, err)
	require.NoError(t, client.IgnoreNotFound(err))
	require.Empty(t, store.images)
	require.Len(t, store.leases, 1)
}
