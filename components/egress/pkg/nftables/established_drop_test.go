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
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
)

func TestComputeEstablishedDrops_RemovedDomainUsesLearnedIPs(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"deb.debian.org"}]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)

	drops := ComputeEstablishedDrops(oldPol, newPol, map[string][]netip.Addr{
		"deb.debian.org": {netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("2001:db8::10")},
	})
	require.Equal(t, []netip.Addr{
		netip.MustParseAddr("203.0.113.10"),
		netip.MustParseAddr("2001:db8::10"),
	}, drops.Addrs)
	require.Empty(t, drops.Prefixes)
	require.False(t, drops.CatchAll)
}

func TestComputeEstablishedDrops_KeepsSurvivingDomainLease(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"deb.debian.org"},{"action":"allow","target":"pypi.org"}]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"pypi.org"}]}`)
	require.NoError(t, err)

	drops := ComputeEstablishedDrops(oldPol, newPol, map[string][]netip.Addr{
		"deb.debian.org": {netip.MustParseAddr("203.0.113.10")},
		"pypi.org":       {netip.MustParseAddr("198.51.100.2")},
	})
	require.Equal(t, []netip.Addr{netip.MustParseAddr("203.0.113.10")}, drops.Addrs)
}

func TestComputeEstablishedDrops_SharedCDNIPKept(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"cdn-a.example"},{"action":"allow","target":"cdn-b.example"}]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"cdn-b.example"}]}`)
	require.NoError(t, err)

	shared := netip.MustParseAddr("203.0.113.50")
	drops := ComputeEstablishedDrops(oldPol, newPol, map[string][]netip.Addr{
		"cdn-a.example": {shared},
		"cdn-b.example": {shared},
	})
	require.Empty(t, drops.Addrs, "shared CDN IP must survive with the remaining domain lease")
}

func TestComputeEstablishedDrops_RemovedDomainSkipsExplicitIPAllow(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"cdn.example"}]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"203.0.113.50"}]}`)
	require.NoError(t, err)

	drops := ComputeEstablishedDrops(oldPol, newPol, map[string][]netip.Addr{
		"cdn.example": {netip.MustParseAddr("203.0.113.50")},
	})
	require.Empty(t, drops.Addrs)
}

func TestComputeEstablishedDrops_RemovedStaticIPAndCIDR(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1"},{"action":"allow","target":"203.0.113.0/24"}]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("1.1.1.1")}, drops.Addrs)
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}, drops.Prefixes)
}

func TestComputeEstablishedDrops_CIDRTightenKeepsRetainedSubnet(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"203.0.113.0/24"}]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"203.0.113.0/25"}]}`)
	require.NoError(t, err)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Empty(t, drops.Addrs)
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("203.0.113.128/25")}, drops.Prefixes)
	require.False(t, drops.Matches(netip.MustParseAddr("203.0.113.10")))
	require.True(t, drops.Matches(netip.MustParseAddr("203.0.113.200")))
}

func TestComputeEstablishedDrops_NewDenyCutsDefaultAllow(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"allow","egress":[]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"allow","egress":[{"action":"deny","target":"9.9.9.9"}]}`)
	require.NoError(t, err)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("9.9.9.9")}, drops.DenyAddrs)
	require.Empty(t, drops.Addrs)
	require.False(t, drops.CatchAll)
	require.True(t, drops.Matches(netip.MustParseAddr("9.9.9.9")))
}

func TestComputeEstablishedDrops_AllowToDenyCatchAll(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"allow","egress":[]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1"}]}`)
	require.NoError(t, err)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.True(t, drops.CatchAll)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("1.1.1.1")}, drops.KeepAddrs)
	require.False(t, drops.Empty())
	require.False(t, drops.Matches(netip.MustParseAddr("1.1.1.1")))
	require.True(t, drops.Matches(netip.MustParseAddr("8.8.8.8")))
}

func TestComputeEstablishedDrops_RemovedPortScopedAllow(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1","ports":[443]}]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Empty(t, drops.Addrs)
	require.Len(t, drops.PortDrops, 1)
	require.Equal(t, netip.MustParseAddr("1.1.1.1"), drops.PortDrops[0].Addr)
	require.Equal(t, []int{443}, drops.PortDrops[0].Ports)
	require.True(t, drops.MatchesFlow(netip.MustParseAddr("1.1.1.1"), 443))
	require.False(t, drops.MatchesFlow(netip.MustParseAddr("1.1.1.1"), 80))
}

