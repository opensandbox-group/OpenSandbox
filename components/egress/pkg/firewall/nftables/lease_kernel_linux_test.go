// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package nftables

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func TestNftDynamicNetlinkLeases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	nft, err := exec.LookPath("nft")
	require.NoError(t, err)
	m := NewManagerWithOptions(Options{})
	m.run = func(ctx context.Context, script string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, nft, "-f", "-")
		cmd.Stdin = strings.NewReader(script)
		return runNftCommand(ctx, cmd)
	}
	const domain = "www.example.com"
	p := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	m.run = defaultRunner

	nftCommand := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(ctx, nft, args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	// Static rules reference the IPv6 set, so use a bare table to test a missing set.
	nftCommand("delete", "table", "inet", tableName)
	nftCommand("add", "table", "inet", tableName)
	nftCommand("add", "set", "inet", tableName, dynAllowV4Set, "{ type ipv4_addr; timeout 360s; }")
	t.Setenv("PATH", t.TempDir()) // Any CLI fallback for lease writes must fail.

	ips := []ResolvedIP{
		{Addr: netip.MustParseAddr("192.0.2.1"), TTL: 90 * time.Second},
		{Addr: netip.MustParseAddr("2001:db8::1"), TTL: 120 * time.Second},
	}
	var script strings.Builder
	for _, ip := range ips {
		WriteTimedElement(&script, tableName, resolvedIPSet(ip.Addr), ip.Addr, ip.TTL)
	}
	// Force IPv4 operations to precede the failing IPv6 operation.
	_, err = m.runDNSLease(ctx, script.String())
	require.ErrorIs(t, err, syscall.ENOENT)
	require.Empty(t, readKernelSetLeaseExpiry(t, ctx, nft, dynAllowV4Set), "an earlier IPv4 write must roll back")
	require.ErrorIs(t, m.AddResolvedDomain(ctx, domain, ips), syscall.ENOENT)
	require.Empty(t, readKernelSetLeaseExpiry(t, ctx, nft, dynAllowV4Set))
	require.Empty(t, m.tracker.dynamicIPs)
	require.Empty(t, m.domains)

	nftCommand("add", "set", "inet", tableName, dynAllowV6Set, "{ type ipv6_addr; timeout 360s; }")
	require.NoError(t, m.AddResolvedDomain(ctx, domain, ips))
	require.Len(t, m.tracker.dynamicIPs, len(ips))
	require.Len(t, m.domains[domain].addresses, len(ips))
	checkExpiry := func() {
		t.Helper()
		for _, ip := range ips {
			expires := readKernelSetLeaseExpiry(t, ctx, nft, resolvedIPSet(ip.Addr))[ip.Addr.String()]
			want := int(ClampTTL(ip.TTL).Seconds())
			require.Greater(t, expires, want-15, "%s expiry", ip.Addr)
			require.LessOrEqual(t, expires, want, "%s expiry", ip.Addr)
		}
	}
	checkExpiry()

	ips[0].TTL, ips[1].TTL = 150*time.Second, 180*time.Second
	require.NoError(t, m.AddResolvedDomain(ctx, domain, ips))
	checkExpiry()

	ips[0].TTL, ips[1].TTL = 210*time.Second, 240*time.Second
	require.NoError(t, m.applyDomainRefresh(ctx, domain, m.domains[domain], ips))
	checkExpiry()

	// Verify connection refresh and scoped endpoint sets also run over direct
	// netlink with no nft binary on PATH.
	require.NoError(t, m.tracker.refreshActiveConnections(ctx, []tcpConnection{
		{remote: ips[0].Addr, state: "ESTABLISHED"},
		{remote: ips[1].Addr, state: "ESTABLISHED"},
	}, m))
	for _, ip := range ips {
		expires := readKernelSetLeaseExpiry(t, ctx, nft, resolvedIPSet(ip.Addr))[ip.Addr.String()]
		require.Greater(t, expires, dynSetTimeoutS-15, "%s connection refresh expiry", ip.Addr)
		require.LessOrEqual(t, expires, dynSetTimeoutS, "%s connection refresh expiry", ip.Addr)
	}

	scoped := NewManagerWithOptions(Options{
		UpstreamProxy:  &UpstreamProxyEndpoint{Port: 3128, UID: 10042},
		Telemetry:      &UpstreamProxyEndpoint{Port: 4318, Mark: 0x8},
		BlockedWebhook: &UpstreamProxyEndpoint{Port: 8443, Mark: 0x10},
	})
	scoped.run = func(ctx context.Context, script string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, nft, "-f", "-")
		cmd.Stdin = strings.NewReader(script)
		return runNftCommand(ctx, cmd)
	}
	require.NoError(t, scoped.ApplyStatic(ctx, p))
	scoped.run = defaultRunner

	proxyIPs := []ResolvedIP{
		{Addr: netip.MustParseAddr("10.9.8.7"), TTL: 90 * time.Second},
		{Addr: netip.MustParseAddr("fd00::1"), TTL: 90 * time.Second},
	}
	telemetryIPs := []ResolvedIP{{Addr: netip.MustParseAddr("10.8.7.6"), TTL: 90 * time.Second}}
	webhookIPs := []ResolvedIP{{Addr: netip.MustParseAddr("10.7.6.5"), TTL: 90 * time.Second}}
	require.NoError(t, scoped.AddUpstreamProxyIPs(ctx, proxyIPs))
	require.NoError(t, scoped.AddTelemetryIPs(ctx, telemetryIPs))
	require.NoError(t, scoped.AddBlockedWebhookIPs(ctx, webhookIPs))
	require.Contains(t, readKernelSetLeaseExpiry(t, ctx, nft, upstreamProxyV4Set), "10.9.8.7")
	require.Contains(t, readKernelSetLeaseExpiry(t, ctx, nft, upstreamProxyV6Set), "fd00::1")
	require.Contains(t, readKernelSetLeaseExpiry(t, ctx, nft, telemetryV4Set), "10.8.7.6")
	require.Contains(t, readKernelSetLeaseExpiry(t, ctx, nft, blockedWebhookV4Set), "10.7.6.5")
}

