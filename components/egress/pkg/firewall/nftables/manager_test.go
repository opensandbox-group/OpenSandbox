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
	"fmt"
	"io"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/log"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/stretchr/testify/require"
)

type pipeWarnLogger struct {
	slogger.Logger
	w io.Writer
}

func (l pipeWarnLogger) Warnf(template string, args ...any) {
	_, _ = fmt.Fprintf(l.w, " "+template+"\n", args...)
}

func (l pipeWarnLogger) With(fields ...slogger.Field) slogger.Logger {
	return pipeWarnLogger{Logger: l.Logger.With(fields...), w: l.w}
}

func (l pipeWarnLogger) Named(name string) slogger.Logger {
	return pipeWarnLogger{Logger: l.Logger.Named(name), w: l.w}
}

func TestApplyStatic_BuildsRuleset_DefaultDeny(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})

	p, err := policy.ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"1.1.1.1"},
			{"action":"allow","target":"2.2.0.0/16"},
			{"action":"deny","target":"2001:db8::/32"}
		]
	}`)
	require.NoError(t, err, "unexpected parse error")

	require.NoError(t, m.ApplyStatic(context.Background(), p), "ApplyStatic returned error")

	expectContains(t, rendered, "add chain inet opensandbox egress { type filter hook output priority 0; policy drop; }")
	expectContains(t, rendered, "add rule inet opensandbox egress ct state established,related accept")
	expectContains(t, rendered, "add rule inet opensandbox egress meta mark 0x1 accept")
	expectContains(t, rendered, "add rule inet opensandbox egress oifname \"lo\" accept")
	expectContains(t, rendered, "add rule inet opensandbox egress tcp dport 853 drop")
	expectContains(t, rendered, "add rule inet opensandbox egress udp dport 853 drop")
	expectContains(t, rendered, "add set inet opensandbox dyn_allow_v4 { type ipv4_addr; timeout 360s; }")
	expectContains(t, rendered, "add set inet opensandbox dyn_allow_v6 { type ipv6_addr; timeout 360s; }")
	expectContains(t, rendered, "add element inet opensandbox allow_v4 { 1.1.1.1, 2.2.0.0/16 }")
	expectContains(t, rendered, "add element inet opensandbox deny_v6 { 2001:db8::/32 }")
	expectContains(t, rendered, "add rule inet opensandbox egress ip daddr @dyn_allow_v4 accept")
	expectContains(t, rendered, "add rule inet opensandbox egress ip6 daddr @dyn_allow_v6 accept")
	expectContains(t, rendered, "add rule inet opensandbox egress drop")
}

func TestApplyStatic_DefaultDenyFallbackRuleUsesPlainDrop(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})

	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(context.Background(), p))

	expectContains(t, rendered, "add chain inet opensandbox egress { type filter hook output priority 0; policy drop; }")
	expectContains(t, rendered, "add rule inet opensandbox egress drop")
	require.NotContains(t, rendered, "counter drop", "counter expression is not supported in the QA pod netns")
}

func TestApplyStatic_AllowsRedirectedDNSBeforeAlwaysDeny(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})

	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)
	denyLoopback, err := policy.ParseValidatedEgressRule(policy.ActionDeny, "127.0.0.0/8")
	require.NoError(t, err)
	merged := policy.MergeAlwaysOverlay(p, []policy.EgressRule{denyLoopback}, nil)

	require.NoError(t, m.ApplyStatic(context.Background(), merged))

	denyRule := "add rule inet opensandbox egress ip daddr @deny_v4 drop"
	denyRuleIndex := strings.Index(rendered, denyRule)
	require.NotEqual(t, -1, denyRuleIndex, "expected rendered ruleset to contain %q", denyRule)
	for _, dnsRule := range []string{
		"add rule inet opensandbox egress icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert, nd-router-solicit } accept",
		"add rule inet opensandbox egress ip daddr 127.0.0.0/8 accept",
		"add rule inet opensandbox egress ip6 daddr ::1 accept",
	} {
		dnsRuleIndex := strings.Index(rendered, dnsRule)
		require.NotEqual(t, -1, dnsRuleIndex, "expected rendered ruleset to contain %q", dnsRule)
		require.Less(t, dnsRuleIndex, denyRuleIndex, "expected %q before %q", dnsRule, denyRule)
	}
}

func TestApplyStatic_ResolverAllowedOnDNSPortOnly(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	resolvers := []netip.AddrPort{
		netip.MustParseAddrPort("192.0.2.53:53"),
		netip.MustParseAddrPort("[2001:db8::1]:5353"),
	}
	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(context.Background(), p.WithResolverAllow(resolvers)))

	require.NotContains(t, rendered, "add element inet opensandbox allow_v4", "a resolver must not be allowed on every port")
	require.NotContains(t, rendered, "add element inet opensandbox allow_v6", "a resolver must not be allowed on every port")
	deny := strings.Index(rendered, "add rule inet opensandbox egress ip daddr @deny_v4 drop")
	require.NotEqual(t, -1, deny)
	for _, rule := range []string{
		"add rule inet opensandbox egress ip daddr 192.0.2.53 tcp dport { 53 } accept\n",
		"add rule inet opensandbox egress ip daddr 192.0.2.53 udp dport { 53 } accept\n",
		"add rule inet opensandbox egress ip6 daddr 2001:db8::1 tcp dport { 5353 } accept\n",
		"add rule inet opensandbox egress ip6 daddr 2001:db8::1 udp dport { 5353 } accept\n",
	} {
		require.Greater(t, strings.Index(rendered, rule), deny, "expected %q after the denies", rule)
	}
	require.Equal(t, 2, strings.Count(rendered, "192.0.2.53"), "no other rule may name the resolver")
}

func TestApplyStatic_KeepsResolverFlowsAcrossTeardown(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	resolvers := []netip.AddrPort{netip.MustParseAddrPort("10.0.0.2:53")}
	open, err := policy.ParsePolicy(`{"defaultAction":"allow","egress":[]}`)
	require.NoError(t, err)
	closed, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[]}`)
	require.NoError(t, err)
	_, err = m.ApplyStaticComputingEstablishedDrops(context.Background(), open.WithResolverAllow(resolvers), closed.WithResolverAllow(resolvers))
	require.NoError(t, err)

	teardown := strings.Index(rendered, "add rule inet opensandbox egress ct direction original ct state established,related drop")
	require.NotEqual(t, -1, teardown, "expected the default-allow to deny change to tear down flows")
	for _, proto := range []string{"tcp", "udp"} {
		keep := strings.Index(rendered, "add rule inet opensandbox egress ip daddr 10.0.0.2 "+proto+" dport { 53 } ct state established,related accept\n")
		require.NotEqual(t, -1, keep, "expected DNS over %s to survive", proto)
		require.Less(t, keep, teardown)
	}
}