func TestComputeEstablishedDrops_PortScopedAllowRetained(t *testing.T) {
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1","ports":[443,80]}]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1","ports":[443]}]}`)
	require.NoError(t, err)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Len(t, drops.PortDrops, 1)
	require.Equal(t, []int{80}, drops.PortDrops[0].Ports)
	require.False(t, drops.MatchesFlow(netip.MustParseAddr("1.1.1.1"), 443))
	require.True(t, drops.MatchesFlow(netip.MustParseAddr("1.1.1.1"), 80))
}

func TestApplyStaticDropEstablished_EmitsDropsBeforeEstablishedAccept(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)

	matched, err := m.applyStaticDropEstablished(context.Background(), p, EstablishedDrops{
		Addrs:    []netip.Addr{netip.MustParseAddr("203.0.113.10")},
		Prefixes: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")},
	})
	require.NoError(t, err)
	require.Equal(t, 0, matched) // no /proc conntrack in unit test
	require.Len(t, scripts, 1)

	script := scripts[0]
	dynAllow := strings.Index(script, "ip daddr @dyn_allow_v4 ct state established,related accept")
	dropIP := strings.Index(script, "ip daddr 203.0.113.10 ct state established,related drop")
	dropCIDR := strings.Index(script, "ip daddr 198.51.100.0/24 ct state established,related drop")
	established := strings.Index(script, "ct state established,related accept\n")
	// Find the blanket accept (last established accept without daddr).
	blanket := strings.LastIndex(script, "add rule inet opensandbox egress ct state established,related accept\n")
	require.GreaterOrEqual(t, dynAllow, 0, script)
	require.GreaterOrEqual(t, dropIP, 0, script)
	require.GreaterOrEqual(t, dropCIDR, 0, script)
	require.GreaterOrEqual(t, established, 0, script)
	require.GreaterOrEqual(t, blanket, 0, script)
	require.Less(t, dynAllow, dropIP, "dyn allow must bypass teardown drops")
	require.Less(t, dropIP, blanket)
	require.Less(t, dropCIDR, blanket)
}

func TestApplyStaticDropEstablished_CatchAllEmitsDrop(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1"}]}`)
	require.NoError(t, err)

	_, err = m.applyStaticDropEstablished(context.Background(), p, EstablishedDrops{
		CatchAll:  true,
		KeepAddrs: []netip.Addr{netip.MustParseAddr("1.1.1.1")},
	})
	require.NoError(t, err)
	script := scripts[0]
	require.Contains(t, script, "ip daddr 1.1.1.1 ct state established,related accept")
	require.Contains(t, script, "add rule inet opensandbox egress ct state established,related drop\n")
	require.NotContains(t, script, "add rule inet opensandbox egress ct state established,related accept\n")
}

func TestApplyStaticDropEstablished_PortDropRule(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)

	_, err = m.applyStaticDropEstablished(context.Background(), p, EstablishedDrops{
		PortDrops: []EstablishedPortDrop{{
			Addr:  netip.MustParseAddr("1.1.1.1"),
			Ports: []int{443},
		}},
	})
	require.NoError(t, err)
	require.Contains(t, scripts[0], "ip daddr 1.1.1.1 tcp dport { 443 } ct state established,related drop")
}

func TestApplyStaticComputingEstablishedDrops_AtomicWithDomainMap(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	oldPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"deb.debian.org"}]}`)
	require.NoError(t, err)
	newPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)

	// Seed domain map as if DNS already learned the IP under the old policy.
	require.NoError(t, m.ApplyStatic(context.Background(), oldPol))
	m.mu.Lock()
	m.domains["deb.debian.org"] = &resolvedDomain{
		addresses: map[netip.Addr]domainLease{netip.MustParseAddr("203.0.113.10"): {renewable: true}},
	}
	m.mu.Unlock()

	matched, err := m.ApplyStaticComputingEstablishedDrops(context.Background(), oldPol, newPol)
	require.NoError(t, err)
	require.Equal(t, 0, matched)
	require.GreaterOrEqual(t, len(scripts), 2)
	require.Contains(t, scripts[len(scripts)-1], "ip daddr 203.0.113.10 ct state established,related drop")
}

func TestCountMatchingConntrackFlowsData(t *testing.T) {
	data := []byte(`
