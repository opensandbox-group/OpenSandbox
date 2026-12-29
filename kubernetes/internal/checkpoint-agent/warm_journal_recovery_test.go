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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func removeWarmJournal(t *testing.T, w *WarmAgent, r WarmRecord) string {
	t.Helper()
	j := WarmJournal{RootDir: filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals")}
	path, err := j.recordPath(r.Owner.Identity)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	return path
}

func TestWarmJournalRecoveryAdoptsOnlyPositiveCompletedOperation(t *testing.T) {
	for _, mode := range []string{"ready", "ready-expired", "pending", "failed", "deleting", "source-deleting", "source-delete-generation", "spec-changed", "pending-expired"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			w, request, store := warmExecutorFixture(t)
			require.NoError(t, w.ProcessMapping(ctx, request))
			current := executorMapping(t, w, client.ObjectKeyFromObject(request))
			r := executorRecord(t, w, current)
			removeWarmJournal(t, w, r)
			switch mode {
			case "pending", "pending-expired":
				current.Status.Phase = sandboxv1alpha1.WarmMappingPhasePending
				current.Status.ImageRef, current.Status.LeaseID = "", ""
				current.Status.CompletionTime = nil
				require.NoError(t, w.Checkpoint.Client.Status().Update(ctx, current))
			case "failed":
				current.Status.Phase = sandboxv1alpha1.WarmMappingPhaseFailed
				current.Status.CleanupPending = true
				require.NoError(t, w.Checkpoint.Client.Status().Update(ctx, current))
			case "source-deleting", "source-delete-generation":
				source := &sandboxv1alpha1.SandboxSnapshot{}
				require.NoError(t, w.Checkpoint.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.SnapshotName}, source))
				source.Finalizers = append(source.Finalizers, nodeSnapshotCleanupFinalizer)
				require.NoError(t, w.Checkpoint.Client.Update(ctx, source))
				require.NoError(t, w.Checkpoint.Client.Delete(ctx, source))
				if mode == "source-delete-generation" {
					// Model the apiserver's terminating metadata, without a fake spec change.
					require.NoError(t, w.Checkpoint.Client.Get(ctx, client.ObjectKeyFromObject(source), source))
					source.Generation++
					require.Equal(t, fmt.Sprintf("%s-%d", source.UID, source.Generation-1), source.Annotations[ClaimOperationAnnotation])
					require.NoError(t, w.Checkpoint.Client.Update(ctx, source))
					_, err := w.readSource(ctx, r.Owner)
					require.Error(t, err, "normal warm admission must reject a deleting source")
				}
				fallthrough
			case "deleting":
				require.NoError(t, w.Checkpoint.Client.Delete(ctx, current))
			case "spec-changed":
				current.Generation++
				current.Spec.SnapshotName = "new-source"
				require.NoError(t, w.Checkpoint.Client.Update(ctx, current))
			}
			if strings.HasSuffix(mode, "expired") {
				w.Checkpoint.Now = func() time.Time { return request.CreationTimestamp.Add(time.Hour) }
			}
			w.Checkpoint.AgentPodUID = "replacement-agent"
			w.Runtime.Importer.Runner = func(context.Context, string, ...string) ([]byte, error) {
				t.Error("missing-journal recovery replayed import")
				return nil, errors.New("import forbidden")
			}
			current = executorMapping(t, w, client.ObjectKeyFromObject(request))
			err := w.ProcessMapping(ctx, current)
			j := WarmJournal{RootDir: filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals")}
			if mode == "pending-expired" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				failed := executorMapping(t, w, client.ObjectKeyFromObject(request))
				require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, failed.Status.Phase)
				require.True(t, failed.Status.CleanupPending)
				require.Equal(t, current.Status.OperationID, failed.Status.OperationID)
				require.Equal(t, current.Status.Deadline, failed.Status.Deadline)
				require.Equal(t, current.Finalizers, failed.Finalizers)
				_, loadErr := j.Load(ctx, r.Owner.Identity)
				require.True(t, os.IsNotExist(loadErr), "expired work resumed journal reconstruction")
				require.Len(t, store.images, 2)
				require.Contains(t, store.leases, r.Owner.LeaseID)
				// A subsequent Failed reconciliation has its own bounded budget
				// to verify positive commit proof and finish owned cleanup.
				require.NoError(t, w.ProcessMapping(ctx, failed))
			} else {
				require.NoError(t, err, "complete independent proof did not recover the missing journal")
			}
			got, loadErr := j.Load(ctx, r.Owner.Identity)
			require.NoError(t, loadErr)
			require.Equal(t, r.Owner, got.Owner)
			require.Equal(t, r.Content, got.Content)
			require.True(t, got.MutationsFinished)
			mapping := &sandboxv1alpha1.WarmMapping{}
			loadErr = w.Checkpoint.APIReader.Get(ctx, client.ObjectKeyFromObject(request), mapping)
			switch mode {
			case "deleting", "source-deleting", "source-delete-generation":
				require.True(t, apierrors.IsNotFound(loadErr))
				require.True(t, got.CleanupComplete)
				require.Empty(t, store.images)
			case "failed", "spec-changed":
				require.NoError(t, loadErr)
				require.NotEqual(t, sandboxv1alpha1.WarmMappingPhaseReady, mapping.Status.Phase)
				require.True(t, got.CleanupComplete)
				require.Empty(t, store.images)
			case "pending-expired":
				require.NoError(t, loadErr)
				require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, mapping.Status.Phase)
				require.False(t, mapping.Status.CleanupPending)
				require.True(t, got.CleanupComplete)
				require.Empty(t, store.images)
				require.NotContains(t, store.leases, r.Owner.LeaseID)
			default:
				require.NoError(t, loadErr)
				require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, mapping.Status.Phase)
				require.Len(t, store.images, 2)
			}
			require.Contains(t, store.leases, "source-retention")
		})
	}
}

