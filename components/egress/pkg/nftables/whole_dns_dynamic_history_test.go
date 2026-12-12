// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/droptelemetry"
)

func historyGroup(t *testing.T, refs wholeDNSGroupRefs, ports tcpSpans, count int) string {
	t.Helper()
	key, _ := packWholeDNSPorts(nil, ports)
	ref, ok := refs.byPorts[string(key)]
	require.True(t, ok, "no group for %v", ports)
	require.Equal(t, count, ref.count)
	return wholeDNSGroupPrefix + strconv.Itoa(ref.id)
}

func TestWholeDNSGroupDeltaKeepsSharedNetReferences(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")
	first := wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 443, Hi: 443}}}
	second := wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 8443, Hi: 8443}}}
	old := map[netip.Addr]wholeDNSEstablishedKeep{a: first, b: second}
	refs := confirmedHistoryRefs(old)
	x, y := historyGroup(t, refs, first.ports, 1), historyGroup(t, refs, second.ports, 1)
	delta := planWholeDNSGroups(old, map[netip.Addr]wholeDNSEstablishedKeep{a: second, b: first}, refs)
	var rendered strings.Builder
	delta.write(&rendered)
	script := rendered.String()
	require.NotContains(t, script, "chain inet")
	require.Contains(t, script, "delete element inet opensandbox established_whole_tcp_v4 { 192.0.2.1 }")
	require.Contains(t, script, "delete element inet opensandbox established_whole_tcp_v6 { 2001:db8::1 }")
	require.Contains(t, script, "192.0.2.1 : jump "+y)
	require.Contains(t, script, "2001:db8::1 : jump "+x)
	delta.publish(&refs)
	require.Equal(t, x, historyGroup(t, refs, first.ports, 1))
	require.Equal(t, y, historyGroup(t, refs, second.ports, 1))
}

