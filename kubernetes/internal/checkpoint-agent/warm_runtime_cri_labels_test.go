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

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/stretchr/testify/require"
)

// CRI adds its managed label asynchronously to both operation images. This
// must not invalidate Prepare, subsequent verification, or owned cleanup.
func TestWarmRuntimeAcceptsCRIManagedImages(t *testing.T) {
	x, r, layout, s := warmRuntimeFixture(t)
	r.CompletionFenceVersion = 1
	s.afterImageCreate = func(item *images.Image) {
		s.images[item.Name].Labels["io.cri-containerd.image"] = "managed"
	}
	ctx := context.Background()
	require.NoError(t, x.Prepare(ctx, r, layout))
	require.NoError(t, x.Verify(ctx, r))
	r.MutationsFinished, r.CleanupStarted = true, true
	require.NoError(t, x.Cleanup(ctx, r))
	require.Empty(t, s.images)
	require.NotContains(t, s.leases, r.Owner.LeaseID)
	require.Contains(t, s.leases, "source-retention")
	require.Len(t, s.blobs, 3)
}

// Allowing the CRI label must not turn ownership into a subset comparison or
// relax completion receipts, descriptor checks, or lease lifetime checks.
func TestWarmRuntimeCRIManagedLabelPreservesFences(t *testing.T) {
	for _, mode := range []string{"main-owner", "main-extra", "main-managed-value", "main-target", "completion-owner", "completion-extra", "completion-managed-value", "completion-receipt", "lease-extra"} {
		t.Run(mode, func(t *testing.T) {
			x, r, layout, s := warmRuntimeFixture(t)
			r.CompletionFenceVersion = 1
			ctx := context.Background()
			require.NoError(t, x.Prepare(ctx, r, layout))
			main := s.images[r.Owner.ImageRef]
			marker := s.images[warmCompletionRef(r)]
			main.Labels["io.cri-containerd.image"] = "managed"
			marker.Labels["io.cri-containerd.image"] = "managed"
			switch mode {
			case "main-owner":
				delete(main.Labels, "sandbox.opensandbox.io/warm-uid")
			case "main-extra":
				main.Labels["foreign"] = "owner"
			case "main-managed-value":
				main.Labels["io.cri-containerd.image"] = "foreign"
			case "main-target":
				main.Target.Size++
			case "completion-owner":
				marker.Labels["sandbox.opensandbox.io/warm-uid"] = "foreign"
			case "completion-extra":
				marker.Labels["foreign"] = "owner"
			case "completion-managed-value":
				marker.Labels["io.cri-containerd.image"] = "foreign"
			case "completion-receipt":
				marker.Labels["sandbox.opensandbox.io/warm-completion"] = "forged"
			case "lease-extra":
				s.leases[r.Owner.LeaseID].Labels["io.cri-containerd.image"] = "managed"
			}
			require.Error(t, x.Verify(ctx, r))
			r.MutationsFinished, r.CleanupStarted = true, true
			require.Error(t, x.Cleanup(ctx, r))
			require.Len(t, s.images, 2)
			require.Contains(t, s.leases, r.Owner.LeaseID)
			require.Len(t, s.blobs, 3)
		})
	}
}
