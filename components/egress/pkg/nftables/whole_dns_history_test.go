// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const staticHistoryHosts = 8192

func staticHistoryAddress(i int) netip.Addr {
	return netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)})
}

// Seed raw confirmed state, not the planner that is under test.
func staticHistory(hosts int, keep wholeDNSEstablishedKeep) EstablishedDrops {
	keeps := make(map[netip.Addr]wholeDNSEstablishedKeep, hosts)
	for i := range hosts {
		keeps[staticHistoryAddress(i)] = keep
	}
	return EstablishedDrops{CatchAll: true, guardWholeDNS: true, wholeDNSKeeps: keeps}
}

type staticHistoryWriter struct {
	writes int
	last   string
	err    error
}

func (w *staticHistoryWriter) run(_ context.Context, script string) ([]byte, error) {
	w.writes++
	w.last = script
	return nil, w.err
}

func staticHistoryManager(now *time.Time, opts Options) (*Manager, *staticHistoryWriter) {
	w := new(staticHistoryWriter)
	m := NewManagerWithRunnerAndOptions(w.run, opts)
	m.tracker.now = func() time.Time { return *now }
	m.now = m.tracker.now
	return m, w
}

func TestWholeDNSHistoryRebuildCountsFinalCoalescedProjection(t *testing.T) {
	for _, splitAtLowerAddress := range []bool{true, false} {
		t.Run(fmt.Sprintf("split-at-lower-address=%v", splitAtLowerAddress), func(t *testing.T) {
			ctx := t.Context()
			w := new(staticHistoryWriter)
			m := NewManagerWithRunnerAndOptions(w.run, Options{})
			p := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
			require.NoError(t, m.ApplyStatic(ctx, p))
			split, merge := staticHistoryAddress(0), staticHistoryAddress(staticHistoryHosts-1)
			if !splitAtLowerAddress {
				split, merge = merge, split
			}
			prior, splitting := alternatingTCPSpans(1, 256), alternatingTCPSpans(3, 256)
			splitting[0].Lo = 1
			d := staticHistory(staticHistoryHosts, wholeDNSEstablishedKeep{ports: prior})
			d.wholeDNSKeeps[split] = wholeDNSEstablishedKeep{ports: splitting}
			m.setLastDropsLocked(d, m.now())
			next := mustPolicy(t, fmt.Sprintf(`{"egress":[{"action":"allow","target":"a.example"},{"action":"allow","target":%q,"ports":[2]}]}`, split.String()))
			before := w.writes
			err := m.ApplyStatic(ctx, next)
			require.ErrorIs(t, err, errWholeDNSHistoryEntries)
			require.ErrorContains(t, err, "limit 2097152")
			require.Equal(t, ApplyUnchanged, ApplyEffectOf(err))
			require.Equal(t, before, w.writes)
			require.Same(t, p, m.domainPolicy)
			require.True(t, m.lastDrops.MatchesFlow(merge, 2))

			// Projection splits 1–3 at one host, but the live grant at the
			// other coalesces 256 intervals. Only the final result fits.
			require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: merge}}))
			m.setLastDropsLocked(d, m.now())
			before = w.writes
			require.NoError(t, m.ApplyStatic(ctx, next))
			require.Equal(t, before+1, w.writes)
			require.Len(t, m.lastDrops.wholeDNSKeeps[split].ports, 257)
			require.Equal(t, wholeDNSEstablishedKeep{ports: allTCP, other: true}, m.lastDrops.wholeDNSKeeps[merge])
			require.Len(t, d.wholeDNSKeeps[split].ports, 256)
		})
	}
}

