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
	images "github.com/containerd/containerd/api/services/images/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Recreate the crash window after the final runtime write and before the
// local completion receipt / Ready CAS. Rewriting only test-owned evidence
// deliberately bypasses the journal's monotonic-save protection.
func loseWarmCompletionReceipt(t *testing.T, w *WarmAgent, request *sandboxv1alpha1.WarmMapping) (*sandboxv1alpha1.WarmMapping, WarmRecord) {
	t.Helper()
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	record := executorRecord(t, w, current)
	record.MutationsFinished = false
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	journal := WarmJournal{RootDir: filepath.Join(record.Owner.WorkRoot, ".warm-journals")}
	path, err := journal.recordPath(record.Owner.Identity)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0600))
	current.Status.Phase = sandboxv1alpha1.WarmMappingPhasePending
	current.Status.ImageRef, current.Status.LeaseID = "", ""
	current.Status.CompletionTime = nil
	current.Status.SizeBytes = 0
	require.NoError(t, w.Checkpoint.Client.Status().Update(context.Background(), current))
	return executorMapping(t, w, client.ObjectKeyFromObject(request)), record
}

func TestWarmCompletionRecoversLostLocalReceiptWithoutReplay(t *testing.T) {
	for _, mode := range []string{"pending", "failed", "deleting"} {
		t.Run(mode, func(t *testing.T) {
			w, request, store := warmExecutorFixture(t)
			ctx := context.Background()
			require.NoError(t, w.ProcessMapping(ctx, request))
			current, record := loseWarmCompletionReceipt(t, w, request)
			if mode == "failed" {
				current.Status.Phase = sandboxv1alpha1.WarmMappingPhaseFailed
				current.Status.CleanupPending = true
				current.Status.ErrorCode = "WARM_OPERATION_UNCERTAIN"
				require.NoError(t, w.Checkpoint.Client.Status().Update(ctx, current))
			} else if mode == "deleting" {
				require.NoError(t, w.Checkpoint.Client.Delete(ctx, current))
			}
			current = executorMapping(t, w, client.ObjectKeyFromObject(request))
			w.Checkpoint.AgentPodUID = "replacement-agent"
			w.Runtime.Importer.Runner = func(context.Context, string, ...string) ([]byte, error) {
				t.Error("recovery replayed a runtime import")
				return nil, context.Canceled
			}
			require.NoError(t, w.ProcessMapping(ctx, current), "positive final runtime receipt was not adopted")
			completed, err := (WarmJournal{RootDir: filepath.Join(record.Owner.WorkRoot, ".warm-journals")}).Load(ctx, record.Owner.Identity)
			require.NoError(t, err)
			require.True(t, completed.MutationsFinished)
			if mode == "pending" {
				got := executorMapping(t, w, client.ObjectKeyFromObject(request))
				require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, got.Status.Phase)
				require.Equal(t, "replacement-agent", got.Status.AgentPodUID)
				require.Len(t, store.images, 2, "main image and final completion image")
				require.False(t, completed.CleanupStarted)
			} else {
				require.True(t, completed.CleanupComplete)
				require.Empty(t, store.images)
				require.NotContains(t, store.leases, record.Owner.LeaseID)
				require.Contains(t, store.leases, "source-retention")
				if mode == "deleting" {
					got := &sandboxv1alpha1.WarmMapping{}
					require.True(t, apierrors.IsNotFound(w.Checkpoint.APIReader.Get(ctx, client.ObjectKeyFromObject(request), got)))
				}
			}
		})
	}
}

func TestWarmCompletionRejectsAmbiguousRecoveryEvidence(t *testing.T) {
	for _, mode := range []string{"missing-marker", "foreign-marker", "marker-target", "marker-token", "missing-main", "missing-lease", "extra-resource", "corrupt-content", "legacy-journal"} {
		t.Run(mode, func(t *testing.T) {
			w, request, store := warmExecutorFixture(t)
			ctx := context.Background()
			require.NoError(t, w.ProcessMapping(ctx, request))
			current, record := loseWarmCompletionReceipt(t, w, request)
			markerRef := strings.Replace(record.Owner.ImageRef, "osb-warm/", "osb-warm-completed/", 1)
			if mode != "missing-marker" {
				require.Contains(t, store.images, markerRef)
			}
			switch mode {
			case "missing-marker":
				delete(store.images, markerRef)
			case "foreign-marker":
				store.images[markerRef].Labels["sandbox.opensandbox.io/warm-uid"] = "foreign"
			case "marker-target":
				store.images[markerRef].Target.Digest = "sha256:" + strings.Repeat("f", 64)
			case "marker-token":
				store.images[markerRef].Labels["sandbox.opensandbox.io/warm-completion"] = "forged"
			case "missing-main":
				delete(store.images, record.Owner.ImageRef)
			case "missing-lease":
				delete(store.leases, record.Owner.LeaseID)
			case "extra-resource":
				store.resources[record.Owner.LeaseID] = append(store.resources[record.Owner.LeaseID], store.resources["source-retention"][0])
			case "corrupt-content":
				store.blobs[record.Content[0].Digest][0] ^= 1
			case "legacy-journal":
				journal := WarmJournal{RootDir: filepath.Join(record.Owner.WorkRoot, ".warm-journals")}
				path, err := journal.recordPath(record.Owner.Identity)
				require.NoError(t, err)
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				var fields map[string]any
				require.NoError(t, json.Unmarshal(raw, &fields))
				delete(fields, "completionFenceVersion")
				raw, err = json.Marshal(fields)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, raw, 0600))
			}
			imagesBefore, leasesBefore := len(store.images), len(store.leases)
			require.Error(t, w.ProcessMapping(ctx, current))
			got := executorMapping(t, w, client.ObjectKeyFromObject(request))
			require.Equal(t, sandboxv1alpha1.WarmMappingPhaseFailed, got.Status.Phase)
			require.True(t, got.Status.CleanupPending)
			require.Contains(t, got.Finalizers, snapshotuse.WarmConsumerFinalizer)
			require.False(t, executorRecord(t, w, got).MutationsFinished)
			require.Len(t, store.images, imagesBefore, "uncertain recovery deleted evidence")
			require.Len(t, store.leases, leasesBefore)
		})
	}
}