ipv4     2 tcp      6 431999 ESTABLISHED src=10.0.0.2 dst=203.0.113.10 sport=12345 dport=80 src=203.0.113.10 dst=10.0.0.2 sport=80 dport=12345 [ASSURED] mark=0 zone=0 use=2
ipv4     2 tcp      6 431999 ESTABLISHED src=10.0.0.2 dst=1.1.1.1 sport=12346 dport=443 src=1.1.1.1 dst=10.0.0.2 sport=443 dport=12346 [ASSURED] mark=0 zone=0 use=2
ipv4     2 udp      17 30 src=10.0.0.2 dst=203.0.113.10 sport=53 dport=53 [UNREPLIED] src=203.0.113.10 dst=10.0.0.2 sport=53 dport=53 mark=0 zone=0 use=2
`)
	n := countMatchingConntrackFlowsData(data, EstablishedDrops{
		Addrs: []netip.Addr{netip.MustParseAddr("203.0.113.10")},
	})
	require.Equal(t, 1, n)

	n = countMatchingConntrackFlowsData(data, EstablishedDrops{
		PortDrops: []EstablishedPortDrop{{
			Addr:  netip.MustParseAddr("1.1.1.1"),
			Ports: []int{443},
		}},
	})
	require.Equal(t, 1, n)

	n = countMatchingConntrackFlowsData(data, EstablishedDrops{
		PortDrops: []EstablishedPortDrop{{
			Addr:  netip.MustParseAddr("1.1.1.1"),
			Ports: []int{80},
		}},
	})
	require.Equal(t, 0, n)
}

func TestPrefixDiff_Basic(t *testing.T) {
	got := prefixDiff(netip.MustParsePrefix("203.0.113.0/24"), []netip.Prefix{netip.MustParsePrefix("203.0.113.0/25")})
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("203.0.113.128/25")}, got)
}

func mustPolicy(t *testing.T, raw string) *policy.NetworkPolicy {
	t.Helper()
	p, err := policy.ParsePolicy(raw)
	require.NoError(t, err)
	return p
}

func withdrawToDefaultDeny(t *testing.T, ctx context.Context, m *Manager, from *policy.NetworkPolicy) {
	t.Helper()
	_, err := m.ApplyStaticComputingEstablishedDrops(ctx, from, policy.DefaultDenyPolicy())
	require.NoError(t, err)
}

func recordingManager() (*Manager, *[]string) {
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	return m, &scripts
}

func ruleIndex(t *testing.T, script, rule string) int {
	t.Helper()
	i := strings.Index(script, "add rule inet opensandbox egress "+rule+"\n")
	require.GreaterOrEqual(t, i, 0, "missing rule %q in:\n%s", rule, script)
	return i
}

func TestOrdinaryReloadConsistentDNSDenies(t *testing.T) {
	from := mustPolicy(t, `{"egress":[{"action":"allow","target":"192.0.2.20","ports":[8443]}]}`)
	for _, tc := range []struct {
		name, action, dohMatch string
		opts                   Options
	}{
		{"global", "deny", "tcp dport 443", Options{}},
		{"ipv4", "allow", "ip daddr @doh_block_v4 tcp dport 443", Options{DoHBlocklistV4: []string{"192.0.2.0/24"}}},
		{"ipv6", "allow", "ip6 daddr @doh_block_v6 tcp dport 443", Options{DoHBlocklistV6: []string{"2001:db8::/64"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var script string
			opts := tc.opts
			opts.BlockDoH443, opts.BlockDoT = true, true
			m := NewManagerWithRunnerAndOptions(func(_ context.Context, s string) ([]byte, error) {
				script = s
				return nil, nil
			}, opts)
			ctx := t.Context()
			require.NoError(t, m.ApplyStatic(ctx, from))
			_, err := m.ApplyStaticComputingEstablishedDrops(ctx, from, policy.DefaultDenyPolicy())
			require.NoError(t, err)
			current := mustPolicy(t, `{"defaultAction":"`+tc.action+`","egress":[{"action":"deny","ports":[8443]}]}`)
			require.NoError(t, m.ApplyStatic(ctx, current))

			// Both address families must consult the same current admission policy.
			_, rest, ok := strings.Cut(script, "add rule inet opensandbox egress ip daddr @dyn_allow_v4 ct state established,related jump ")
			require.True(t, ok, "expected a guarded IPv4 DNS rule")
			guard, _, _ := strings.Cut(rest, "\n")
			lateDrop := ruleIndex(t, script, "ip daddr 192.0.2.20 tcp dport { 8443 } ct state established,related drop")
			require.Less(t, lateDrop, ruleIndex(t, script, "ct state established,related accept"))
			require.True(t, m.lastDrops.MatchesFlow(netip.MustParseAddr("192.0.2.20"), 8443), "this withdrawal has no separate keep")
			for _, dest := range []string{"ip daddr @dyn_allow_v4", "ip6 daddr @dyn_allow_v6"} {
				jump := ruleIndex(t, script, dest+" ct state established,related jump "+guard)
				require.Less(t, jump, lateDrop, "the guard must return to the carried withdrawal")
				require.NotContains(t, script, dest+" ct state established,related accept\n")
			}
			freshAccept := min(ruleIndex(t, script, "ip daddr @dyn_allow_v4 accept"), ruleIndex(t, script, "ip6 daddr @dyn_allow_v6 accept"))
			prefix := "add rule inet opensandbox " + guard + " "
			accept := strings.Index(script, prefix+"accept\n")
			for _, match := range []string{"ip daddr @deny_v4", "ip6 daddr @deny_v6", "tcp dport { 8443 }", "tcp dport 853", "udp dport 853", tc.dohMatch} {
				pos := strings.Index(script, prefix+match+" return\n")
				require.NotEqual(t, -1, pos, match)
				require.Less(t, pos, accept, match)
				require.Less(t, ruleIndex(t, script, match+" drop"), freshAccept, match)
			}
			require.Equal(t, 2, strings.Count(script, " tcp dport 443 "), "DoH must retain its configured scope in both chains")
		})
	}
}

func TestOrdinaryReloadPreservesOnlyAdmittedDNSPorts(t *testing.T) {
	ctx := t.Context()
	m, scripts := recordingManager()
	const domain = `{"action":"allow","target":"*.svc.example"}`
	const restricted = domain + `,{"action":"deny","ports":[8443]},{"action":"deny","target":"192.0.2.30"}`
	before := mustPolicy(t, `{"egress":[`+domain+`]}`)
	after := mustPolicy(t, `{"egress":[`+restricted+`]}`)
	unrelated := mustPolicy(t, `{"egress":[`+restricted+`,{"action":"allow","target":"203.0.113.1"}]}`)
	early := netip.MustParseAddr("192.0.2.10")
	late := netip.MustParseAddr("192.0.2.20")
	blocked := netip.MustParseAddr("192.0.2.30")

	_, err := m.ApplyStaticComputingEstablishedDrops(ctx, mustPolicy(t, `{"defaultAction":"allow"}`), before)
	require.NoError(t, err)
	require.NoError(t, m.AddResolvedDomain(ctx, "early.svc.example", []ResolvedIP{{Addr: early, TTL: time.Minute}}))
	require.NoError(t, m.ApplyStatic(ctx, after))
	require.NoError(t, m.AddResolvedDomain(ctx, "late.svc.example", []ResolvedIP{{Addr: late, TTL: time.Minute}, {Addr: blocked, TTL: time.Minute}}))

	for _, p := range []*policy.NetworkPolicy{after, mustPolicy(t, `{"egress":[`+restricted+`]}`), unrelated} {
		require.NoError(t, m.ApplyStatic(ctx, p))
		require.False(t, m.lastDrops.MatchesFlow(early, 8443), "preserve the earlier admission")
		require.False(t, m.lastDrops.MatchesFlow(late, 443), "preserve the admitted sibling port")
		require.True(t, m.lastDrops.MatchesFlow(late, 8443), "an ordinary reload must not add a never-admitted port")
		require.True(t, m.lastDrops.MatchesFlow(blocked, 443), "an address deny is not a DNS exemption")
		script := (*scripts)[len(*scripts)-1]
		require.NotContains(t, script, "ip daddr "+late.String()+" ct state established,related accept\n")
		require.Less(t, ruleIndex(t, script, "tcp dport { 8443 } drop"), ruleIndex(t, script, "ip daddr @dyn_allow_v4 accept"))
	}
}

// DNS replies from the :15353 redirect, loopback TCP and marked proxy upstream
// flows are ct established; they must be accepted before any teardown drop.
func TestBuildRuleset_InfraAcceptsPrecedeEstablishedTeardown(t *testing.T) {
	m, scripts := recordingManager()
	oldPol := mustPolicy(t, `{"defaultAction":"allow","egress":[]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1"},{"action":"deny","target":"9.9.9.9"}]}`)
	_, err := m.ApplyStaticComputingEstablishedDrops(context.Background(), oldPol, newPol)
	require.NoError(t, err)
	script := (*scripts)[len(*scripts)-1]

	firstDrop := ruleIndex(t, script, "ip daddr 9.9.9.9 ct state established,related drop")
	blanketDrop := ruleIndex(t, script, "ct state established,related drop")
	for _, infra := range []string{
		"meta mark 0x1 accept",
		`oifname "lo" accept`,
		"ip daddr 127.0.0.1 udp dport 15353 accept",
		"ip daddr 127.0.0.1 tcp dport 15353 accept",
		"ip6 daddr ::1 accept",
	} {
		i := ruleIndex(t, script, infra)
		require.Less(t, i, firstDrop, "%q must precede teardown drops", infra)
		require.Less(t, i, blanketDrop, "%q must precede the catch-all drop", infra)
	}

	// Conntrack accounting mirrors the chain: loopback and marked flows are
	// never counted as torn down.
	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.False(t, drops.MatchesFlow(netip.MustParseAddr("127.0.0.1"), 15353))
	require.False(t, drops.MatchesFlow(netip.MustParseAddr("::1"), 15353))
	data := []byte(`
ipv4     2 tcp      6 431999 ESTABLISHED src=10.0.0.2 dst=8.8.8.8 sport=1 dport=443 src=8.8.8.8 dst=10.0.0.2 sport=443 dport=1 [ASSURED] mark=1 zone=0 use=2
ipv4     2 tcp      6 431999 ESTABLISHED src=127.0.0.1 dst=127.0.0.1 sport=2 dport=15353 src=127.0.0.1 dst=127.0.0.1 sport=15353 dport=2 [ASSURED] mark=0 zone=0 use=2
ipv4     2 tcp      6 431999 ESTABLISHED src=10.0.0.2 dst=8.8.4.4 sport=3 dport=443 src=8.8.4.4 dst=10.0.0.2 sport=443 dport=3 [ASSURED] mark=0 zone=0 use=2
ipv4     2 tcp      6 431999 ESTABLISHED src=10.0.0.2 dst=8.8.4.4 sport=4 dport=443 src=8.8.4.4 dst=10.0.0.2 sport=443 dport=4 [ASSURED] mark=0x3 zone=0 use=2
`)
	// mark=0x3 is not exempt: the chain matches `meta mark 0x1` exactly.
	require.Equal(t, 2, countMatchingConntrackFlowsData(data, drops))
}

