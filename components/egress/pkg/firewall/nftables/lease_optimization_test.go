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

package nftables

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func TestConnectionRefreshAndScopedEndpointsUseDNSLeaseRunner(t *testing.T) {
	ctx := context.Background()
	var cliScripts, leaseScripts []string
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		cliScripts = append(cliScripts, script)
		return nil, nil
	}, Options{
		UpstreamProxy:  &UpstreamProxyEndpoint{Port: 3128, UID: 10042},
		Telemetry:      &UpstreamProxyEndpoint{Port: 4318, Mark: 0x8},
		BlockedWebhook: &UpstreamProxyEndpoint{Port: 8443, Mark: 0x10},
	})
	m.runDNSLease = func(_ context.Context, script string) ([]byte, error) {
		leaseScripts = append(leaseScripts, script)
		return nil, nil
	}

	now := time.Unix(1_000, 0)
	m.tracker.now = func() time.Time { return now }

	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, p))
	require.Len(t, cliScripts, 1, "static apply must still use the full runner")
	require.Empty(t, leaseScripts)

	ip := netip.MustParseAddr("192.0.2.10")
	require.NoError(t, m.AddResolvedDomain(ctx, "api.example.com", []ResolvedIP{{Addr: ip, TTL: time.Minute}}))
	require.NoError(t, m.tracker.refreshActiveConnections(ctx, []tcpConnection{{remote: ip, state: "ESTABLISHED"}}, m))
	require.NoError(t, m.AddUpstreamProxyIPs(ctx, []ResolvedIP{{Addr: netip.MustParseAddr("10.9.8.7"), TTL: time.Minute}}))
	require.NoError(t, m.AddTelemetryIPs(ctx, []ResolvedIP{{Addr: netip.MustParseAddr("10.8.7.6"), TTL: time.Minute}}))
	require.NoError(t, m.AddBlockedWebhookIPs(ctx, []ResolvedIP{{Addr: netip.MustParseAddr("10.7.6.5"), TTL: time.Minute}}))

	require.Len(t, cliScripts, 1, "lease refreshes and scoped endpoints must not invoke CLI runner when runDNSLease is set")
	require.Len(t, leaseScripts, 5)
	require.Contains(t, leaseScripts[1], "dyn_allow_v4 { 192.0.2.10 timeout 360s }")
	require.Contains(t, leaseScripts[2], "upstream_proxy_v4 { 10.9.8.7 timeout 120s }")
	require.Contains(t, leaseScripts[3], "telemetry_v4 { 10.8.7.6 timeout 120s }")
	require.Contains(t, leaseScripts[4], "blocked_webhook_v4 { 10.7.6.5 timeout 120s }")
}

func TestAddResolvedDeadlines_SkipsRedundantKernelWrites(t *testing.T) {
	ctx := context.Background()
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	now := time.Unix(1_000, 0)
	m.tracker.now = func() time.Time { return now }

	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, p))
	scripts = nil

	ip1 := netip.MustParseAddr("192.0.2.1")
	ip2 := netip.MustParseAddr("192.0.2.2")

	// First observation writes to kernel.
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example.com", []ResolvedIP{{Addr: ip1, TTL: time.Minute}}))
	require.Len(t, scripts, 1)
	firstDeadline := m.tracker.dynamicIPs[ip1]

	// Immediate repeat and shorter-TTL sibling domain skip redundant kernel writes
	// while still tracking domain metadata.
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example.com", []ResolvedIP{{Addr: ip1, TTL: time.Minute}}))
	require.NoError(t, m.AddResolvedDomain(ctx, "b.example.com", []ResolvedIP{{Addr: ip1, TTL: 5 * time.Second}}))
	require.Len(t, scripts, 1)
	require.Contains(t, m.domains, "b.example.com")
	require.Equal(t, firstDeadline, m.tracker.dynamicIPs[ip1])

	// Advancing below leaseExtendMinDelta still skips ip1, writing only new ip2.
	now = now.Add(leaseExtendMinDelta - time.Second)
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example.com", []ResolvedIP{
		{Addr: ip1, TTL: time.Minute},
		{Addr: ip2, TTL: time.Minute},
	}))
	require.Len(t, scripts, 2)
	require.NotContains(t, scripts[1], ip1.String())
	require.Contains(t, scripts[1], ip2.String())
	require.Equal(t, firstDeadline, m.tracker.dynamicIPs[ip1])

	// Advancing to leaseExtendMinDelta refreshes ip1.
	now = now.Add(time.Second)
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example.com", []ResolvedIP{{Addr: ip1, TTL: time.Minute}}))
	require.Len(t, scripts, 3)
	require.Contains(t, scripts[2], ip1.String())
	require.Equal(t, now.Add(ClampTTL(time.Minute)), m.tracker.dynamicIPs[ip1])

	// A substantially longer TTL at the same instant extends immediately.
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example.com", []ResolvedIP{{Addr: ip1, TTL: 5 * time.Minute}}))
	require.Len(t, scripts, 4)
	require.Equal(t, now.Add(ClampTTL(5*time.Minute)), m.tracker.dynamicIPs[ip1])
}