func TestWholeDNSHistoryRebuildReleasesOnlyRetiredHosts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		effect  ApplyEffect
		overlap bool
	}{
		{"8192 expired records", ApplyUnchanged, false},
		{"8191 retired and one still live", ApplyUnknown, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Unix(1000, 0)
			m, w := staticHistoryManager(&now, Options{})
			old := mustPolicy(t, `{"egress":[{"action":"allow","target":"overlap.example"},{"action":"allow","target":"fresh.example"}]}`)
			next := mustPolicy(t, `{"egress":[{"action":"allow","target":"198.18.0.0/19"},{"action":"allow","target":"overlap.example"},{"action":"allow","target":"fresh.example"},{"action":"deny","target":"198.19.0.1","ports":[443]}]}`)
			require.NoError(t, m.ApplyStatic(ctx, old))
			ack := staticHistory(staticHistoryHosts, wholeDNSEstablishedKeep{ports: allTCP, other: true})
			kept, fresh := staticHistoryAddress(0), netip.MustParseAddr("198.19.0.2")
			if tc.overlap {
				kept = netip.MustParseAddr("198.19.0.1")
				ack.wholeDNSKeeps[kept] = ack.wholeDNSKeeps[staticHistoryAddress(0)]
				delete(ack.wholeDNSKeeps, staticHistoryAddress(0))
			}
			require.NoError(t, m.AddResolvedDomain(ctx, "overlap.example", []ResolvedIP{{Addr: kept}}))
			if !tc.overlap {
				now = now.Add(ClampTTL(0) + time.Second)
			}
			require.NoError(t, m.AddResolvedDomain(ctx, "fresh.example", []ResolvedIP{{Addr: fresh}}))
			m.setLastDropsLocked(ack, now)
			failure := errors.New("replacement not acknowledged")
			w.err = &ApplyError{Effect: tc.effect, Err: failure}
			before := w.writes
			require.ErrorIs(t, m.ApplyStatic(ctx, next), failure)
			require.Equal(t, before+1, w.writes)
			require.Same(t, old, m.domainPolicy)
			require.Len(t, m.lastDrops.wholeDNSKeeps, staticHistoryHosts)
			require.True(t, m.lastDrops.MatchesFlow(fresh, 443))
			if tc.effect == ApplyUnknown {
				require.ErrorIs(t, m.AddResolvedDomain(ctx, "fresh.example", []ResolvedIP{{Addr: fresh}}), errStaticStateUncertain)
			}
			w.err = nil
			before = w.writes
			err := m.ApplyStatic(ctx, old)
			require.ErrorIs(t, err, errWholeDNSHistoryHosts, "failed replacement did not free acknowledged capacity")
			require.ErrorContains(t, err, "limit 8192")
			require.Equal(t, before, w.writes)

			deadline := m.tracker.dynamicIPs[fresh]
			now = now.Add(10 * time.Second)
			require.NoError(t, m.ApplyStatic(ctx, next))
			require.Len(t, ack.wholeDNSKeeps, staticHistoryHosts, "projection does not change borrowed state")
			require.Equal(t, deadline, m.tracker.dynamicIPs[fresh], "capture cannot renew the DNS timer")
			require.False(t, m.lastDrops.MatchesFlow(fresh, 443))
			if tc.overlap {
				require.Len(t, m.lastDrops.wholeDNSKeeps, 2)
				require.False(t, m.lastDrops.MatchesFlow(kept, 443), "fresh denial does not erase confirmed history")
			} else {
				require.Len(t, m.lastDrops.wholeDNSKeeps, 1)
				require.NotContains(t, m.tracker.dynamicIPs, kept)
			}
			keeps := m.lastDrops.wholeDNSKeeps
			require.NoError(t, m.ApplyStatic(ctx, next))
			require.Equal(t, keeps, m.lastDrops.wholeDNSKeeps)
		})
	}
}

func TestStaticHistoryQuotaReplansWhenLiveAdmissionExpires(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove_source=%v", removed), func(t *testing.T) {
			ctx := t.Context()
			now := time.Unix(1000, 0)
			m, w := staticHistoryManager(&now, Options{})
			p := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
			next := p
			if removed {
				next = mustPolicy(t, `{"defaultAction":"deny"}`)
			}
			addr := netip.MustParseAddr("192.0.2.51")
			require.NoError(t, m.ApplyStatic(ctx, p))
			require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}))
			now = now.Add(ClampTTL(0) - time.Second)
			m.setLastDropsLocked(staticHistory(staticHistoryHosts, wholeDNSEstablishedKeep{ports: allTCP, other: true}), now)
			before := w.writes
			samples := 0
			m.tracker.now = func() time.Time {
				samples++
				if samples == 1 {
					return now
				}
				return now.Add(time.Second)
			}
			require.NoError(t, m.ApplyStatic(ctx, next))
			require.Equal(t, before+1, w.writes, "the stale over-quota plan never reaches nft")
			require.Len(t, m.lastDrops.wholeDNSKeeps, staticHistoryHosts)
			require.NotContains(t, m.tracker.dynamicIPs, addr)
			require.True(t, m.lastDrops.MatchesFlow(addr, 443))
		})
	}
}

