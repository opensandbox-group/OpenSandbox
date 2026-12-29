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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftnetlink"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

func TestParseConntrackTCPEntries(t *testing.T) {
	data := []byte(`ipv4 2 tcp 6 431999 ESTABLISHED src=10.10.0.5 dst=1.1.1.1 sport=51234 dport=443 packets=1 bytes=60 src=1.1.1.1 dst=10.10.0.5 sport=443 dport=51234 [ASSURED] mark=0 zone=0 use=2
ipv4 2 tcp 6 30 TIME_WAIT src=10.10.0.5 dst=1.1.1.2 sport=51235 dport=443 packets=1 bytes=60 src=1.1.1.2 dst=10.10.0.5 sport=443 dport=51235 [ASSURED] mark=0 zone=0 use=2
ipv6 10 tcp 6 431999 SYN_SENT src=fd00::5 dst=2001:db8::1 sport=40000 dport=8080 packets=0 bytes=0 src=2001:db8::1 dst=fd00::5 sport=8080 dport=40000 [ASSURED] mark=0 zone=0 use=2
ipv4 2 udp 17 29 src=10.10.0.5 dst=10.0.0.1 sport=53234 dport=53 packets=1 bytes=60 src=10.0.0.1 dst=10.10.0.5 sport=53 dport=53234 [UNREPLIED] mark=0 zone=0 use=2
garbage line without fields
`)
	entries := parseConntrackTCPEntries(data)
	require.Len(t, entries, 3, "only TCP entries with parseable src/dst are kept")

	assert.Equal(t, "10.10.0.5", entries[0].src.String())
	assert.Equal(t, "1.1.1.1", entries[0].dst.String())
	assert.Equal(t, "ESTABLISHED", entries[0].state)

	assert.Equal(t, "TIME_WAIT", entries[1].state)

	assert.Equal(t, "fd00::5", entries[2].src.String())
	assert.Equal(t, "2001:db8::1", entries[2].dst.String())
	assert.Equal(t, "SYN_SENT", entries[2].state)
}

func TestActiveConntrackTCPState(t *testing.T) {
	for _, state := range []string{"ESTABLISHED", "SYN_SENT", "SYN_RECV", "FIN_WAIT", "CLOSE_WAIT", "CLOSING", "LAST_ACK"} {
		assert.True(t, activeConntrackTCPState(state), "%s must be active", state)
	}
	for _, state := range []string{"TIME_WAIT", "CLOSE", "LISTEN", "NONE", "UNKNOWN"} {
		assert.False(t, activeConntrackTCPState(state), "%s must not be active", state)
	}
}

func TestRefreshPlanRenewsActiveAndPrunes(t *testing.T) {
	now := time.Now()
	st := &refreshState{
		dyn: map[netip.Addr]time.Time{
			netip.MustParseAddr("1.1.1.1"): now.Add(60 * time.Second),  // active -> renew
			netip.MustParseAddr("2.2.2.2"): now.Add(-10 * time.Second), // expired, active -> renew
			netip.MustParseAddr("3.3.3.3"): now.Add(-10 * time.Second), // expired, idle -> prune
		},
		prev: nil,
	}
	active := map[netip.Addr]struct{}{
		netip.MustParseAddr("1.1.1.1"): {},
		netip.MustParseAddr("2.2.2.2"): {},
	}

	ips := st.plan(active, now)
	got := make(map[string]bool)
	for _, ip := range ips {
		got[ip.Addr.String()] = true
		require.Equal(t, time.Duration(dynSetTimeoutS)*time.Second, ip.TTL, "refresh re-adds with the full set timeout")
	}
	assert.True(t, got["1.1.1.1"], "active lease must be renewed")
	assert.True(t, got["2.2.2.2"], "expired-but-active lease must be renewed")
	assert.False(t, got["3.3.3.3"], "expired idle lease must be pruned, not refreshed")

	// the mirror now reflects the refresh
	assert.NotContains(t, st.dyn, netip.MustParseAddr("3.3.3.3"), "pruned lease must leave the mirror")
	assert.Equal(t, map[netip.Addr]struct{}{netip.MustParseAddr("1.1.1.1"): {}, netip.MustParseAddr("2.2.2.2"): {}}, st.prev)
}