type warmCompletionResponseClient struct {
	images.ImagesClient
}

func (c warmCompletionResponseClient) Create(ctx context.Context, r *images.CreateImageRequest, opts ...grpc.CallOption) (*images.CreateImageResponse, error) {
	response, err := c.ImagesClient.Create(ctx, r, opts...)
	if err == nil && strings.HasPrefix(r.Image.Name, "osb-warm-completed/") {
		return nil, status.Error(codes.Unavailable, "final runtime response lost after commit")
	}
	return response, err
}

func TestWarmCompletionRecoversLostFinalRuntimeResponse(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	original := w.Runtime.Images
	w.Runtime.Images = warmCompletionResponseClient{original}
	require.Error(t, w.ProcessMapping(context.Background(), request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	record := executorRecord(t, w, current)
	require.False(t, record.MutationsFinished)
	require.Len(t, store.images, 2)
	require.True(t, current.Status.CleanupPending)
	w.Runtime.Images = original
	w.Checkpoint.AgentPodUID = "replacement-agent"
	require.NoError(t, w.ProcessMapping(context.Background(), current))
	completed := executorRecord(t, w, executorMapping(t, w, client.ObjectKeyFromObject(request)))
	require.True(t, completed.MutationsFinished)
	require.True(t, completed.CleanupComplete)
	require.Empty(t, store.images)
	require.Contains(t, store.leases, "source-retention")
}

func TestWarmCompletionWaitsForLateFinalRuntimeCommit(t *testing.T) {
	w, request, store := warmExecutorFixture(t)
	entered, release, committed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	store.beforeImageCreate = func(ctx context.Context, r *images.CreateImageRequest) error {
		if !strings.HasPrefix(r.Image.Name, "osb-warm-completed/") {
			return nil
		}
		close(entered)
		<-release
		return nil
	}
	// The client's call ends while the server's final create still runs.
	original := w.Runtime.Images
	w.Runtime.Images = warmCompletionCanceledClient{ImagesClient: original, entered: entered}
	require.Error(t, w.ProcessMapping(context.Background(), request))
	current := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.False(t, executorRecord(t, w, current).MutationsFinished)
	require.Len(t, store.images, 1)
	w.Runtime.Images = original
	require.Error(t, w.ProcessMapping(context.Background(), current), "uncommitted final RPC was treated as finished")
	require.False(t, executorRecord(t, w, executorMapping(t, w, client.ObjectKeyFromObject(request))).MutationsFinished)
	store.mu.Lock()
	store.afterImageCreate = func(*images.Image) { close(committed) }
	store.mu.Unlock()
	close(release)
	select {
	case <-committed:
	case <-time.After(5 * time.Second):
		t.Fatal("late final create did not commit")
	}
	current = executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.NoError(t, w.ProcessMapping(context.Background(), current))
	require.True(t, executorRecord(t, w, executorMapping(t, w, client.ObjectKeyFromObject(request))).CleanupComplete)
	require.Empty(t, store.images)
}

type warmCompletionCanceledClient struct {
	images.ImagesClient
	entered <-chan struct{}
}

func (c warmCompletionCanceledClient) Create(ctx context.Context, r *images.CreateImageRequest, opts ...grpc.CallOption) (*images.CreateImageResponse, error) {
	if !strings.HasPrefix(r.Image.Name, "osb-warm-completed/") {
		return c.ImagesClient.Create(ctx, r, opts...)
	}
	callCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _, _ = c.ImagesClient.Create(callCtx, r, opts...); close(done) }()
	select {
	case <-c.entered:
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
	cancel()
	<-done
	return nil, status.Error(codes.Canceled, "client stopped while server commit was pending")
}

func TestWarmCompletionJournalProtocolIsImmutable(t *testing.T) {
	j, r, _ := warmJournalFixture(t)
	r.CompletionFenceVersion = 1
	require.NoError(t, j.Save(context.Background(), r))
	changed := r
	changed.CompletionFenceVersion = 0
	require.Error(t, j.Save(context.Background(), changed))
	changed.CompletionFenceVersion = 2
	require.Error(t, j.Save(context.Background(), changed))
	got, err := j.Load(context.Background(), r.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, r, got)
}
