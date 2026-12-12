// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNftFirstPortlessDNSAfterWidening(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 85*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	const port, deniedPort = "28443", "32443"
	const v4, unrelated = "198.18.0.2", "198.18.0.3"
	startWithdrawalEchoPeerWithFamily(t, ctx, true, port, deniedPort)
	m := NewManagerWithOptions(Options{})
	wide := mustPolicy(t, `{"defaultAction":"allow"}`)
	whole := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[32443]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, wide))
	denied := openWithdrawalStream(t, v4, deniedPort)
	unobserved := openWithdrawalStream(t, unrelated, port)
	withdrawToDefaultDeny(t, ctx, m, wide)
	require.NoError(t, m.ApplyStatic(ctx, whole)) // The domain hasn't answered yet.
	answer := []ResolvedIP{
		{Addr: netip.MustParseAddr(v4), TTL: time.Second},
		{Addr: netip.MustParseAddr(withdrawalEchoPeerV6), TTL: time.Second},
	}
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", answer))
	var admitted [2]net.Conn
	for i, ip := range answer {
		require.True(t, kernelHasSetElement(t, ctx, resolvedIPSet(ip.Addr), ip.Addr.String()))
		admitted[i] = openWithdrawalStream(t, ip.Addr.String(), port)
	}
	requireWithdrawalDrop(t, ctx, denied, 51)
	requireWithdrawalDrop(t, ctx, unobserved, 52)
	require.Eventually(t, func() bool {
		for _, ip := range answer {
			if kernelHasSetElement(t, ctx, resolvedIPSet(ip.Addr), ip.Addr.String()) {
				return false
			}
		}
		return true
	}, 68*time.Second, 250*time.Millisecond, "both address grants must naturally expire")

	checkEstablishedOnly := func(mark byte) {
		t.Helper()
		for i, ip := range answer {
			require.NoError(t, withdrawalEcho(admitted[i], mark), "established stream to %s", ip.Addr)
			requireWithdrawalSYNDrop(t, ip.Addr.String(), port)
		}
	}
	checkEstablishedOnly(53) // No static capture has occurred since the answer.
	require.NoError(t, m.ApplyStatic(ctx, whole))
	checkEstablishedOnly(54)
}