func TestRefreshPlanFinalRefreshOnActivityEnd(t *testing.T) {
	now := time.Now()
	addr := netip.MustParseAddr("1.1.1.1")
	st := &refreshState{
		dyn:  map[netip.Addr]time.Time{addr: now.Add(300 * time.Second)},
		prev: map[netip.Addr]struct{}{addr: {}},
	}

	// connection closed between ticks: one final refresh makes the set
	// timeout the reconnect grace period
	ips := st.plan(nil, now)
	require.Len(t, ips, 1)
	assert.Equal(t, addr, ips[0].Addr)

	// next tick without activity and without a new lease: nothing to refresh
	st.dyn[addr] = now.Add(-1 * time.Second)
	assert.Empty(t, st.plan(nil, now.Add(2*time.Second)), "expired lease with no activity and no prior activity must not refresh")
	assert.NotContains(t, st.dyn, addr, "fully idle expired lease must be pruned")
}

func TestRefreshTickBucketsAndApplies(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	s1 := subject.FromSandboxUID("u-1")
	s2 := subject.FromSandboxUID("u-2")
	ctx := context.Background()
	require.NoError(t, a.ApplyDenyFirst(ctx, s1, testSlot("u-1", "10.0.0.5")))
	require.NoError(t, a.ApplyDenyFirst(ctx, s2, testSlot("u-2", "10.0.0.6")))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s1, pol))
	require.NoError(t, a.ApplyPolicy(ctx, s2, pol))

	// seed leases for both subjects (mirrors the dyn sets in the kernel)
	require.NoError(t, a.AddResolvedIPs(ctx, s1, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute}}))
	require.NoError(t, a.AddResolvedIPs(ctx, s2, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("2.2.2.2"), TTL: time.Minute}}))

	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		return []conntrackEntry{
			{src: netip.MustParseAddr("10.0.0.5"), dst: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"},
			{src: netip.MustParseAddr("10.0.0.6"), dst: netip.MustParseAddr("2.2.2.2"), state: "ESTABLISHED"},
			// unknown source: ignored (fail closed, no subject)
			{src: netip.MustParseAddr("10.0.0.99"), dst: netip.MustParseAddr("9.9.9.9"), state: "ESTABLISHED"},
			// inactive state: ignored
			{src: netip.MustParseAddr("10.0.0.5"), dst: netip.MustParseAddr("8.8.8.8"), state: "TIME_WAIT"},
		}, nil
	}

	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()

	var mirrored []string
	a.sandboxMir = func(_ context.Context, s subject.Subject, ips []nftables.ResolvedIP) error {
		for _, ip := range ips {
			mirrored = append(mirrored, string(s)+"="+ip.Addr.String())
		}
		return nil
	}
	a.refreshTick(ctx)

	scripts := runner.scripts
	require.Len(t, scripts, 1, "all subjects' refreshes are batched into ONE nft transaction")
	joined := scripts[0]
	require.Contains(t, joined, "1.1.1.1 timeout 360s")
	require.Contains(t, joined, "2.2.2.2 timeout 360s")
	assert.NotContains(t, joined, "8.8.8.8", "inactive connections must not refresh")
	assert.NotContains(t, joined, "9.9.9.9", "unknown sources must not refresh")
	require.Contains(t, joined, "subj_s_u_1_dyn_v4", "refresh must target the subject's dynamic sets")
	require.Contains(t, joined, "subj_s_u_2_dyn_v4")

	require.ElementsMatch(t, []string{"s-u-1=1.1.1.1", "s-u-2=2.2.2.2"}, mirrored, "sandbox mirror must receive the same refreshed IPs")
}

