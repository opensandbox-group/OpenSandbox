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

package fastsandboxnft

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/iptables"
	"github.com/alibaba/opensandbox/egress/pkg/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/nftnetlink"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/stretchr/testify/require"
)

func TestHotPathScriptsCompileToDirectNetlink(t *testing.T) {
	var scripts []string
	a := NewApplier(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	}, Options{MitmRedirectPort: 18081})

	ctx := context.Background()
	require.NoError(t, a.ApplyReset(ctx))
	_, ok, err := nftnetlink.CompileScript(scripts[0])
	require.NoError(t, err)
	require.False(t, ok, "ApplyReset should fall back to CLI")

	scripts = nil
	s := subject.FromSandboxUID("hot-1")
	att := testSlot("hot-1", "172.30.0.5")
	mitmFrag, err := iptables.MitmAddElementFragment(iptables.MitmRedirectEntry{
		SandboxIP: att.IP,
		Gateway:   att.Gateway,
	}, 18081)
	require.NoError(t, err)

	require.NoError(t, a.ApplyDenyFirstWithExtra(ctx, s, att, mitmFrag))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"10.99.0.0/24"},{"action":"allow","target":"example.com"},{"action":"deny","target":"192.0.2.1"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{
		{Addr: netip.MustParseAddr("93.184.216.34"), TTL: 120 * time.Second},
	}))
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("hot-1", "172.30.0.6")))
	require.NoError(t, a.Remove(ctx, s))

	require.Len(t, scripts, 5)
	names := []string{"ApplyDenyFirstWithExtra", "ApplyPolicy", "AddResolvedIPs", "ApplyDenyFirst(reset)", "Remove"}
	for i, script := range scripts {
		batch, compiled, compileErr := nftnetlink.CompileScript(script)
		require.NoError(t, compileErr, "%s failed compilation:\n%s", names[i], script)
		require.True(t, compiled, "%s must compile to direct netlink:\n%s", names[i], script)
		require.NotEmpty(t, batch.Messages, "%s emitted empty netlink batch", names[i])
	}
}