func TestStaticHistoryQuotaRetryAfterCarryExpiry(t *testing.T) {
	for _, duringPreparation := range []bool{false, true} {
		t.Run(fmt.Sprintf("expiry_during_preparation=%v", duringPreparation), func(t *testing.T) {
			ctx := t.Context()
			upstream := netip.MustParseAddr("203.0.113.9")
			now := time.Unix(1000, 0)
			m, w := staticHistoryManager(&now, Options{
				UpstreamProxy: &UpstreamProxyEndpoint{Port: 3128, Mark: 42, IPs: []netip.Addr{upstream}},
			})
			p := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"allow","target":"b.example"}]}`)
			require.NoError(t, m.ApplyStatic(ctx, p))
			live, expired := netip.MustParseAddr("192.0.2.51"), netip.MustParseAddr("192.0.2.52")
			now = now.Add(-ClampTTL(0))
			require.NoError(t, m.AddResolvedDomain(ctx, "b.example", []ResolvedIP{{Addr: expired}}))
			now = now.Add(ClampTTL(0))
			committed := now
			now = now.Add(establishedCarryTTL() - time.Second)
			require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: live}}))
			timedUpstream := netip.MustParseAddr("203.0.113.10")
			require.NoError(t, m.AddUpstreamProxyIPs(ctx, []ResolvedIP{{Addr: timedUpstream}}))
			m.setLastDropsLocked(staticHistory(staticHistoryHosts, wholeDNSEstablishedKeep{ports: allTCP, other: true}), committed)
			deadline := m.tracker.dynamicIPs[live]
			before := w.writes
			require.ErrorIs(t, m.ApplyStatic(ctx, p), errWholeDNSHistoryHosts)
			require.Equal(t, before, w.writes)
			require.Equal(t, deadline, m.tracker.dynamicIPs[live])
			require.Len(t, m.lastDrops.wholeDNSKeeps, staticHistoryHosts)

			if duringPreparation {
				samples := 0
				m.tracker.now = func() time.Time {
					samples++
					if samples == 2 {
						now = now.Add(2 * time.Second)
					}
					return now
				}
			} else {
				now = now.Add(2 * time.Second)
			}
			require.NoError(t, m.ApplyStatic(ctx, p))
			require.Equal(t, before+1, w.writes, "retry is one ordinary replacement")
			require.True(t, m.lastDrops.Empty())
			require.Equal(t, deadline, m.tracker.dynamicIPs[live])
			require.NotContains(t, m.tracker.dynamicIPs, expired)
			require.Regexp(t, fmt.Sprintf(`192[.]0[.]2[.]51 timeout +%ds`, (ClampTTL(0)-2*time.Second)/time.Second), w.last)
			require.NotContains(t, w.last, expired.String())
			require.NotContains(t, w.last, timedUpstream.String(), "ordinary replacement must not replay endpoint observations")
			require.Contains(t, w.last, upstream.String(), "permanent upstream configuration survives replacement")
		})
	}
}

func TestWholeDNSHistoryProjectsRemainingPortsAndFamilies(t *testing.T) {
	ctx := t.Context()
	m := NewManagerWithRunnerAndOptions(new(staticHistoryWriter).run, Options{})
	require.NoError(t, m.ApplyStatic(ctx, mustPolicy(t, `{"defaultAction":"deny"}`)))
	v4, v6 := netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("2001:db8::2")
	history := map[netip.Addr]wholeDNSEstablishedKeep{
		v4: {ports: tcpSpans{{Lo: 20, Hi: 50}}, other: true},
		v6: {ports: tcpSpans{{Lo: 1, Hi: 80}}, other: true},
	}
	m.setLastDropsLocked(EstablishedDrops{
		guardWholeDNS: true,
		wholeDNSKeeps: history,
		Prefixes:      []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
		PortDrops:     []EstablishedPortDrop{{Prefix: netip.MustParsePrefix("::/0"), Ranges: tcpSpans{{Lo: 10, Hi: 60}}}},
	}, m.now())
	p := mustPolicy(t, `{"egress":[{"action":"allow","ports":[30]},{"action":"allow","target":"0.0.0.0/0","ports":[40]},{"action":"deny","target":"2001:db8::2","ports":[55]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	require.Equal(t, map[netip.Addr]wholeDNSEstablishedKeep{
		v4: {ports: tcpSpans{{Lo: 20, Hi: 29}, {Lo: 31, Hi: 39}, {Lo: 41, Hi: 50}}, other: true},
		v6: {ports: tcpSpans{{Lo: 10, Hi: 29}, {Lo: 31, Hi: 60}}},
	}, m.lastDrops.wholeDNSKeeps)
	require.Equal(t, wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 1, Hi: 80}}, other: true}, history[v6])
}