// TestRefreshTickPendingRedelivery: when the Pod apply succeeds but the
// sandbox mirror fails, the IPs become pending and the next tick redelivers
// them UNCONDITIONALLY (no conntrack activity required), so a transient
// mirror miss never leaves the subject self-locked until re-resolution.
func TestRefreshTickPendingRedelivery(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	s := subject.FromSandboxUID("u-1")
	ctx := context.Background()
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("u-1", "10.0.0.5")))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute}}))

	a.conntrack = func(context.Context) ([]conntrackEntry, error) { return nil, nil }
	mirrorFail := true
	a.sandboxMir = func(context.Context, subject.Subject, []nftables.ResolvedIP) error {
		if mirrorFail {
			return context.DeadlineExceeded
		}
		return nil
	}

	// tick 1: no active connections, nothing to refresh yet
	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()
	a.refreshTick(ctx)
	assert.Empty(t, runner.scripts, "no activity and no pending -> no refresh")

	// tick 2: an active connection appears; the mirror fails -> pending
	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		return []conntrackEntry{{src: netip.MustParseAddr("10.0.0.5"), dst: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"}}, nil
	}
	a.refreshTick(ctx)
	require.Len(t, runner.scripts, 1, "active connection refreshed")
	require.NotNil(t, a.states[s].pending, "failed mirror delivery must mark the IPs pending")

	// tick 3: connection gone, conntrack empty — pending forces redelivery
	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()
	a.conntrack = func(context.Context) ([]conntrackEntry, error) { return nil, nil }
	mirrorFail = false
	a.refreshTick(ctx)
	require.Len(t, runner.scripts, 1, "pending IPs must be redelivered without conntrack activity")
	require.Contains(t, runner.scripts[0], "1.1.1.1 timeout 360s")
	assert.Empty(t, a.states[s].pending, "successful redelivery clears the pending set")

	// tick 4: nothing owed anymore
	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()
	a.refreshTick(ctx)
	assert.Empty(t, runner.scripts)
}

func TestRefreshTickConntrackErrorClearsPrev(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	s := subject.FromSandboxUID("u-1")
	ctx := context.Background()
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("u-1", "10.0.0.5")))

	addr := netip.MustParseAddr("1.1.1.1")
	a.states[s] = &refreshState{
		dyn:  map[netip.Addr]time.Time{addr: time.Now().Add(30 * time.Second)},
		prev: map[netip.Addr]struct{}{addr: {}},
	}
	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		return nil, context.DeadlineExceeded
	}

	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()

	a.refreshTick(ctx)
	assert.Empty(t, runner.scripts, "no refresh without conntrack data")
	assert.Empty(t, a.states[s].prev, "previous activity must be cleared so no stale lease lingers")
}

func TestRefreshTickNoActiveConnectionsSkipsSubject(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	s := subject.FromSandboxUID("u-1")
	ctx := context.Background()
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("u-1", "10.0.0.5")))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute}}))

	a.conntrack = func(context.Context) ([]conntrackEntry, error) { return nil, nil }

	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()

	a.refreshTick(ctx)
	assert.Empty(t, runner.scripts, "no active connections -> no refresh scripts")
}

// TestRefreshTickUsesReboundDispatchIP: after a fencing rebind moved the
// subject IP (new attachment -> ApplyDenyFirst re-registration), the refresh
// bucketing must match conntrack entries against the NEW source IP —
// otherwise active connections from the new IP never renew their leases.
func TestRefreshTickUsesReboundDispatchIP(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	s := subject.FromSandboxUID("u-1")
	ctx := context.Background()
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("u-1", "10.0.0.5")))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute}}))

	// the subject's IP moved (rebind: deny-first re-registration wipes the
	// old leases, then the sandbox re-learns its DNS after re-activation)
	moved := testSlot("u-1", "10.0.0.7")
	require.NoError(t, a.ApplyDenyFirst(ctx, s, moved))
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute}}))

	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		return []conntrackEntry{
			{src: netip.MustParseAddr("10.0.0.7"), dst: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"},
		}, nil
	}

	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()

	a.refreshTick(ctx)
	require.Len(t, runner.scripts, 1, "the moved source IP must still bucket to the subject")
	require.Contains(t, runner.scripts[0], "1.1.1.1 timeout 360s")
}

