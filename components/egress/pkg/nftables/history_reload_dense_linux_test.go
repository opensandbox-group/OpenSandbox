// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func TestNftDenseDNSReloadPreservesEffectivePortUnion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	startWithdrawalEchoPeer(t, ctx, "2", "4", "65000")
	const host = "198.18.0.2"
	policyWith := func(liftFirst bool) *policy.NetworkPolicy {
		t.Helper()
		rules := []map[string]any{{"action": "allow", "target": "api.example"}}
		for start := 0; start < 4096; start += 256 {
			ports := make([]int, 256)
			for i := range ports {
				ports[i] = 2 * (start + i + 1)
			}
			if liftFirst && start == 0 {
				ports[0] = 65000
			}
			rules = append(rules, map[string]any{"action": "deny", "ports": ports})
		}
		raw, err := json.Marshal(map[string]any{"egress": rules})
		require.NoError(t, err)
		return mustPolicy(t, string(raw))
	}
	m := NewManagerWithOptions(Options{})
	wide := mustPolicy(t, `{"defaultAction":"allow"}`)
	closed := mustPolicy(t, `{"defaultAction":"deny"}`)
	require.NoError(t, m.ApplyStatic(ctx, wide))
	never := openWithdrawalStream(t, host, "4")
	_, err := m.ApplyStaticComputingEstablishedDrops(ctx, wide, closed)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, policyWith(false)))
	require.NoError(t, m.AddResolvedDomain(ctx, "api.example", []ResolvedIP{{Addr: netip.MustParseAddr(host)}}))
	oldOnly := openWithdrawalStream(t, host, "65000")
	require.NoError(t, m.ApplyStatic(ctx, policyWith(true)))
	newOnly := openWithdrawalStream(t, host, "2")
	require.NoError(t, withdrawalEcho(oldOnly, 75), "an ordinary deny must not cut prior admitted traffic")
	require.NoError(t, m.ApplyStatic(ctx, closed))
	require.NoError(t, withdrawalEcho(newOnly, 76))
	require.NoError(t, withdrawalEcho(oldOnly, 77))
	requireWithdrawalDrop(t, ctx, never, 78)
	for _, port := range []string{"2", "65000"} {
		conn, err := net.DialTimeout("tcp4", net.JoinHostPort(host, port), 250*time.Millisecond)
		if conn != nil {
			_ = conn.Close()
		}
		var timeout net.Error
		require.ErrorAs(t, err, &timeout)
		require.True(t, timeout.Timeout(), "history alone must not permit a fresh connection")
	}
}