func TestNftDomainAnswerDoesNotShortenSharedLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	m := NewManagerWithOptions(Options{})
	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, p))
	addr := netip.MustParseAddr("192.0.2.1")
	require.NoError(t, m.AddResolvedDomain(ctx, "long.example.com", []ResolvedIP{{Addr: addr, TTL: 300 * time.Second}}))
	require.NoError(t, m.AddResolvedDomain(ctx, "short.example.com", []ResolvedIP{{Addr: addr, TTL: time.Second}}))
	leases := readKernelLeaseExpiry(t, ctx)
	require.Contains(t, leases, addr.String())
	require.Greater(t, leases[addr.String()], 240, "the shorter answer must not replace a live long lease")
}

func TestNftPolicyReplacementKeepsOnlySurvivingDomainLeases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	m := NewManagerWithOptions(Options{})
	now := time.Unix(1000, 0)
	m.tracker.now = func() time.Time { return now }
	wide, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	tight, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"keep.example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, wide))
	shared := netip.MustParseAddr("192.0.2.1")
	removed := netip.MustParseAddr("192.0.2.2")
	unattributed := netip.MustParseAddr("192.0.2.3")
	require.NoError(t, m.AddResolvedDomain(ctx, "keep.example.com", []ResolvedIP{{Addr: shared, TTL: 120 * time.Second}}))
	require.NoError(t, m.AddResolvedDomain(ctx, "remove.example.com", []ResolvedIP{{Addr: shared, TTL: 300 * time.Second}, {Addr: removed, TTL: 300 * time.Second}}))
	require.NoError(t, m.AddResolvedIPs(ctx, []ResolvedIP{{Addr: unattributed, TTL: 300 * time.Second}}))
	before := readKernelLeaseExpiry(t, ctx)
	require.Len(t, before, 3)
	require.Greater(t, before[shared.String()], 240)

	now = now.Add(70 * time.Second)
	require.NoError(t, m.ApplyStatic(ctx, tight))
	after := readKernelLeaseExpiry(t, ctx)
	require.Len(t, after, 1, "the revoked and unattributed leases must not survive")
	require.Contains(t, after, shared.String())
	require.Greater(t, after[shared.String()], 90, "the still-permitted source keeps its remaining lease")
	require.LessOrEqual(t, after[shared.String()], 110, "replacement cannot renew or inherit the revoked source's longer lease")

	require.NoError(t, m.ApplyStatic(ctx, policy.DefaultDenyPolicy()))
	require.Empty(t, readKernelLeaseExpiry(t, ctx), "revoking the last source must remove the shared lease")
	require.Error(t, m.AddResolvedDomain(ctx, "keep.example.com", []ResolvedIP{{Addr: shared, TTL: time.Minute}}))
	require.Empty(t, readKernelLeaseExpiry(t, ctx), "a delayed DNS answer must not restore the revoked lease")
}