func TestParseConntrackTCPLineActiveOnly(t *testing.T) {
	activeLine := []byte("ipv4 2 tcp 6 431999 ESTABLISHED src=10.10.0.5 dst=1.1.1.1 sport=51234 dport=443 packets=1 bytes=60 src=1.1.1.1 dst=10.10.0.5 sport=443 dport=51234 [ASSURED]")
	e, ok := parseConntrackTCPLine(activeLine, true)
	require.True(t, ok)
	assert.Equal(t, "10.10.0.5", e.src.String())
	assert.Equal(t, "1.1.1.1", e.dst.String())
	assert.Equal(t, "ESTABLISHED", e.state)

	timeWaitLine := []byte("ipv4 2 tcp 6 30 TIME_WAIT src=10.10.0.5 dst=1.1.1.2 sport=51235 dport=443")
	_, ok = parseConntrackTCPLine(timeWaitLine, true)
	assert.False(t, ok, "activeOnly must skip TIME_WAIT")

	udpLine := []byte("ipv4 2 udp 17 29 src=10.10.0.5 dst=10.0.0.1 sport=53234 dport=53")
	_, ok = parseConntrackTCPLine(udpLine, true)
	assert.False(t, ok, "UDP lines must be skipped")
}

func TestRefreshTickConntrackRunsOutsideApplierLock(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	ctx := context.Background()

	s1 := subject.FromSandboxUID("u-1")
	s2 := subject.FromSandboxUID("u-2")
	require.NoError(t, a.ApplyDenyFirst(ctx, s1, testSlot("u-1", "10.0.0.5")))
	require.NoError(t, a.ApplyDenyFirst(ctx, s2, testSlot("u-2", "10.0.0.6")))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s1, pol))
	require.NoError(t, a.ApplyPolicy(ctx, s2, pol))
	require.NoError(t, a.AddResolvedIPs(ctx, s1, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute}}))

	enteredConntrack := make(chan struct{})
	releaseConntrack := make(chan struct{})
	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		close(enteredConntrack)
		<-releaseConntrack
		return []conntrackEntry{
			{src: netip.MustParseAddr("10.0.0.5"), dst: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"},
		}, nil
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		a.refreshTick(ctx)
	}()

	<-enteredConntrack

	// While conntrack reading is blocked, concurrent ApplyPolicy and
	// AddResolvedIPs must not block on a.mu.
	opDone := make(chan error, 1)
	go func() {
		if err := a.ApplyPolicy(ctx, s2, pol); err != nil {
			opDone <- err
			return
		}
		opDone <- a.AddResolvedIPs(ctx, s2, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("2.2.2.2"), TTL: time.Minute}})
	}()

	select {
	case err := <-opDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		close(releaseConntrack)
		t.Fatal("concurrent ApplyPolicy/AddResolvedIPs blocked while refreshTick was reading conntrack")
	}

	close(releaseConntrack)
	<-done
}

func TestRefreshTickChunksLargeScaleWithinNetlinkBudget(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	ctx := context.Background()

	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)

	const totalSubjects = 512
	entries := make([]conntrackEntry, 0, totalSubjects)
	expectedSets := make([]string, 0, totalSubjects)
	for i := 0; i < totalSubjects; i++ {
		uid := fmt.Sprintf("sbx-%032x", i)
		s := subject.FromSandboxUID(uid)
		srcIP := fmt.Sprintf("10.10.%d.%d", i/250, (i%250)+2)
		dstIP := fmt.Sprintf("198.51.%d.%d", i/250, (i%250)+1)
		require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot(uid, srcIP)))
		require.NoError(t, a.ApplyPolicy(ctx, s, pol))
		require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{
			{Addr: netip.MustParseAddr(dstIP), TTL: time.Minute},
		}))
		entries = append(entries, conntrackEntry{
			src:   netip.MustParseAddr(srcIP),
			dst:   netip.MustParseAddr(dstIP),
			state: "ESTABLISHED",
		})
		expectedSets = append(expectedSets, dynSetName(s, "v4"))
	}

	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		return entries, nil
	}

	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()

	a.refreshTick(ctx)

	runner.mu.Lock()
	scripts := append([]string(nil), runner.scripts...)
	runner.mu.Unlock()

	require.Greater(t, len(scripts), 1, "512 active subjects must split into multiple bounded refresh chunks")
	for i, script := range scripts {
		batch, ok, compileErr := nftnetlink.CompileScript(script)
		require.NoError(t, compileErr, "chunk %d failed netlink compile", i)
		require.True(t, ok, "chunk %d exceeded direct netlink budget and would fall back to CLI", i)
		require.NotEmpty(t, batch.Messages)
	}

	combined := strings.Join(scripts, "\n")
	for _, setName := range expectedSets {
		require.Contains(t, combined, setName, "every active subject must be refreshed")
	}
}