func TestComputeEstablishedDrops_AllowDenyOverlapTearsDownDeny(t *testing.T) {
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.0/24"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.0/24"},{"action":"deny","target":"1.2.3.4"}]}`)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("1.2.3.4")}, drops.DenyAddrs)
	require.True(t, drops.Matches(netip.MustParseAddr("1.2.3.4")))
	require.False(t, drops.Matches(netip.MustParseAddr("1.2.3.5")))
	for _, keep := range drops.KeepPrefixes {
		require.False(t, keep.Contains(netip.MustParseAddr("1.2.3.4")), "keep %s must exclude the new deny", keep)
	}
	require.NotContains(t, drops.KeepAddrs, netip.MustParseAddr("1.2.3.4"))

	m, scripts := recordingManager()
	_, err := m.ApplyStaticComputingEstablishedDrops(context.Background(), oldPol, newPol)
	require.NoError(t, err)
	script := (*scripts)[len(*scripts)-1]
	deny := ruleIndex(t, script, "ip daddr 1.2.3.4 ct state established,related drop")
	require.Less(t, deny, ruleIndex(t, script, "ip daddr @dyn_allow_v4 ct state established,related accept"),
		"explicit deny teardown must precede the DNS-learned established accept")
	require.Less(t, deny, ruleIndex(t, script, "ip daddr @allow_v4 ct state established,related accept"),
		"deny teardown must precede the static allow established accept")
}

func TestComputeEstablishedDrops_CatchAllKeepsAreDenyAware(t *testing.T) {
	oldPol := mustPolicy(t, `{"defaultAction":"allow","egress":[]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.0/24"},{"action":"deny","target":"1.2.3.4"}]}`)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.True(t, drops.CatchAll)
	require.True(t, drops.Matches(netip.MustParseAddr("1.2.3.4")))
	require.False(t, drops.Matches(netip.MustParseAddr("1.2.3.200")))
	require.True(t, drops.Matches(netip.MustParseAddr("8.8.8.8")))
	for _, keep := range drops.KeepPrefixes {
		require.False(t, keep.Contains(netip.MustParseAddr("1.2.3.4")))
	}
}