func TestOrdinaryReloadToDefaultAllowKeepsOnlyEligibleDNSPorts(t *testing.T) {
	for _, denyDomain := range []bool{false, true} {
		t.Run(fmt.Sprintf("deny_domain=%v", denyDomain), func(t *testing.T) {
			ctx := t.Context()
			m, scripts := recordingManager()
			original := mustPolicy(t, `{"egress":[{"action":"allow","target":"2001:db8::/64","ports":[8443]}]}`)
			restricted := mustPolicy(t, `{"egress":[{"action":"allow","target":"view.example"},{"action":"deny","ports":[8443]}]}`)
			rules := `{"action":"deny","target":"2001:db8::b","ports":[8443]}`
			if denyDomain {
				rules += `,{"action":"deny","target":"view.example"}`
			}
			open := mustPolicy(t, `{"defaultAction":"allow","egress":[`+rules+`]}`)
			x, y := netip.MustParseAddr("2001:db8::a"), netip.MustParseAddr("2001:db8::b")
			require.NoError(t, m.ApplyStatic(ctx, original))
			withdrawToDefaultDeny(t, ctx, m, original)
			require.NoError(t, m.ApplyStatic(ctx, restricted))
			require.NoError(t, m.AddResolvedDomain(ctx, "view.example", []ResolvedIP{{Addr: x}, {Addr: y}}))

			for range 2 {
				require.NoError(t, m.ApplyStatic(ctx, open))
				require.NotContains(t, (*scripts)[len(*scripts)-1], "add element inet opensandbox dyn_allow_v6")
				require.False(t, m.lastDrops.MatchesFlow(x, 8443), "the replacement permits direct traffic to this address")
				require.True(t, m.lastDrops.MatchesFlow(y, 8443), "the sibling is still denied")
			}
			if denyDomain {
				writes := len(*scripts)
				require.ErrorContains(t, m.AddResolvedDomain(ctx, "view.example", []ResolvedIP{{Addr: x}}), "no longer allowed")
				require.Len(t, *scripts, writes, "the denied domain cannot install a new DNS grant")
			}
		})
	}
}