func TestRefreshTickSplitsByWireBytesBudget(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	a.maxRefreshBatch = 100
	a.maxRefreshBytes = 1024 // forces splitting well below maxRefreshBatch
	ctx := context.Background()

	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)

	var entries []conntrackEntry
	for i := 0; i < 10; i++ {
		uid := fmt.Sprintf("wire-%02d", i)
		s := subject.FromSandboxUID(uid)
		srcIP := fmt.Sprintf("10.20.0.%d", i+2)
		dstIP := fmt.Sprintf("203.0.113.%d", i+1)
		require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot(uid, srcIP)))
		require.NoError(t, a.ApplyPolicy(ctx, s, pol))
		require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{
			{Addr: netip.MustParseAddr(dstIP), TTL: time.Minute},
		}))
		entries = append(entries, conntrackEntry{
			src:   netip.MustParseAddr(srcIP),
			dst:   netip.MustParseAddr(dstIP),
			state: "ESTABLISHED",
		})
	}
	a.conntrack = func(context.Context) ([]conntrackEntry, error) { return entries, nil }

	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()

	a.refreshTick(ctx)

	runner.mu.Lock()
	scripts := append([]string(nil), runner.scripts...)
	runner.mu.Unlock()

	require.Greater(t, len(scripts), 2, "wire byte cap must split refresh into multiple chunks")
	for i, script := range scripts {
		wire, ok := nftnetlink.EstimateInnerWireBytes(script)
		require.True(t, ok, "chunk %d must compile", i)
		require.LessOrEqual(t, wire+nftnetlink.BatchEnvelopeWireBytes, a.maxRefreshBytes, "chunk %d exceeded maxRefreshBytes", i)
	}
}

