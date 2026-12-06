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
	"go.uber.org/zap/zapcore"
)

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
	policyWithDNS := merged.WithExtraAllowIPs([]netip.Addr{netip.MustParseAddr("127.0.0.1")})

	require.NoError(t, m.ApplyStatic(context.Background(), policyWithDNS))

	denyRule := "add rule inet opensandbox egress ip daddr @deny_v4 drop"
	denyRuleIndex := strings.Index(rendered, denyRule)
	require.NotEqual(t, -1, denyRuleIndex, "expected rendered ruleset to contain %q", denyRule)
	for _, dnsRule := range []string{
		"add rule inet opensandbox egress icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert, nd-router-solicit } accept",
		"add rule inet opensandbox egress ip daddr 127.0.0.1 udp dport 15353 accept",
		"add rule inet opensandbox egress ip daddr 127.0.0.1 tcp dport 15353 accept",
		"add rule inet opensandbox egress ip6 daddr ::1 accept",
	} {
		dnsRuleIndex := strings.Index(rendered, dnsRule)
		require.NotEqual(t, -1, dnsRuleIndex, "expected rendered ruleset to contain %q", dnsRule)
		require.Less(t, dnsRuleIndex, denyRuleIndex, "expected %q before %q", dnsRule, denyRule)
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
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zapcore.EncoderConfig{MessageKey: "msg"}), zapcore.AddSync(w), zapcore.WarnLevel)
	l, err := slogger.NewWithExtraCores(slogger.Config{Level: "info", OutputPaths: []string{"stdout"}}, core)
	require.NoError(t, err)
	previous := log.Logger
	log.Logger = l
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
		ips = append(ips, ResolvedIP{Addr: netip.AddrFrom4([4]byte{198, 51, 100, byte(index)}), TTL: time.Minute})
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
		previous[i] = ResolvedIP{Addr: netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)}), TTL: time.Minute}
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
	now = now.Add(ClampTTL(ips[0].TTL) - 30*time.Second)
	manager.refreshDomains(ctx, func(context.Context, string) ([]ResolvedIP, error) {
		lookups++
		return nil, fmt.Errorf("upstream unavailable")
	})
	require.Equal(t, 3, lookups)
	entry = manager.domains["example.com"]
	require.Equal(t, 1, entry.failures)
	require.Equal(t, now.Add(25*time.Second), entry.retryAt, "retry must stay possible before the lease lapses")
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

// Issue #2423: the MITM REDIRECT rewrites the intercepted dport to the
// listener port before this chain runs, so the exemption must precede the
// floor drop, user port rules, and the final default-deny drop.
func TestApplyStatic_MitmRedirectExemptedBeforePortRules(t *testing.T) {
	var rendered string
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	}, Options{MitmRedirectPort: 18081})
	// Default-deny policy allowing only 443, plus the port floor: neither
	// covers the rewritten dport 18081.
	p, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","ports":[443]}]}`)
	require.NoError(t, err)
	p = policy.MergeAlwaysOverlay(p, []policy.EgressRule{
		policy.NewPortFloorDenyRule([]policy.PortRange{{Lo: 1, Hi: 79}, {Lo: 81, Hi: 442}, {Lo: 444, Hi: 65535}}),
	}, nil)
	require.NoError(t, m.ApplyStatic(context.Background(), p))

	exempt := "add rule inet opensandbox egress ip daddr 127.0.0.1 tcp dport 18081 accept"
	expectContains(t, rendered, exempt)
	for _, later := range []string{
		"add rule inet opensandbox egress tcp dport { 1-79, 81-442, 444-65535 } drop",
		"add rule inet opensandbox egress tcp dport { 443 } accept",
		"add rule inet opensandbox egress drop",
	} {
		idx := strings.Index(rendered, later)
		require.NotEqual(t, -1, idx, "expected rendered ruleset to contain %q", later)
		require.Less(t, strings.Index(rendered, exempt), idx,
			"the mitm redirect exemption must precede %q", later)
	}
}

// Mesh compat: the mesh's outbound REDIRECT rewrites ALL captured outbound
// TCP — workload dials included, not just mitmproxy's upstream legs — to
// 127.0.0.1:15001 before this filter chain runs, so under dns+nft default-deny
// the accept must cover every UID and must be present whether or not
// transparent MITM is enabled. Deliberate semantic: destination authority for
// TCP the sidecar does not itself intercept rests with the mesh
// (REGISTRY_ONLY/ServiceEntries); see the Options field comment.
func TestApplyStatic_MeshOutboundAcceptAllUIDs(t *testing.T) {
	for name, opts := range map[string]Options{
		"with transparent MITM":    {MitmRedirectPort: 18081, MeshOutboundPort: 15001},
		"without transparent MITM": {MeshOutboundPort: 15001},
	} {
		t.Run(name, func(t *testing.T) {
			var rendered string
			m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
				rendered = script
				return nil, nil
			}, opts)
			require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))

			accept := "add rule inet opensandbox egress ip daddr 127.0.0.1 tcp dport 15001 accept"
			expectContains(t, rendered, accept)
			for _, line := range strings.Split(rendered, "\n") {
				if strings.Contains(line, "dport 15001") {
					require.NotContains(t, line, "skuid",
						"the mesh outbound accept must cover all UIDs — the mesh, not a UID scope, is the destination authority")
				}
			}
			finalDrop := "add rule inet opensandbox egress drop"
			require.Less(t, strings.Index(rendered, accept), strings.Index(rendered, finalDrop),
				"the mesh outbound accept must precede the default-deny drop")
		})
	}
}

