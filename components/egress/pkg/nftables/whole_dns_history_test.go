// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWholeDNSHistoryCapacityIsTransactional(t *testing.T) {
	ctx := t.Context()
	writes := 0
	m := NewManagerWithRunnerAndOptions(func(context.Context, string) ([]byte, error) {
		writes++
		return nil, nil
	}, Options{})
	p := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	grow, merge := netip.MustParseAddr("198.18.0.0"), netip.MustParseAddr("198.18.0.1")
	answer := []ResolvedIP{{Addr: grow}, {Addr: merge}}
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", answer[:1]))

	// Model acknowledged history at capacity, without a two-million-element nft fixture.
	// Each host owns 256 disjoint TCP intervals still covered by a late drop.
	const hosts = maxResolvedDomains * maxDomainAddresses
	prior := wholeDNSEstablishedKeep{ports: make(tcpSpans, maxWholeDNSHistoryEntries/hosts)}
	for i := range prior.ports {
		prior.ports[i].Lo, prior.ports[i].Hi = 2*i+1, 2*i+1
	}
	extra := netip.MustParseAddr("2001:db8::1")
	d := EstablishedDrops{guardWholeDNS: true, wholeDNSKeeps: make(map[netip.Addr]wholeDNSEstablishedKeep, hosts), PortDrops: []EstablishedPortDrop{
		{Prefix: netip.MustParsePrefix("198.18.0.0/19"), Ranges: prior.ports},
		{Addr: grow, Ports: []int{65535}}, // One additional disjoint interval.
		{Addr: merge, Ports: []int{2}},    // Connects existing intervals 1 and 3.
		{Addr: extra, Ports: []int{443}},
	}}
	for i := range hosts {
		d.wholeDNSKeeps[netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)})] = prior
	}
	m.setLastDropsLocked(d, m.now())
	r := m.wholeDNSReadmission
	require.Equal(t, maxWholeDNSHistoryEntries, r.spans)
	// Both traversal orders must fit. Do not let the randomized Go map order
	// decide whether this regression actually exercises growth before coalescing.
	for _, order := range [][]netip.Addr{{grow, merge}, {merge, grow}} {
		plan := wholeDNSReadmissionPlan{hosts: hosts, spans: r.spans}
		for _, addr := range order {
			require.NoError(t, plan.stage(d, addr, r.newAdmission(d, addr)))
		}
		require.Equal(t, maxWholeDNSHistoryEntries, plan.spans)
	}

	before := writes
	require.ErrorContains(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: extra}}), "too many whole DNS hosts")
	require.NotContains(t, m.tracker.dynamicIPs, extra)
	require.ErrorContains(t, m.AddResolvedDomain(ctx, "a.example", answer[:1]), "too many whole DNS established exceptions")
	require.ErrorContains(t, m.ApplyStatic(ctx, p), "too many whole DNS established exceptions")
	require.Equal(t, before, writes, "a capacity refusal must not reach nft")
	require.True(t, m.lastDrops.MatchesFlow(grow, 65535))
	require.True(t, m.lastDrops.MatchesFlow(merge, 2))
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", answer))
	require.Equal(t, before+1, writes, "the two grants belong to one transaction")
	require.False(t, m.lastDrops.MatchesFlow(grow, 65535))
	require.False(t, m.lastDrops.MatchesFlow(merge, 2))
	require.Equal(t, maxWholeDNSHistoryEntries, m.wholeDNSReadmission.spans)
	require.NoError(t, m.ApplyStatic(ctx, mustPolicy(t, `{"defaultAction":"allow"}`)))
	require.Empty(t, m.lastDrops.wholeDNSKeeps, "retiring the withdrawals releases their budget")
}