func TestWholeDNSHistoryAdmissionAcrossDisjointLateWindows(t *testing.T) {
	ctx := t.Context()
	m := NewManagerWithRunnerAndOptions(new(staticHistoryWriter).run, Options{})
	addr := netip.MustParseAddr("198.18.0.2")
	old := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[102,105,126,129]}]}`)
	next := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[103,105,126,128]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, old))
	m.setLastDropsLocked(EstablishedDrops{
		guardWholeDNS: true,
		PortDrops:     []EstablishedPortDrop{{Addr: addr, Ranges: tcpSpans{{Lo: 100, Hi: 110}, {Lo: 120, Hi: 130}}}},
		KeepPorts:     []EstablishedPortDrop{{Addr: addr, Ranges: tcpSpans{{Lo: 109, Hi: 123}}}},
	}, m.now())
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}))
	require.NoError(t, m.ApplyStatic(ctx, old))
	prior := m.lastDrops.wholeDNSKeeps[addr]
	require.Equal(t, tcpSpans{{Lo: 100, Hi: 101}, {Lo: 103, Hi: 104}, {Lo: 106, Hi: 108}, {Lo: 124, Hi: 125}, {Lo: 127, Hi: 128}, {Lo: 130, Hi: 130}}, prior.ports)
	require.NoError(t, m.ApplyStatic(ctx, next))
	require.Equal(t, tcpSpans{{Lo: 100, Hi: 104}, {Lo: 106, Hi: 108}, {Lo: 124, Hi: 125}, {Lo: 127, Hi: 130}}, m.lastDrops.wholeDNSKeeps[addr].ports)
	require.True(t, m.lastDrops.MatchesFlow(addr, 105), "denied in both views")
	require.False(t, m.lastDrops.MatchesFlow(addr, 121), "durable keep straddles both windows")
	require.False(t, prior.ports.contains(102))
}

func TestWholeDNSHistoryReloadPreservesAdmissionWitnessDeadline(t *testing.T) {
	for _, distinct := range []bool{false, true} {
		for _, source := range []string{"both", "previous only", "different masks", "old port cut", "old address cut"} {
			if source == "different masks" && !distinct {
				continue
			}
			t.Run(fmt.Sprintf("distinct=%v/%s", distinct, source), func(t *testing.T) {
				ctx := t.Context()
				now := time.Unix(1000, 0)
				m, _ := staticHistoryManager(&now, Options{})
				const raw = `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[444,8443]}]}`
				p := mustPolicy(t, raw)
				next := p
				if source == "different masks" {
					p = mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[444,446]}]}`)
					next = mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[442,444]}]}`)
				} else if distinct {
					next = mustPolicy(t, raw)
				}
				require.NoError(t, m.ApplyStatic(ctx, p))
				addr := netip.MustParseAddr("198.18.0.2")
				require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}))
				earlier := m.tracker.dynamicIPs[addr]
				later := earlier.Add(time.Minute)
				late := EstablishedPortDrop{Addr: addr, Ranges: tcpSpans{{Lo: 442, Hi: 446}}}
				drops := EstablishedDrops{guardWholeDNS: true, PortDrops: []EstablishedPortDrop{late}}
				installed, want := drops, earlier
				switch source {
				case "old port cut":
					installed.DenyPortDrops = []EstablishedPortDrop{late}
					want = later
				case "old address cut":
					installed.DenyAddrs = []netip.Addr{addr}
					want = later
				}
				m.setLastDropsLocked(installed, m.now())
				plan := staticApplyPlan{
					drops: drops,
					domains: map[string]*resolvedDomain{
						"a.example": {addresses: map[netip.Addr]domainLease{addr: {dnsUntil: later}}},
					},
					leases: map[netip.Addr]time.Time{addr: later},
				}
				if source == "previous only" {
					plan.domains, plan.leases = nil, nil
				}
				require.NoError(t, m.keepOrdinaryWholeDNSLocked(&plan, next, now))
				require.Equal(t, want, plan.nextExpiry)
				require.Equal(t, wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 442, Hi: 443}, {Lo: 445, Hi: 446}}}, plan.drops.wholeDNSKeeps[addr])
				require.True(t, plan.drops.MatchesFlow(addr, 444), "a deny shared by both views survives the union")
				require.False(t, plan.drops.MatchesFlow(addr, 443))
				require.True(t, m.lastDrops.MatchesFlow(addr, 443), "planning does not publish the exception")
			})
		}
	}
}

func TestWholeDNSHistoryDenseOppositeDeniesAllocateForTheFinalMask(t *testing.T) {
	ctx := t.Context()
	densePolicy := func(parity int) string {
		rules := []map[string]any{{"action": "allow", "target": "*.example"}}
		for block := range 2 {
			ports := make([]int, 256)
			for i := range ports {
				ports[i] = 2*(block*len(ports)+i) + 1 + parity
			}
			rules = append(rules, map[string]any{"action": "deny", "ports": ports})
		}
		raw, err := json.Marshal(map[string]any{"egress": rules})
		require.NoError(t, err)
		return string(raw)
	}
	wide := mustPolicy(t, `{"defaultAction":"allow"}`)
	old, next := mustPolicy(t, densePolicy(0)), mustPolicy(t, densePolicy(1))
	owners := []string{"early.example", "late.example"}
	measure := func(hosts int) uint64 {
		t.Helper()
		start := time.Unix(1000, 0)
		now := start
		m, w := staticHistoryManager(&now, Options{})
		require.NoError(t, m.ApplyStatic(ctx, wide))
		withdrawToDefaultDeny(t, ctx, m, wide)
		require.NoError(t, m.ApplyStatic(ctx, old))
		for i, owner := range owners {
			first := i * maxDomainAddresses
			if first >= hosts {
				break
			}
			answer := make([]ResolvedIP, min(hosts-first, maxDomainAddresses))
			for j := range answer {
				answer[j] = ResolvedIP{Addr: staticHistoryAddress(first + j), TTL: time.Duration(i) * time.Minute}
			}
			require.NoError(t, m.AddResolvedDomain(ctx, owner, answer))
		}
		now = now.Add(3 * time.Second)
		writes := w.writes
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		err := m.ApplyStatic(ctx, next)
		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		require.Equal(t, writes+1, w.writes)
		require.Len(t, m.lastDrops.wholeDNSKeeps, hosts)
		for i := range hosts {
			addr, slot := staticHistoryAddress(i), i/maxDomainAddresses
			deadline := start.Add(ClampTTL(time.Duration(slot) * time.Minute))
			require.Equal(t, wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 1, Hi: 65535}}, other: true}, m.lastDrops.wholeDNSKeeps[addr])
			require.Equal(t, deadline, m.tracker.dynamicIPs[addr])
			require.Equal(t, deadline, m.domains[owners[slot]].addresses[addr].deadline())
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	one, many := measure(1), measure(128)
	// Allow for the extra owner state and emitted keys, not hundreds of
	// temporary intervals for each host. Even one dense half per host would
	// consume this headroom (128 hosts × 512 spans × 16 bytes, before growth).
	require.LessOrEqual(t, many, one+1<<20, "allocation should scale with shared input and final TCP intervals")
}

func TestWholeDNSHistoryChangedDenyCoalescesWithConfirmedHistory(t *testing.T) {
	ctx := t.Context()
	m := NewManagerWithRunnerAndOptions(new(staticHistoryWriter).run, Options{})
	wide := mustPolicy(t, `{"defaultAction":"allow"}`)
	old := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[2,4]}]}`)
	next := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"},{"action":"deny","ports":[4,65000]}]}`)
	require.NoError(t, m.ApplyStatic(ctx, wide))
	withdrawToDefaultDeny(t, ctx, m, wide)
	require.NoError(t, m.ApplyStatic(ctx, old))
	addr := netip.MustParseAddr("198.18.0.2")
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}))
	require.NoError(t, m.ApplyStatic(ctx, old)) // Capture in a confirmed ordinary replacement.
	prior := m.lastDrops.wholeDNSKeeps[addr]
	require.Equal(t, wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 1, Hi: 1}, {Lo: 3, Hi: 3}, {Lo: 5, Hi: 65535}}, other: true}, prior)
	deadline := m.tracker.dynamicIPs[addr]

	require.NoError(t, m.ApplyStatic(ctx, next))
	require.Equal(t, deadline, m.tracker.dynamicIPs[addr])
	require.Equal(t, wholeDNSEstablishedKeep{ports: tcpSpans{{Lo: 1, Hi: 3}, {Lo: 5, Hi: 65535}}, other: true}, m.lastDrops.wholeDNSKeeps[addr])
	require.False(t, prior.ports.contains(2), "confirmed history was not mutated")
	require.True(t, m.lastDrops.MatchesFlow(addr, 4))
	require.False(t, m.lastDrops.MatchesFlow(addr, 65000), "newly denied port retains confirmed history")
}