// old {allow 10.0.0.0/8, allow example.com} → new {allow example.com}: the
// prefix drop must not cut example.com's lease IP inside 10/8.
func TestComputeEstablishedDrops_SurvivingDomainLeaseInsideRemovedPrefix(t *testing.T) {
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"10.0.0.0/8"},{"action":"allow","target":"example.com"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	lease := netip.MustParseAddr("10.1.2.3")

	drops := ComputeEstablishedDrops(oldPol, newPol, map[string][]netip.Addr{"example.com": {lease}})
	require.False(t, drops.CatchAll)
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, drops.Prefixes)
	require.Contains(t, drops.KeepAddrs, lease)
	require.False(t, drops.Matches(lease))
	require.True(t, drops.Matches(netip.MustParseAddr("10.9.9.9")))

	m, scripts := recordingManager()
	require.NoError(t, m.ApplyStatic(context.Background(), oldPol))
	require.NoError(t, m.AddResolvedDomain(context.Background(), "example.com", []ResolvedIP{{Addr: lease}}))
	_, err := m.ApplyStaticComputingEstablishedDrops(context.Background(), oldPol, newPol)
	require.NoError(t, err)
	script := (*scripts)[len(*scripts)-1]
	require.Less(t,
		ruleIndex(t, script, "ip daddr 10.1.2.3 ct state established,related accept"),
		ruleIndex(t, script, "ip daddr 10.0.0.0/8 ct state established,related drop"))
}

func TestComputeEstablishedDrops_SurvivingDomainLeaseInsideRemovedPortPrefix(t *testing.T) {
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"10.0.0.0/8","ports":[443]},{"action":"allow","target":"example.com"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	lease := netip.MustParseAddr("10.1.2.3")

	drops := ComputeEstablishedDrops(oldPol, newPol, map[string][]netip.Addr{"example.com": {lease}})
	require.Len(t, drops.PortDrops, 1)
	require.False(t, drops.MatchesFlow(lease, 443))
	require.True(t, drops.MatchesFlow(netip.MustParseAddr("10.9.9.9"), 443))
}

func TestComputeEstablishedDrops_CatchAllKeepsPortOnlyAllow(t *testing.T) {
	oldPol := mustPolicy(t, `{"defaultAction":"allow","egress":[]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","ports":[443]}]}`)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.True(t, drops.CatchAll)
	require.Len(t, drops.KeepPorts, 1)
	require.False(t, drops.MatchesFlow(netip.MustParseAddr("8.8.8.8"), 443))
	require.True(t, drops.MatchesFlow(netip.MustParseAddr("8.8.8.8"), 80))

	m, scripts := recordingManager()
	_, err := m.ApplyStaticComputingEstablishedDrops(context.Background(), oldPol, newPol)
	require.NoError(t, err)
	script := (*scripts)[len(*scripts)-1]
	require.Less(t,
		ruleIndex(t, script, "tcp dport { 443 } ct state established,related accept"),
		ruleIndex(t, script, "ct state established,related drop"))
}

func TestComputeEstablishedDrops_PortlessToPortScopedAllowKeepsPort(t *testing.T) {
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4","ports":[443]}]}`)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("1.2.3.4")}, drops.Addrs)
	require.False(t, drops.MatchesFlow(netip.MustParseAddr("1.2.3.4"), 443))
	require.True(t, drops.MatchesFlow(netip.MustParseAddr("1.2.3.4"), 80))
}

// {allow 1.2.3.4, deny ports [8080]}: new dials to :8080 are denied by the
// port-scoped deny ahead of the plain allow, so established :8080 must go too.
func TestTCPPortAllowed_PortScopedDenyBeatsPortlessAllow(t *testing.T) {
	pol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4"},{"action":"deny","ports":[8080]}]}`)
	addr := netip.MustParseAddr("1.2.3.4")
	filter := newTeardownPortFilter(pol)
	denied := filter.deniedWindow(addr, allTCP)
	require.True(t, denied.contains(8080))
	require.False(t, denied.contains(443))

	ports, ranges := filter.portsNoLongerAllowed(addr, []int{443, 8080}, nil)
	require.Equal(t, []int{8080}, ports)
	require.Empty(t, ranges)

	scoped := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4"},{"action":"deny","target":"1.2.3.4","ports":[8080]}]}`)
	filter = newTeardownPortFilter(scoped)
	require.True(t, filter.deniedWindow(addr, allTCP).contains(8080))

	ranged := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4"},{"action":"deny","ports":[5000]}]}`)
	filter = newTeardownPortFilter(ranged)
	_, ranges = filter.portsNoLongerAllowed(addr, nil, []policy.PortRange{{Lo: 1000, Hi: 9000}})
	require.Len(t, ranges, 1, "a deny inside a large range must not be missed")
}

func TestComputeEstablishedDrops_PortDenyOnAllowedIP(t *testing.T) {
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4"},{"action":"deny","ports":[8080]}]}`)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Len(t, drops.DenyPortDrops, 1)
	require.True(t, drops.MatchesFlow(netip.MustParseAddr("1.2.3.4"), 8080))
	require.False(t, drops.MatchesFlow(netip.MustParseAddr("1.2.3.4"), 443))

	m, scripts := recordingManager()
	_, err := m.ApplyStaticComputingEstablishedDrops(context.Background(), oldPol, newPol)
	require.NoError(t, err)
	script := (*scripts)[len(*scripts)-1]
	require.Less(t,
		ruleIndex(t, script, "tcp dport { 8080 } ct state established,related drop"),
		ruleIndex(t, script, "ip daddr @allow_v4 ct state established,related accept"))

	// Old port-scoped allow on the same IP: only the newly denied port drops.
	oldPorts := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.2.3.4","ports":[443,8080]}]}`)
	drops = ComputeEstablishedDrops(oldPorts, newPol, nil)
	require.True(t, drops.MatchesFlow(netip.MustParseAddr("1.2.3.4"), 8080))
	require.False(t, drops.MatchesFlow(netip.MustParseAddr("1.2.3.4"), 443))
}

