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
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	containertypes "github.com/containerd/containerd/api/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Opt-in metadata-only canary. It creates one new image record in a dedicated
// namespace, with no imported content, task, container, VM, or Kubernetes Pod.
func TestImageCleanupLiveConditionalTarget(t *testing.T) {
	namespace := os.Getenv("OSB_TEST_IMAGE_CLEANUP_NAMESPACE")
	if namespace == "" {
		t.Skip("requires an explicit isolated image cleanup namespace")
	}
	require.Regexp(t, regexp.MustCompile(`^osb-cleanup-canary-[a-z0-9-]{8,64}$`), namespace)
	address, err := mutationRuntimeTestAddress(os.Getenv("OSB_TEST_ISOLATED_CONTAINERD_SOCKET"))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cleaner := ContainerdImageCleaner{Address: address, Namespace: namespace}
	rpc, closeClient, err := cleaner.client(ctx)
	require.NoError(t, err)
	defer closeClient()
	rpcCtx := metadata.AppendToOutgoingContext(ctx, "containerd-namespace", namespace)
	name := fmt.Sprintf("osb-cleanup-canary-%d", time.Now().UnixNano())
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(name)))
	artifact := ArtifactRef{URI: "file:///metadata-only-canary/index.json", Digest: digest, SizeBytes: 123, MediaType: MediaTypeOCIIndex}
	_, err = rpc.Create(rpcCtx, &images.CreateImageRequest{Image: &images.Image{Name: name, Target: &containertypes.Descriptor{Digest: digest, Size: 123, MediaType: MediaTypeOCIIndex}, Labels: map[string]string{"sandbox.opensandbox.io/cleanup-canary": namespace}}})
	require.NoError(t, err)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if err := cleaner.Delete(cleanupCtx, name, artifact); err != nil {
			t.Errorf("cleanup isolated canary image: %v", err)
		}
	}()
	wrong := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(name+"-other")))
	_, err = rpc.Delete(rpcCtx, &images.DeleteImageRequest{Name: name, Sync: true, Target: &containertypes.Descriptor{Digest: wrong}})
	require.Equal(t, codes.NotFound, status.Code(err), "runtime lacks target-conditional image deletion")
	current, err := rpc.Get(rpcCtx, &images.GetImageRequest{Name: name})
	require.NoError(t, err)
	require.Equal(t, digest, current.GetImage().GetTarget().GetDigest())
	require.NoError(t, cleaner.Delete(ctx, name, artifact))
	_, err = rpc.Get(rpcCtx, &images.GetImageRequest{Name: name})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.NoError(t, cleaner.Delete(ctx, name, artifact))
	t.Logf("verified target-conditional cleanup and idempotent absence in namespace %s", namespace)
}