func TestWholeDNSHistoryRebuildReleasesOnlyRetiredHosts(t *testing.T) {
	const hosts = maxResolvedDomains * maxDomainAddresses
	for _, tc := range []struct {
		name        string
		keepOverlap bool
		effect      ApplyEffect
	}{
		{"8192 expired records", false, ApplyUnchanged},
		{"8191 retired and one still live", true, ApplyUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var writes int
			var lastScript string
			var writeErr error
			m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
				writes++
				lastScript = script
				return nil, writeErr
			}, Options{})
			now := time.Unix(1000, 0)
			m.tracker.now = func() time.Time { return now }
			old := mustPolicy(t, `{"egress":[{"action":"allow","target":"198.18.0.0/19"},{"action":"allow","target":"198.19.0.0/24"}]}`)
			holding := mustPolicy(t, `{"egress":[{"action":"allow","target":"*.seed.example"},{"action":"allow","target":"overlap.example"},{"action":"allow","target":"b.example"}]}`)
			next := mustPolicy(t, `{"egress":[{"action":"allow","target":"198.18.0.0/19"},{"action":"allow","target":"overlap.example"},{"action":"allow","target":"b.example"},{"action":"deny","target":"198.19.0.1","ports":[443]}]}`)
			require.NoError(t, m.ApplyStatic(ctx, old))
			_, err := m.ApplyStaticComputingEstablishedDrops(ctx, old, holding)
			require.NoError(t, err)
			require.NoError(t, m.ApplyStatic(ctx, holding))

			kept := netip.MustParseAddr("198.19.0.1")
			fresh := netip.MustParseAddr("198.19.0.2")
			var answer [maxDomainAddresses]ResolvedIP
			for slot := range maxResolvedDomains {
				domain := fmt.Sprintf("batch%d.seed.example", slot)
				for i := range answer {
					n := slot*len(answer) + i
					answer[i].Addr = netip.AddrFrom4([4]byte{198, 18, byte(n >> 8), byte(n)})
				}
				if tc.keepOverlap && slot == maxResolvedDomains-1 {
					domain = "overlap.example"
					answer[len(answer)-1].Addr = kept
				}
				require.NoError(t, m.AddResolvedDomain(ctx, domain, answer[:]))
			}
			acknowledged := m.lastDrops.wholeDNSKeeps
			require.Len(t, acknowledged, hosts)
			require.Len(t, m.domains, maxResolvedDomains)
			if !tc.keepOverlap {
				now = now.Add(61 * time.Second)
			}

			fail := errors.New("replacement not acknowledged")
			writeErr = &ApplyError{Effect: tc.effect, Err: fail}
			before := writes
			require.ErrorIs(t, m.ApplyStatic(ctx, next), fail)
			require.Equal(t, before+1, writes)
			require.Same(t, holding, m.domainPolicy)
			require.Len(t, m.lastDrops.wholeDNSKeeps, hosts)
			require.Equal(t, 2*hosts, m.wholeDNSReadmission.spans)
			before = writes
			if tc.keepOverlap {
				require.ErrorIs(t, m.AddResolvedDomain(ctx, "b.example", []ResolvedIP{{Addr: fresh}}), errStaticStateUncertain)
			} else {
				require.ErrorContains(t, m.AddResolvedDomain(ctx, "b.example", []ResolvedIP{{Addr: fresh}}), "too many whole DNS hosts")
			}
			require.Equal(t, before, writes, "failed replacement did not free acknowledged capacity")
			writeErr = nil

			if !tc.keepOverlap {
				// Remove expired sources without retiring either withdrawal.
				require.NoError(t, m.ApplyStatic(ctx, mustPolicy(t, `{"egress":[{"action":"allow","target":"b.example"}]}`)))
				require.Empty(t, m.domains)
				require.Len(t, m.lastDrops.wholeDNSKeeps, hosts)
			}
			require.NoError(t, m.ApplyStatic(ctx, next))
			require.Len(t, acknowledged, hosts, "projection never mutates confirmed input")
			if tc.keepOverlap {
				require.Len(t, m.lastDrops.wholeDNSKeeps, 1)
				require.True(t, m.tracker.dynamicIPs[kept].After(now))
				require.Equal(t, acknowledged[kept], m.lastDrops.wholeDNSKeeps[kept])
				require.False(t, m.lastDrops.MatchesFlow(kept, 443), "a fresh deny cannot erase admission history")
			} else {
				require.Empty(t, m.lastDrops.wholeDNSKeeps)
			}

			before = writes
			require.NoError(t, m.AddResolvedDomain(ctx, "b.example", []ResolvedIP{{Addr: fresh}}))
			require.Equal(t, before+1, writes)
			require.Contains(t, lastScript, "dyn_allow_v4 { 198.19.0.2 timeout")
			require.Contains(t, lastScript, "established_whole_tcp_v4 { 198.19.0.2 . 1-65535")
			require.True(t, m.tracker.dynamicIPs[fresh].After(now))
			require.False(t, m.lastDrops.MatchesFlow(fresh, 443))
			keeps := m.lastDrops.wholeDNSKeeps
			require.NoError(t, m.ApplyStatic(ctx, next))
			require.Equal(t, keeps, m.lastDrops.wholeDNSKeeps, "no-op reload preserves remaining history")
		})
	}
}