// A later full ApplyStatic recreates the table; the still-relevant drops must
// be re-emitted, and dropped again once the destination is re-allowed.
func TestApplyStatic_ReemitsStillRelevantDrops(t *testing.T) {
	m, scripts := recordingManager()
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"203.0.113.10"},{"action":"allow","target":"example.com"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	dropRule := "add rule inet opensandbox egress ip daddr 203.0.113.10 ct state established,related drop\n"

	_, err := m.ApplyStaticComputingEstablishedDrops(context.Background(), oldPol, newPol)
	require.NoError(t, err)
	require.Contains(t, (*scripts)[len(*scripts)-1], dropRule)

	// Only the live lease inside the withdrawal needs an established exemption.
	lease := netip.MustParseAddr("203.0.113.10")
	unaffected := netip.MustParseAddr("198.51.100.7")
	require.NoError(t, m.AddResolvedDomain(context.Background(), "example.com", []ResolvedIP{{Addr: lease}, {Addr: unaffected}}))
	require.NoError(t, m.ApplyStatic(context.Background(), newPol))
	script := (*scripts)[len(*scripts)-1]
	require.Contains(t, script, dropRule, "plain ApplyStatic must keep the teardown")
	require.NotContains(t, m.lastDrops.KeepAddrs, lease)
	require.NotContains(t, m.lastDrops.wholeDNSKeeps, unaffected)
	require.False(t, m.lastDrops.MatchesFlow(unaffected, 443), "no exemption is needed outside the withdrawal")
	require.False(t, m.lastDrops.MatchesFlow(lease, 443), "the admitted port survives the withdrawal")
	require.True(t, m.lastDrops.MatchesFlow(lease, 853), "DoT did not get a DNS exemption")
	require.Contains(t, script, "dyn_allow_v4 { "+lease.String()+" timeout ", "fresh admission still uses a timed grant")

	// Re-allowing the destination retires the drop.
	require.NoError(t, m.ApplyStatic(context.Background(), oldPol))
	require.NotContains(t, (*scripts)[len(*scripts)-1], dropRule)
	m.mu.Lock()
	require.True(t, m.lastDrops.Empty())
	m.mu.Unlock()
}

func TestApplyStatic_ReemitsCatchAllUntilDefaultAllow(t *testing.T) {
	m, scripts := recordingManager()
	oldPol := mustPolicy(t, `{"defaultAction":"allow","egress":[]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1"}]}`)
	blanketDrop := "add rule inet opensandbox egress ct state established,related drop\n"

	_, err := m.ApplyStaticComputingEstablishedDrops(context.Background(), oldPol, newPol)
	require.NoError(t, err)
	require.Contains(t, (*scripts)[len(*scripts)-1], blanketDrop)

	// A destination allowed after the commit stays kept even once removed by
	// a plain apply the caller did not opt in to.
	widened := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"1.1.1.1"},{"action":"allow","target":"8.8.8.8"}]}`)
	require.NoError(t, m.ApplyStatic(context.Background(), widened))
	require.NoError(t, m.ApplyStatic(context.Background(), newPol))
	script := (*scripts)[len(*scripts)-1]
	require.Contains(t, script, blanketDrop)
	require.Contains(t, script, "ip daddr 8.8.8.8 ct state established,related accept")

	require.NoError(t, m.ApplyStatic(context.Background(), oldPol))
	require.NotContains(t, (*scripts)[len(*scripts)-1], blanketDrop)
}

func TestRemovedPrefixParts_DefaultAllowNewPolicyKeepsPermittedRange(t *testing.T) {
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"10.0.0.0/8"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"allow","egress":[{"action":"deny","target":"10.0.0.0/24"}]}`)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Empty(t, drops.Prefixes, "default-allow new policy must not tear down the still-permitted /8")
	require.False(t, drops.Matches(netip.MustParseAddr("10.9.9.9")))
	require.True(t, drops.Matches(netip.MustParseAddr("10.0.0.5")), "explicit deny still tears down")
}

