// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTCPSpansUnionMergesSortedIntervals(t *testing.T) {
	a := tcpSpans{{Lo: 1, Hi: 3}, {Lo: 8, Hi: 10}, {Lo: 14, Hi: 15}, {Lo: 65535, Hi: 65535}}
	b := tcpSpans{{Lo: 2, Hi: 2}, {Lo: 4, Hi: 6}, {Lo: 9, Hi: 12}, {Lo: 20, Hi: 20}, {Lo: 65533, Hi: 65534}}
	want := tcpSpans{{Lo: 1, Hi: 6}, {Lo: 8, Hi: 12}, {Lo: 14, Hi: 15}, {Lo: 20, Hi: 20}, {Lo: 65533, Hi: 65535}}
	beforeA, beforeB := slices.Clone(a), slices.Clone(b)
	require.Equal(t, want, a.union(b))
	require.Equal(t, want, b.union(a))
	require.Equal(t, beforeA, a)
	require.Equal(t, beforeB, b)
}

func TestTCPSpansSubtractCoverageWalksSingleWindowGaps(t *testing.T) {
	t.Run("blocker crosses gaps", func(t *testing.T) {
		window := tcpSpans{{Lo: 65520, Hi: 65535}}
		first := tcpSpans{{Lo: 65524, Hi: 65525}, {Lo: 65529, Hi: 65531}}
		second := tcpSpans{{Lo: 65522, Hi: 65527}, {Lo: 65530, Hi: 65534}}
		want := tcpSpans{{Lo: 65520, Hi: 65521}, {Lo: 65528, Hi: 65528}, {Lo: 65535, Hi: 65535}}
		require.Equal(t, want, window.subtractCoverage(first, nil, second))
		require.Equal(t, want, window.subtractCoverage(second, first, nil))
	})
	t.Run("fully covered through the last port", func(t *testing.T) {
		window := tcpSpans{{Lo: 65527, Hi: 65535}}
		first := tcpSpans{{Lo: 65527, Hi: 65529}, {Lo: 65531, Hi: 65532}, {Lo: 65535, Hi: 65535}}
		second := tcpSpans{{Lo: 65530, Hi: 65530}, {Lo: 65533, Hi: 65534}}
		require.Empty(t, window.subtractCoverage(first, nil, second))
	})
	t.Run("intersection after the first window", func(t *testing.T) {
		windows := tcpSpans{{Lo: 1001, Hi: 1001}, {Lo: 65531, Hi: 65535}}
		denied := tcpOverlap{
			{{Lo: 1000, Hi: 1000}, {Lo: 1002, Hi: 1002}, {Lo: 65532, Hi: 65534}},
			{{Lo: 1001, Hi: 1001}, {Lo: 65533, Hi: 65535}},
		}
		var pair tcpDenyPair
		require.Equal(t, windows[:1], pair.subtract(windows[:1], nil, nil, denied))
		want := tcpSpans{{Lo: 1001, Hi: 1001}, {Lo: 65531, Hi: 65532}, {Lo: 65535, Hi: 65535}}
		require.Equal(t, want, pair.subtract(windows, nil, nil, denied))
	})
}

func TestWholeDNSStaticVectorsDistinguishSharedPrefixes(t *testing.T) {
	ports := tcpSpans{{Lo: 7, Hi: 8}, {Lo: 10, Hi: 11}}
	var b strings.Builder
	refs := writeWholeDNSEstablishedKeeps(&b, map[netip.Addr]wholeDNSEstablishedKeep{
		netip.MustParseAddr("192.0.2.2"):   {ports: ports[:1]},
		netip.MustParseAddr("192.0.2.10"):  {ports: ports},
		netip.MustParseAddr("2001:db8::1"): {ports: tcpSpans{{Lo: 7, Hi: 8}}, other: true},
		netip.MustParseAddr("2001:db8::2"): {other: true},
	}, true)
	script := b.String()
	v4 := regexp.MustCompile(`established_whole_tcp_v4 \{ 192\.0\.2\.2 : jump (\w+), 192\.0\.2\.10 : jump (\w+) \}`).FindStringSubmatch(script)
	require.Len(t, v4, 3, "the map must give each host a target in numeric address order")
	short, long := v4[1], v4[2]
	require.NotEqual(t, short, long, "shared backing storage cannot give a host another host's ports")
	require.Contains(t, script, "established_whole_tcp_v6 { 2001:db8::1 : jump "+short+" }",
		"equal masks share one group across families and independently of backing storage")
	require.Equal(t, short, historyGroup(t, refs, ports[:1], 2))
	require.Equal(t, long, historyGroup(t, refs, ports, 1))
	require.Contains(t, script, "established_whole_other_v6 { 2001:db8::1, 2001:db8::2 }")
	require.NotContains(t, script, "add element inet opensandbox established_whole_other_v4")
	for _, family := range wholeDNSKeepSets {
		require.Contains(t, script, family.addr+" @"+family.other+" tcp dport 0 ct state established,related accept")
		require.Contains(t, script, family.addr+" @"+family.other+" udp dport != 853 ct state established,related accept")
		require.Contains(t, script, "meta l4proto != { tcp, udp } "+family.addr+" @"+family.other+" ct state established,related accept")
	}
	for group, ports := range map[string]string{short: "7-8", long: "7-8, 10-11"} {
		set := group + "_ports"
		require.Contains(t, script, "add rule inet "+tableName+" "+group+" tcp dport @"+set+" accept\n")
		element := "add element inet " + tableName + " " + set + " { "
		require.Equal(t, 1, strings.Count(script, element))
		require.Contains(t, script, element+ports+" }\n")
	}
}