func TestWholeDNSHistoryUsesOnlyConfirmedLiveGrants(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1000, 0)
	m, w := staticHistoryManager(&now, Options{})
	old := mustPolicy(t, `{"egress":[{"action":"allow","target":"*.example"},{"action":"deny","target":"::ffff:198.18.0.2","ports":[8443]},{"action":"deny","target":"2001:db8::2%origin0","ports":[8443]},{"action":"deny","ports":[9443]}]}`)
	closed := mustPolicy(t, `{"defaultAction":"deny"}`)
	require.NoError(t, m.ApplyStatic(ctx, old))
	expired, pending := netip.MustParseAddr("198.18.0.3"), netip.MustParseAddr("198.18.0.4")
	grant := func(name string, addr netip.Addr) error {
		return m.AddResolvedDomain(ctx, name+".example", []ResolvedIP{{Addr: addr}})
	}
	require.NoError(t, grant("expired", expired))
	now = now.Add(ClampTTL(0))
	v4, v6 := netip.MustParseAddr("::ffff:198.18.0.2"), netip.MustParseAddr("2001:db8::2")
	require.NoError(t, grant("v4", v4))
	require.NoError(t, grant("v6", v6))
	fail := errors.New("DNS grant not acknowledged")
	w.err = &ApplyError{Effect: ApplyUnknown, Err: fail}
	require.ErrorIs(t, grant("pending", pending), fail)
	w.err = nil
	m.setLastDropsLocked(EstablishedDrops{CatchAll: true, guardWholeDNS: true}, now)
	require.NoError(t, m.ApplyStatic(ctx, closed))
	for _, addr := range []netip.Addr{v4, v6} {
		require.False(t, m.lastDrops.MatchesFlow(addr, 8443), "mapped or zoned literal must not deny a different packet identity: %s", addr)
		require.True(t, m.lastDrops.MatchesFlow(addr, 9443), "targetless deny still applies")
		require.False(t, m.lastDrops.MatchesFlow(addr, 0), "whole admission includes the TCP-zero companion")
	}
	for _, addr := range []netip.Addr{expired, pending} {
		require.True(t, m.lastDrops.MatchesFlow(addr, 8443), "no confirmed live admission: %s", addr)
		require.True(t, m.lastDrops.MatchesFlow(addr, 0))
	}
}