func TestApplyStatic_CarryAgesOutAfterConntrackTimeout(t *testing.T) {
	m, scripts := recordingManager()
	now := time.Unix(1_000_000, 0)
	m.now = func() time.Time { return now }
	m.tracker.now = m.now
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"203.0.113.10"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[]}`)
	_, err := m.ApplyStaticComputingEstablishedDrops(context.Background(), oldPol, newPol)
	require.NoError(t, err)
	require.False(t, m.lastDrops.Empty())
	committed := m.lastDropsAt

	const drop = "ip daddr 203.0.113.10 ct state established,related drop"
	now = now.Add(time.Minute)
	require.NoError(t, m.ApplyStatic(context.Background(), newPol))
	require.Contains(t, (*scripts)[len(*scripts)-1], drop, "carry is re-emitted inside the window")
	require.Equal(t, committed, m.lastDropsAt, "carry keeps the original commit time")

	now = committed.Add(establishedCarryTTL() + time.Second)
	require.NoError(t, m.ApplyStatic(context.Background(), newPol))
	require.NotContains(t, (*scripts)[len(*scripts)-1], drop, "carry expires after the conntrack established timeout")
	require.True(t, m.lastDrops.Empty())
	require.True(t, m.lastDropsAt.IsZero())
}

func TestComputeEstablishedDrops_CIDRSplitInteriorDropped(t *testing.T) {
	// Portless CIDR tightened to two non-contiguous endpoint subnets leaves an interior gap.
	oldPol := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"203.0.113.0/24"}]}`)
	newPol := mustPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"203.0.113.0/26"},
		{"action":"allow","target":"203.0.113.192/26"}
	]}`)

	drops := ComputeEstablishedDrops(oldPol, newPol, nil)
	require.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("203.0.113.128/26"),
		netip.MustParsePrefix("203.0.113.64/26"),
	}, drops.Prefixes)
	require.False(t, drops.Matches(netip.MustParseAddr("203.0.113.10")))
	require.True(t, drops.Matches(netip.MustParseAddr("203.0.113.100")))
	require.False(t, drops.Matches(netip.MustParseAddr("203.0.113.200")))

	// Carried drops stay relevant when re-applied under the same split policy.
	kept := drops.stillRelevant(newPol)
	require.True(t, kept.Matches(netip.MustParseAddr("203.0.113.100")))
	require.False(t, kept.Matches(netip.MustParseAddr("203.0.113.10")))

	// Portless CIDR tightened to only its first and last single IPs still drops the interior.
	endpointsOnly := mustPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"203.0.113.0"},
		{"action":"allow","target":"203.0.113.255"}
	]}`)
	endpointDrops := ComputeEstablishedDrops(oldPol, endpointsOnly, nil)
	require.False(t, endpointDrops.Matches(netip.MustParseAddr("203.0.113.0")))
	require.True(t, endpointDrops.Matches(netip.MustParseAddr("203.0.113.100")))
	require.False(t, endpointDrops.Matches(netip.MustParseAddr("203.0.113.255")))

	// Control: two contiguous halves covering the full /24 emit no drops.
	fullCover := mustPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"203.0.113.0/25"},
		{"action":"allow","target":"203.0.113.128/25"}
	]}`)
	require.Empty(t, ComputeEstablishedDrops(oldPol, fullCover, nil).Prefixes)

	// Port-scoped CIDR tightened to both endpoints with an interior gap.
	oldPort := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"203.0.113.0/24","ports":[443]}]}`)
	newPort := mustPolicy(t, `{"defaultAction":"deny","egress":[
		{"action":"allow","target":"203.0.113.0/26","ports":[443]},
		{"action":"allow","target":"203.0.113.192/26","ports":[443]}
	]}`)
	portDrops := ComputeEstablishedDrops(oldPort, newPort, nil)
	require.Len(t, portDrops.PortDrops, 1)
	require.False(t, portDrops.MatchesFlow(netip.MustParseAddr("203.0.113.10"), 443))
	require.True(t, portDrops.MatchesFlow(netip.MustParseAddr("203.0.113.100"), 443))
	require.False(t, portDrops.MatchesFlow(netip.MustParseAddr("203.0.113.200"), 443))

	keptPort := portDrops.stillRelevant(newPort)
	require.True(t, keptPort.MatchesFlow(netip.MustParseAddr("203.0.113.100"), 443))
	require.False(t, keptPort.MatchesFlow(netip.MustParseAddr("203.0.113.10"), 443))
}

func TestPrefixDiff_BoundariesAndOrdering(t *testing.T) {
	t.Run("invalid and empty", func(t *testing.T) {
		require.Nil(t, prefixDiff(netip.Prefix{}, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}))
		require.Equal(t,
			[]netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")},
			prefixDiff(netip.MustParsePrefix("10.0.0.1/24"), nil),
		)
	})

	t.Run("ipv4 full range boundaries and cross-family isolation", func(t *testing.T) {
		require.Nil(t, prefixDiff(netip.MustParsePrefix("0.0.0.0/0"), []netip.Prefix{
			netip.MustParsePrefix("0.0.0.0/1"),
			netip.MustParsePrefix("128.0.0.0/1"),
		}))
		got := prefixDiff(netip.MustParsePrefix("0.0.0.0/30"), []netip.Prefix{
			{},
			netip.MustParsePrefix("::ffff:0.0.0.1/128"),
			netip.MustParsePrefix("0.0.0.2/32"),
			netip.MustParsePrefix("0.0.0.1/32"),
			netip.MustParsePrefix("0.0.0.1/32"),
		})
		require.Equal(t, []netip.Prefix{
			netip.MustParsePrefix("0.0.0.0/32"),
			netip.MustParsePrefix("0.0.0.3/32"),
		}, got)
		require.Nil(t, prefixDiff(
			netip.MustParsePrefix("255.255.255.255/32"),
			[]netip.Prefix{netip.MustParsePrefix("255.255.255.255/32")},
		))
	})

	t.Run("ipv6 full range boundaries and 4-in-6 isolation", func(t *testing.T) {
		require.Nil(t, prefixDiff(netip.MustParsePrefix("::/0"), []netip.Prefix{
			netip.MustParsePrefix("::/1"),
			netip.MustParsePrefix("8000::/1"),
		}))
		got := prefixDiff(netip.MustParsePrefix("2001:db8::/126"), []netip.Prefix{
			netip.MustParsePrefix("2001:db8::1/128"),
			netip.MustParsePrefix("2001:db8::2/128"),
		})
		require.Equal(t, []netip.Prefix{
			netip.MustParsePrefix("2001:db8::/128"),
			netip.MustParsePrefix("2001:db8::3/128"),
		}, got)
		mapped := netip.MustParsePrefix("::ffff:192.0.2.0/120")
		require.Equal(t, []netip.Prefix{mapped}, prefixDiff(mapped, []netip.Prefix{
			netip.MustParsePrefix("192.0.2.0/24"),
		}))
		maxHost := netip.MustParsePrefix("ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff/128")
		require.Nil(t, prefixDiff(maxHost, []netip.Prefix{maxHost}))
		// Gap wider than 2^64 exercises u128.bitLen() when hi != 0.
		require.Equal(t,
			[]netip.Prefix{netip.MustParsePrefix("2001:db8:8000::/33")},
			prefixDiff(netip.MustParsePrefix("2001:db8::/32"), []netip.Prefix{netip.MustParsePrefix("2001:db8::/33")}),
		)
	})
}

