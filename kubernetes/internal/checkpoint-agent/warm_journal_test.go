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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/internal/snapshotuse"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func warmJournalFixture(t *testing.T) (WarmJournal, WarmRecord, *sandboxv1alpha1.WarmMapping) {
	t.Helper()
	start := metav1.NewTime(time.Date(2026, 11, 19, 1, 0, 0, 0, time.UTC))
	deadline := metav1.NewTime(start.Add(15 * time.Minute))
	mapping := &sandboxv1alpha1.WarmMapping{
		ObjectMeta: metav1.ObjectMeta{Name: "warm-a", Namespace: "test", UID: "warm-uid", Generation: 2, ResourceVersion: "7", Finalizers: []string{snapshotuse.WarmConsumerFinalizer}},
		Spec:       sandboxv1alpha1.WarmMappingSpec{SnapshotName: "snapshot-a", NodeName: "node-221"},
		Status: sandboxv1alpha1.WarmMappingStatus{
			OperationGeneration: 2, OperationID: "attempt-a", AgentPodUID: "agent-a", NodeName: "node-221", StartTime: &start, Deadline: &deadline,
			Binding: &sandboxv1alpha1.WarmSnapshotBinding{SnapshotName: "snapshot-a", SnapshotUID: "snapshot-uid", SnapshotGeneration: 1, SourceNodeName: "node-221", RuntimeClassName: "kata-canary", ManifestDigest: "sha256:" + strings.Repeat("a", 64), ArtifactDigest: "sha256:" + strings.Repeat("b", 64), ArtifactSizeBytes: 42},
		},
	}
	owner, err := warmOwnerFromMapping(mapping, "node-221", t.TempDir(), PublicationRuntime{Address: "/run/containerd/containerd.sock", Namespace: "k8s.io", Snapshotter: "devmapper"})
	require.NoError(t, err)
	return WarmJournal{RootDir: filepath.Join(owner.WorkRoot, ".warm-journals")}, WarmRecord{Version: 1, Owner: owner, Content: []WarmContent{
		{Digest: "sha256:" + strings.Repeat("b", 64), SizeBytes: 42, MediaType: MediaTypeOCIIndex},
		{Digest: "sha256:" + strings.Repeat("c", 64), SizeBytes: 100, MediaType: MediaTypeContainerdCheckpoint},
		{Digest: "sha256:" + strings.Repeat("d", 64), SizeBytes: 20, MediaType: MediaTypeContainerdCheckpointConfig},
	}}, mapping
}

// Removing the journal write or weakening its immutable-owner comparison must
// lose the restart record or permit the conflicting update below.
func TestWarmJournalPersistsImmutableOperationIntent(t *testing.T) {
	j, r, _ := warmJournalFixture(t)
	ctx := context.Background()
	require.NoError(t, j.Save(ctx, r))
	restarted := WarmJournal{RootDir: j.RootDir}
	got, err := restarted.Load(ctx, r.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, r, got)
	r.MutationsStarted = true
	require.NoError(t, restarted.Save(ctx, r))
	r.MutationsFinished = true
	require.NoError(t, restarted.Save(ctx, r))
	r.CleanupStarted = true
	require.NoError(t, restarted.Save(ctx, r))
	r.CleanupComplete = true
	require.NoError(t, restarted.Save(ctx, r))
	require.NoError(t, restarted.Save(ctx, r), "identical completion retry")
	raw, err := os.ReadFile(filepath.Join(j.RootDir, "warm-uid", "2", "attempt-a.json"))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "init_exec_token")
	require.NotContains(t, string(raw), "workload-token")
}

func TestWarmJournalRequiresSealedContentBeforeMutationStart(t *testing.T) {
	j, complete, _ := warmJournalFixture(t)
	pure := WarmRecord{Version: 1, Owner: complete.Owner, PreparationOnly: true}
	require.NoError(t, j.Save(context.Background(), pure))
	started := complete
	started.MutationsStarted = true
	require.Error(t, j.Save(context.Background(), started), "mutation began while sealing content")
	require.NoError(t, j.Save(context.Background(), complete))
	require.Error(t, j.Save(context.Background(), pure), "sealed content regressed to preparation-only")
	require.NoError(t, j.Save(context.Background(), started))
	pure.MutationsStarted = true
	require.Error(t, validateWarmRecord(pure), "preparation-only journal claimed runtime mutations")
}

