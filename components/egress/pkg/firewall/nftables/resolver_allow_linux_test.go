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

//go:build linux

package nftables

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

// TestNftResolverAllowedOnDNSPortOnly sends unmarked traffic, the way a client
// reaches a resolver that skips the DNS redirect, through a real kernel table.
func TestNftResolverAllowedOnDNSPortOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}

	const host, dns, other = "198.18.0.2", "53", "18080"
	startWithdrawalEchoPeer(t, ctx, dns, other)
	resolvers := []netip.AddrPort{netip.MustParseAddrPort(net.JoinHostPort(host, dns))}
	withResolver := func(raw string) *policy.NetworkPolicy {
		return mustPolicy(t, raw).WithResolverAllow(resolvers)
	}
	open := withResolver(`{"defaultAction":"allow","egress":[]}`)
	closed := withResolver(`{"defaultAction":"deny","egress":[]}`)
	udp := func(port string) net.Conn {
		t.Helper()
		c, err := net.Dial("udp4", net.JoinHostPort(host, port))
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	m := NewManagerWithOptions(Options{})

	require.NoError(t, m.ApplyStatic(ctx, open))
	dnsTCP, otherTCP := openWithdrawalStream(t, host, dns), openWithdrawalStream(t, host, other)
	dnsUDP, otherUDP := udp(dns), udp(other)
	require.NoError(t, withdrawalEcho(dnsUDP, 1))
	require.NoError(t, withdrawalEcho(otherUDP, 1))

	_, err := m.ApplyStaticComputingEstablishedDrops(ctx, open, closed)
	require.NoError(t, err)
	require.NoError(t, withdrawalEcho(dnsTCP, 2), "established DNS over TCP must survive")
	require.NoError(t, withdrawalEcho(dnsUDP, 2), "established DNS over UDP must survive")
	requireWithdrawalDrop(t, ctx, otherTCP, 2)
	require.Error(t, withdrawalEcho(otherUDP, 2))

	require.NoError(t, m.ApplyStatic(ctx, closed))
	openWithdrawalStream(t, host, dns)
	require.NoError(t, withdrawalEcho(udp(dns), 3), "new DNS over UDP must pass")
	require.Error(t, withdrawalEcho(udp(other), 3))
	fresh, err := net.DialTimeout("tcp4", net.JoinHostPort(host, other), time.Second)
	if fresh != nil {
		require.NoError(t, fresh.Close())
	}
	var opErr *net.OpError
	require.ErrorAs(t, err, &opErr)
	require.True(t, opErr.Timeout(), "another service on the resolver address should be filtered: %v", err)
}