func TestRefreshTickDoesNotResurrectRevokedSubjectsBetweenChunks(t *testing.T) {
	cases := []struct {
		name   string
		revoke func(t *testing.T, a *Applier, ctx context.Context, target subject.Subject)
	}{
		{
			name: "Remove between chunks",
			revoke: func(t *testing.T, a *Applier, ctx context.Context, target subject.Subject) {
				require.NoError(t, a.Remove(ctx, target))
			},
		},
		{
			name: "ApplyDenyFirst reset between chunks",
			revoke: func(t *testing.T, a *Applier, ctx context.Context, target subject.Subject) {
				require.NoError(t, a.ApplyDenyFirst(ctx, target, testSlot(string(target), "10.30.0.99")))
			},
		},
		{
			name: "ApplyAlwaysRulesReload between chunks",
			revoke: func(t *testing.T, a *Applier, ctx context.Context, _ subject.Subject) {
				require.NoError(t, a.ApplyAlwaysRulesReload(ctx, nil, nil))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s1 := subject.FromSandboxUID("u-1")
			s2 := subject.FromSandboxUID("u-2")
			set1 := dynSetName(s1, "v4")
			set2 := dynSetName(s2, "v4")

			var (
				mu             sync.Mutex
				refreshScripts []string
				inRefresh      bool
				firstSubj      subject.Subject
			)

			a := NewApplier(func(_ context.Context, script string) ([]byte, error) {
				mu.Lock()
				active := inRefresh
				mu.Unlock()
				isDynRefresh := strings.Contains(script, "add element inet "+TableName+" "+set1) ||
					strings.Contains(script, "add element inet "+TableName+" "+set2)
				if active && isDynRefresh && strings.Contains(script, "timeout 360s") {
					mu.Lock()
					refreshScripts = append(refreshScripts, script)
					if len(refreshScripts) == 1 {
						if strings.Contains(script, set1) {
							firstSubj = s1
						} else {
							firstSubj = s2
						}
					}
					mu.Unlock()
				}
				return nil, nil
			})
			a.maxRefreshBatch = 1

			ctx := context.Background()
			pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
			require.NoError(t, err)
			require.NoError(t, a.ApplyDenyFirst(ctx, s1, testSlot("u-1", "10.30.0.5")))
			require.NoError(t, a.ApplyDenyFirst(ctx, s2, testSlot("u-2", "10.30.0.6")))
			require.NoError(t, a.ApplyPolicy(ctx, s1, pol))
			require.NoError(t, a.ApplyPolicy(ctx, s2, pol))
			require.NoError(t, a.AddResolvedIPs(ctx, s1, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute}}))
			require.NoError(t, a.AddResolvedIPs(ctx, s2, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("2.2.2.2"), TTL: time.Minute}}))

			a.conntrack = func(context.Context) ([]conntrackEntry, error) {
				return []conntrackEntry{
					{src: netip.MustParseAddr("10.30.0.5"), dst: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"},
					{src: netip.MustParseAddr("10.30.0.6"), dst: netip.MustParseAddr("2.2.2.2"), state: "ESTABLISHED"},
				}, nil
			}

			var revokedSubj subject.Subject
			revokedOnce := false
			a.afterRefreshChunk = func() {
				if revokedOnce {
					return
				}
				revokedOnce = true
				mu.Lock()
				other := s2
				if firstSubj == s2 {
					other = s1
				}
				mu.Unlock()
				revokedSubj = other
				// Runs while a.mu is unlocked between chunks: proves both
				// lock release and that chunk 2 will not resurrect revoked leases.
				tc.revoke(t, a, ctx, other)
			}

			mu.Lock()
			inRefresh = true
			mu.Unlock()

			a.refreshTick(ctx)

			mu.Lock()
			got := append([]string(nil), refreshScripts...)
			mu.Unlock()

			require.True(t, revokedOnce, "afterRefreshChunk must run between chunks")
			require.Len(t, got, 1, "revoked second subject must not be refreshed in a later chunk")
			assert.NotContains(t, got[0], dynSetName(revokedSubj, "v4"))
		})
	}
}

func TestWriteResolvedIPsFragmentGroupsAndDedupesPerFamily(t *testing.T) {
	s := subject.FromSandboxUID("u-1")
	var b strings.Builder
	writeResolvedIPsFragment(&b, s, []nftables.ResolvedIP{
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: 60 * time.Second},
		{Addr: netip.MustParseAddr("1.1.1.2"), TTL: 120 * time.Second},
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: 240 * time.Second}, // duplicate with longer TTL
		{Addr: netip.MustParseAddr("2001:db8::1"), TTL: 60 * time.Second},
		{Addr: netip.MustParseAddr("2001:db8::2"), TTL: 60 * time.Second},
	})
	script := b.String()
	lines := strings.Split(strings.TrimSpace(script), "\n")
	require.Len(t, lines, 6, "3 grouped commands for v4 + 3 grouped commands for v6")
	assert.Contains(t, lines[0], "{ 1.1.1.1, 1.1.1.2 }")
	assert.Contains(t, lines[1], "{ 1.1.1.1, 1.1.1.2 }")
	assert.Contains(t, lines[2], "{ 1.1.1.1 timeout 300s, 1.1.1.2 timeout 180s }")

	batch, ok, err := nftnetlink.CompileScript(script)
	require.NoError(t, err)
	require.True(t, ok, "grouped timed element script must compile cleanly to direct netlink")
	require.Len(t, batch.Messages, 6)
}