func TestDefaultAllow_SkipsNoopKernelWritesAndPreservesTightening(t *testing.T) {
	ctx := context.Background()
	var scripts []string
	var failWrites bool
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		if failWrites {
			return nil, errors.New("unexpected kernel write")
		}
		scripts = append(scripts, script)
		return nil, nil
	})
	now := time.Unix(1_000, 0)
	m.tracker.now = func() time.Time { return now }

	allowAll, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, allowAll))
	require.Len(t, scripts, 1)

	// With defaultAction=allow and empty lastDrops, DNS answers and active TCP
	// refreshes must not write to kernel dyn_allow sets, yet must maintain
	// in-memory dynamicIPs for future policy tightening.
	failWrites = true
	ip := netip.MustParseAddr("198.51.100.42")
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	require.NoError(t, m.AddResolvedDomain(canceledCtx, "api.example.com", []ResolvedIP{{Addr: ip, TTL: time.Minute}}))
	require.Equal(t, now.Add(ClampTTL(time.Minute)), m.tracker.dynamicIPs[ip])

	now = now.Add(30 * time.Second)
	require.NoError(t, m.tracker.refreshActiveConnections(canceledCtx, []tcpConnection{{remote: ip, state: "ESTABLISHED"}}, m))
	require.Equal(t, now.Add(dynSetTimeoutS*time.Second), m.tracker.dynamicIPs[ip])
	require.Len(t, scripts, 1)

	// Tightening to defaultAction=allow with an explicit deny rule installs
	// carried drops; subsequent DNS grants and TCP refreshes MUST write to
	// kernel dyn_allow while lastDrops is non-empty.
	failWrites = false
	tightAllow, err := policy.ParsePolicy(`{"defaultAction":"allow","egress":[{"action":"deny","target":"203.0.113.9"}]}`)
	require.NoError(t, err)
	_, err = m.ApplyStaticComputingEstablishedDrops(ctx, allowAll, tightAllow)
	require.NoError(t, err)
	require.False(t, m.lastDrops.Empty())
	require.Len(t, scripts, 2)

	ip2 := netip.MustParseAddr("198.51.100.43")
	require.NoError(t, m.AddResolvedDomain(ctx, "next.example.com", []ResolvedIP{{Addr: ip2, TTL: time.Minute}}))
	require.Len(t, scripts, 3)
	require.Contains(t, scripts[2], "dyn_allow_v4 { 198.51.100.43")

	require.NoError(t, m.tracker.refreshActiveConnections(ctx, []tcpConnection{{remote: ip2, state: "ESTABLISHED"}}, m))
	require.Len(t, scripts, 4)
	require.Contains(t, scripts[3], "dyn_allow_v4 { 198.51.100.43 timeout 360s }")
}

func TestSkippedSubDeltaRenewalClampsDomainLedger(t *testing.T) {
	ctx := context.Background()
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	now := time.Unix(1_000, 0)
	m.tracker.now = func() time.Time { return now }

	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, p))
	scripts = nil

	ip := netip.MustParseAddr("192.0.2.55")
	shortAnswer := []ResolvedIP{{Addr: ip, TTL: 5 * time.Second}}

	// T=0: install initial lease (1000 + 65 = 1065).
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example.com", shortAnswer))
	require.Len(t, scripts, 1)
	installed := m.tracker.dynamicIPs[ip]
	require.Equal(t, now.Add(ClampTTL(5*time.Second)), installed)
	require.Equal(t, installed, m.domains["a.example.com"].addresses[ip].dnsUntil)

	// T=9s (< leaseExtendMinDelta): kernel write skipped; domain dnsUntil must
	// remain clamped to the actual installed kernel deadline (no drift).
	now = now.Add(leaseExtendMinDelta - time.Second)
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example.com", shortAnswer))
	require.Len(t, scripts, 1)
	require.Equal(t, installed, m.tracker.dynamicIPs[ip])
	require.Equal(t, installed, m.domains["a.example.com"].addresses[ip].dnsUntil)

	// Background applyDomainRefresh with a <10s delta must also stay clamped.
	require.NoError(t, m.applyDomainRefresh(ctx, "a.example.com", m.domains["a.example.com"], shortAnswer))
	require.Len(t, scripts, 1)
	require.Equal(t, installed, m.tracker.dynamicIPs[ip])
	require.Equal(t, installed, m.domains["a.example.com"].addresses[ip].dnsUntil)

	// T=13s (52s real lease left < 60s domainRefreshLead): refreshDomains must
	// trigger on time and extend both kernel and domain deadlines.
	now = time.Unix(1_013, 0)
	lookups := 0
	m.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return shortAnswer, nil
	})
	require.Equal(t, 1, lookups, "clamped dnsUntil must not delay background revalidation")
	require.Len(t, scripts, 2)
	refreshed := now.Add(ClampTTL(5 * time.Second))
	require.Equal(t, refreshed, m.tracker.dynamicIPs[ip])
	require.Equal(t, refreshed, m.domains["a.example.com"].addresses[ip].dnsUntil)

	// Repeat the <10s skip and advance past real kernel expiry without refresh:
	// ApplyStatic must not resurrect the expired kernel lease.
	now = now.Add(leaseExtendMinDelta - time.Second)
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example.com", shortAnswer))
	require.Len(t, scripts, 2)
	require.Equal(t, refreshed, m.domains["a.example.com"].addresses[ip].dnsUntil)

	now = refreshed.Add(3 * time.Second)
	require.NoError(t, m.ApplyStatic(ctx, p))
	require.Len(t, scripts, 3)
	require.NotContains(t, scripts[2], ip.String(), "expired kernel lease must not be resurrected by ApplyStatic")
	require.NotContains(t, m.tracker.dynamicIPs, ip)
}