func TestWarmJournalRecoveryRejectsIncompleteOrConflictingProof(t *testing.T) {
	for _, mode := range []string{"missing-marker", "foreign-marker", "bad-hash", "missing-main", "missing-lease", "corrupt-content", "legacy", "source-uid", "source-bytes", "measurement", "source-deleting-unretained", "corrupt-journal"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			w, request, store := warmExecutorFixture(t)
			require.NoError(t, w.ProcessMapping(ctx, request))
			current := executorMapping(t, w, client.ObjectKeyFromObject(request))
			r := executorRecord(t, w, current)
			path := removeWarmJournal(t, w, r)
			switch mode {
			case "missing-marker", "legacy":
				delete(store.images, warmCompletionRef(r))
			case "foreign-marker":
				store.images[warmCompletionRef(r)].Labels["sandbox.opensandbox.io/warm-uid"] = "foreign"
			case "bad-hash":
				store.images[warmCompletionRef(r)].Labels[warmCompletionLabel] = "v1:forged"
			case "missing-main":
				delete(store.images, r.Owner.ImageRef)
			case "missing-lease":
				delete(store.leases, r.Owner.LeaseID)
			case "corrupt-content":
				store.blobs[r.Content[0].Digest][0] ^= 1
			case "source-uid", "source-bytes", "source-deleting-unretained":
				source := &sandboxv1alpha1.SandboxSnapshot{}
				require.NoError(t, w.Checkpoint.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.SnapshotName}, source))
				if mode == "source-uid" {
					source.UID = "replaced-source"
					require.NoError(t, w.Checkpoint.Client.Update(ctx, source))
				} else if mode == "source-bytes" {
					index, err := FileArtifactPath(ArtifactRef{URI: source.Status.ArtifactURI, Digest: source.Status.ArchiveSha256, SizeBytes: source.Status.ArtifactSizeBytes, MediaType: source.Status.ArtifactMediaType})
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(index, []byte("changed source"), 0600))
				} else {
					source.Finalizers = []string{"test/foreign-preserve"}
					require.NoError(t, w.Checkpoint.Client.Update(ctx, source))
					require.NoError(t, w.Checkpoint.Client.Delete(ctx, source))
					require.NoError(t, w.Checkpoint.Client.Delete(ctx, current))
				}
			case "measurement":
				w.MeasureRuntime = func(context.Context, string) (WarmRuntimeMeasurement, error) {
					return WarmRuntimeMeasurement{}, errors.New("incompatible runtime")
				}
			case "corrupt-journal":
				require.NoError(t, os.WriteFile(path, []byte("broken existing journal"), 0600))
			}
			imageCount, leaseCount := len(store.images), len(store.leases)
			current = executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.Error(t, w.ProcessMapping(ctx, current))
			got := executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, got.Status.Phase)
			require.True(t, got.Status.CleanupPending)
			require.Contains(t, got.Finalizers, snapshotuse.WarmConsumerFinalizer)
			raw, err := os.ReadFile(path)
			if mode == "corrupt-journal" {
				require.NoError(t, err)
				require.Equal(t, "broken existing journal", string(raw))
			} else {
				require.True(t, os.IsNotExist(err), "rejected proof created a journal")
			}
			require.Len(t, store.images, imageCount)
			require.Len(t, store.leases, leaseCount)
		})
	}
}

type warmRecoveryReadClient struct {
	images.ImagesClient
	once func()
}

func (c *warmRecoveryReadClient) Get(ctx context.Context, r *images.GetImageRequest, opts ...grpc.CallOption) (*images.GetImageResponse, error) {
	if strings.HasPrefix(r.Name, "osb-warm-completed/") && c.once != nil {
		run := c.once
		c.once = nil
		run()
	}
	return c.ImagesClient.Get(ctx, r, opts...)
}