func TestWholeDNSVerdictGroupsFenceAnUnacknowledgedMove(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1000, 0)
	m, w := staticHistoryManager(&now, Options{})
	seedWithdrawnPolicy(t, m, `{"defaultAction":"allow"}`)
	old := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[2443]}]}`)
	next := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, old))
	addr := netip.MustParseAddr("192.0.2.1")
	grant := func() error { return m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}) }
	require.NoError(t, grant())
	narrow := m.lastDrops.wholeDNSKeeps[addr].ports
	spans := m.wholeDNSReadmission.spans
	m.run = func(_ context.Context, script string) ([]byte, error) {
		m.run = w.run
		require.Contains(t, script, "delete table inet opensandbox\n")
		require.Contains(t, script, "_ports { 1-65535 }")
		// The live source expires between the rejected attempt and fallback.
		now = now.Add(61 * time.Second)
		return nil, &ApplyError{Effect: ApplyUnchanged, Err: errors.New("Error: Could not process rule: No such file or directory\ndelete table inet opensandbox")}
	}
	require.NoError(t, m.ApplyStatic(ctx, next))
	group := historyGroup(t, m.wholeDNSReadmission.groups, narrow, 1)
	require.NotContains(t, w.last, "delete table inet opensandbox\n")
	require.Contains(t, w.last, "192.0.2.1 : jump "+group+" }")
	require.Contains(t, w.last, group+"_ports { 1-2442, 2444-65535 }")

	failure := errors.New("acknowledgment lost")
	w.err = &ApplyError{Effect: ApplyUnknown, Err: failure}
	require.ErrorIs(t, grant(), failure)
	require.Contains(t, w.last, "_ports { 1-65535 }", "the rejected plan never installed the wide group")
	require.Contains(t, w.last, "delete element inet opensandbox established_whole_tcp_v4 { 192.0.2.1 }")
	require.Contains(t, w.last, "delete chain inet opensandbox "+group+"\n")
	require.Equal(t, group, historyGroup(t, m.wholeDNSReadmission.groups, narrow, 1))
	require.Len(t, m.wholeDNSReadmission.groups.byPorts, 1)
	require.Equal(t, spans, m.wholeDNSReadmission.spans)
	require.True(t, m.lastDrops.MatchesFlow(addr, 2443))
	require.NotContains(t, m.tracker.dynamicIPs, addr)
	require.ErrorIs(t, grant(), errStaticStateUncertain)
	w.err = nil
	require.NoError(t, m.ApplyStatic(ctx, next))
	require.NoError(t, grant())
	require.False(t, m.lastDrops.MatchesFlow(addr, 2443))
	probe := historyGroup(t, m.wholeDNSReadmission.groups, allTCP, 1)
	require.Contains(t, w.last, "192.0.2.1 : jump "+probe+" }")
}

func TestWholeDNSPersistentGrantUsesRemainingOriginalLease(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		beforeTimed, beforeSubmit time.Duration
	}{
		{"live", 30*time.Second + 250*time.Millisecond, 30*time.Second + 250*time.Millisecond},
		{"expires preparing history", 61 * time.Second, 61 * time.Second},
		{"expires assembling timed elements", 59 * time.Second, 61 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			marker := counterReadMarker(t)
			cfg := droptelemetry.Config{Mode: droptelemetry.Counter}
			base := time.Unix(1000, 0)
			m, w := staticHistoryManager(&base, Options{DropTelemetry: droptelemetry.New(cfg, tableName)})
			seedWithdrawnPolicy(t, m, `{"defaultAction":"allow"}`)
			require.NoError(t, m.ApplyStatic(ctx, mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)))
			addr := netip.MustParseAddr("192.0.2.1")
			if tc.beforeSubmit >= time.Minute {
				require.NoError(t, m.AddResolvedIPs(ctx, []ResolvedIP{{Addr: addr, TTL: 2 * time.Minute}}))
				require.Empty(t, m.lastDrops.wholeDNSKeeps, "direct address updates cannot create history")
			}
			directUntil := m.tracker.dynamicIPs[addr]
			t.Setenv("OPENSANDBOX_TEST_COUNTER_MARKER", marker)
			clock := []time.Duration{0, tc.beforeTimed, tc.beforeSubmit}
			m.tracker.now = func() time.Time {
				delay := clock[0]
				if len(clock) > 1 {
					clock = clock[1:]
				}
				return base.Add(delay)
			}
			before := w.writes
			grant := func() error { return m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}) }
			err := grant()
			require.NoFileExists(t, marker, "incremental groups must not harvest counters")
			if tc.beforeSubmit >= time.Minute {
				require.ErrorContains(t, err, "expired before installation")
				require.Equal(t, before, w.writes)
				require.Empty(t, m.lastDrops.wholeDNSKeeps)
				require.Empty(t, m.wholeDNSReadmission.groups.byPorts)
				require.Empty(t, m.domains)
				require.Equal(t, directUntil, m.tracker.dynamicIPs[addr])
				return
			}
			require.NoError(t, err)
			require.Equal(t, before+1, w.writes)
			require.Contains(t, w.last, "192.0.2.1 timeout 30s", "only the remaining lease, rounded to nft seconds")
			require.Equal(t, base.Add(time.Minute), m.tracker.dynamicIPs[addr])
			require.NotContains(t, w.last, "add counter inet", "incremental groups must not replace counters")
			m.tracker.now = func() time.Time { return base.Add(tc.beforeSubmit) }
			require.NoError(t, grant())
			require.NoFileExists(t, marker, "a warm answer must not enter the replacement path")
			require.NotContains(t, w.last, "established_whole")
			require.Contains(t, w.last, "192.0.2.1 timeout 60s")
			require.Equal(t, base.Add(tc.beforeSubmit+time.Minute), m.tracker.dynamicIPs[addr])
		})
	}
}

func TestWholeDNSHistoryCapacityIsTransactional(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1000, 0)
	m, w := staticHistoryManager(&now, Options{})
	p := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	grow, merge := staticHistoryAddress(0), staticHistoryAddress(1)
	answer := []ResolvedIP{{Addr: grow}, {Addr: merge}}
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", answer[:1]))

	// A small shared vector fills the independent address and interval quotas.
	ports := alternatingTCPSpans(1, 128)
	extra := netip.MustParseAddr("2001:db8::1")
	d := staticHistory(staticHistoryHosts, wholeDNSEstablishedKeep{ports: ports})
	d.CatchAll = false
	d.PortDrops = []EstablishedPortDrop{
		{Prefix: netip.MustParsePrefix("198.18.0.0/18"), Ranges: ports},
		{Addr: grow, Ports: []int{65535}},
		{Addr: merge, Ports: []int{2}}, // Joins the 1 and 3 singleton intervals.
		{Addr: extra, Ports: []int{443}},
	}
	m.setLastDropsLocked(d, now, confirmedHistoryRefs(d.wholeDNSKeeps))
	before := w.writes
	err := m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: extra}})
	require.ErrorIs(t, err, errWholeDNSHistoryHosts)
	require.ErrorContains(t, err, "limit 16384")
	require.NotContains(t, m.domains["a.example"].addresses, extra)
	err = m.AddResolvedDomain(ctx, "a.example", answer[:1])
	require.ErrorIs(t, err, errWholeDNSHistoryEntries)
	require.ErrorContains(t, err, "limit 2097152")
	require.ErrorIs(t, m.ApplyStatic(ctx, p), errWholeDNSHistoryEntries)
	require.Equal(t, before, w.writes, "refusal must not partially write the answer")
	require.True(t, m.lastDrops.MatchesFlow(grow, 65535))
	require.True(t, m.lastDrops.MatchesFlow(merge, 2))

	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", answer))
	require.Equal(t, before+1, w.writes, "only the final coalesced result fits")
	require.False(t, m.lastDrops.MatchesFlow(grow, 65535))
	require.False(t, m.lastDrops.MatchesFlow(merge, 2))
	require.Equal(t, 2_097_152, m.wholeDNSReadmission.spans)
	require.NoError(t, m.ApplyStatic(ctx, mustPolicy(t, `{"defaultAction":"allow"}`)))
	require.Empty(t, m.lastDrops.wholeDNSKeeps, "retiring the withdrawals releases their budget")
}

func TestWholeDNSHistoryCompactsCoalescedManagerWritesDynamic(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1000, 0)
	m, w := staticHistoryManager(&now, Options{})
	p := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	const rawSpans = 8192
	ports := alternatingTCPSpans(1, rawSpans)
	var answer [maxDomainAddresses]ResolvedIP
	d := staticHistory(len(answer), wholeDNSEstablishedKeep{ports: ports, other: true})
	for i := range answer {
		answer[i].Addr = staticHistoryAddress(i)
	}
	m.setLastDropsLocked(d, now, confirmedHistoryRefs(d.wholeDNSKeeps))
	grant := func() error { return m.AddResolvedDomain(ctx, "a.example", answer[:]) }
	failure := errors.New("write did not reach nft")
	w.err = &ApplyError{Effect: ApplyUnchanged, Err: failure}
	require.ErrorIs(t, grant(), failure)
	require.Equal(t, len(answer)*(rawSpans+1), m.wholeDNSReadmission.spans)
	for _, keep := range m.lastDrops.wholeDNSKeeps {
		require.Len(t, keep.ports, rawSpans)
		require.Equal(t, rawSpans, cap(keep.ports))
	}
	require.Empty(t, m.domains)
	w.err = nil
	require.NoError(t, grant())
	for i := range 2 {
		if i != 0 {
			require.NoError(t, m.ApplyStatic(ctx, p))
		}
		require.Len(t, m.lastDrops.wholeDNSKeeps, len(answer))
		require.Equal(t, 2*len(answer), m.wholeDNSReadmission.spans)
		for _, keep := range m.lastDrops.wholeDNSKeeps {
			require.Equal(t, wholeDNSEstablishedKeep{ports: allTCP, other: true}, keep)
			require.LessOrEqual(t, cap(keep.ports), 65)
		}
	}
	for i, span := range ports {
		require.Equal(t, 2*i+1, span.Lo, "borrowed span %d", i)
		require.Equal(t, span.Lo, span.Hi)
	}
}