func TestWholeDNSHistoryCompactsCoalescedManagerWrites(t *testing.T) {
	ctx := t.Context()
	w := new(staticHistoryWriter)
	m := NewManagerWithRunnerAndOptions(w.run, Options{})
	p := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	answer := make([]ResolvedIP, maxDomainAddresses)
	ports := alternatingTCPSpans(1, 4096)
	drops := staticHistory(len(answer), wholeDNSEstablishedKeep{ports: ports, other: true})
	for i := range answer {
		answer[i].Addr = staticHistoryAddress(i)
	}
	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", answer))
	m.setLastDropsLocked(drops, m.now())
	failure := errors.New("write did not reach nft")
	w.err = &ApplyError{Effect: ApplyUnchanged, Err: failure}
	require.ErrorIs(t, m.ApplyStatic(ctx, p), failure)
	for _, keep := range m.lastDrops.wholeDNSKeeps {
		require.Len(t, keep.ports, 4096)
		require.Equal(t, 4096, cap(keep.ports))
	}
	w.err = nil
	for range 2 {
		require.NoError(t, m.ApplyStatic(ctx, p))
		require.Len(t, m.lastDrops.wholeDNSKeeps, len(answer))
		for _, keep := range m.lastDrops.wholeDNSKeeps {
			require.Equal(t, wholeDNSEstablishedKeep{ports: allTCP, other: true}, keep)
			require.LessOrEqual(t, cap(keep.ports), 65)
		}
	}
	for i, span := range ports {
		require.Equal(t, 2*i+1, span.Lo)
		require.Equal(t, span.Lo, span.Hi)
	}
}