func TestWholeDNSHistoryProjectsRemainingPortsAndFamilies(t *testing.T) {
	ctx := t.Context()
	m := NewManagerWithRunnerAndOptions(func(context.Context, string) ([]byte, error) { return nil, nil }, Options{})
	require.NoError(t, m.ApplyStatic(ctx, mustPolicy(t, `{"defaultAction":"deny"}`)))
	v4, v6 := netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("2001:db8::2")
	history := map[netip.Addr]wholeDNSEstablishedKeep{
		v4: {ports: tcpSpans{{Lo: 20, Hi: 50}}, other: true},
		v6: {ports: tcpSpans{{Lo: 1, Hi: 80}}, other: true},
	}
	m.setLastDropsLocked(EstablishedDrops{
		guardWholeDNS: true,
		wholeDNSKeeps: history,
		Prefixes:      []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
		PortDrops:     []EstablishedPortDrop{{Prefix: netip.MustParsePrefix("::/0"), Ranges: tcpSpans{{Lo: 10, Hi: 60}}}},
	}, m.now())
	p := mustPolicy(t, `{"egress":[{"action":"allow","ports":[30]},{"action":"allow","target":"0.0.0.0/0","ports":[40]},{"action":"deny","target":"2001:db8::2","ports":[55]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	require.Equal(t, map[netip.Addr]wholeDNSEstablishedKeep{
		v4: {ports: tcpSpans{{Lo: 20, Hi: 29}, {Lo: 31, Hi: 39}, {Lo: 41, Hi: 50}}, other: true},
		v6: {ports: tcpSpans{{Lo: 10, Hi: 29}, {Lo: 31, Hi: 60}}},
	}, m.lastDrops.wholeDNSKeeps)
	require.Equal(t, wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 1, Hi: 80}}, other: true}, history[v6])
}

func TestWholeDNSHistoryRebuildCountsFinalCoalescedProjection(t *testing.T) {
	ctx := t.Context()
	writes := 0
	m := NewManagerWithRunnerAndOptions(func(context.Context, string) ([]byte, error) {
		writes++
		return nil, nil
	}, Options{})
	p := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	split, merge := netip.MustParseAddr("198.18.0.0"), netip.MustParseAddr("198.18.0.1")
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: merge}}))

	const hosts = maxResolvedDomains * maxDomainAddresses
	prior := make(tcpSpans, maxWholeDNSHistoryEntries/hosts)
	splitting := make(tcpSpans, len(prior))
	for i := range prior {
		port := 2*i + 1
		prior[i].Lo, prior[i].Hi = port, port
		splitting[i].Lo, splitting[i].Hi = port+2, port+2
	}
	splitting[0].Lo = 1
	history := make(map[netip.Addr]wholeDNSEstablishedKeep, hosts)
	for i := range hosts {
		history[netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)})] = wholeDNSEstablishedKeep{ports: prior}
	}
	history[split] = wholeDNSEstablishedKeep{ports: splitting}
	m.setLastDropsLocked(EstablishedDrops{CatchAll: true, guardWholeDNS: true, wholeDNSKeeps: history}, m.now())
	require.Equal(t, maxWholeDNSHistoryEntries, m.wholeDNSReadmission.spans)

	// Port 2 splits the old 1–3 interval. Rejecting projection alone would
	// miss that the live lease at the other host coalesces its old intervals.
	next := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"allow","target":"198.18.0.0","ports":[2]}]}`)
	before := writes
	require.NoError(t, m.ApplyStatic(ctx, next))
	require.Equal(t, before+1, writes)
	require.Len(t, m.lastDrops.wholeDNSKeeps[split].ports, len(prior)+1)
	require.Equal(t, wholeDNSEstablishedKeep{ports: allTCP, other: true}, m.lastDrops.wholeDNSKeeps[merge])
	require.Equal(t, maxWholeDNSHistoryEntries+3-len(prior), m.wholeDNSReadmission.spans)
}

