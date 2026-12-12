// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/alibaba/opensandbox/egress/pkg/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
)

func kernelWholeDNSGroup(t *testing.T, ctx context.Context, addr string) string {
	t.Helper()
	family := 0
	if netip.MustParseAddr(addr).Is6() {
		family = 1
	}
	set := wholeDNSKeepSets[family].tcp
	out, err := exec.CommandContext(ctx, "nft", "get", "element", "inet", tableName, set, "{", addr, "}").CombinedOutput()
	if err != nil {
		require.Contains(t, string(out), "No such file or directory")
		return ""
	}
	_, verdict, found := strings.Cut(string(out), " : jump ")
	require.True(t, found, "%s", out)
	return strings.Trim(strings.Fields(verdict)[0], `"},`)
}

func TestNftWholeDNSVerdictGroupsMoveAndRetire(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	const a, b, v6 = "198.18.0.2", "198.18.0.3", withdrawalEchoPeerV6
	startWithdrawalEchoPeerWithFamily(t, ctx, true, "2443", "28443", "32443")
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		require.NoError(t, provider.Shutdown(context.Background()))
	})
	require.NoError(t, telemetry.RegisterDropMetrics())
	cfg := droptelemetry.Config{Mode: droptelemetry.Counter}
	m := NewManagerWithOptions(Options{BlockDoT: true, DropTelemetry: droptelemetry.New(cfg, tableName)})
	now := time.Unix(1000, 0)
	m.now = func() time.Time { return now }
	m.tracker.now = m.now
	wide := mustPolicy(t, `{"defaultAction":"allow"}`)
	old := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[2443,32443]}]}`)
	next := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[32443]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, wide))
	never, neverV6 := openWithdrawalStream(t, b, "32443"), openWithdrawalStream(t, v6, "32443")
	beforeReplacement := openWithdrawalStream(t, a, "32443")
	withdrawToDefaultDeny(t, ctx, m, wide)
	require.NoError(t, m.ApplyStatic(ctx, old))
	answer := []ResolvedIP{historyIP(a), historyIP(b), historyIP(v6)}
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", answer))
	group := kernelWholeDNSGroup(t, ctx, a)
	require.NotEmpty(t, group)
	require.Equal(t, group, kernelWholeDNSGroup(t, ctx, b))
	require.Equal(t, group, kernelWholeDNSGroup(t, ctx, v6), "families share the scalar port group")
	allowed, allowedV6 := openWithdrawalStream(t, a, "28443"), openWithdrawalStream(t, v6, "28443")
	requireWithdrawalDrop(t, ctx, beforeReplacement, 70)

	// The replacement cannot grow history from expired sources. Re-read the
	// group name because a successful table replacement can assign new ordinals.
	now = now.Add(61 * time.Second)
	require.NoError(t, m.ApplyStatic(ctx, next))
	var metrics metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &metrics))
	var harvested int64
	for _, scope := range metrics.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != "egress.blocked.packets" {
				continue
			}
			for _, point := range metric.Data.(metricdata.Sum[int64]).DataPoints {
				if reason, ok := point.Attributes.Value("reason"); ok && reason.AsString() == string(droptelemetry.EstablishedRevoke) {
					harvested += point.Value
				}
			}
		}
	}
	require.Positive(t, harvested, "static replacement must harvest the previous withdrawal counter")
	group = kernelWholeDNSGroup(t, ctx, a)
	require.NotEmpty(t, group)
	require.Equal(t, group, kernelWholeDNSGroup(t, ctx, v6))
	require.True(t, kernelHasSetElement(t, ctx, group+"_ports", "28443"))
	for _, port := range []string{"0", "853", "2443", "32443"} {
		require.False(t, kernelHasSetElement(t, ctx, group+"_ports", port), "port %s never gained TCP history", port)
	}
	require.True(t, kernelHasSetElement(t, ctx, wholeDNSKeepSets[0].other, a))
	require.True(t, kernelHasSetElement(t, ctx, wholeDNSKeepSets[1].other, v6))
	require.NoError(t, withdrawalEcho(allowed, 71))
	require.NoError(t, withdrawalEcho(allowedV6, 74))
	requireWithdrawalDrop(t, ctx, never, 72)
	requireWithdrawalDrop(t, ctx, neverV6, 75)
	for _, host := range []string{a, v6} {
		require.False(t, kernelHasSetElement(t, ctx, resolvedIPSet(netip.MustParseAddr(host)), host))
		requireWithdrawalSYNDrop(t, host, "28443")
	}
	readDrops := func() uint64 {
		t.Helper()
		out, err := exec.CommandContext(ctx, "nft", "-j", "list", "counters", "table", "inet", tableName).CombinedOutput()
		require.NoError(t, err, "%s", out)
		counts, err := droptelemetry.ParseCounters(out)
		require.NoError(t, err)
		return counts[string(droptelemetry.EstablishedRevoke)]
	}
	before := readDrops()
	require.Positive(t, before)

	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", answer[:1]))
	wider := kernelWholeDNSGroup(t, ctx, a)
	require.NotEmpty(t, wider)
	require.NotEqual(t, group, wider)
	require.Equal(t, group, kernelWholeDNSGroup(t, ctx, b))
	require.Equal(t, group, kernelWholeDNSGroup(t, ctx, v6))
	require.True(t, kernelHasSetElement(t, ctx, wider+"_ports", "2443"))
	require.False(t, kernelHasSetElement(t, ctx, wider+"_ports", "32443"))
	openWithdrawalStream(t, a, "2443")

	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", answer[1:]))
	require.Equal(t, wider, kernelWholeDNSGroup(t, ctx, b))
	require.Equal(t, wider, kernelWholeDNSGroup(t, ctx, v6))
	for _, object := range [][]string{{"chain", group}, {"set", group + "_ports"}} {
		out, err := exec.CommandContext(ctx, "nft", "list", object[0], "inet", tableName, object[1]).CombinedOutput()
		require.Error(t, err)
		require.Contains(t, string(out), "No such file or directory")
	}
	require.GreaterOrEqual(t, readDrops(), before, "incremental changes must not reset the counter")
	require.NoError(t, withdrawalEcho(allowed, 73))
	require.NoError(t, withdrawalEcho(allowedV6, 76))
}

func TestNftExpiredDNSHistoryQuotaReclaimsBeforeGrant(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	startWithdrawalEchoPeer(t, ctx, "28443", "28444")
	m := NewManagerWithOptions(Options{UpstreamProxy: &UpstreamProxyEndpoint{Port: 28444, UID: uint32(os.Geteuid())}})
	now := time.Unix(1000, 0)
	m.now = func() time.Time { return now }
	m.tracker.now = m.now
	seedWithdrawnPolicy(t, m, `{"defaultAction":"allow"}`)
	p := mustPolicy(t, `{"egress":[{"action":"allow","target":"*.history.example"},{"action":"deny","target":"198.18.0.3","ports":[28444]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	first, upstream := historyIP("198.18.0.2"), historyIP("198.18.0.3")
	var answer [maxDomainAddresses]ResolvedIP
	// Fill the independent 16K history budget across two generations of
	// DNS owners without exceeding the smaller concurrent cache limit.
	for i := range staticHistoryHosts / len(answer) {
		if i == maxResolvedDomains {
			now = now.Add(61 * time.Second)
		}
		for j := range answer {
			k := i*len(answer) + j
			answer[j] = ResolvedIP{Addr: netip.AddrFrom4([4]byte{198, 19, byte(k >> 8), byte(k)})}
		}
		if i == staticHistoryHosts/len(answer)-1 {
			answer[0] = first
		}
		require.NoError(t, m.AddResolvedDomain(ctx, fmt.Sprintf("d%d.history.example", i), answer[:]))
	}
	require.Len(t, m.lastDrops.wholeDNSKeeps, 16_384)
	group := kernelWholeDNSGroup(t, ctx, first.Addr.String())
	require.NotEmpty(t, group)
	admitted := openWithdrawalStream(t, first.Addr.String(), "28443")
	// Free a cache slot without aging the kernel leases we want to preserve.
	now = now.Add(61 * time.Second)
	require.NoError(t, m.AddResolvedIPs(ctx, []ResolvedIP{first}))
	require.NoError(t, m.AddUpstreamProxyIPs(ctx, []ResolvedIP{upstream}))
	openWithdrawalStream(t, upstream.Addr.String(), "28444")
	nearExpiry := netip.MustParseAddr("192.0.2.10")
	require.NoError(t, m.addResolvedDeadlinesLocked(ctx, map[netip.Addr]time.Time{nearExpiry: now.Add(3 * time.Second)}, now, directDNSGrant, false))
	m.lastDropsAt = m.now().Add(-establishedCarryTTL())
	m.run = func(ctx context.Context, script string) ([]byte, error) {
		if strings.HasPrefix(script, flushWithdrawal) || strings.HasPrefix(script, "delete table ") {
			require.True(t, kernelHasSetElement(t, ctx, dynAllowV4Set, nearExpiry.String()))
			require.Eventually(t, func() bool {
				return !kernelHasSetElement(t, ctx, dynAllowV4Set, nearExpiry.String())
			}, 8*time.Second, 50*time.Millisecond, "a concurrent timed element must not be replayed")
		}
		return defaultRunner(ctx, script)
	}
	require.NoError(t, m.AddResolvedDomain(ctx, "new.history.example", []ResolvedIP{upstream}))
	require.Empty(t, m.lastDrops.wholeDNSKeeps)
	require.False(t, kernelHasSetElement(t, ctx, dynAllowV4Set, nearExpiry.String()))
	for _, ip := range []ResolvedIP{first, upstream} {
		require.True(t, kernelHasSetElement(t, ctx, dynAllowV4Set, ip.Addr.String()))
	}
	require.True(t, kernelHasSetElement(t, ctx, upstreamProxyV4Set, upstream.Addr.String()))
	openWithdrawalStream(t, upstream.Addr.String(), "28444")
	openWithdrawalStream(t, upstream.Addr.String(), "28443")
	require.NoError(t, withdrawalEcho(admitted, 82))
	out, err := defaultRunner(ctx, "list table inet "+tableName+"\n")
	require.NoError(t, err, "%s", out)
	for _, family := range wholeDNSKeepSets {
		require.NotContains(t, string(out), family.tcp)
		require.NotContains(t, string(out), family.other)
	}
	require.NotContains(t, string(out), group)
	require.NotContains(t, string(out), wholeDNSGuardChain)
}

func TestNftUnacknowledgedFirstDNSHistoryDoesNotSurviveRepair(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if !isolatedNftTest(t, ctx) {
		return
	}
	startWithdrawalEchoPeer(t, ctx, "28443")
	m := NewManagerWithOptions(Options{})
	const host, other = "198.18.0.2", "198.18.0.3"
	wide := mustPolicy(t, `{"defaultAction":"allow"}`)
	whole := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, wide))
	unconfirmed := openWithdrawalStream(t, other, "28443")
	withdrawToDefaultDeny(t, ctx, m, wide)
	require.NoError(t, m.ApplyStatic(ctx, whole))
	grant := func(addr string) error { return m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{historyIP(addr)}) }
	m.run = func(ctx context.Context, script string) ([]byte, error) {
		out, err := defaultRunner(ctx, script)
		require.NoError(t, err, "%s", out)
		return out, &ApplyError{Effect: ApplyUnknown, Err: context.DeadlineExceeded}
	}
	require.ErrorIs(t, grant(other), context.DeadlineExceeded)
	group := kernelWholeDNSGroup(t, ctx, other)
	require.NotEmpty(t, group, "the kernel wrote, but the manager didn't get the ACK")
	require.True(t, kernelHasSetElement(t, ctx, group+"_ports", "28443"))
	m.run = defaultRunner
	require.ErrorIs(t, grant(host), errStaticStateUncertain)
	require.NoError(t, m.ApplyStatic(ctx, whole))
	require.Empty(t, kernelWholeDNSGroup(t, ctx, other))
	requireWithdrawalDrop(t, ctx, unconfirmed, 55)
	require.NoError(t, grant(host))
	openWithdrawalStream(t, host, "28443")
}