func TestApplyStatic_DefaultAllowUsesAcceptPolicy(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})

	p, err := policy.ParsePolicy(`{
		"defaultAction":"allow",
		"egress":[{"action":"deny","target":"10.0.0.0/8"}]
	}`)
	require.NoError(t, err, "unexpected parse error")

	require.NoError(t, m.ApplyStatic(context.Background(), p), "ApplyStatic returned error")

	expectContains(t, rendered, "policy accept;")
	expectContains(t, rendered, "add rule inet opensandbox egress tcp dport 853 drop")
	require.NotContains(t, rendered, " egress drop", "did not expect final drop rule when defaultAction is allow:\n%s", rendered)
	expectContains(t, rendered, "add element inet opensandbox deny_v4 { 10.0.0.0/8 }")
}

func expectContains(t *testing.T, s, substr string) {
	t.Helper()
	require.Contains(t, s, substr, "expected rendered ruleset to contain %q\nrendered:\n%s", substr, s)
}

func TestApplyStatic_RetryWhenTableMissing(t *testing.T) {
	var calls int
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		calls++
		scripts = append(scripts, script)
		if calls == 1 {
			return nil, fmt.Errorf("nft apply failed: exit status 1 (output: /dev/stdin:1:19-29: Error: No such file or directory; did you mean table ‘opensandbox’ in family inet?\ndelete table inet opensandbox\n                  ^^^^^^^^^^^)")
		}
		return nil, nil
	})

	p, _ := policy.ParsePolicy(`{"egress":[]}`)
	require.NoError(t, m.ApplyStatic(context.Background(), p), "expected retry to succeed")
	require.Equal(t, 2, calls, "expected 2 calls (fail then retry)")
	require.GreaterOrEqual(t, len(scripts), 2, "expected second attempt script to be recorded")
	require.NotContains(t, scripts[1], "delete table inet opensandbox", "expected second attempt to drop delete-table line")
}

func TestApplyStatic_DoHBlocklist(t *testing.T) {
	var rendered string
	opts := Options{
		BlockDoT:       true,
		BlockDoH443:    true,
		DoHBlocklistV4: []string{"9.9.9.9"},
		DoHBlocklistV6: []string{"2001:db8::/32"},
	}
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	}, opts)

	p, _ := policy.ParsePolicy(`{"defaultAction":"allow","egress":[]}`)
	require.NoError(t, m.ApplyStatic(context.Background(), p), "ApplyStatic returned error")

	expectContains(t, rendered, "add set inet opensandbox doh_block_v4 { type ipv4_addr; flags interval; }")
	expectContains(t, rendered, "add element inet opensandbox doh_block_v4 { 9.9.9.9 }")
	expectContains(t, rendered, "add rule inet opensandbox egress ip daddr @doh_block_v4 tcp dport 443 drop")
	expectContains(t, rendered, "add rule inet opensandbox egress ip6 daddr @doh_block_v6 tcp dport 443 drop")
}

func TestAddResolvedIPs_BuildsDynamicElements(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	ips := []ResolvedIP{
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: 120 * time.Second},
		{Addr: netip.MustParseAddr("2001:db8::1"), TTL: 60 * time.Second},
	}
	require.NoError(t, m.AddResolvedIPs(context.Background(), ips), "AddResolvedIPs returned error")
	expectContains(t, rendered, "add element inet opensandbox dyn_allow_v4 { 1.1.1.1 timeout 180s }")
	expectContains(t, rendered, "add element inet opensandbox dyn_allow_v6 { 2001:db8::1 timeout 120s }")
}

func TestAddResolvedIPs_ClampsTTL(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	ips := []ResolvedIP{
		{Addr: netip.MustParseAddr("10.0.0.1"), TTL: 10 * time.Second},
		{Addr: netip.MustParseAddr("10.0.0.2"), TTL: 9999 * time.Second},
	}
	require.NoError(t, m.AddResolvedIPs(context.Background(), ips), "AddResolvedIPs returned error")
	expectContains(t, rendered, "10.0.0.1 timeout 70s")
	expectContains(t, rendered, "10.0.0.2 timeout 360s")
}

func TestAddResolvedIPs_KeepsLongestDeadlineForMappedAddress(t *testing.T) {
	now := time.Unix(1_000, 0)
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	manager.tracker.now = func() time.Time { return now }
	require.NoError(t, manager.AddResolvedIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("192.0.2.1"), TTL: 120 * time.Second},
		{Addr: netip.MustParseAddr("::ffff:192.0.2.1"), TTL: 10 * time.Second},
	}))
	require.Equal(t, map[netip.Addr]time.Time{
		netip.MustParseAddr("192.0.2.1"): now.Add(180 * time.Second),
	}, manager.tracker.dynamicIPs)
}

func TestAddResolvedIPs_EmptyNoOp(t *testing.T) {
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		require.FailNow(t, "runner should not be called for empty ips")
		return nil, nil
	})
	require.NoError(t, m.AddResolvedIPs(context.Background(), nil), "AddResolvedIPs returned error")
	require.NoError(t, m.AddResolvedIPs(context.Background(), []ResolvedIP{}), "AddResolvedIPs returned error")
}

func TestDomainRefresh_OnlyRenewsObservedAndConfirmedIPs(t *testing.T) {
	var scripts []string
	manager := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	allowed, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, manager.ApplyStatic(ctx, allowed))
	now := time.Unix(1_000, 0)
	manager.tracker.now = func() time.Time { return now }
	first := ResolvedIP{Addr: netip.MustParseAddr("192.0.2.1"), TTL: time.Minute}
	rotated := ResolvedIP{Addr: netip.MustParseAddr("192.0.2.2"), TTL: time.Minute}
	newAddress := ResolvedIP{Addr: netip.MustParseAddr("192.0.2.3"), TTL: time.Minute}
	ipv6 := ResolvedIP{Addr: netip.MustParseAddr("2001:db8::1"), TTL: time.Minute}
	require.NoError(t, manager.AddResolvedDomain(ctx, "EXAMPLE.COM.", []ResolvedIP{first, rotated}))
	require.NoError(t, manager.AddResolvedDomain(ctx, "example.com", []ResolvedIP{ipv6}))
	now = now.Add(domainRefreshLead)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		return []ResolvedIP{first, ipv6, newAddress}, nil
	})
	require.Len(t, scripts, 4)
	require.Contains(t, scripts[3], "192.0.2.1 timeout 120s")
	require.Contains(t, scripts[3], "2001:db8::1 timeout 120s")
	require.NotContains(t, scripts[3], rotated.Addr.String())
	require.NotContains(t, scripts[3], newAddress.Addr.String())

	now = now.Add(domainRefreshLead)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		return nil, fmt.Errorf("upstream unavailable")
	})
	require.Len(t, scripts, 4, "failed DNS must not extend a lease")
	require.Len(t, manager.domains, 1, "transient errors may be retried")
	now = now.Add(time.Minute)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		return []ResolvedIP{rotated, newAddress}, nil
	})
	require.Len(t, scripts, 4, "rotated or unobserved IPs must not be authorized")
	require.Empty(t, manager.domains)

	require.NoError(t, manager.AddResolvedDomain(ctx, "example.com", []ResolvedIP{first}))
	now = now.Add(domainRefreshLead)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) { return nil, nil })
	require.Len(t, scripts, 5, "negative answers must not extend a lease")
	require.Empty(t, manager.SnapshotResolvedDomains(), "negative DNS stops renewal")
}