// Mesh compat: Istio excludes the mesh proxy's own UID from its outbound
// capture, so the proxy's sockets — pilot-agent/Envoy xDS and CA dials and
// Envoy's re-originated upstream legs — keep their real destinations and never
// match the 127.0.0.1:15001 accept; under default-deny they would be dropped.
// The chain must accept all sockets owned by that UID (delegation semantic:
// the mesh is the destination authority, and the UID is protected by the
// server-side runAsUser rejection).
func TestApplyStatic_MeshProxyUIDAcceptedUnderMeshCompat(t *testing.T) {
	var rendered string
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	}, Options{MeshOutboundPort: 15001, MeshProxyUID: 1337})
	require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))

	accept := "add rule inet opensandbox egress meta skuid 1337 accept"
	expectContains(t, rendered, accept)
	finalDrop := "add rule inet opensandbox egress drop"
	require.Less(t, strings.Index(rendered, accept), strings.Index(rendered, finalDrop),
		"the mesh proxy UID accept must precede the default-deny drop")
}

func TestApplyStatic_MeshProxyUIDZeroStillAccepted(t *testing.T) {
	var rendered string
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	}, Options{MeshOutboundPort: 15001, MeshProxyUID: 0})
	require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))

	expectContains(t, rendered, "add rule inet opensandbox egress meta skuid 0 accept")
}

func TestApplyStatic_NoMeshProxyUIDAcceptWithoutMeshCompat(t *testing.T) {
	var rendered string
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	}, Options{MeshProxyUID: 1337}) // no MeshOutboundPort: mesh compat off
	require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.NotContains(t, rendered, "meta skuid",
		"no mesh proxy UID accept without mesh compat")
}

func TestApplyStatic_NoMeshOutboundAcceptWithoutMeshCompat(t *testing.T) {
	var rendered string
	m := NewManagerWithRunnerAndOptions(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	}, Options{MitmRedirectPort: 18081})
	require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.NotContains(t, rendered, "dport 15001", "no mesh outbound accept without mesh compat")
}

func TestApplyStatic_NoMitmRedirectExemptionWhenDisabled(t *testing.T) {
	var rendered string
	m := NewManagerWithRunner(func(_ context.Context, script string) ([]byte, error) {
		rendered = script
		return nil, nil
	})
	require.NoError(t, m.ApplyStatic(context.Background(), policy.DefaultDenyPolicy()))
	require.NotContains(t, rendered, "dport 18081", "no exemption without transparent MITM")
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

func TestDomainLeaseActive_BindsToGrantedLeasesOnly(t *testing.T) {
	m := NewManagerWithRunner(func(context.Context, string) ([]byte, error) { return nil, nil })
	allowed, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, m.ApplyStatic(ctx, allowed))
	now := time.Unix(1_000, 0)
	m.tracker.now = func() time.Time { return now }

	granted := ResolvedIP{Addr: netip.MustParseAddr("192.0.2.1"), TTL: time.Minute}
	require.NoError(t, m.AddResolvedDomain(ctx, "API.example.com.", []ResolvedIP{granted}))

	require.True(t, m.DomainLeaseActive("api.example.com", granted.Addr))
	require.True(t, m.DomainLeaseActive("API.example.com.", granted.Addr), "domain lookup is case/root-dot insensitive")
	require.True(t, m.DomainLeaseActive("api.example.com", netip.MustParseAddr("::ffff:192.0.2.1")), "mapped addresses are unmapped")
	require.False(t, m.DomainLeaseActive("api.example.com", netip.MustParseAddr("192.0.2.9")), "an address the DNS proxy never answered holds no lease")
	require.False(t, m.DomainLeaseActive("other.example.com", granted.Addr), "the lease belongs to the resolved name")
	require.False(t, m.DomainLeaseActive("", granted.Addr))
	require.False(t, m.DomainLeaseActive("api.example.com", netip.Addr{}))

	// An expired lease (no TCP-activity grace) no longer binds.
	now = now.Add(ClampTTL(granted.TTL) + time.Second)
	require.False(t, m.DomainLeaseActive("api.example.com", granted.Addr))
}
