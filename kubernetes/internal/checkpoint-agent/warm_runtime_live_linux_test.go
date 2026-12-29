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

	content "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

// This opt-in component acceptance requires a dedicated containerd daemon and
// a newly created namespace with generated checkpoint bytes. It never starts
// a task/container or reads a business snapshot.
func TestWarmRuntimeLiveNoUnpackAndOwnedCleanup(t *testing.T) {
	namespace := os.Getenv("OSB_TEST_WARM_RUNTIME_NAMESPACE")
	if namespace == "" {
		t.Skip("set an isolated OSB_TEST_WARM_RUNTIME_NAMESPACE to opt in")
	}
	require.Regexp(t, regexp.MustCompile(`^osep0015-warm-runtime-[a-z0-9-]{1,40}$`), namespace)
	address, err := mutationRuntimeTestAddress(os.Getenv("OSB_TEST_ISOLATED_CONTAINERD_SOCKET"))
	require.NoError(t, err)
	evidence := os.Getenv("OSB_TEST_WARM_RUNTIME_EVIDENCE_DIR")
	require.True(t, filepath.IsAbs(evidence) && filepath.Clean(evidence) == evidence && strings.HasPrefix(evidence, "/tmp/osep0015-warm-runtime-"), "an explicit task-owned evidence directory is required")
	require.NoError(t, validateRealDirectoryAncestors(evidence))
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_, r, layout, _ := warmRuntimeFixture(t)
	r.Owner.Identity.CRUID = "warm-live-" + uuid.NewString()
	r.Owner.Identity.OperationID = uuid.NewString()
	r.Owner.ImageRef = warmImageRef(r.Owner.Identity)
	r.Owner.LeaseID = warmLeaseID(r.Owner.Identity)
	r.Owner.Runtime.Namespace = namespace
	r.Owner.Runtime.Address = address
	r.Owner.WorkRoot = filepath.Join(evidence, r.Owner.Identity.CRUID)
	require.NoError(t, os.Mkdir(r.Owner.WorkRoot, 0o750))
	// Preserve generated transport and journal evidence even on a failed test;
	// Go's temporary fixture cleanup must not erase runtime ownership evidence.
	persistentLayout := filepath.Join(r.Owner.WorkRoot, "oci")
	require.NoError(t, os.MkdirAll(filepath.Join(persistentLayout, "blobs", "sha256"), 0o750))
	for _, relative := range []string{"index.json", "oci-layout"} {
		raw, err := os.ReadFile(filepath.Join(layout, relative))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(persistentLayout, relative), raw, 0o600))
	}
	for _, d := range r.Content {
		if d.MediaType == MediaTypeOCIIndex {
			continue
		}
		relative := filepath.Join("blobs", "sha256", strings.TrimPrefix(d.Digest, "sha256:"))
		raw, err := os.ReadFile(filepath.Join(layout, relative))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(persistentLayout, relative), raw, 0o600))
	}
	layout = persistentLayout
	x := &ContainerdWarmRuntime{Importer: &ContainerdOCIImporter{Address: r.Owner.Runtime.Address, Namespace: namespace, TarRunner: SparseTarRunner}}
	command := func(args ...string) string {
		t.Helper()
		output, err := execCommand(ctx, "ctr", append([]string{"--address", r.Owner.Runtime.Address}, args...)...)
		require.NoError(t, err, string(output))
		return string(output)
	}
	for _, existing := range strings.Fields(command("namespaces", "list", "-q")) {
		require.NotEqual(t, namespace, existing, "refuse to reuse an existing namespace")
	}
	command("namespaces", "create", namespace)
	capture := func(phase string) {
		t.Helper()
		observation := map[string]any{"phase": phase, "namespace": namespace, "atUTC": time.Now().UTC(), "imageIDs": strings.Fields(command("-n", namespace, "images", "list", "-q")), "leaseIDs": strings.Fields(command("-n", namespace, "leases", "list", "-q")), "taskIDs": strings.Fields(command("-n", namespace, "tasks", "list", "-q")), "containerIDs": strings.Fields(command("-n", namespace, "containers", "list", "-q"))}
		if phase == "prepared" {
			rpc, closeClient, err := x.clients(ctx, r.Owner)
			require.NoError(t, err)
			defer closeClient()
			rpcCtx := metadata.AppendToOutgoingContext(ctx, "containerd-namespace", namespace)
			image, err := rpc.images.Get(rpcCtx, &images.GetImageRequest{Name: r.Owner.ImageRef})
			require.NoError(t, err)
			leaseList, err := rpc.leases.List(rpcCtx, &leases.ListRequest{})
			require.NoError(t, err)
			require.Len(t, leaseList.Leases, 1)
			resources, err := rpc.leases.ListResources(rpcCtx, &leases.ListResourcesRequest{ID: r.Owner.LeaseID})
			require.NoError(t, err)
			require.Len(t, resources.Resources, 3)
			want, got := map[string]bool{}, map[string]bool{}
			infos := []*content.Info{}
			for _, d := range r.Content {
				want[d.Digest] = true
				info, err := rpc.content.Info(rpcCtx, &content.InfoRequest{Digest: d.Digest})
				require.NoError(t, err)
				require.Equal(t, d.Digest, info.Info.Digest)
				require.Equal(t, d.SizeBytes, info.Info.Size)
				infos = append(infos, info.Info)
			}
			for _, item := range resources.Resources {
				require.Equal(t, "content", item.Type)
				got[item.ID] = true
			}
			require.Equal(t, want, got)
			require.Equal(t, r.Owner.ImageRef, image.Image.Name)
			require.Equal(t, r.Owner.Binding.ArtifactDigest, image.Image.Target.Digest)
			require.Equal(t, r.Owner.Identity.CRUID, image.Image.Labels["sandbox.opensandbox.io/warm-uid"])
			require.Equal(t, r.Owner.Binding.SnapshotUID, leaseList.Leases[0].Labels["sandbox.opensandbox.io/snapshot-uid"])
			observation["image"], observation["lease"], observation["resources"], observation["contents"] = image.Image, leaseList.Leases[0], resources.Resources, infos
		}
		raw, err := json.MarshalIndent(observation, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(r.Owner.WorkRoot, phase+"-runtime.json"), raw, 0o600))
	}
	capture("before")
	journal := WarmJournal{RootDir: filepath.Join(r.Owner.WorkRoot, ".warm-journals")}
	unlock, err := acquireCleanupLock(ctx, r.Owner.WorkRoot, "warm-map-"+r.Owner.Identity.CRUID)
	require.NoError(t, err)
	defer unlock()
	r.MutationsStarted = false
	require.NoError(t, journal.Save(ctx, r))
	r.MutationsStarted = true
	require.NoError(t, journal.Save(ctx, r))
	start := time.Now()
	require.NoError(t, x.Prepare(ctx, r, layout))
	t.Logf("real no-unpack preparation elapsed=%s namespace=%s", time.Since(start), namespace)
	r.MutationsFinished = true
	require.NoError(t, journal.Save(ctx, r))
	for _, kind := range []string{"tasks", "containers"} {
		require.Empty(t, strings.TrimSpace(command("-n", namespace, kind, "list", "-q")))
	}
	require.Equal(t, []string{r.Owner.ImageRef}, strings.Fields(command("-n", namespace, "images", "list", "-q")))
	start = time.Now()
	require.NoError(t, x.Verify(ctx, r))
	t.Logf("real image/content/lease verification elapsed=%s", time.Since(start))
	capture("prepared")
	r.CleanupStarted = true
	require.NoError(t, journal.Save(ctx, r))
	start = time.Now()
	require.NoError(t, x.Cleanup(ctx, r))
	require.NoError(t, x.Cleanup(ctx, r))
	t.Logf("real owned image/lease cleanup elapsed=%s", time.Since(start))
	r.CleanupComplete = true
	require.NoError(t, journal.Save(ctx, r))
	require.Empty(t, strings.TrimSpace(command("-n", namespace, "images", "list", "-q")))
	require.Empty(t, strings.TrimSpace(command("-n", namespace, "leases", "list", "-q")))
	for _, kind := range []string{"tasks", "containers"} {
		require.Empty(t, strings.TrimSpace(command("-n", namespace, kind, "list", "-q")))
	}
	capture("cleaned")
	// Namespace removal is housekeeping; content is left to ordinary containerd
	// GC. If GC is still pending, retain the empty test namespace for inspection.
	output, err := execCommand(ctx, "ctr", "--address", r.Owner.Runtime.Address, "namespaces", "remove", namespace)
	if err != nil {
		t.Logf("test namespace retained pending GC: %s (%v)", namespace, err)
	} else {
		t.Logf("removed empty test namespace %s: %s", namespace, strings.TrimSpace(string(output)))
	}
}