func TestDomainRefresh_StalledWarningDoesNotBlockAnotherDNSGrant(t *testing.T) {
	const domain = "old.example.com"
	old := ResolvedIP{Addr: netip.MustParseAddr("192.0.2.1"), TTL: time.Minute}
	fresh := ResolvedIP{Addr: netip.MustParseAddr("192.0.2.2"), TTL: time.Minute}
	renewalErr := errors.New("injected renewal failure")
	var rejectRenewal bool
	var lastInstalled string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		if rejectRenewal && strings.Contains(script, old.Addr.String()) {
			return nil, renewalErr
		}
		lastInstalled = script
		return nil, nil
	})
	ctx := t.Context()
	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(ctx, p))
	now := time.Unix(1000, 0)
	m.tracker.now = func() time.Time { return now }
	require.NoError(t, m.AddResolvedDomain(ctx, domain, []ResolvedIP{old}))
	expiry := m.tracker.dynamicIPs[old.Addr]
	now = expiry.Add(-domainRefreshLead)
	rejectRenewal = true

	r, w := io.Pipe()
	previous := log.Logger
	log.Logger = pipeWarnLogger{Logger: previous, w: w}
	defer func() { log.Logger = previous }()
	batchDone := make(chan struct{})
	go func() {
		defer close(batchDone)
		defer w.Close()
		m.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) { return []ResolvedIP{old}, nil })
	}()
	defer func() { _ = r.Close(); <-batchDone }()

	// io.Pipe is synchronous: reading one byte proves the warning write
	// started and holds it there until the rest of the record is consumed.
	var first [1]byte
	_, err = io.ReadFull(r, first[:])
	require.NoError(t, err)
	granted := make(chan error, 1)
	go func() { granted <- m.AddResolvedDomain(ctx, "new.example.com", []ResolvedIP{fresh}) }()
	var waitedForLog bool
	select {
	case err = <-granted:
	case <-time.After(2 * time.Second):
		waitedForLog = true
	}
	rest, readErr := io.ReadAll(r)
	if waitedForLog {
		err = <-granted
	}
	require.NoError(t, readErr)
	require.Contains(t, string(rest), domain)
	require.Contains(t, string(rest), renewalErr.Error())
	require.NoError(t, err)
	require.Contains(t, lastInstalled, fresh.Addr.String())
	require.Equal(t, expiry, m.tracker.dynamicIPs[old.Addr], "a failed renewal must not extend the installed lease")
	require.Equal(t, expiry, m.domains[domain].addresses[old.Addr].dnsUntil)
	require.False(t, waitedForLog, "unrelated DNS grant did not finish until the warning was drained")
}

func TestDomainRefresh_PreservesLongerTCPGracePeriod(t *testing.T) {
	var scripts []string
	manager := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	allowed, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, manager.ApplyStatic(ctx, allowed))
	now := time.Unix(1_000, 0)
	manager.tracker.now = func() time.Time { return now }
	ips := []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1")}}
	require.NoError(t, manager.AddResolvedDomain(ctx, "example.com", ips))
	require.NoError(t, manager.tracker.refreshActiveConnections(ctx, []tcpConnection{{remote: ips[0].Addr, state: "ESTABLISHED"}}, manager))
	require.NoError(t, manager.tracker.refreshActiveConnections(ctx, nil, manager))
	lookups := 0
	lookup := func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return nil, nil
	}
	manager.refreshDomains(ctx, lookup)
	require.Zero(t, lookups, "a fresh TCP lease must not trigger a DNS query")
	require.Len(t, scripts, 4, "background DNS must not shorten the final TCP lease")
	require.Contains(t, scripts[3], "192.0.2.1 timeout 360s")
	require.Len(t, manager.domains, 1)
	now = now.Add(dynSetTimeoutS*time.Second - domainRefreshLead)
	manager.refreshDomains(ctx, lookup)
	require.Equal(t, 1, lookups)
	manager.refreshDomains(ctx, lookup)
	require.Equal(t, 1, lookups, "retired addresses must not schedule another lookup")
	require.Len(t, scripts, 4, "negative DNS stops domain refresh without revoking TCP grace")
}