// The bound source node records where sealed artifacts were published. It is
// not the execution node; the journal must persist and reload the separation.
func TestWarmJournalKeepsArtifactSourceDistinctFromExecutionNode(t *testing.T) {
	j, r, _ := warmJournalFixture(t)
	r.Owner.Binding.SourceNodeName = "node-220"
	r.Owner.NodeName = "node-219"
	require.NoError(t, validateWarmRecord(r))
	require.NoError(t, j.Save(context.Background(), r))
	got, err := j.Load(context.Background(), r.Owner.Identity)
	require.NoError(t, err)
	require.Equal(t, r, got)
}

func TestWarmJournalRejectsConflictingOrRegressingRecords(t *testing.T) {
	for _, mode := range []string{"node", "namespace", "mapping", "snapshot-uid", "snapshot-generation", "manifest", "artifact", "runtime-address", "runtime-namespace", "snapshotter", "work-root", "content-size", "content-digest", "lost-content", "lost-start", "lost-finish", "lost-cleanup", "lost-completion", "extended-deadline"} {
		t.Run(mode, func(t *testing.T) {
			j, r, _ := warmJournalFixture(t)
			require.NoError(t, j.Save(context.Background(), r))
			r.MutationsStarted = true
			require.NoError(t, j.Save(context.Background(), r))
			r.MutationsFinished = true
			require.NoError(t, j.Save(context.Background(), r))
			r.CleanupStarted = true
			require.NoError(t, j.Save(context.Background(), r))
			r.CleanupComplete = true
			require.NoError(t, j.Save(context.Background(), r))
			raw, err := json.Marshal(r)
			require.NoError(t, err)
			var changed WarmRecord
			require.NoError(t, json.Unmarshal(raw, &changed))
			switch mode {
			case "node":
				changed.Owner.NodeName = "other"
			case "namespace":
				changed.Owner.Namespace = "other"
			case "mapping":
				changed.Owner.MappingName = "other"
			case "snapshot-uid":
				changed.Owner.Binding.SnapshotUID = "other"
			case "snapshot-generation":
				changed.Owner.Binding.SnapshotGeneration++
			case "manifest":
				changed.Owner.Binding.ManifestDigest = "sha256:" + strings.Repeat("e", 64)
			case "artifact":
				changed.Owner.Binding.ArtifactSizeBytes++
			case "runtime-address":
				changed.Owner.Runtime.Address = "/other.sock"
			case "runtime-namespace":
				changed.Owner.Runtime.Namespace = "other"
			case "snapshotter":
				changed.Owner.Runtime.Snapshotter = "other"
			case "work-root":
				changed.Owner.WorkRoot += "-changed"
			case "content-size":
				changed.Content[1].SizeBytes++
			case "content-digest":
				changed.Content[1].Digest = "sha256:" + strings.Repeat("e", 64)
			case "lost-content":
				changed.Content = nil
			case "lost-start":
				changed.MutationsStarted = false
			case "lost-finish":
				changed.MutationsFinished = false
			case "lost-cleanup":
				changed.CleanupStarted = false
			case "lost-completion":
				changed.CleanupComplete = false
			case "extended-deadline":
				changed.Owner.Deadline = changed.Owner.Deadline.Add(time.Second)
			}
			require.Error(t, j.Save(context.Background(), changed))
			got, err := j.Load(context.Background(), r.Owner.Identity)
			require.NoError(t, err)
			require.Equal(t, r, got, "rejected save destroyed ownership evidence")
		})
	}
}

func TestWarmJournalRejectsCorruptPartialAndOversizedEvidence(t *testing.T) {
	for _, mode := range []string{"truncated", "trailing", "unknown-field", "oversize", "wrong-operation", "wrong-generation"} {
		t.Run(mode, func(t *testing.T) {
			j, r, _ := warmJournalFixture(t)
			require.NoError(t, j.Save(context.Background(), r))
			path := filepath.Join(j.RootDir, "warm-uid", "2", "attempt-a.json")
			raw, err := json.Marshal(r)
			require.NoError(t, err)
			switch mode {
			case "truncated":
				raw = raw[:len(raw)/2]
			case "trailing":
				raw = append(raw, []byte(" {}")...)
			case "unknown-field":
				raw = append([]byte(`{"untrusted":true,`), raw[1:]...)
			case "oversize":
				raw = []byte(strings.Repeat(" ", publicationRecordMaxBytes+1))
			case "wrong-operation":
				changed := r
				changed.Owner.Identity.Operation = OperationCheckpoint
				raw, err = json.Marshal(changed)
			case "wrong-generation":
				changed := r
				changed.Owner.Identity.Generation++
				raw, err = json.Marshal(changed)
			}
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			_, err = j.Load(context.Background(), r.Owner.Identity)
			require.Error(t, err)
			require.Error(t, j.Save(context.Background(), r))
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, raw, after)
		})
	}
}