func TestNftSharedIPTeardownCountsOnlyDroppedLeases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	const keep = "keep.example.com"
	wide := mustPolicy(t, `{"egress":[{"action":"allow","target":"*.example.com"}]}`)
	tight := mustPolicy(t, `{"egress":[{"action":"allow","target":"keep.example.com"}]}`)
	shared := netip.MustParseAddr("192.0.2.1")
	flow := []byte("ipv4 2 tcp 6 431999 ESTABLISHED src=10.0.0.2 dst=192.0.2.1 sport=12345 dport=443 src=192.0.2.1 dst=10.0.0.2 sport=443 dport=12345 [ASSURED]\n")
	for _, tc := range []struct {
		name         string
		elapsed      time.Duration
		retired      bool
		earlyTCP     bool
		refreshTCP   bool
		clockStep    time.Duration
		maxRemaining int
		removedFirst bool
		want         int
	}{
		{name: "live retired owner", elapsed: time.Minute, retired: true, want: 0},
		{name: "expired retired owner", elapsed: 121 * time.Second, retired: true, want: 1},
		{name: "expired retired owner with unrelated TCP", elapsed: 121 * time.Second, retired: true, refreshTCP: true, want: 1},
		{name: "expired renewable owner in DNS backoff", elapsed: 121 * time.Second, want: 1},
		{name: "previously credited owner after a delayed TCP poll", elapsed: 361 * time.Second, retired: true, earlyTCP: true, refreshTCP: true, want: 0},
		{name: "lease expires while rendering replacement", elapsed: 110 * time.Second, retired: true, clockStep: 11 * time.Second, want: 1},
		{name: "lease expires while assembling timed elements", elapsed: 110 * time.Second, retired: true, clockStep: 6 * time.Second, want: 1},
		{name: "live lease loses time while assembling timed elements", elapsed: 110 * time.Second, retired: true, clockStep: 3 * time.Second, maxRemaining: 4, want: 0},
		{name: "revoked sources do not delay the replacement", elapsed: 59 * time.Second, retired: true, clockStep: 2 * time.Second, removedFirst: true, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManagerWithOptions(Options{})
			now := time.Unix(1000, 0)
			m.tracker.now = func() time.Time { return now }
			require.NoError(t, m.ApplyStatic(ctx, wide))
			if tc.removedFirst {
				for i := range 4 {
					addr := netip.AddrFrom4([4]byte{192, 0, 2, byte(10 + i)})
					require.NoError(t, m.AddResolvedDomain(ctx, "remove.example.com", []ResolvedIP{{Addr: addr, TTL: time.Duration(i) * time.Second}}))
				}
			}
			require.NoError(t, m.AddResolvedDomain(ctx, keep, []ResolvedIP{{Addr: shared, TTL: time.Minute}}))
			active := []tcpConnection{{remote: shared, state: "ESTABLISHED"}}
			if tc.retired {
				m.applyDomainRefresh(ctx, keep, m.domains[keep], nil)
			}
			if tc.earlyTCP {
				require.NoError(t, m.tracker.refreshActiveConnections(ctx, active, m))
			}
			now = now.Add(tc.elapsed)
			if !tc.retired {
				m.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
					return nil, errors.New("resolver temporarily unavailable")
				})
				require.True(t, m.domains[keep].retryAt.After(now), "expired observation must be in retry backoff")
			}
			if !tc.removedFirst {
				require.NoError(t, m.AddResolvedDomain(ctx, "remove.example.com", []ResolvedIP{{Addr: shared, TTL: 300 * time.Second}}))
			}
			if tc.refreshTCP {
				require.NoError(t, m.tracker.refreshActiveConnections(ctx, active, m))
			}
			if tc.clockStep != 0 {
				m.tracker.now = func() time.Time {
					snapshotAt := now
					now = now.Add(tc.clockStep)
					return snapshotAt
				}
			}
			if tc.removedFirst {
				plan := m.retainedDomainLeasesLocked(tight, now, true)
				require.Equal(t, m.tracker.dynamicIPs[shared], plan.nextExpiry,
					"only the surviving grant may set the replacement's replan deadline")
			}
			_, err := m.ApplyStaticComputingEstablishedDrops(ctx, wide, tight)
			require.NoError(t, err)
			m.tracker.now = func() time.Time { return now }
			leases := readKernelLeaseExpiry(t, ctx)
			remaining, retained := leases[shared.String()]
			require.Equal(t, tc.want == 0, retained, "only a still-live source may keep the shared grant")
			if tc.maxRemaining != 0 {
				require.Positive(t, remaining)
				require.LessOrEqual(t, remaining, tc.maxRemaining, "kernel timeout must use the remaining time after assembly")
			}
			if tc.removedFirst {
				require.Len(t, leases, 1)
				for i := range 4 {
					addr := netip.AddrFrom4([4]byte{192, 0, 2, byte(10 + i)})
					require.True(t, m.lastDrops.MatchesFlow(addr, 443), "expired revoked sources remain teardown targets")
				}
			}
			require.Equal(t, tc.want, countMatchingConntrackFlowsData(flow, m.lastDrops),
				"the conntrack count must agree with whether the shared grant survives")
			require.NoError(t, m.ApplyStatic(ctx, tight))
			require.Equal(t, tc.want, countMatchingConntrackFlowsData(flow, m.lastDrops),
				"ordinary reload must not turn an expired source into a keep")
		})
	}
}