func TestDomainRefresh_PolicyReplacementDiscardsInflightResult(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoke=%t", revoke), func(t *testing.T) {
			var scripts []string
			manager := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
				scripts = append(scripts, script)
				return nil, nil
			})
			allowed, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"example.com"}]}`)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			require.NoError(t, manager.ApplyStatic(ctx, allowed))
			now := time.Unix(1_000, 0)
			manager.tracker.now = func() time.Time { return now }
			ips := []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1"), TTL: time.Minute}}
			require.NoError(t, manager.AddResolvedDomain(ctx, "example.com", ips))
			now = now.Add(domainRefreshLead)
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				manager.refreshDomains(ctx, func(ctx context.Context, _ string) ([]ResolvedIP, error) {
					close(started)
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return ips, nil
				})
			}()
			<-started
			if revoke {
				allowed = policy.DefaultDenyPolicy()
			}
			require.NoError(t, manager.ApplyStatic(ctx, allowed))
			close(release)
			<-done
			require.Len(t, scripts, 3, "old lookup must not repopulate the new ruleset")
			if revoke {
				require.Empty(t, manager.SnapshotResolvedDomains())
				require.Error(t, manager.AddResolvedDomain(ctx, "example.com", ips))
				require.Len(t, scripts, 3, "late foreground callback must respect revocation")
			} else {
				require.Equal(t, map[string][]netip.Addr{"example.com": {ips[0].Addr}}, manager.SnapshotResolvedDomains())
			}
		})
	}
}

func TestAddResolvedDomain_BoundsTrackingAndRequiresSuccessfulWrite(t *testing.T) {
	var writes int
	var writeErr error
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) {
		writes++
		return nil, writeErr
	})
	allowed, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, manager.ApplyStatic(ctx, allowed))
	now := time.Unix(1_000, 0)
	manager.tracker.now = func() time.Time { return now }
	ips := []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1"), TTL: time.Minute}}
	writeErr = fmt.Errorf("nft unavailable")
	require.Error(t, manager.AddResolvedDomain(ctx, "failed.example.com", ips))
	require.Empty(t, manager.domains)
	writeErr = nil
	for index := 0; index < maxResolvedDomains; index++ {
		require.NoError(t, manager.AddResolvedDomain(ctx, fmt.Sprintf("%d.example.com", index), ips))
	}
	require.NoError(t, manager.AddResolvedDomain(ctx, "0.example.com", ips))
	before := writes
	require.Error(t, manager.AddResolvedDomain(ctx, "new.example.com", ips))
	require.Equal(t, before, writes, "do not install a grant before reserving tracking capacity")
	require.Contains(t, manager.domains, "1.example.com", "a still-live observation must not be evicted")

	now = now.Add(ClampTTL(ips[0].TTL) + time.Second)
	writeErr = fmt.Errorf("nft unavailable")
	require.Error(t, manager.AddResolvedDomain(ctx, "new.example.com", ips))
	require.Len(t, manager.domains, maxResolvedDomains, "failed kernel write must put no observation at risk")
	require.NotContains(t, manager.domains, "new.example.com")
	writeErr = nil
	require.NoError(t, manager.AddResolvedDomain(ctx, "new.example.com", ips))
	require.Len(t, manager.domains, maxResolvedDomains)
	for index := 0; index < maxDomainAddresses+1; index++ {
		ips = append(ips, ResolvedIP{Addr: netip.AddrFrom4([4]byte{198, 51, byte(index >> 8), byte(index)}), TTL: time.Minute})
	}
	before = writes
	require.Error(t, manager.AddResolvedDomain(ctx, "new.example.com", ips))
	require.Equal(t, before, writes)
	require.Len(t, manager.domains["new.example.com"].addresses, 1)
	writeErr = fmt.Errorf("table does not exist")
	require.NoError(t, manager.RemoveEnforcement(ctx))
	require.Empty(t, manager.domains)
	require.Error(t, manager.AddResolvedDomain(ctx, "new.example.com", ips))
	writeErr = nil
	require.NoError(t, manager.ApplyStatic(ctx, allowed))
	require.Empty(t, manager.domains)
	allowAll, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
	require.NoError(t, err)
	require.NoError(t, manager.ApplyStatic(ctx, allowAll))
	require.NoError(t, manager.AddResolvedDomain(ctx, "new.example.com", ips))
	require.Empty(t, manager.domains, "default-allow needs no background authorization")
}

func TestAddResolvedDomain_RejectsOverflowAcrossAnswersBeforeWrite(t *testing.T) {
	var writes int
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) {
		writes++
		return nil, nil
	})
	ctx := context.Background()
	p, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	require.NoError(t, manager.ApplyStatic(ctx, p))
	now := time.Unix(1_000, 0)
	manager.tracker.now = func() time.Time { return now }
	previous := make([]ResolvedIP, maxDomainAddresses)
	for i := range previous {
		previous[i] = ResolvedIP{Addr: netip.AddrFrom4([4]byte{192, 0, byte((i + 1) >> 8), byte(i + 1)}), TTL: time.Minute}
	}
	require.NoError(t, manager.AddResolvedDomain(ctx, "example.com", previous))
	written := writes
	newIP := []ResolvedIP{{Addr: netip.MustParseAddr("198.51.100.1"), TTL: time.Minute}}
	require.Error(t, manager.AddResolvedDomain(ctx, "example.com", newIP))
	require.Equal(t, written, writes)
	require.Contains(t, manager.domains["example.com"].addresses, previous[0].Addr)
	now = now.Add(ClampTTL(previous[0].TTL) + time.Second)
	require.NoError(t, manager.AddResolvedDomain(ctx, "example.com", newIP))
	require.Equal(t, written+1, writes)
	require.Contains(t, manager.domains["example.com"].addresses, newIP[0].Addr)
}

func TestDomainRefresh_BoundsWorkersAndStopsOnCancellation(t *testing.T) {
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	allowed, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, manager.ApplyStatic(ctx, allowed))
	for index := 0; index < maxResolvedDomains; index++ {
		require.NoError(t, manager.AddResolvedDomain(ctx, fmt.Sprintf("%d.example.com", index), []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1")}}))
	}
	started, done := make(chan struct{}, maxResolvedDomains), make(chan struct{})
	go func() {
		defer close(done)
		manager.refreshDomains(ctx, func(ctx context.Context, _ string) ([]ResolvedIP, error) {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		})
	}()
	for range domainRefreshWorkers {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("lookup worker did not start")
		}
	}
	select {
	case <-started:
		t.Fatal("too many lookup workers")
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("refresh did not stop after cancellation")
	}
	require.Empty(t, started, "cancelled batch must not start queued lookups")
}

func TestDomainRefresh_SkipsFreshLeasesAndBacksOffFailures(t *testing.T) {
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	allowed, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, manager.ApplyStatic(ctx, allowed))
	now := time.Unix(1_000, 0)
	manager.tracker.now = func() time.Time { return now }
	ips := []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1"), TTL: 5 * time.Minute}}
	require.NoError(t, manager.AddResolvedDomain(ctx, "example.com", ips))

	lookups := 0
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return nil, fmt.Errorf("upstream unavailable")
	})
	require.Zero(t, lookups, "a domain whose lease is not near expiry must not be queried")

	now = now.Add(ClampTTL(ips[0].TTL) - domainRefreshLead)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return nil, fmt.Errorf("upstream unavailable")
	})
	require.Equal(t, 1, lookups, "a domain near lease expiry must be queried")
	entry := manager.domains["example.com"]
	require.NotNil(t, entry)
	require.Equal(t, 1, entry.failures)
	require.Equal(t, now.Add(domainRefreshInterval), entry.retryAt, "the first failure must retry at the base interval")

	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return nil, fmt.Errorf("upstream unavailable")
	})
	require.Equal(t, 1, lookups, "a backed-off domain must not be re-queried")

	now = now.Add(time.Minute)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return ips, nil
	})
	require.Equal(t, 2, lookups, "backoff expiry must re-query")
	entry = manager.domains["example.com"]
	require.NotNil(t, entry)
	require.Zero(t, entry.failures)
	require.True(t, entry.retryAt.IsZero(), "success must clear the backoff")

	// Little lease left: the retry delay must be clamped so one retry stays
	// possible before the earliest lease expires (less one lookup timeout).
	// Keep the domain recently queried so idle-expiry does not skip it here.
	now = now.Add(ClampTTL(ips[0].TTL) - 30*time.Second)
	manager.domains["example.com"].lastQueried = now
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return nil, fmt.Errorf("upstream unavailable")
	})
	require.Equal(t, 3, lookups)
	entry = manager.domains["example.com"]
	require.Equal(t, 1, entry.failures)
	require.Equal(t, now.Add(25*time.Second), entry.retryAt, "retry must stay possible before the lease lapses")
}

func TestDomainRefresh_StopsRefreshingIdleDomainsAndPrunesAfterExpiry(t *testing.T) {
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	allowed, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, manager.ApplyStatic(ctx, allowed))
	now := time.Unix(1_000, 0)
	manager.tracker.now = func() time.Time { return now }

	ips := []ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1"), TTL: 5 * time.Minute}}
	require.NoError(t, manager.AddResolvedDomain(ctx, "idle.example.com", ips))

	// Past idle window, lease still live: stop refreshing, keep live grant tracked.
	now = now.Add(domainIdleRefreshTTL + time.Second)
	lookups := 0
	manager.domains["idle.example.com"].addresses[ips[0].Addr] = domainLease{
		dnsUntil:  now.Add(10 * time.Second),
		renewable: true,
	}
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return ips, nil
	})
	require.Zero(t, lookups, "idle domain must not be revalidated in background")
	require.Contains(t, manager.domains, "idle.example.com", "live lease must remain tracked until expiry")

	// Once remaining lease expires, idle domain is pruned immediately.
	now = now.Add(11 * time.Second)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return ips, nil
	})
	require.Zero(t, lookups)
	require.NotContains(t, manager.domains, "idle.example.com", "expired idle domain must be pruned")
	require.Contains(t, manager.retiredDomains, "idle.example.com", "expired idle mapping must stay in revocation history")
}

func TestDomainRefresh_RetainsRevocationHistoryAfterIdlePrune(t *testing.T) {
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	wide, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	tight, err := policy.ParsePolicy(`{"defaultAction":"deny"}`)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, manager.ApplyStatic(ctx, wide))
	now := time.Unix(1_000, 0)
	manager.tracker.now = func() time.Time { return now }

	addr := netip.MustParseAddr("192.0.2.55")
	require.NoError(t, manager.AddResolvedDomain(ctx, "udp.example.com", []ResolvedIP{{Addr: addr, TTL: time.Minute}}))

	// Idle past both domainIdleRefreshTTL and the DNS lease: pruned from active slots.
	now = now.Add(domainIdleRefreshTTL + ClampTTL(time.Minute) + time.Second)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		t.Fatal("expired idle domain must not be refreshed")
		return nil, nil
	})
	require.NotContains(t, manager.domains, "udp.example.com")

	// Renewal view ignores retired domains.
	renewable, _ := manager.snapshotResolvedDomainsLocked(time.Time{})
	require.NotContains(t, renewable, "udp.example.com")

	// Teardown view includes retired mappings so dropEstablished tears down non-TCP flows.
	_, err = manager.ApplyStaticComputingEstablishedDrops(ctx, wide, tight)
	require.NoError(t, err)
	require.Contains(t, manager.lastDrops.Addrs, addr)
	require.Empty(t, manager.retiredDomains, "revoked domain history is cleared after commit")
	require.Zero(t, manager.retiredAddrCount)
}

func TestApplyStaticComputingEstablishedDrops_RetiredHistoryOverflowFailsClosed(t *testing.T) {
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	wide, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	expanded, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"},{"action":"allow","target":"*.other.example"}]}`)
	require.NoError(t, err)
	tight, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"keep.example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	now := time.Unix(1_000, 0)
	manager.now = func() time.Time { return now }
	manager.tracker.now = func() time.Time { return now }

	require.NoError(t, manager.ApplyStatic(ctx, wide))
	// Saturate retired history budget, then prune an idle domain so it overflows.
	manager.retiredAddrCount = maxRetiredDomainAddrs
	overflowAddr := netip.MustParseAddr("192.0.2.77")
	require.NoError(t, manager.AddResolvedDomain(ctx, "overflow.example.com", []ResolvedIP{{Addr: overflowAddr, TTL: time.Minute}}))
	now = now.Add(domainIdleRefreshTTL + ClampTTL(time.Minute) + time.Second)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) { return nil, nil })
	require.True(t, manager.retiredOverflowed)
	require.NotContains(t, manager.retiredDomains, "overflow.example.com")

	// Still-live surviving domain stays protected by KeepAddrs even on CatchAll.
	keepAddr := netip.MustParseAddr("192.0.2.88")
	require.NoError(t, manager.AddResolvedDomain(ctx, "keep.example.com", []ResolvedIP{{Addr: keepAddr, TTL: time.Minute}}))

	// Appending a new domain allow rule cannot revoke any domain: no CatchAll,
	// and retiredOverflowed remains set for a future narrowing change.
	_, err = manager.ApplyStaticComputingEstablishedDrops(ctx, wide, expanded)
	require.NoError(t, err)
	require.False(t, manager.lastDrops.CatchAll)
	require.True(t, manager.retiredOverflowed)

	// Narrowing domain rules with dropEstablished=true fails closed via CatchAll
	// so unrecorded retired non-TCP flows are torn down while surviving grants stay kept.
	_, err = manager.ApplyStaticComputingEstablishedDrops(ctx, expanded, tight)
	require.NoError(t, err)
	require.True(t, manager.lastDrops.CatchAll)
	require.True(t, manager.lastDrops.Matches(overflowAddr))
	require.False(t, manager.lastDrops.Matches(keepAddr))
	require.False(t, manager.retiredOverflowed, "CatchAll teardown clears overflow flag after commit")
}

