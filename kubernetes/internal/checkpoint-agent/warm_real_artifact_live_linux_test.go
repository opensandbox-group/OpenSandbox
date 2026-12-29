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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	content "github.com/containerd/containerd/api/services/content/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// This is a real-artifact runtime ADAPTER acceptance, not a Kubernetes claim,
// publication/BOM acceptance, deployed WarmMapping Ready, or Guest restore.
// A retained journal supplies immutable artifact provenance only; new component
// ownership is persisted separately before touching an isolated runtime.
func TestWarmRuntimeLiveRealArtifactImportAndCleanup(t *testing.T) {
	namespace := os.Getenv("OSB_TEST_REAL_ARTIFACT_NAMESPACE")
	if namespace == "" {
		t.Skip("set OSB_TEST_REAL_ARTIFACT_NAMESPACE for isolated real-artifact acceptance")
	}
	require.Regexp(t, regexp.MustCompile(`^osep0015-real-artifact-[a-z0-9-]{1,40}$`), namespace)
	address, err := mutationRuntimeTestAddress(os.Getenv("OSB_TEST_ISOLATED_CONTAINERD_SOCKET"))
	require.NoError(t, err)
	evidence := os.Getenv("OSB_TEST_REAL_ARTIFACT_EVIDENCE_DIR")
	require.True(t, filepath.IsAbs(evidence) && filepath.Clean(evidence) == evidence && strings.HasPrefix(evidence, "/tmp/osep0015-real-artifact-"))
	require.NoError(t, validateRealDirectoryAncestors(evidence))
	layout := os.Getenv("OSB_TEST_REAL_ARTIFACT_LAYOUT")
	require.True(t, filepath.IsAbs(layout) && filepath.Clean(layout) == layout)
	raw, err := os.ReadFile(os.Getenv("OSB_TEST_REAL_ARTIFACT_SOURCE_JOURNAL"))
	require.NoError(t, err)
	var original WarmRecord
	require.NoError(t, json.Unmarshal(raw, &original))
	require.NoError(t, validateWarmRecord(original))
	require.True(t, original.MutationsFinished && !original.CleanupStarted)
	sourceSHA := sha256.Sum256(raw)
	write := func(name string, value any) {
		t.Helper()
		encoded, err := json.MarshalIndent(value, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(evidence, name+".json"), encoded, 0o600))
	}
	r := original
	r.Owner.Identity = OperationIdentity{CRUID: namespace, Generation: 1, Operation: OperationWarm, OperationID: namespace}
	r.Owner.Namespace, r.Owner.MappingName = namespace, namespace
	r.Owner.Runtime = PublicationRuntime{Address: address, Namespace: namespace, Snapshotter: "native"}
	r.Owner.WorkRoot = evidence
	r.Owner.ImageRef, r.Owner.LeaseID = warmImageRef(r.Owner.Identity), warmLeaseID(r.Owner.Identity)
	r.Owner.StartedAt = time.Now().UTC()
	r.Owner.Deadline = r.Owner.StartedAt.Add(900 * time.Second)
	r.MutationsStarted, r.MutationsFinished, r.CleanupStarted, r.CleanupComplete = false, false, false, false
	r.CompletionRecovery = false
	require.Equal(t, 1, r.CompletionFenceVersion)
	require.NoError(t, validateWarmRecord(r))
	write("provenance", map[string]any{"sourceJournalSHA256": hex.EncodeToString(sourceSHA[:]), "sourceOwner": original.Owner, "componentOwner": r.Owner, "layout": layout, "scope": "runtime adapter; no Kubernetes CR, claim or BOM measurement"})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	ctx = log.IntoContext(ctx, zap.New(zap.UseDevMode(true)))
	command := func(args ...string) string {
		t.Helper()
		output, err := execCommand(ctx, "ctr", append([]string{"--address", address}, args...)...)
		require.NoError(t, err, "%s", output)
		return string(output)
	}
	for _, existing := range strings.Fields(command("namespaces", "list", "-q")) {
		require.NotEqual(t, namespace, existing, "refuse to reuse an existing namespace")
	}
	importCalls := 0
	importer := &ContainerdOCIImporter{Address: address, Namespace: namespace, TarRunner: SparseTarRunner}
	importer.Runner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		importCalls++
		write("import-command", map[string]any{"binary": name, "args": args, "atUTC": time.Now().UTC()})
		return execCommand(ctx, name, args...)
	}
	x := &ContainerdWarmRuntime{Importer: importer}
	rpc, closeClient, err := x.clients(ctx, r.Owner)
	require.NoError(t, err)
	defer closeClient()
	rpcCtx := metadata.AppendToOutgoingContext(ctx, "containerd-namespace", namespace)
	for _, d := range r.Content {
		_, err := rpc.content.Info(rpcCtx, &content.InfoRequest{Digest: d.Digest})
		require.Equal(t, codes.NotFound, status.Code(err), "all real descriptors must be absent before import: %s", d.Digest)
	}
	write("missing-before", r.Content)
	command("namespaces", "create", namespace)
	capture := func(phase string, images, leases int) {
		t.Helper()
		objects := map[string]any{"atUTC": time.Now().UTC(), "phase": phase}
		for _, kind := range []string{"images", "leases", "tasks", "containers"} {
			ids := strings.Fields(command("-n", namespace, kind, "list", "-q"))
			objects[kind] = ids
			want := 0
			if kind == "images" {
				want = images
			}
			if kind == "leases" {
				want = leases
			}
			require.Len(t, ids, want)
		}
		write(phase+"-runtime", objects)
	}
	capture("before", 0, 0)
	journal := WarmJournal{RootDir: filepath.Join(evidence, ".warm-journals")}
	require.NoError(t, journal.Save(ctx, r))
	r.MutationsStarted = true
	require.NoError(t, journal.Save(ctx, r))
	start := time.Now()
	err = x.Prepare(ctx, r, layout)
	prepare := time.Since(start)
	write("prepare-result", map[string]any{"wallSeconds": prepare.Seconds(), "success": err == nil, "error": fmt.Sprint(err), "importCalls": importCalls, "atUTC": time.Now().UTC()})
	require.NoError(t, err)
	require.Equal(t, 1, importCalls)
	r.MutationsFinished = true
	require.NoError(t, journal.Save(ctx, r))
	write("prepared-record", r)
	capture("prepared", 2, 1)
	start = time.Now()
	require.NoError(t, x.Verify(ctx, r))
	verify := time.Since(start)
	resources, err := rpc.inspect(rpcCtx, r)
	require.NoError(t, err)
	require.Len(t, resources.resources, 3)
	write("verified-content", r.Content)
	r.CleanupStarted = true
	require.NoError(t, journal.Save(ctx, r))
	start = time.Now()
	require.NoError(t, x.Cleanup(ctx, r))
	cleanup := time.Since(start)
	require.NoError(t, x.Cleanup(ctx, r))
	r.CleanupComplete = true
	require.NoError(t, journal.Save(ctx, r))
	write("cleaned-record", r)
	capture("cleaned", 0, 0)
	command("namespaces", "remove", namespace)
	write("timing", map[string]any{"prepareSeconds": prepare.Seconds(), "verifySeconds": verify.Seconds(), "cleanupSeconds": cleanup.Seconds(), "importCalls": importCalls, "namespaceRemoved": namespace, "prepareDeadlineSeconds": 900})
	finalRaw, err := os.ReadFile(os.Getenv("OSB_TEST_REAL_ARTIFACT_SOURCE_JOURNAL"))
	require.NoError(t, err)
	require.Equal(t, raw, finalRaw, "retained source journal must remain byte-identical")
}