func TestWarmJournalRecoveryFencesLateJournalAndConsumerChanges(t *testing.T) {
	for _, mode := range []string{"journal-appears", "valid-journal-appears", "finalizer-lost", "operation-changed", "source-changed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			w, request, store := warmExecutorFixture(t)
			require.NoError(t, w.ProcessMapping(ctx, request))
			current := executorMapping(t, w, client.ObjectKeyFromObject(request))
			r := executorRecord(t, w, current)
			originalBytes, err := json.Marshal(r)
			require.NoError(t, err)
			path := removeWarmJournal(t, w, r)
			w.Runtime.Images = &warmRecoveryReadClient{ImagesClient: w.Runtime.Images, once: func() {
				switch mode {
				case "journal-appears":
					require.NoError(t, os.WriteFile(path, []byte("late independent evidence"), 0600))
				case "valid-journal-appears":
					require.NoError(t, os.WriteFile(path, originalBytes, 0600))
				case "finalizer-lost", "operation-changed":
					latest := executorMapping(t, w, client.ObjectKeyFromObject(request))
					if mode == "finalizer-lost" {
						latest.Finalizers = nil
						require.NoError(t, w.Checkpoint.Client.Update(ctx, latest))
					} else {
						latest.Status.OperationID = "replacement-operation"
						require.NoError(t, w.Checkpoint.Client.Status().Update(ctx, latest))
					}
				case "source-changed":
					source := &sandboxv1alpha1.SandboxSnapshot{}
					require.NoError(t, w.Checkpoint.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.SnapshotName}, source))
					source.Generation++
					require.NoError(t, w.Checkpoint.Client.Update(ctx, source))
				}
			}}
			require.Error(t, w.ProcessMapping(ctx, current))
			require.Nil(t, w.Runtime.Images.(*warmRecoveryReadClient).once, "runtime proof read was skipped")
			raw, err := os.ReadFile(path)
			if mode == "journal-appears" {
				require.NoError(t, err)
				require.Equal(t, "late independent evidence", string(raw))
			} else if mode == "valid-journal-appears" {
				require.NoError(t, err)
				require.Equal(t, originalBytes, raw)
			} else {
				require.True(t, os.IsNotExist(err))
			}
			require.Len(t, store.images, 2)
			require.Contains(t, store.leases, r.Owner.LeaseID)
		})
	}
}

func TestWarmJournalRecoveryProvenanceIsImmutable(t *testing.T) {
	w, request, _ := warmExecutorFixture(t)
	ctx := context.Background()
	require.NoError(t, w.ProcessMapping(ctx, request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	r := executorRecord(t, w, current)
	j := WarmJournal{RootDir: filepath.Join(w.Checkpoint.scratchDir(), ".warm-journals")}
	changed := r
	changed.CompletionRecovery = true
	require.Error(t, j.Save(ctx, changed), "normal history was relabeled as recovery")
	removeWarmJournal(t, w, r)
	require.NoError(t, w.ProcessMapping(ctx, current))
	r = executorRecord(t, w, executorMapping(t, w, client.ObjectKeyFromObject(request)))
	require.True(t, r.CompletionRecovery)
	changed = r
	changed.CompletionRecovery = false
	require.Error(t, j.Save(ctx, changed), "recovery history lost its no-replay fence")
	changed = r
	changed.CompletionFenceVersion = 0
	require.Error(t, j.Save(ctx, changed), "recovery accepted legacy protocol")
	got, err := j.Load(ctx, r.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, r, got)
}

func TestWarmJournalRecoveryResumesDurableReconstructionWithoutImport(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(map[bool]string{false: "sealed-intent", true: "started"}[started], func(t *testing.T) {
			ctx := context.Background()
			w, request, store := warmExecutorFixture(t)
			require.NoError(t, w.ProcessMapping(ctx, request))
			current := executorMapping(t, w, client.ObjectKeyFromObject(request))
			r := executorRecord(t, w, current)
			r.MutationsStarted, r.MutationsFinished = started, false
			raw, err := json.Marshal(r)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(raw, &fields))
			fields["completionRecovery"] = true
			raw, err = json.Marshal(fields)
			require.NoError(t, err)
			path := removeWarmJournal(t, w, r)
			require.NoError(t, os.WriteFile(path, raw, 0600))
			w.Runtime.Importer.Runner = func(context.Context, string, ...string) ([]byte, error) {
				t.Error("interrupted reconstruction replayed import")
				return nil, errors.New("import forbidden")
			}
			require.NoError(t, w.ProcessMapping(ctx, current))
			got := executorRecord(t, w, executorMapping(t, w, client.ObjectKeyFromObject(request)))
			require.True(t, got.MutationsFinished)
			// Lost proof after the first recovery save must never fall through
			// to normal Prepare, even if all content still exists.
			require.NoError(t, os.WriteFile(path, raw, 0600))
			delete(store.images, warmCompletionRef(r))
			require.Error(t, w.ProcessMapping(ctx, current))
			got = executorRecord(t, w, executorMapping(t, w, client.ObjectKeyFromObject(request)))
			require.False(t, got.MutationsFinished)
		})
	}
}