func TestWarmJournalValidatesContentAndStateBeforeWriting(t *testing.T) {
	for _, mode := range []string{"empty-content", "partial-content", "duplicate", "wrong-index", "negative-size", "overflow", "unknown-media", "unordered", "finish-before-start", "cleanup-before-finish", "complete-before-cleanup", "relative-root", "wrong-journal-root", "relative-runtime", "empty-runtime", "foreign-image", "foreign-lease"} {
		t.Run(mode, func(t *testing.T) {
			j, r, _ := warmJournalFixture(t)
			switch mode {
			case "empty-content":
				r.Content = nil
			case "partial-content":
				r.Content = r.Content[:2]
			case "duplicate":
				r.Content[2].Digest = r.Content[1].Digest
			case "wrong-index":
				r.Content[0].SizeBytes++
			case "negative-size":
				r.Content[1].SizeBytes = -1
			case "overflow":
				r.Content[1].SizeBytes = int64(^uint64(0) >> 1)
			case "unknown-media":
				r.Content[1].MediaType = "application/foreign"
			case "unordered":
				r.Content[1], r.Content[2] = r.Content[2], r.Content[1]
			case "finish-before-start":
				r.MutationsFinished = true
			case "cleanup-before-finish":
				r.MutationsStarted, r.CleanupStarted = true, true
			case "complete-before-cleanup":
				r.MutationsStarted, r.MutationsFinished, r.CleanupComplete = true, true, true
			case "relative-root":
				r.Owner.WorkRoot = "relative"
			case "wrong-journal-root":
				j.RootDir += "-foreign"
			case "relative-runtime":
				r.Owner.Runtime.Address = "relative.sock"
			case "empty-runtime":
				r.Owner.Runtime.Namespace = ""
			case "foreign-image":
				r.Owner.ImageRef = "business/image:tag"
			case "foreign-lease":
				r.Owner.LeaseID = "business-lease"
			}
			require.Error(t, j.Save(context.Background(), r))
			_, err := os.Stat(j.RootDir)
			require.True(t, os.IsNotExist(err), "invalid intent created journal files")
		})
	}
}

func TestWarmJournalCancellationAndOperationIsolation(t *testing.T) {
	j, r, _ := warmJournalFixture(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, j.Save(canceled, r), context.Canceled)
	_, err := os.Stat(j.RootDir)
	require.True(t, os.IsNotExist(err))
	require.NoError(t, j.Save(context.Background(), r))
	_, err = j.Load(canceled, r.Owner.Identity)
	require.ErrorIs(t, err, context.Canceled)
	for _, identity := range []OperationIdentity{
		{CRUID: "other-uid", Generation: 2, Operation: OperationWarm, OperationID: "attempt-a"},
		{CRUID: "warm-uid", Generation: 3, Operation: OperationWarm, OperationID: "attempt-a"},
		{CRUID: "warm-uid", Generation: 2, Operation: OperationWarm, OperationID: "attempt-b"},
	} {
		_, err := j.Load(context.Background(), identity)
		require.True(t, os.IsNotExist(err))
		require.NotEqual(t, warmLeaseID(r.Owner.Identity), warmLeaseID(identity))
		require.NotEqual(t, warmImageRef(r.Owner.Identity), warmImageRef(identity))
	}
	for _, unsafe := range []string{"", ".", "..", "../escape", `..\escape`} {
		identity := r.Owner.Identity
		identity.CRUID = unsafe
		_, err := j.Load(context.Background(), identity)
		require.Error(t, err)
		identity = r.Owner.Identity
		identity.OperationID = unsafe
		_, err = j.Load(context.Background(), identity)
		require.Error(t, err)
	}
}

