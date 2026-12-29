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

//go:build linux

package checkpointagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// This component acceptance runs real containerd import/cleanup through the
// full executor with generated publications and a process-local Kubernetes API,
// runtime measurement and source-disk lease service. It is not deployed CR or
// real Guest restoration acceptance.
func TestWarmExecutorLiveReadyAndOwnedDeletion(t *testing.T) {
	namespace := os.Getenv("OSB_TEST_WARM_EXECUTOR_NAMESPACE")
	if namespace == "" {
		t.Skip("set an isolated OSB_TEST_WARM_EXECUTOR_NAMESPACE to opt in")
	}
	require.Regexp(t, regexp.MustCompile(`^osep0015-warm-executor-[a-z0-9-]{1,40}$`), namespace)
	address, err := mutationRuntimeTestAddress(os.Getenv("OSB_TEST_ISOLATED_CONTAINERD_SOCKET"))
	require.NoError(t, err)
	evidence := os.Getenv("OSB_TEST_WARM_EXECUTOR_EVIDENCE_DIR")
	require.True(t, filepath.IsAbs(evidence) && filepath.Clean(evidence) == evidence && strings.HasPrefix(evidence, "/tmp/osep0015-warm-executor-"))
	require.NoError(t, validateRealDirectoryAncestors(evidence))
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	w, request := warmClaimFixtureWithRuntime(t, PublicationRuntime{Address: address, Namespace: namespace, Snapshotter: "devmapper"}, namespace)
	w.Checkpoint.OCIImporter = &ContainerdOCIImporter{Address: address, Namespace: namespace, TarRunner: SparseTarRunner}
	w.Runtime = &ContainerdWarmRuntime{Importer: w.Checkpoint.OCIImporter}
	command := func(args ...string) string {
		t.Helper()
		output, err := execCommand(ctx, "ctr", append([]string{"--address", address}, args...)...)
		require.NoError(t, err, "%s", output)
		return string(output)
	}
	for _, existing := range strings.Fields(command("namespaces", "list", "-q")) {
		require.NotEqual(t, namespace, existing, "refuse to reuse an existing namespace")
	}
	command("namespaces", "create", namespace)
	write := func(name string, value any) {
		t.Helper()
		raw, err := json.MarshalIndent(value, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(evidence, name+".json"), raw, 0o600))
	}
	capture := func(phase string) {
		t.Helper()
		objects := map[string]any{"atUTC": time.Now().UTC(), "phase": phase, "namespace": namespace}
		for _, kind := range []string{"images", "leases", "tasks", "containers"} {
			ids := strings.Fields(command("-n", namespace, kind, "list", "-q"))
			objects[kind] = ids
			if kind == "tasks" || kind == "containers" || phase != "ready" {
				require.Empty(t, ids)
			} else if kind == "images" {
				require.Len(t, ids, 2)
			} else {
				require.Len(t, ids, 1)
			}
		}
		write(phase+"-runtime", objects)
	}
	capture("before")
	start := time.Now()
	require.NoError(t, w.ProcessMapping(ctx, request))
	prepareTime := time.Since(start)
	ready := executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
	write("ready-mapping", ready)
	r := executorRecord(t, w, ready)
	write("ready-journal", r)
	require.True(t, r.MutationsFinished)
	require.NoError(t, w.Runtime.Verify(ctx, r))
	rpc, closeClient, err := w.Runtime.clients(ctx, r.Owner)
	require.NoError(t, err)
	defer closeClient()
	resources, err := rpc.leases.ListResources(metadata.AppendToOutgoingContext(ctx, "containerd-namespace", namespace), &leases.ListResourcesRequest{ID: r.Owner.LeaseID})
	require.NoError(t, err)
	require.Len(t, resources.Resources, 3)
	write("ready-lease-resources", resources)
	capture("ready")
	interrupted, _ := loseWarmCompletionReceipt(t, w, ready)
	w.Checkpoint.AgentPodUID = "replacement-live-agent"
	start = time.Now()
	require.NoError(t, w.ProcessMapping(ctx, interrupted))
	recoverTime := time.Since(start)
	ready = executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
	write("recovered-mapping", ready)
	write("recovered-journal", executorRecord(t, w, ready))
	removeWarmJournal(t, w, executorRecord(t, w, ready))
	start = time.Now()
	require.NoError(t, w.ProcessMapping(ctx, ready))
	journalRecoverTime := time.Since(start)
	ready = executorMapping(t, w, client.ObjectKeyFromObject(request))
	require.Equal(t, sandboxv1alpha1.WarmMappingPhaseReady, ready.Status.Phase)
	write("journal-recovered-mapping", ready)
	write("journal-recovered-receipt", executorRecord(t, w, ready))
	start = time.Now()
	require.NoError(t, w.ProcessMapping(ctx, ready))
	verifyTime := time.Since(start)
	// The source is retained by its cleanup finalizer while the consumer is
	// removed. This is process-local API state, not a cluster source deletion.
	source := &sandboxv1alpha1.SandboxSnapshot{}
	require.NoError(t, w.Checkpoint.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.SnapshotName}, source))
	source.Finalizers = append(source.Finalizers, nodeSnapshotCleanupFinalizer)
	require.NoError(t, w.Checkpoint.Client.Update(ctx, source))
	require.NoError(t, w.Checkpoint.Client.Delete(ctx, source))
	removeWarmJournal(t, w, executorRecord(t, w, ready))
	require.NoError(t, w.Checkpoint.Client.Delete(ctx, ready))
	deleting := executorMapping(t, w, client.ObjectKeyFromObject(ready))
	start = time.Now()
	require.NoError(t, w.ProcessMapping(ctx, deleting))
	cleanupTime := time.Since(start)
	got := &sandboxv1alpha1.WarmMapping{}
	err = w.Checkpoint.APIReader.Get(ctx, client.ObjectKeyFromObject(ready), got)
	require.Error(t, err)
	require.NoError(t, client.IgnoreNotFound(err))
	journal := WarmJournal{RootDir: filepath.Join(r.Owner.WorkRoot, ".warm-journals")}
	completed, err := journal.Load(ctx, r.Owner.Identity)
	require.NoError(t, err)
	require.True(t, completed.CleanupComplete)
	write("completed-journal", completed)
	capture("cleaned")
	command("namespaces", "remove", namespace)
	write("executor-timing", map[string]any{"missingJournalRecoveryMillis": float64(journalRecoverTime) / float64(time.Millisecond), "completionRecoveryMillis": float64(recoverTime) / float64(time.Millisecond), "prepareToReadyMillis": float64(prepareTime) / float64(time.Millisecond), "readyRevalidationMillis": float64(verifyTime) / float64(time.Millisecond), "ownedDeletionMillis": float64(cleanupTime) / float64(time.Millisecond), "namespaceRemoved": namespace})
	t.Logf("executor Ready=%s revalidation=%s deletion=%s; removed isolated namespace %s", prepareTime, verifyTime, cleanupTime, namespace)
}