func TestPortlessIPPolicy_CachedAllowsAndZonedLiteral(t *testing.T) {
	pol := &policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress: []policy.EgressRule{
			{Action: policy.ActionAllow, Target: "10.0.0.0/25"},
			{Action: policy.ActionAllow, Target: "10.0.0.128/25"},
			{Action: policy.ActionDeny, Target: "10.0.0.10/32"},
			{Action: policy.ActionAllow, Target: "2001:db8::/127"},
			{Action: policy.ActionAllow, Target: "2001:db8::2/127"},
			{Action: policy.ActionAllow, Target: "2001:db8::8/127"},
			{Action: policy.ActionDeny, Target: "2001:db8::1/128"},
			{Action: policy.ActionDeny, Target: "2001:db8::8/127"},
			{Action: policy.ActionAllow, Target: "fe80::1%eth0"},
		},
	}
	ipPol := compilePortlessIPPolicy(pol)
	require.True(t, ipPol.denies(netip.MustParseAddr("10.0.0.10")))
	require.True(t, ipPol.denies(netip.MustParseAddr("::ffff:10.0.0.10")))
	require.False(t, ipPol.denies(netip.MustParseAddr("10.0.0.11")))
	require.True(t, ipPol.denies(netip.MustParseAddr("2001:db8::1")))
	require.False(t, ipPol.denies(netip.MustParseAddr("2001:db8::2")))
	require.False(t, ipPol.denies(netip.MustParseAddr("fe80::1%eth0")))

	// Adjacent allows minus single deny leave only the denied host removed.
	require.Equal(t,
		[]netip.Prefix{netip.MustParsePrefix("10.0.0.10/32")},
		removedPrefixParts(&ipPol, netip.MustParsePrefix("10.0.0.0/24")),
	)
	// Same for adjacent IPv6 allows minus partial/full denies (merged + subtracted v6 spans).
	require.Equal(t,
		[]netip.Prefix{netip.MustParsePrefix("2001:db8::1/128")},
		removedPrefixParts(&ipPol, netip.MustParsePrefix("2001:db8::/126")),
	)
	require.Equal(t,
		[]netip.Prefix{netip.MustParsePrefix("2001:db8::8/127")},
		removedPrefixParts(&ipPol, netip.MustParsePrefix("2001:db8::8/127")),
	)
	// Zoned IPv6 literal must not carve an exception out of an unzoned CIDR.
	fe80 := netip.MustParsePrefix("fe80::/126")
	require.Equal(t, []netip.Prefix{fe80}, removedPrefixParts(&ipPol, fe80))
}

func TestApplyStatic_RejectsDomainPortPoliciesUntilScopedBackendLands(t *testing.T) {
	m, scripts := recordingManager()
	scoped, err := policy.ParseClassicPolicy(`{"egress":[{"action":"allow","target":"api.example.com","ports":[443]}]}`)
	require.NoError(t, err)
	plain := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`)

	err = m.ApplyStatic(context.Background(), scoped)
	require.ErrorIs(t, err, policy.ErrDomainPortsUnsupported)
	require.Equal(t, ApplyUnchanged, ApplyEffectOf(err))
	require.Empty(t, *scripts)

	_, err = m.ApplyStaticComputingEstablishedDrops(context.Background(), scoped, plain)
	require.ErrorIs(t, err, policy.ErrDomainPortsUnsupported)
	require.Equal(t, ApplyUnchanged, ApplyEffectOf(err))
	require.Empty(t, *scripts)

	// Mutating an already-parsed portless rule to add Ports must still fail closed.
	mutated := mustPolicy(t, `{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`)
	mutated.Egress[0].Ports = []int{443}
	err = m.ApplyStatic(context.Background(), mutated)
	require.ErrorIs(t, err, policy.ErrDomainPortsUnsupported)
	require.Equal(t, ApplyUnchanged, ApplyEffectOf(err))
	require.Empty(t, *scripts)

	// Malformed Classic domain-port semantics must fail semantic validation, not ErrDomainPortsUnsupported.
	badScopedDeny := &policy.NetworkPolicy{
		DefaultAction: policy.ActionDeny,
		Egress:        []policy.EgressRule{{Action: policy.ActionDeny, Target: "api.example.com", Ports: []int{443}}},
	}
	err = m.ApplyStatic(context.Background(), badScopedDeny)
	require.Error(t, err)
	require.NotErrorIs(t, err, policy.ErrDomainPortsUnsupported)
	require.Equal(t, ApplyUnchanged, ApplyEffectOf(err))
	_, err = m.ApplyStaticComputingEstablishedDrops(context.Background(), badScopedDeny, plain)
	require.Error(t, err)
	require.NotErrorIs(t, err, policy.ErrDomainPortsUnsupported)
	require.Equal(t, ApplyUnchanged, ApplyEffectOf(err))
	require.Empty(t, *scripts)

	// Quiescence and context cancellation take precedence over policy validation.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	invalidPort := &policy.NetworkPolicy{DefaultAction: policy.ActionDeny, Egress: []policy.EgressRule{{Action: policy.ActionAllow, Target: "api.example.com", Ports: []int{70000}}}}
	err = m.ApplyStatic(canceledCtx, invalidPort)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, ApplyUnchanged, ApplyEffectOf(err))
	m.Quiesce()
	err = m.ApplyStatic(context.Background(), invalidPort)
	require.ErrorIs(t, err, ErrQuiesced)
	require.Equal(t, ApplyUnchanged, ApplyEffectOf(err))
}
