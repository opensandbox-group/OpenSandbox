// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"net/netip"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func requireHistoryElement(t *testing.T, ctx context.Context, set, key string, present bool) {
	t.Helper()
	args := append([]string{"get", "element", "inet", tableName, set, "{"}, strings.Fields(key)...)
	out, err := exec.CommandContext(ctx, "nft", append(args, "}")...).CombinedOutput()
	if present {
		require.NoError(t, err, "%s %s: %s", set, key, out)
	} else {
		require.Error(t, err, "%s %s", set, key)
		require.Contains(t, string(out), "No such file or directory")
	}
}

func TestNftPartialWithdrawalRetiresOnlyCoveredDNSHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	const a, b = "2001:db8:a::9", "198.18.0.2"
	startWithdrawalEchoPeer(t, ctx, "2443", "28443", "32443")
	m := NewManagerWithOptions(Options{})
	initial := mustPolicy(t, `{"egress":[{"action":"allow","target":"2001:db8:a::/64"},{"action":"allow","target":"198.18.0.0/24"}]}`)
	closed := mustPolicy(t, `{"defaultAction":"deny"}`)
	dns := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[32443]}]}`)
	partial := mustPolicy(t, `{"egress":[{"action":"allow","target":"2001:db8:a::/64"},{"action":"allow","target":"198.18.0.2","ports":[2443]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, initial))
	never := openWithdrawalStream(t, b, "32443")
	_, err := m.ApplyStaticComputingEstablishedDrops(ctx, initial, closed)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, dns))
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: netip.MustParseAddr(a)}, {Addr: netip.MustParseAddr(b)}}))
	allowed := openWithdrawalStream(t, b, "28443")
	requireHistoryElement(t, ctx, "established_whole_tcp_v6", a+" . 28443", true)
	requireHistoryElement(t, ctx, "established_whole_tcp_v4", b+" . 2443", true)
	require.NoError(t, m.ApplyStatic(ctx, partial))
	requireHistoryElement(t, ctx, dynAllowV4Set, b, false)
	requireHistoryElement(t, ctx, dynAllowV6Set, a, false)
	requireHistoryElement(t, ctx, "established_whole_tcp_v6", a+" . 28443", false)
	requireHistoryElement(t, ctx, "established_whole_other_v6", a, false)
	requireHistoryElement(t, ctx, "established_whole_tcp_v4", b+" . 2443", false)
	requireHistoryElement(t, ctx, "established_whole_tcp_v4", b+" . 28443", true)
	requireHistoryElement(t, ctx, "established_whole_other_v4", b, true)
	require.NoError(t, withdrawalEcho(allowed, 65))
	requireWithdrawalDrop(t, ctx, never, 66)
	openWithdrawalStream(t, b, "2443")
}