func TestReadConntrackFromStreamsAndHonorsCancel(t *testing.T) {
	input := strings.Join([]string{
		"ipv4 2 tcp 6 431999 ESTABLISHED src=10.10.0.5 dst=1.1.1.1 sport=51234 dport=443 packets=1 bytes=60 src=1.1.1.1 dst=10.10.0.5 sport=443 dport=51234 [ASSURED]",
		"ipv4 2 tcp 6 30 TIME_WAIT src=10.10.0.5 dst=1.1.1.2 sport=51235 dport=443",
		"ipv4 2 udp 17 29 src=10.10.0.5 dst=10.0.0.1 sport=53234 dport=53",
		"ipv6 10 tcp 6 431999 SYN_SENT src=fd00::5 dst=2001:db8::1 sport=40000 dport=8080",
	}, "\n")
	entries, err := readConntrackFrom(context.Background(), strings.NewReader(input))
	require.NoError(t, err)
	require.Len(t, entries, 2, "streaming reader must keep only active TCP entries")
	assert.Equal(t, "10.10.0.5", entries[0].src.String())
	assert.Equal(t, "fd00::5", entries[1].src.String())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = readConntrackFrom(ctx, strings.NewReader(input))
	require.ErrorIs(t, err, context.Canceled)
}

func TestRefreshTickClearsPendingWhenSandboxMirIsNil(t *testing.T) {
	var (
		mu           sync.Mutex
		failNext     bool
		refreshCount int
	)
	a := NewApplier(func(_ context.Context, script string) ([]byte, error) {
		if strings.Contains(script, "timeout 360s") {
			mu.Lock()
			defer mu.Unlock()
			refreshCount++
			if failNext {
				failNext = false
				return nil, context.DeadlineExceeded
			}
		}
		return nil, nil
	})
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }

	s := subject.FromSandboxUID("u-1")
	ctx := context.Background()
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("u-1", "10.40.0.5")))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute},
	}))

	// Tick 1: active connection fails transiently -> marked pending.
	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		return []conntrackEntry{{src: netip.MustParseAddr("10.40.0.5"), dst: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"}}, nil
	}
	mu.Lock()
	failNext = true
	refreshCount = 0
	mu.Unlock()
	a.refreshTick(ctx)
	require.Contains(t, a.states[s].pending, netip.MustParseAddr("1.1.1.1"))

	// Tick 2: connection gone, redelivery succeeds with sandboxMir == nil ->
	// pending must be cleared immediately.
	now = now.Add(30 * time.Second)
	a.conntrack = func(context.Context) ([]conntrackEntry, error) { return nil, nil }
	a.refreshTick(ctx)
	assert.Empty(t, a.states[s].pending, "successful Pod-netns refresh with sandboxMir==nil must clear pending")

	// Tick 3: 1 hour later with no activity -> lease must age out, not renew forever.
	now = now.Add(time.Hour)
	mu.Lock()
	beforeIdle := refreshCount
	mu.Unlock()
	a.refreshTick(ctx)
	mu.Lock()
	afterIdle := refreshCount
	mu.Unlock()
	assert.Equal(t, beforeIdle, afterIdle, "idle lease must not keep renewing after pending is cleared")
	assert.NotContains(t, a.states[s].dyn, netip.MustParseAddr("1.1.1.1"))

	// markPendingLocked must not resurrect state for deny-first or cleared subjects.
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("u-1", "10.40.0.5")))
	a.mu.Lock()
	a.markPendingLocked(s, []nftables.ResolvedIP{{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute}})
	_, hasState := a.states[s]
	a.mu.Unlock()
	assert.False(t, hasState, "markPendingLocked must not recreate state for deny-first subject")
}

