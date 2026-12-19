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
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/iptables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftnetlink"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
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

func TestQuarantineHotPathScriptsCompileToDirectNetlink(t *testing.T) {
	for _, tc := range []struct {
		name string
		ip1  string
		ip2  string
		gw   string
	}{
		{name: "ipv4", ip1: "172.30.0.10", ip2: "172.30.0.11", gw: "172.30.0.1"},
		{name: "ipv6", ip1: "fd33:1::10", ip2: "fd33:1::11", gw: "fd33:1::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var scripts []string
			quarantined := false
			a := NewApplier(func(_ context.Context, script string) ([]byte, error) {
				scripts = append(scripts, script)
				return nil, nil
			}, Options{
				SubjectQuarantine: true,
				MitmRedirectPort:  18081,
				QuarantineStatus: func(subject.Subject) (bool, error) {
					return quarantined, nil
				},
			})

			ctx := context.Background()
			require.NoError(t, a.ApplyReset(ctx))
			scripts = nil

			s := subject.FromSandboxUID("q-hot")
			att1 := actionhandler.NetworkAttachment{IP: netip.MustParseAddr(tc.ip1), Gateway: netip.MustParseAddr(tc.gw)}
			att2 := actionhandler.NetworkAttachment{IP: netip.MustParseAddr(tc.ip2), Gateway: netip.MustParseAddr(tc.gw)}

			require.NoError(t, a.ApplyDenyFirst(ctx, s, att1))
			require.NoError(t, a.Quarantine(ctx, s))
			quarantined = true
			require.NoError(t, a.ApplyDenyFirst(ctx, s, att2))
			require.NoError(t, a.Remove(ctx, s))

			require.Len(t, scripts, 4)
			names := []string{"ApplyDenyFirst", "Quarantine", "ApplyDenyFirst(rebind-quarantined)", "Remove(quarantined)"}
			for i, script := range scripts {
				batch, compiled, err := nftnetlink.CompileScript(script)
				require.NoError(t, err, "%s failed compilation:\n%s", names[i], script)
				require.True(t, compiled, "%s must compile to direct netlink:\n%s", names[i], script)
				require.NotEmpty(t, batch.Messages, "%s emitted empty netlink batch", names[i])
			}
		})
	}
}

func TestBatchedPolicyAndRefreshUsePreCompiledRunnerWithoutRecompile(t *testing.T) {
	ctx := context.Background()
	a := NewApplier(nil, Options{MitmRedirectPort: 18081})

	var (
		mu              sync.Mutex
		rawRunCalls     int
		policyExecCalls int
		elemExecCalls   int
		firstBlocked    = make(chan struct{})
		releaseFirst    = make(chan struct{})
		firstSeen       bool
	)
	now := time.Unix(1_700_000_000, 0)
	a.now = func() time.Time { return now }
	a.run = func(_ context.Context, script string) ([]byte, error) {
		mu.Lock()
		rawRunCalls++
		mu.Unlock()
		return nil, nil
	}
	a.runPolicyCompiled = func(_ context.Context, _ string, batch nftnetlink.CompiledBatch) ([]byte, error) {
		require.NotEmpty(t, batch.Messages)
		mu.Lock()
		policyExecCalls++
		block := !firstSeen
		if block {
			firstSeen = true
		}
		mu.Unlock()
		if block {
			close(firstBlocked)
			<-releaseFirst
		}
		return nil, nil
	}
	a.runElemCompiled = func(_ context.Context, _ string, batch nftnetlink.CompiledBatch) ([]byte, error) {
		require.NotEmpty(t, batch.Messages)
		mu.Lock()
		elemExecCalls++
		mu.Unlock()
		return nil, nil
	}

	subjs := []subject.Subject{
		subject.FromSandboxUID("single-compile-0"),
		subject.FromSandboxUID("single-compile-1"),
		subject.FromSandboxUID("single-compile-2"),
	}
	for i, s := range subjs {
		require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot(string(s), fmt.Sprintf("172.30.9.%d", i+2))))
	}
	mu.Lock()
	rawRunCalls = 0
	mu.Unlock()

	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"},{"action":"allow","target":"10.77.0.0/24"}]}`)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		require.NoError(t, a.ApplyPolicy(ctx, subjs[0], pol))
	}()
	<-firstBlocked
	for _, s := range subjs[1:] {
		wg.Add(1)
		go func(subj subject.Subject) {
			defer wg.Done()
			require.NoError(t, a.ApplyPolicy(ctx, subj, pol))
		}(s)
	}
	require.Eventually(t, func() bool {
		a.policyBatchMu.Lock()
		defer a.policyBatchMu.Unlock()
		return len(a.policyBatchQueue) == 2
	}, 3*time.Second, time.Millisecond)
	close(releaseFirst)
	wg.Wait()

	mu.Lock()
	require.Equal(t, 0, rawRunCalls, "ApplyPolicy must execute pre-compiled netlink batches without re-invoking a.run")
	require.Equal(t, 2, policyExecCalls, "expected 1 leader + 1 merged follower batch")
	mu.Unlock()

	dst := netip.MustParseAddr("93.184.216.34")
	for _, s := range subjs[:2] {
		require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{{Addr: dst, TTL: 60 * time.Second}}))
	}
	mu.Lock()
	rawRunCalls = 0
	mu.Unlock()

	now = now.Add(45 * time.Second)
	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		return []conntrackEntry{
			{src: netip.MustParseAddr("172.30.9.2"), dst: dst, state: "ESTABLISHED"},
			{src: netip.MustParseAddr("172.30.9.3"), dst: dst, state: "ESTABLISHED"},
		}, nil
	}
	a.refreshTick(ctx)

	mu.Lock()
	require.Equal(t, 0, rawRunCalls, "refreshTick must execute merged pre-compiled netlink batches without re-invoking a.run")
	require.Equal(t, 1, elemExecCalls)
	mu.Unlock()
}
