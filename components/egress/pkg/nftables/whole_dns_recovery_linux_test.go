// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNftPartialWithdrawalRetiresOnlyCoveredDNSHistory(t *testing.T) {
	testPartialWithdrawalRetiresOnlyCoveredDNSHistory(t, true)
}

func TestNftPartialWithdrawalRetiresOnlyCoveredDNSHistoryDynamic(t *testing.T) {
	testPartialWithdrawalRetiresOnlyCoveredDNSHistory(t, false)
}

func testPartialWithdrawalRetiresOnlyCoveredDNSHistory(t *testing.T, reapply bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	const v4, v6 = "198.18.0.2", withdrawalEchoPeerV6
	startWithdrawalEchoPeerWithFamily(t, ctx, true, "2443", "28443", "32443")
	m := NewManagerWithOptions(Options{})
	initial := mustPolicy(t, `{"egress":[{"action":"allow","target":"2001:db8:a::/64"},{"action":"allow","target":"198.18.0.0/24"}]}`)
	dns := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[32443]}]}`)
	partial := mustPolicy(t, `{"egress":[{"action":"allow","target":"2001:db8:a::/64"},{"action":"allow","target":"198.18.0.2","ports":[2443]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, initial))
	never := openWithdrawalStream(t, v4, "32443")
	withdrawToDefaultDeny(t, ctx, m, initial)
	require.NoError(t, m.ApplyStatic(ctx, dns))
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{historyIP(v4), historyIP(v6)}))
	allowedV4, allowedV6 := openWithdrawalStream(t, v4, "28443"), openWithdrawalStream(t, v6, "28443")
	if reapply {
		require.NoError(t, m.ApplyStatic(ctx, dns))
	}
	before := kernelWholeDNSGroup(t, ctx, v4)
	require.NotEmpty(t, before, "the dynamic admission itself must have recorded history")
	require.Equal(t, before, kernelWholeDNSGroup(t, ctx, v6))
	require.True(t, kernelHasSetElement(t, ctx, before+"_ports", "2443"))
	require.True(t, kernelHasSetElement(t, ctx, before+"_ports", "28443"))

	require.NoError(t, m.ApplyStatic(ctx, partial))
	require.False(t, kernelHasSetElement(t, ctx, dynAllowV4Set, v4))
	require.False(t, kernelHasSetElement(t, ctx, dynAllowV6Set, v6))
	require.Empty(t, kernelWholeDNSGroup(t, ctx, v6))
	require.False(t, kernelHasSetElement(t, ctx, wholeDNSKeepSets[1].other, v6))
	after := kernelWholeDNSGroup(t, ctx, v4)
	require.NotEmpty(t, after)
	require.False(t, kernelHasSetElement(t, ctx, after+"_ports", "2443"))
	require.True(t, kernelHasSetElement(t, ctx, after+"_ports", "28443"))
	require.True(t, kernelHasSetElement(t, ctx, wholeDNSKeepSets[0].other, v4))
	require.NoError(t, withdrawalEcho(allowedV4, 65))
	require.NoError(t, withdrawalEcho(allowedV6, 66))
	requireWithdrawalDrop(t, ctx, never, 67)
	openWithdrawalStream(t, v4, "2443")
}