func TestNftUnknownPolicyApplyFencesDNSUntilVerifiedReplacement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	m := NewManagerWithOptions(Options{})
	allow, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, allow))
	m.run = func(ctx context.Context, script string) ([]byte, error) {
		m.run = defaultRunner
		out, err := defaultRunner(ctx, script)
		if err != nil {
			return out, err
		}
		return out, &ApplyError{Effect: ApplyUnknown, Err: errors.New("lost nft apply acknowledgement")}
	}
	require.Error(t, m.ApplyStatic(ctx, policy.DefaultDenyPolicy()))
	ips := []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.4"), TTL: time.Minute}}
	require.Error(t, m.AddResolvedDomain(ctx, "example.com", ips), "an old-policy answer cannot be granted after an unacknowledged replacement")
	require.Empty(t, readKernelLeaseExpiry(t, ctx))
	require.NoError(t, m.ApplyStatic(ctx, allow))
	require.NoError(t, m.AddResolvedDomain(ctx, "example.com", ips))
	require.Contains(t, readKernelLeaseExpiry(t, ctx), ips[0].Addr.String())
}

func readKernelLeaseExpiry(t *testing.T, ctx context.Context) map[string]int {
	t.Helper()
	return readKernelSetLeaseExpiry(t, ctx, "nft", dynAllowV4Set)
}

func readKernelSetLeaseExpiry(t *testing.T, ctx context.Context, nft, set string) map[string]int {
	t.Helper()
	data, err := exec.CommandContext(ctx, nft, "-j", "list", "set", "inet", tableName, set).CombinedOutput()
	require.NoError(t, err, "%s", data)
	var result struct {
		Nftables []struct {
			Set struct {
				Elem []struct {
					Elem struct {
						Val     string
						Expires int
					}
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(data, &result))
	leases := make(map[string]int)
	for _, entry := range result.Nftables {
		for _, wrapper := range entry.Set.Elem {
			leases[wrapper.Elem.Val] = wrapper.Elem.Expires
		}
	}
	return leases
}