func TestDomainRefresh_PreservesPostTeardownUDPGrantPastIdleWindow(t *testing.T) {
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	initial, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"192.0.2.0/24"},{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	afterTeardown, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	now := time.Unix(1_000, 0)
	manager.now = func() time.Time { return now }
	manager.tracker.now = func() time.Time { return now }

	require.NoError(t, manager.ApplyStatic(ctx, initial))
	_, err = manager.ApplyStaticComputingEstablishedDrops(ctx, initial, afterTeardown)
	require.NoError(t, err)
	require.NotEmpty(t, manager.lastDrops.Prefixes)

	// Admit a domain resolving inside the removed CIDR (e.g. long-lived UDP/QUIC)
	// and another outside it.
	inCIDR := netip.MustParseAddr("192.0.2.55")
	outsideCIDR := netip.MustParseAddr("198.51.100.10")
	require.NoError(t, manager.AddResolvedDomain(ctx, "udp.example.com", []ResolvedIP{{Addr: inCIDR, TTL: time.Minute}}))
	require.NoError(t, manager.AddResolvedDomain(ctx, "other.example.com", []ResolvedIP{{Addr: outsideCIDR, TTL: time.Minute}}))

	// Past idle window with both leases near expiry and no TCP credit:
	// udp.example.com must keep refreshing because dyn_allow bypasses the
	// carried CIDR drop; other.example.com is idle and must be skipped.
	now = now.Add(domainIdleRefreshTTL + time.Second)
	manager.domains["udp.example.com"].addresses[inCIDR] = domainLease{dnsUntil: now.Add(10 * time.Second), renewable: true}
	manager.domains["other.example.com"].addresses[outsideCIDR] = domainLease{dnsUntil: now.Add(10 * time.Second), renewable: true}

	var refreshed []string
	var mu sync.Mutex
	manager.refreshDomains(ctx, func(_ context.Context, domain string) ([]ResolvedIP, error) {
		mu.Lock()
		refreshed = append(refreshed, domain)
		mu.Unlock()
		if domain == "udp.example.com" {
			return []ResolvedIP{{Addr: inCIDR, TTL: time.Minute}}, nil
		}
		return nil, nil
	})
	require.Equal(t, []string{"udp.example.com"}, refreshed)

	// Once an ordinary ApplyStatic captures udp.example.com into wholeDNSKeeps,
	// established non-TCP traffic is preserved independently of dyn_allow, so
	// idle expiry resumes.
	require.NoError(t, manager.ApplyStatic(ctx, afterTeardown))
	require.False(t, manager.lastDrops.Matches(inCIDR))
	now = now.Add(ClampTTL(time.Minute) + time.Second)
	lookups := 0
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return nil, nil
	})
	require.Zero(t, lookups)
	require.NotContains(t, manager.domains, "udp.example.com")
}