func TestWholeDNSHistoryAdmissionAcrossDisjointLateWindows(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rebuild bool
		want    tcpSpans
	}{
		{"cold DNS grant", false, tcpSpans{{Lo: 100, Hi: 101}, {Lo: 103, Hi: 104}, {Lo: 106, Hi: 108}, {Lo: 124, Hi: 125}, {Lo: 127, Hi: 128}, {Lo: 130, Hi: 130}}},
		{"old and new admission on rebuild", true, tcpSpans{{Lo: 100, Hi: 104}, {Lo: 106, Hi: 108}, {Lo: 124, Hi: 125}, {Lo: 127, Hi: 130}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			writes := 0
			m := NewManagerWithRunnerAndOptions(func(context.Context, string) ([]byte, error) {
				writes++
				return nil, nil
			}, Options{})
			now := time.Unix(1000, 0)
			m.tracker.now = func() time.Time { return now }
			addr := netip.MustParseAddr("198.18.0.2")
			old := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[102,105,126,129]}]}`)
			require.NoError(t, m.ApplyStatic(ctx, old))
			d := EstablishedDrops{
				guardWholeDNS: true,
				PortDrops:     []EstablishedPortDrop{{Addr: addr, Ranges: tcpSpans{{Lo: 100, Hi: 110}, {Lo: 120, Hi: 130}}}},
				// A durable TCP keep straddles both late-drop windows.
				KeepPorts: []EstablishedPortDrop{{Addr: addr, Ranges: tcpSpans{{Lo: 109, Hi: 123}}}},
			}
			grant := func() error { return m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}) }
			if tc.rebuild {
				require.NoError(t, grant())
				d.wholeDNSKeeps = map[netip.Addr]wholeDNSEstablishedKeep{
					addr: {ports: tcpSpans{{Lo: 100, Hi: 101}, {Lo: 124, Hi: 125}}},
				}
			}
			m.setLastDropsLocked(d, m.now())
			before := writes
			if tc.rebuild {
				next := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[103,105,126,128]}]}`)
				require.NoError(t, m.ApplyStatic(ctx, next))
			} else {
				require.NoError(t, grant())
			}
			require.Equal(t, before+1, writes)
			require.Equal(t, now.Add(ClampTTL(0)), m.tracker.dynamicIPs[addr])
			require.Equal(t, wholeDNSEstablishedKeep{ports: tc.want}, m.lastDrops.wholeDNSKeeps[addr])
			require.True(t, m.lastDrops.MatchesFlow(addr, 105), "a port denied in both views gains no history")
			require.False(t, m.lastDrops.MatchesFlow(addr, 121), "a durable keep is still effective")
		})
	}
}

