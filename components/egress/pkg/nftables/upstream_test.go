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
	"net/netip"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

// The infra exception must be scoped to (mitmproxy UID, proxy IP, proxy port)
// so the sandbox allow sets — which are IP-only — cannot be abused to reach
// the proxy directly and bounce CONNECT requests to denied destinations.
func TestBuildRulesetWithUpstreamProxyScopesAccept(t *testing.T) {
	rendered, _, err := buildRuleset(policy.DefaultDenyPolicy(), Options{
		BlockDoT: true,
		UpstreamProxy: &UpstreamProxyEndpoint{
			Port: 8443,
			UID:  10042,
			IPs:  []netip.Addr{netip.MustParseAddr("10.20.30.40")},
		},
	}, EstablishedDrops{})
	require.NoError(t, err)

	expectContains(t, rendered, "add set inet opensandbox upstream_proxy_v4 { type ipv4_addr; flags timeout; }")
	expectContains(t, rendered, "add set inet opensandbox upstream_proxy_v6 { type ipv6_addr; flags timeout; }")
	expectContains(t, rendered, "add element inet opensandbox upstream_proxy_v4 { 10.20.30.40 }")
	expectContains(t, rendered,
		"add rule inet opensandbox egress ip daddr @upstream_proxy_v4 tcp dport 8443 meta skuid 10042 accept")
	expectContains(t, rendered,
		"add rule inet opensandbox egress ip6 daddr @upstream_proxy_v6 tcp dport 8443 meta skuid 10042 accept")
}

// Forward mode (OSEP-0030) scopes the gateway accept to the forwarder socket
// mark rather than a UID, and exempts the forwarder's redirect target.
func TestBuildRulesetForwardModeScopesGatewayByMark(t *testing.T) {
	rendered, _, err := buildRuleset(policy.DefaultDenyPolicy(), Options{
		UpstreamProxy: &UpstreamProxyEndpoint{
			Port: 3000,
			Mark: 0x4,
			IPs:  []netip.Addr{netip.MustParseAddr("10.20.30.40")},
		},
		ForwardRedirectPort: 18082,
	}, EstablishedDrops{})
	require.NoError(t, err)

	expectContains(t, rendered,
		"add rule inet opensandbox egress ip daddr @upstream_proxy_v4 tcp dport 3000 meta mark 0x4 accept")
	expectContains(t, rendered,
		"add rule inet opensandbox egress ip6 daddr @upstream_proxy_v6 tcp dport 3000 meta mark 0x4 accept")
	expectContains(t, rendered, "add rule inet opensandbox egress ip daddr 127.0.0.1 tcp dport 18082 accept")
	require.NotContains(t, rendered, "meta skuid")
	require.NotContains(t, rendered, "telemetry_v4")
	require.Contains(t, rendered, "add chain inet opensandbox egress { type filter hook output priority 0; policy drop; }")
}

func TestBuildRulesetForwardModeScopesTelemetryByMark(t *testing.T) {
	rendered, _, err := buildRuleset(policy.DefaultDenyPolicy(), Options{
		UpstreamProxy: &UpstreamProxyEndpoint{
			Port: 3000,
			Mark: 0x4,
			IPs:  []netip.Addr{netip.MustParseAddr("10.20.30.40")},
		},
		Telemetry: &UpstreamProxyEndpoint{
			Port: 4318,
			Mark: 0x8,
			IPs:  []netip.Addr{netip.MustParseAddr("172.17.0.1")},
		},
		ForwardRedirectPort: 18082,
	}, EstablishedDrops{})
	require.NoError(t, err)

	expectContains(t, rendered, "add set inet opensandbox telemetry_v4 { type ipv4_addr; flags timeout; }")
	expectContains(t, rendered, "add element inet opensandbox telemetry_v4 { 172.17.0.1 }")
	expectContains(t, rendered,
		"add rule inet opensandbox egress ip daddr @telemetry_v4 tcp dport 4318 meta mark 0x8 accept")
	expectContains(t, rendered,
		"add rule inet opensandbox egress ip6 daddr @telemetry_v6 tcp dport 4318 meta mark 0x8 accept")
}