func TestDomainRefresh_KeepsActiveTCPAndQueriedDomainsPastIdleWindow(t *testing.T) {
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	allowed, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, manager.ApplyStatic(ctx, allowed))
	now := time.Unix(1_000, 0)
	manager.tracker.now = func() time.Time { return now }

	tcpAddr := netip.MustParseAddr("192.0.2.10")
	queriedAddr := netip.MustParseAddr("192.0.2.11")
	require.NoError(t, manager.AddResolvedDomain(ctx, "tcp.example.com", []ResolvedIP{{Addr: tcpAddr, TTL: time.Minute}}))
	require.NoError(t, manager.AddResolvedDomain(ctx, "queried.example.com", []ResolvedIP{{Addr: queriedAddr, TTL: time.Minute}}))

	now = now.Add(domainIdleRefreshTTL + time.Second)
	// A foreground query keeps queried.example.com refreshing once near expiry.
	require.NoError(t, manager.AddResolvedDomain(ctx, "queried.example.com", []ResolvedIP{{Addr: queriedAddr, TTL: time.Minute}}))
	now = now.Add(domainRefreshLead)
	// Active TCP lease keeps tcp.example.com refreshing even without a recent query.
	tcpEntry := manager.domains["tcp.example.com"]
	tcpEntry.addresses[tcpAddr] = domainLease{
		dnsUntil:  now.Add(10 * time.Second),
		tcpUntil:  now.Add(10 * time.Second),
		renewable: true,
	}

	var refreshed []string
	var mu sync.Mutex
	manager.refreshDomains(ctx, func(_ context.Context, domain string) ([]ResolvedIP, error) {
		mu.Lock()
		refreshed = append(refreshed, domain)
		mu.Unlock()
		return nil, nil
	})
	require.ElementsMatch(t, []string{"tcp.example.com", "queried.example.com"}, refreshed)
}

func TestAddResolvedDomain_AllowsRotatingCDNAddressesPastOldLimit(t *testing.T) {
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	allowed, err := policy.ParsePolicy(`{"egress":[{"action":"allow","target":"cdn.example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, manager.ApplyStatic(ctx, allowed))
	now := time.Unix(1_000, 0)
	manager.tracker.now = func() time.Time { return now }

	for i := range 128 {
		addr := netip.AddrFrom4([4]byte{198, 51, 100, byte(i + 1)})
		require.NoError(t, manager.AddResolvedDomain(ctx, "cdn.example.com", []ResolvedIP{{Addr: addr, TTL: time.Minute}}))
	}
	require.Len(t, manager.domains["cdn.example.com"].addresses, 128)
}

func TestApplyStatic_NormalizesOverlappingAllow(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	p, err := policy.ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"100.64.0.0/10"},
			{"action":"allow","target":"100.100.2.136"}
		]
	}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(context.Background(), p))
	expectContains(t, rendered, "add element inet opensandbox allow_v4 { 100.64.0.0/10 }")
}

func TestApplyStatic_PortOnlyRuleMatchesAllDestinations(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	p, err := policy.ParsePolicy(`{
		"defaultAction":"allow",
		"egress":[{"action":"deny","ports":[25]}]
	}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(context.Background(), p))
	expectContains(t, rendered, "add rule inet opensandbox egress tcp dport { 25 } drop")
}

func TestApplyStatic_TargetWithPortsScopesThatTargetOnly(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	p, err := policy.ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"10.0.0.5","ports":[22,80]},
			{"action":"deny","target":"2001:db8::/32","ports":[8080]}
		]
	}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(context.Background(), p))
	expectContains(t, rendered, "add rule inet opensandbox egress ip daddr 10.0.0.5 tcp dport { 22, 80 } accept")
	expectContains(t, rendered, "add rule inet opensandbox egress ip6 daddr 2001:db8::/32 tcp dport { 8080 } drop")
	// A rule with Ports must not also open a blanket allow for its target on
	// every port: it must not appear in the allow_v4 set element line.
	require.NotContains(t, rendered, "add element inet opensandbox allow_v4 { 10.0.0.5 }")
}