func TestWholeDNSHistoryReloadPreservesAdmissionWitnessDeadline(t *testing.T) {
	for _, tc := range []struct {
		name           string
		distinctPolicy bool
		oldExplicitCut bool
	}{
		{"same policy uses the earlier witness", false, false},
		{"separately parsed policy uses the earlier witness", true, false},
		{"old cut prevents the earlier witness", false, true},
		{"old cut still differs after parsing a new copy", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m := NewManagerWithRunnerAndOptions(func(context.Context, string) ([]byte, error) { return nil, nil }, Options{})
			now := time.Unix(1000, 0)
			m.tracker.now = func() time.Time { return now }
			const raw = `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[8443]}]}`
			p := mustPolicy(t, raw)
			next := p
			if tc.distinctPolicy {
				next = mustPolicy(t, raw)
				require.NotSame(t, p, next)
			}
			require.NoError(t, m.ApplyStatic(ctx, p))
			addr := netip.MustParseAddr("198.18.0.2")
			require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}))
			earlier := m.tracker.dynamicIPs[addr]
			later := earlier.Add(time.Minute)
			late := EstablishedPortDrop{Addr: addr, Ports: []int{443}}
			drops := EstablishedDrops{guardWholeDNS: true, PortDrops: []EstablishedPortDrop{late}}
			installed := drops
			wantExpiry := earlier
			if tc.oldExplicitCut {
				installed.DenyPortDrops = []EstablishedPortDrop{late}
				wantExpiry = later
			}
			m.setLastDropsLocked(installed, m.now())
			plan := staticApplyPlan{
				drops: drops,
				domains: map[string]*resolvedDomain{
					"a.example": {addresses: map[netip.Addr]domainLease{addr: {dnsUntil: later}}},
				},
				leases: map[netip.Addr]time.Time{addr: later},
			}
			require.NoError(t, m.keepOrdinaryWholeDNSLocked(&plan, next, now))
			require.Equal(t, wantExpiry, plan.nextExpiry)
			require.Equal(t, wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 443, Hi: 443}}}, plan.drops.wholeDNSKeeps[addr])
			require.Empty(t, m.lastDrops.wholeDNSKeeps, "planning never publishes the new exception")
		})
	}
}

func TestWholeDNSHistoryChangedDenyCoalescesWithConfirmedHistory(t *testing.T) {
	ctx := t.Context()
	m := NewManagerWithRunnerAndOptions(func(context.Context, string) ([]byte, error) { return nil, nil }, Options{})
	wide := mustPolicy(t, `{"defaultAction":"allow"}`)
	tight := mustPolicy(t, `{"defaultAction":"deny"}`)
	old := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[2,4]}]}`)
	next := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[4,65000]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, wide))
	_, err := m.ApplyStaticComputingEstablishedDrops(ctx, wide, tight)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, old))
	addr := netip.MustParseAddr("198.18.0.2")
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}))
	prior := m.lastDrops.wholeDNSKeeps[addr]
	require.Equal(t, wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 1, Hi: 1}, {Lo: 3, Hi: 3}, {Lo: 5, Hi: 65535}}, other: true}, prior)
	deadline := m.tracker.dynamicIPs[addr]

	require.NoError(t, m.ApplyStatic(ctx, next))
	require.Equal(t, deadline, m.tracker.dynamicIPs[addr])
	require.Equal(t, wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 1, Hi: 3}, {Lo: 5, Hi: 65535}}, other: true}, m.lastDrops.wholeDNSKeeps[addr])
	require.False(t, prior.ports.contains(2), "the installed history was borrowed, not mutated")
	require.True(t, m.lastDrops.MatchesFlow(addr, 4), "both views deny this port")
	require.False(t, m.lastDrops.MatchesFlow(addr, 65000), "a newly denied port retains its confirmed established history")
}