func TestWarmOperationRequiresPersistedConsumerBindingAndAbsoluteDeadline(t *testing.T) {
	for _, mode := range []string{"nil", "uid", "namespace", "resource-version", "finalizer", "deleting", "generation", "operation", "agent", "binding", "source-name", "node", "start", "deadline", "extended-deadline", "inverted-deadline", "image", "lease"} {
		t.Run(mode, func(t *testing.T) {
			_, r, mapping := warmJournalFixture(t)
			switch mode {
			case "nil":
				mapping = nil
			case "uid":
				mapping.UID = ""
			case "namespace":
				mapping.Namespace = ""
			case "resource-version":
				mapping.ResourceVersion = ""
			case "finalizer":
				mapping.Finalizers = nil
			case "deleting":
				now := metav1.Now()
				mapping.DeletionTimestamp = &now
			case "generation":
				mapping.Generation++
			case "operation":
				mapping.Status.OperationID = ""
			case "agent":
				mapping.Status.AgentPodUID = ""
			case "binding":
				mapping.Status.Binding = nil
			case "source-name":
				mapping.Spec.SnapshotName = "changed"
			case "node":
				mapping.Spec.NodeName = "node-219"
			case "start":
				mapping.Status.StartTime = nil
			case "deadline":
				mapping.Status.Deadline = nil
			case "extended-deadline":
				mapping.Status.Deadline = &metav1.Time{Time: mapping.Status.StartTime.Add(16 * time.Minute)}
			case "inverted-deadline":
				mapping.Status.Deadline = mapping.Status.StartTime.DeepCopy()
			case "image":
				mapping.Status.ImageRef = "foreign/image:tag"
			case "lease":
				mapping.Status.LeaseID = "foreign-lease"
			}
			_, err := warmOwnerFromMapping(mapping, "node-221", r.Owner.WorkRoot, r.Owner.Runtime)
			require.Error(t, err, "unfenced consumer accepted")
		})
	}
}

// A completion receipt cannot be invented after effects without the earlier
// intent/start record having survived. Skipping the previous-record check must
// make these fail even though each proposed record is internally consistent.
func TestWarmJournalRequiresDurableIntentBeforeProgress(t *testing.T) {
	for _, mode := range []string{"initial-started", "initial-finished", "initial-cleanup", "initial-complete", "skip-start", "skip-finish", "skip-cleanup"} {
		t.Run(mode, func(t *testing.T) {
			j, r, _ := warmJournalFixture(t)
			ctx := context.Background()
			if strings.HasPrefix(mode, "skip-") {
				require.NoError(t, j.Save(ctx, r))
			}
			if mode == "skip-finish" || mode == "skip-cleanup" {
				r.MutationsStarted = true
				require.NoError(t, j.Save(ctx, r))
			}
			if mode == "skip-cleanup" {
				r.MutationsFinished = true
				require.NoError(t, j.Save(ctx, r))
			}
			r.MutationsStarted = true
			if mode != "initial-started" {
				r.MutationsFinished = true
			}
			if mode == "initial-cleanup" || mode == "initial-complete" || mode == "skip-finish" || mode == "skip-cleanup" {
				r.CleanupStarted = true
			}
			if mode == "initial-complete" || mode == "skip-cleanup" {
				r.CleanupComplete = true
			}
			require.Error(t, j.Save(ctx, r), "progress was accepted without durable earlier intent")
		})
	}
}

func TestWarmJournalRejectsSymlinkOwnershipPaths(t *testing.T) {
	for _, mode := range []string{"root", "uid", "record"} {
		t.Run(mode, func(t *testing.T) {
			j, r, _ := warmJournalFixture(t)
			outside := t.TempDir()
			preserved := filepath.Join(outside, "preserved")
			require.NoError(t, os.WriteFile(preserved, []byte("preserve"), 0o600))
			path, target := j.RootDir, outside
			if mode == "uid" {
				require.NoError(t, os.MkdirAll(j.RootDir, 0o700))
				path = filepath.Join(j.RootDir, "warm-uid")
			}
			if mode == "record" {
				require.NoError(t, os.MkdirAll(filepath.Join(j.RootDir, "warm-uid", "2"), 0o700))
				path, target = filepath.Join(j.RootDir, "warm-uid", "2", "attempt-a.json"), preserved
			}
			if err := os.Symlink(target, path); err != nil {
				t.Skipf("symlink unavailable on this host: %v", err)
			}
			require.Error(t, j.Save(context.Background(), r))
			_, err := j.Load(context.Background(), r.Owner.Identity)
			require.Error(t, err)
			raw, err := os.ReadFile(preserved)
			require.NoError(t, err)
			require.Equal(t, "preserve", string(raw))
		})
	}
}