func TestAddTelemetryIPsFeedsScopedSets(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	}, Options{
		Telemetry: &UpstreamProxyEndpoint{Port: 4318, Mark: 0x8},
	})

	err := m.AddTelemetryIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("10.8.7.6"), TTL: 60 * time.Second},
	})
	require.NoError(t, err)
	require.Len(t, scripts, 1)
	expectContains(t, scripts[0], "add element inet opensandbox telemetry_v4 { 10.8.7.6 timeout 120s }")
	require.NotContains(t, scripts[0], "upstream_proxy")
	require.NotContains(t, scripts[0], "dyn_allow")
}

func TestBuildRulesetWithoutUpstreamProxyOmitsScopedSets(t *testing.T) {
	rendered, _, err := buildRuleset(policy.DefaultDenyPolicy(), Options{BlockDoT: true}, EstablishedDrops{})
	require.NoError(t, err)
	require.NotContains(t, rendered, "upstream_proxy")
	// OSEP-0025 D16: no automatic OUTPUT exception for the egress's own dials
	// (e.g. the credential resolver) — no UID-scoped accept rule exists unless
	// an operator endpoint is configured. Resolver reachability stays an
	// operator-provisioned exclusion.
	require.NotContains(t, rendered, "meta skuid")
}

// DNS-learned proxy addresses land in the scoped sets with their (clamped)
// TTL — the same add/delete/add refresh pattern as the sandbox dynamic sets.
func TestAddUpstreamProxyIPsFeedsScopedSets(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	}, Options{
		UpstreamProxy: &UpstreamProxyEndpoint{Port: 3128, UID: 10042},
	})

	err := m.AddUpstreamProxyIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("10.9.8.7"), TTL: 60 * time.Second},
		{Addr: netip.MustParseAddr("fd00::1"), TTL: 60 * time.Second},
	})
	require.NoError(t, err)
	require.Len(t, scripts, 1)
	expectContains(t, scripts[0], "add element inet opensandbox upstream_proxy_v4 { 10.9.8.7 timeout 120s }")
	expectContains(t, scripts[0], "add element inet opensandbox upstream_proxy_v6 { fd00::1 timeout 120s }")
	require.NotContains(t, scripts[0], "dyn_allow")
}

// Without a configured endpoint the callback must be a no-op — it must never
// write to the sandbox sets.
func TestAddUpstreamProxyIPsNoopWhenUnset(t *testing.T) {
	called := false
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		called = true
		return nil, nil
	})
	require.NoError(t, m.AddUpstreamProxyIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("10.9.8.7"), TTL: 60 * time.Second},
	}))
	require.False(t, called)
}

// Permanently seeded IPs (literal or /etc/hosts hostAliases) must not be
// overwritten with timed elements if a stray DNS query resolves the same IP.
func TestAddUpstreamProxyIPsPreservesStaticSeededIPs(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	}, Options{
		UpstreamProxy: &UpstreamProxyEndpoint{
			Port: 3128,
			Mark: 0x4,
			IPs:  []netip.Addr{netip.MustParseAddr("10.20.30.40")},
		},
	})

	require.NoError(t, m.AddUpstreamProxyIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("10.20.30.40"), TTL: 30 * time.Second},
	}))
	require.Empty(t, scripts, "already-seeded static IP must not trigger timed replacement")

	require.NoError(t, m.AddUpstreamProxyIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("10.20.30.40"), TTL: 30 * time.Second},
		{Addr: netip.MustParseAddr("10.20.30.41"), TTL: 30 * time.Second},
	}))
	require.Len(t, scripts, 1)
	require.NotContains(t, scripts[0], "10.20.30.40")
	expectContains(t, scripts[0], "add element inet opensandbox upstream_proxy_v4 { 10.20.30.41 timeout 90s }")
}