func TestAddResolvedIPsDuplicateIPUsesMaxTTLInScriptAndMirror(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }

	s := subject.FromSandboxUID("u-ttl")
	ctx := context.Background()
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("u-ttl", "10.41.0.5")))
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, pol))

	addr := netip.MustParseAddr("1.1.1.1")
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{
		{Addr: addr, TTL: 240 * time.Second}, // clamps to 300s
		{Addr: addr, TTL: 0},                 // clamps to 60s
	}))

	script := runner.last()
	require.Contains(t, script, "1.1.1.1 timeout 300s")
	assert.Equal(t, now.Add(300*time.Second), a.states[s].dyn[addr],
		"st.dyn mirror must match the max clamped TTL written to nftables")
}

func TestApplyPolicyEvictsRevokedDomainLeasesAndStopsRenewal(t *testing.T) {
	runner := &fakeRunner{}
	a := NewApplier(runner.Run)
	now := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }

	s := subject.FromSandboxUID("u-revoke")
	ctx := context.Background()
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("u-revoke", "10.42.0.5")))

	wide, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[
		{"action":"allow","target":"revoked.example.com"},
		{"action":"allow","target":"kept.example.com"}
	]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, wide))

	revokedIP := netip.MustParseAddr("93.184.216.34")
	sharedIP := netip.MustParseAddr("198.51.100.10")
	keptOnlyIP := netip.MustParseAddr("203.0.113.20")

	require.NoError(t, a.AddResolvedIPs(ctx, s, "revoked.example.com", []nftables.ResolvedIP{
		{Addr: revokedIP, TTL: 180 * time.Second},
		{Addr: sharedIP, TTL: 180 * time.Second},
	}))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "kept.example.com", []nftables.ResolvedIP{
		{Addr: sharedIP, TTL: 120 * time.Second},
		{Addr: keptOnlyIP, TTL: 120 * time.Second},
	}))

	// Tighten policy to revoke revoked.example.com while keeping kept.example.com.
	tight, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[
		{"action":"allow","target":"kept.example.com"}
	]}`)
	require.NoError(t, err)
	require.NoError(t, a.ApplyPolicy(ctx, s, tight))

	swapScript := runner.last()
	require.Contains(t, swapScript, "flush set inet opensandbox-fast-sandbox subj_s_u_revoke_dyn_v4")
	require.Contains(t, swapScript, "flush set inet opensandbox-fast-sandbox subj_s_u_revoke_dyn_v6")
	require.Contains(t, swapScript, sharedIP.String()+" timeout 180s", "shared IP must retain kept.example.com's shorter clamped TTL, not revoked.example.com's 240s")
	require.Contains(t, swapScript, keptOnlyIP.String(), "kept.example.com IP must be retained")
	require.NotContains(t, swapScript, revokedIP.String(), "revoked domain's exclusive IP must be evicted")
	assert.Equal(t, now.Add(180*time.Second), a.states[s].dyn[sharedIP], "in-memory st.dyn must match surviving domain's shorter expiry rather than revoked domain's TTL")

	// The swap script with flush + re-add must still compile cleanly to direct netlink.
	_, compiled, compileErr := nftnetlink.CompileScript(swapScript)
	require.NoError(t, compileErr)
	require.True(t, compiled, "revoked-domain dyn flush + re-add must compile to direct netlink:\n%s", swapScript)

	// Even with an active conntrack connection to revokedIP, refreshTick must never renew it.
	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		return []conntrackEntry{
			{src: netip.MustParseAddr("10.42.0.5"), dst: revokedIP, state: "ESTABLISHED"},
			{src: netip.MustParseAddr("10.42.0.5"), dst: keptOnlyIP, state: "ESTABLISHED"},
		}, nil
	}
	runner.mu.Lock()
	runner.scripts = nil
	runner.mu.Unlock()

	a.refreshTick(ctx)
	require.Len(t, runner.scripts, 1)
	require.Contains(t, runner.scripts[0], keptOnlyIP.String())
	require.NotContains(t, runner.scripts[0], revokedIP.String(), "active connection to revoked domain IP must not renew lease")
	assert.NotContains(t, a.states[s].dyn, revokedIP)
}