func TestWholeDNSHistoryNoOpCompactsBorrowedStorageAfterAcknowledgment(t *testing.T) {
	ctx := t.Context()
	w := new(staticHistoryWriter)
	m := NewManagerWithRunnerAndOptions(w.run, Options{})
	p := mustPolicy(t, `{"defaultAction":"deny"}`)
	require.NoError(t, m.ApplyStatic(ctx, p))
	large, empty, small := staticHistoryAddress(0), staticHistoryAddress(1), staticHistoryAddress(2)
	oversized, modest := make(tcpSpans, 1, 8192), make(tcpSpans, 1, 64)
	oversized[0], modest[0] = allTCP[0], allTCP[0]
	history := map[netip.Addr]wholeDNSEstablishedKeep{
		large: {ports: oversized, other: true},
		empty: {ports: oversized[:0:0], other: true},
		small: {ports: modest, other: true},
	}
	m.setLastDropsLocked(EstablishedDrops{CatchAll: true, guardWholeDNS: true, wholeDNSKeeps: history}, m.now())
	unknown := errors.New("acknowledgment lost")
	w.err = &ApplyError{Effect: ApplyUnknown, Err: unknown}
	require.ErrorIs(t, m.ApplyStatic(ctx, p), unknown)
	require.Equal(t, 8192, cap(m.lastDrops.wholeDNSKeeps[large].ports))
	require.NotNil(t, m.lastDrops.wholeDNSKeeps[empty].ports)
	w.err = nil
	for range 2 {
		require.NoError(t, m.ApplyStatic(ctx, p))
		require.Equal(t, allTCP, m.lastDrops.wholeDNSKeeps[large].ports)
		require.Equal(t, 1, cap(m.lastDrops.wholeDNSKeeps[large].ports))
		require.Nil(t, m.lastDrops.wholeDNSKeeps[empty].ports)
		require.False(t, m.lastDrops.MatchesFlow(empty, 0))
		require.True(t, m.lastDrops.MatchesFlow(empty, 1))
		require.Equal(t, 64, cap(m.lastDrops.wholeDNSKeeps[small].ports), "modest slack requires no copy")
	}
	require.Equal(t, 8192, cap(history[large].ports))
	require.NotNil(t, history[empty].ports)
}

func TestWholeDNSHistoryBorrowsCompactLatePortScope(t *testing.T) {
	ctx := t.Context()
	w := new(staticHistoryWriter)
	m := NewManagerWithRunnerAndOptions(w.run, Options{})
	addr := staticHistoryAddress(0)
	const first = 12000
	var ports [256]int
	for i := range ports {
		ports[i] = first + i
	}
	rawPorts, err := json.Marshal(ports)
	require.NoError(t, err)
	old := mustPolicy(t, fmt.Sprintf(`{"egress":[{"action":"allow","target":%q,"ports":%s}]}`, addr.String(), rawPorts))
	whole := mustPolicy(t, `{"egress":[{"action":"allow","target":"a.example"}]}`)
	require.NoError(t, m.ApplyStatic(ctx, old))
	withdrawToDefaultDeny(t, ctx, m, old)
	require.NoError(t, m.ApplyStatic(ctx, whole))
	want := tcpSpans{{Lo: first, Hi: first + len(ports) - 1}}
	var view wholeDNSAdmissionView
	view.index(whole, m.lastDrops, Options{})
	owned := view.lateTCP.scopes[hostPrefix(addr)]
	require.Equal(t, want, owned)
	require.LessOrEqual(t, cap(owned), len(want)+64, "compact the owned storage before a borrower hides its capacity")

	require.NoError(t, m.AddResolvedDomain(ctx, "a.example", []ResolvedIP{{Addr: addr}}))
	prior := m.lastDrops.wholeDNSKeeps[addr]
	failure := errors.New("capture not acknowledged")
	w.err = &ApplyError{Effect: ApplyUnchanged, Err: failure}
	require.ErrorIs(t, m.ApplyStatic(ctx, whole), failure)
	require.Equal(t, prior, m.lastDrops.wholeDNSKeeps[addr], "failed capture cannot publish a replacement")
	w.err = nil
	for range 2 {
		require.NoError(t, m.ApplyStatic(ctx, whole))
		require.Equal(t, wholeDNSEstablishedKeep{ports: want}, m.lastDrops.wholeDNSKeeps[addr])
	}
}