func TestApplyStatic_PortScopedDenyWinsOverPlainAllow(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	// A blanket allow for 10.0.0.5 plus a port-scoped deny on port 22 for
	// everyone: the port-scoped deny must be emitted (and therefore take
	// effect, since nft "drop"/"accept" are terminal) before the plain
	// allow_v4 set rule that would otherwise let 10.0.0.5:22 through.
	p, err := policy.ParsePolicy(`{
		"defaultAction":"deny",
		"egress":[
			{"action":"allow","target":"10.0.0.5"},
			{"action":"deny","ports":[22]}
		]
	}`)
	require.NoError(t, err)
	require.NoError(t, m.ApplyStatic(context.Background(), p))

	portDenyRule := "add rule inet opensandbox egress tcp dport { 22 } drop"
	allowSetRule := "add rule inet opensandbox egress ip daddr @allow_v4 accept"
	portDenyIndex := strings.Index(rendered, portDenyRule)
	allowSetIndex := strings.Index(rendered, allowSetRule)
	require.NotEqual(t, -1, portDenyIndex, "expected rendered ruleset to contain %q", portDenyRule)
	require.NotEqual(t, -1, allowSetIndex, "expected rendered ruleset to contain %q", allowSetRule)
	require.Less(t, portDenyIndex, allowSetIndex, "port-scoped deny must be evaluated before the plain allow set")
}

func TestRefreshActiveConnections_RenewsKnownActiveIP(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	require.NoError(t, m.AddResolvedIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute},
	}))

	require.NoError(t, m.tracker.refreshActiveConnections(context.Background(), []tcpConnection{
		{remote: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"},
		{remote: netip.MustParseAddr("2.2.2.2"), state: "ESTABLISHED"},
		{remote: netip.MustParseAddr("1.1.1.1"), state: "TIME_WAIT"},
	}, m))

	require.Len(t, scripts, 2)
	require.Equal(t, "add element inet opensandbox dyn_allow_v4 { 1.1.1.1 }\n"+
		"delete element inet opensandbox dyn_allow_v4 { 1.1.1.1 }\n"+
		"add element inet opensandbox dyn_allow_v4 { 1.1.1.1 timeout 360s }\n", scripts[1])
}

func TestRefreshActiveConnections_RenewsOnceAfterConnectionCloses(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	require.NoError(t, m.AddResolvedIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("2001:db8::1"), TTL: time.Minute},
	}))
	active := []tcpConnection{
		{remote: netip.MustParseAddr("2001:db8::1"), state: "ESTABLISHED"},
	}
	require.NoError(t, m.tracker.refreshActiveConnections(context.Background(), active, m))
	require.NoError(t, m.tracker.refreshActiveConnections(context.Background(), nil, m))
	require.NoError(t, m.tracker.refreshActiveConnections(context.Background(), nil, m))

	require.Len(t, scripts, 3)
	require.Equal(t, "add element inet opensandbox dyn_allow_v6 { 2001:db8::1 }\n"+
		"delete element inet opensandbox dyn_allow_v6 { 2001:db8::1 }\n"+
		"add element inet opensandbox dyn_allow_v6 { 2001:db8::1 timeout 360s }\n", scripts[1])
	require.Equal(t, scripts[1], scripts[2])
}

func TestRefreshActiveConnections_DoesNotExtendFailedRenewal(t *testing.T) {
	now := time.Unix(1_000, 0)
	manager := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	manager.tracker.now = func() time.Time { return now }
	address := netip.MustParseAddr("192.0.2.1")
	require.NoError(t, manager.AddResolvedIPs(context.Background(), []ResolvedIP{{Addr: address, TTL: time.Minute}}))
	expiresAt := manager.tracker.dynamicIPs[address]
	now = now.Add(30 * time.Second)
	manager.run = func(context.Context, string) ([]byte, error) { return nil, fmt.Errorf("nft failed") }
	require.Error(t, manager.tracker.refreshActiveConnections(context.Background(), []tcpConnection{{remote: address, state: "ESTABLISHED"}}, manager))
	require.Equal(t, expiresAt, manager.tracker.dynamicIPs[address])
	require.Empty(t, manager.tracker.previousActiveIPs)
}

func TestApplyStatic_ClearsTrackedDynamicIPs(t *testing.T) {
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	require.NoError(t, m.AddResolvedIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute},
	}))
	require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.NoError(t, m.tracker.refreshActiveConnections(context.Background(), []tcpConnection{
		{remote: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"},
	}, m))

	require.Len(t, scripts, 2)
}

func TestAddResolvedIPs_DoesNotTrackFailedInsert(t *testing.T) {
	m := NewManagerWithRunner(func(_ context.Context, _ string) ([]byte, error) {
		return nil, fmt.Errorf("nft failed")
	})
	require.Error(t, m.AddResolvedIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute},
	}))

	m.run = func(_ context.Context, _ string) ([]byte, error) {
		require.FailNow(t, "failed insert must not become refresh eligible")
		return nil, nil
	}
	require.NoError(t, m.tracker.refreshActiveConnections(context.Background(), []tcpConnection{
		{remote: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"},
	}, m))
}

func TestRefreshActiveConnections_ForgetsExpiredInactiveIP(t *testing.T) {
	now := time.Unix(1_000, 0)
	m := NewManagerWithRunner(func(_ context.Context, _ string) ([]byte, error) {
		return nil, nil
	})
	m.tracker.now = func() time.Time { return now }
	require.NoError(t, m.AddResolvedIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: 10 * time.Second},
	}))
	now = now.Add(71 * time.Second)
	require.NoError(t, m.tracker.refreshActiveConnections(context.Background(), nil, m))

	require.Empty(t, m.tracker.dynamicIPs)
}

func TestRefreshActiveConnections_RenewsExpiredActiveIP(t *testing.T) {
	now := time.Unix(1_000, 0)
	var scripts []string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	})
	m.tracker.now = func() time.Time { return now }
	require.NoError(t, m.AddResolvedIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: 10 * time.Second},
	}))
	now = now.Add(71 * time.Second)
	require.NoError(t, m.tracker.refreshActiveConnections(context.Background(), []tcpConnection{
		{remote: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"},
	}, m))

	require.Len(t, scripts, 2)
	require.Equal(t, now.Add(6*time.Minute), m.tracker.dynamicIPs[netip.MustParseAddr("1.1.1.1")])
}

func TestStartConnectionRefresh_StopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{}, 1)
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, _ string) ([]byte, error) {
		return nil, nil
	}, Options{ConnectionRefreshInterval: time.Millisecond})
	m.tracker.listConnections = func(context.Context) ([]tcpConnection, error) {
		select {
		case called <- struct{}{}:
		default:
		}
		return nil, nil
	}
	m.StartConnectionRefresh(ctx)
	select {
	case <-called:
	case <-time.After(time.Second):
		require.FailNow(t, "refresh worker did not run")
	}
	cancel()
	time.Sleep(10 * time.Millisecond)
	for len(called) > 0 {
		<-called
	}
	time.Sleep(10 * time.Millisecond)
	require.Empty(t, called)
}