func alternatingTCPSpans(first, count int) tcpSpans {
	spans := make(tcpSpans, count)
	for i := range spans {
		port := first + 2*i
		spans[i].Lo, spans[i].Hi = port, port
	}
	return spans
}

func TestScopedEstablishedKeepCoverageSharesCompactAncestry(t *testing.T) {
	odd, even := alternatingTCPSpans(1, 2048), alternatingTCPSpans(2, 2048)
	beforeOdd, beforeEven := slices.Clone(odd), slices.Clone(even)
	v4 := netip.MustParsePrefix("198.18.0.0/24")
	nested := netip.MustParsePrefix("198.18.0.128/25")
	v6 := netip.MustParsePrefix("2001:db8::/24")
	var coverage scopedEstablishedKeepCoverage
	coverage.compile(EstablishedDrops{KeepPorts: []EstablishedPortDrop{
		{Ranges: odd},
		{Prefix: v4, Ranges: even},
		{Prefix: nested, Ranges: tcpSpans{{Lo: 4097, Hi: 4098}}},
		{Prefix: v6, Ranges: tcpSpans{{Lo: 2, Hi: 2}}},
	}})

	a := netip.MustParseAddr("198.18.0.1")
	borrowed := coverage.spansAt(a)
	want := tcpSpans{{Lo: 1, Hi: 4096}}
	require.Equal(t, want, borrowed)
	require.LessOrEqual(t, cap(coverage.unions[v4]), len(want)+64, "the owned result must not pin the pre-coalesced buffer")
	samePath := true
	allocs := testing.AllocsPerRun(2, func() {
		for i := range 128 {
			host := netip.AddrFrom4([4]byte{198, 18, 0, byte(i)})
			mask := coverage.spansAt(host)
			samePath = samePath && len(mask) == 1 && mask[0] == want[0]
		}
	})
	require.True(t, samePath)
	require.LessOrEqual(t, allocs, 4.0, "lookups of the same ancestry must not rebuild its dense union")
	require.Equal(t, tcpSpans{{Lo: 1, Hi: 4098}}, coverage.spansAt(netip.MustParseAddr("198.18.0.129")))
	require.Equal(t, beforeOdd, coverage.spansAt(netip.MustParseAddr("198.18.1.1")))
	ipv6 := coverage.spansAt(netip.MustParseAddr("2001:db8::17"))
	require.True(t, ipv6.contains(2))
	require.False(t, ipv6.contains(4096), "same prefix length is not the same authorization path")
	other := tcpSpans{{Lo: 8192, Hi: 8192}, {Lo: 8193, Hi: 8193}}
	extended := append(borrowed, other[0])
	_ = append(coverage.spansAt(a), other[1])
	require.Equal(t, other[0], extended[1], "append to one borrow must not overwrite another")
	require.Equal(t, beforeOdd, odd)
	require.Equal(t, beforeEven, even)

	coverage.compile(EstablishedDrops{KeepPorts: []EstablishedPortDrop{
		{Ranges: tcpSpans{{Lo: 8443, Hi: 8443}}},
		{Prefix: v4, Ranges: tcpSpans{{Lo: 8444, Hi: 8444}}},
	}})
	require.Equal(t, tcpSpans{{Lo: 8443, Hi: 8444}}, coverage.spansAt(a))
	require.Equal(t, want, borrowed, "recompiling must not overwrite an earlier borrow")
	coverage.compile(EstablishedDrops{})
	require.Empty(t, coverage.spansAt(a))
}

func TestScopedEstablishedKeepCoverageBoundsDistinctAncestries(t *testing.T) {
	const hosts = 64
	odd, even := alternatingTCPSpans(1, 16), make(tcpSpans, hosts)
	scopes := make([]EstablishedPortDrop, 1, hosts+1)
	scopes[0].Ranges = odd
	for i := range hosts {
		port := 2 * (i%len(odd) + 1)
		even[i].Lo, even[i].Hi = port, port
		scopes = append(scopes, EstablishedPortDrop{
			Addr:   netip.AddrFrom4([4]byte{198, 18, 0, byte(i + 1)}),
			Ranges: even[i : i+1],
		})
	}
	beforeOdd, beforeEven := slices.Clone(odd), slices.Clone(even)
	var coverage scopedEstablishedKeepCoverage
	coverage.compile(EstablishedDrops{KeepPorts: scopes})

	// A second pass exercises both retained and uncached paths after saturation.
	for range 2 {
		for i, scope := range scopes[1:] {
			mask := coverage.spansAt(scope.Addr)
			for port := 1; port <= 2*len(odd)+1; port++ {
				want := port%2 == 1 && port < 2*len(odd) || port == beforeEven[i].Lo
				if mask.contains(port) != want {
					t.Fatalf("%s port %d: got %v; want kept=%t", scope.Addr, port, mask, want)
				}
			}
		}
	}
	var compiled, retained int
	for _, spans := range coverage.scopes {
		compiled += cap(spans)
	}
	for _, spans := range coverage.unions {
		retained += cap(spans)
	}
	require.Positive(t, retained, "the fixture must exercise cached paths")
	require.Less(t, len(coverage.unions), hosts, "the fixture must exhaust the relative budget")
	require.LessOrEqual(t, retained, compiled, "distinct paths cannot multiply retained span storage")
	require.Equal(t, beforeOdd, odd)
	require.Equal(t, beforeEven, even)
}