func TestStartConnectionRefresh_PollErrorClearsPriorActivity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var scripts []string
	var polls int
	done := make(chan struct{})
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	}, Options{ConnectionRefreshInterval: time.Millisecond})
	m.tracker.listConnections = func(context.Context) ([]tcpConnection, error) {
		polls++
		switch polls {
		case 1:
			return []tcpConnection{{remote: netip.MustParseAddr("1.1.1.1"), state: "ESTABLISHED"}}, nil
		case 2:
			return nil, fmt.Errorf("proc unavailable")
		default:
			select {
			case <-done:
			default:
				close(done)
			}
			return nil, nil
		}
	}
	require.NoError(t, m.AddResolvedIPs(context.Background(), []ResolvedIP{
		{Addr: netip.MustParseAddr("1.1.1.1"), TTL: time.Minute},
	}))
	m.StartConnectionRefresh(ctx)
	select {
	case <-done:
	case <-time.After(time.Second):
		require.FailNow(t, "refresh worker did not complete poll sequence")
	}
	cancel()
	time.Sleep(10 * time.Millisecond)

	// Initial insert plus the active renewal. A stale final renewal must not be
	// emitted after the observation gap.
	require.Len(t, scripts, 2)
}

func TestNewManager_DefaultsConnectionRefreshInterval(t *testing.T) {
	m := NewManagerWithOptions(Options{})
	require.Equal(t, 30*time.Second, m.opts.ConnectionRefreshInterval)
}

func TestManagerSerializesConcurrentTrackerUpdates(t *testing.T) {
	m := NewManagerWithRunner(func(_ context.Context, _ string) ([]byte, error) {
		return nil, nil
	})
	addr := netip.MustParseAddr("1.1.1.1")
	var wg sync.WaitGroup
	errs := make(chan error, 60)
	for range 20 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			errs <- m.AddResolvedIPs(context.Background(), []ResolvedIP{{Addr: addr, TTL: time.Minute}})
		}()
		go func() {
			defer wg.Done()
			errs <- m.tracker.refreshActiveConnections(context.Background(), []tcpConnection{{remote: addr, state: "ESTABLISHED"}}, m)
		}()
		go func() {
			defer wg.Done()
			errs <- m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestApplyStatic_PortFloorRangesDenyBeforeAllows(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	// Platform port floor arrives as an always-deny range rule; a user
	// port-only allow must never open a floor port. The user policy is
	// parsed (normalizing target kinds), then the floor is prepended the
	// same way MergeAlwaysOverlay prepends always-deny rules.
	p, err := policy.ParsePolicy(`{"defaultAction":"allow","egress":[{"action":"allow","ports":[22]}]}`)
	require.NoError(t, err)
	p.Egress = append([]policy.EgressRule{
		policy.NewPortFloorDenyRule([]policy.PortRange{{Lo: 1, Hi: 79}, {Lo: 81, Hi: 442}, {Lo: 444, Hi: 65535}}),
	}, p.Egress...)
	require.NoError(t, m.ApplyStatic(context.Background(), p))

	floorRule := "add rule inet opensandbox egress tcp dport { 1-79, 81-442, 444-65535 } drop"
	userAllow := "add rule inet opensandbox egress tcp dport { 22 } accept"
	expectContains(t, rendered, floorRule)
	expectContains(t, rendered, userAllow)
	require.Less(t, strings.Index(rendered, floorRule), strings.Index(rendered, userAllow),
		"the platform floor must be evaluated before any user port allow")
}

// Issues #2423 and #3473: nat OUTPUT REDIRECTs (sidecar DNS/MITM/forwarder or
// a workload-installed transparent proxy) rewrite daddr to loopback while
// leaving oif on the original egress interface, so loopback accepts must
// precede the port floor drop, user port rules, and the final default-deny drop.
func TestApplyStatic_LoopbackRedirectExemptedBeforePortRules(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	// Default-deny policy allowing only 443, plus the port floor: neither
	// covers rewritten loopback listener ports (e.g. 18081 or 8922).
	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","ports":[443]}]}`)
	require.NoError(t, err)
	p = policy.MergeAlwaysOverlay(p, []policy.EgressRule{
		policy.NewPortFloorDenyRule([]policy.PortRange{{Lo: 1, Hi: 79}, {Lo: 81, Hi: 442}, {Lo: 444, Hi: 65535}}),
	}, nil)
	require.NoError(t, m.ApplyStatic(context.Background(), p))

	for _, exempt := range []string{
		"add rule inet opensandbox egress ip daddr 127.0.0.0/8 accept",
		"add rule inet opensandbox egress ip6 daddr ::1 accept",
	} {
		expectContains(t, rendered, exempt)
		for _, later := range []string{
			"add rule inet opensandbox egress tcp dport { 1-79, 81-442, 444-65535 } drop",
			"add rule inet opensandbox egress tcp dport { 443 } accept",
			"add rule inet opensandbox egress drop",
		} {
			idx := strings.Index(rendered, later)
			require.NotEqual(t, -1, idx, "expected rendered ruleset to contain %q", later)
			require.Less(t, strings.Index(rendered, exempt), idx,
				"loopback exemption %q must precede %q", exempt, later)
		}
	}
}

func TestIsMissingTableErrorMatchesOnlyThatTablesDelete(t *testing.T) {
	missing := func(line string) error {
		return errors.New("nft apply failed: exit status 1 (output: Error: Could not process rule: No such file or directory\n" + line + ")")
	}
	require.True(t, IsMissingTableError(missing("delete table inet other"), "other"))
	require.True(t, IsMissingTableError(missing("delete table inet Other"), "Other"), "the message is compared case-insensitively")
	require.False(t, IsMissingTableError(missing("delete table inet other"), tableName), "another table's delete")
	require.False(t, IsMissingTableError(missing("add rule inet other forward jump gone"), "other"), "a different missing object")
	require.False(t, IsMissingTableError(errors.New("delete table inet other: permission denied"), "other"), "a different failure")
	require.False(t, IsMissingTableError(nil, "other"))
	require.False(t, IsMissingTableError(missing("delete table inet other-longer"), "other"), "a table whose name only starts with it")
}

func TestRemoveDeleteTableLineDropsOnlyThatTablesDelete(t *testing.T) {
	script := "delete table inet other\ndelete table inet other-longer\ndelete table inet keep\n\nadd table inet other\n"

	require.Equal(t, "delete table inet other-longer\ndelete table inet keep\nadd table inet other", RemoveDeleteTableLine(script, "other"))
}
