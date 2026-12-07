// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package nftables

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func historyIP(addr string) ResolvedIP {
	return ResolvedIP{Addr: netip.MustParseAddr(addr)}
}

type quotaRunner struct {
	scripts       []string
	beforeReclaim func() error
}

const flushWithdrawal = "flush chain inet opensandbox " + withdrawalChain + "\n"

func (r *quotaRunner) run(_ context.Context, script string) ([]byte, error) {
	r.scripts = append(r.scripts, script)
	if strings.HasPrefix(script, flushWithdrawal) && r.beforeReclaim != nil {
		return nil, r.beforeReclaim()
	}
	return nil, nil
}

func newQuotaManager(t *testing.T) (*Manager, *quotaRunner, *time.Time) {
	t.Helper()
	r := &quotaRunner{}
	m := NewManagerWithRunnerAndOptions(r.run, Options{})
	now := time.Unix(1000000, 0)
	m.now = func() time.Time { return now }
	m.tracker.now = m.now
	require.NoError(t, m.ApplyStatic(t.Context(), mustPolicy(t, `{"egress":[{"action":"allow","target":"*.example"}]}`)))
	return m, r, &now
}

func seedFullQuotaHistory(m *Manager, committed time.Time) {
	d := staticHistory(staticHistoryHosts, wholeDNSEstablishedKeep{ports: allTCP, other: true})
	m.setLastDropsLocked(d, committed, confirmedHistoryRefs(d.wholeDNSKeeps))
}

func TestDNSHistoryQuotaReclaimsOnlyAfterAcknowledgement(t *testing.T) {
	ctx := t.Context()
	m, r, now := newQuotaManager(t)
	old := historyIP("198.18.0.1")
	require.NoError(t, m.AddResolvedDomain(ctx, "old.example", []ResolvedIP{old}))
	require.NoError(t, m.tracker.refreshActiveConnections(ctx, []tcpConnection{{remote: old.Addr, state: "ESTABLISHED"}}, m))
	*now = now.Add(7 * time.Minute)
	live, direct := historyIP("198.18.0.2"), historyIP("192.0.2.3")
	require.NoError(t, m.AddResolvedDomain(ctx, "live.example", []ResolvedIP{live}))
	require.NoError(t, m.AddResolvedIPs(ctx, []ResolvedIP{direct}))
	knownLive := m.domains["live.example"]
	liveUntil, directUntil := m.tracker.dynamicIPs[live.Addr], m.tracker.dynamicIPs[direct.Addr]
	seedFullQuotaHistory(m, now.Add(-establishedCarryTTL()))
	group := historyGroup(t, m.wholeDNSReadmission.groups, allTCP, staticHistoryHosts)
	fresh := historyIP("192.0.2.50")
	observation := *now
	r.beforeReclaim = func() error {
		require.Len(t, m.lastDrops.wholeDNSKeeps, staticHistoryHosts, "no history is freed before ACK")
		require.NotContains(t, m.domains, "new.example")
		*now = now.Add(5 * time.Second)
		delayQuotaRetryFormatting(m, now, 5*time.Second)
		return nil
	}
	before := len(r.scripts)
	require.NoError(t, m.AddResolvedDomain(ctx, "new.example", []ResolvedIP{fresh}))
	require.Len(t, r.scripts, before+2)
	require.Zero(t, m.lastDropsAt)
	require.Nil(t, m.wholeDNSReadmission)
	retirement := r.scripts[before]
	require.NotContains(t, retirement, "delete table")
	require.NotContains(t, retirement, "dyn_allow")
	require.NotContains(t, retirement, "upstream_proxy")
	require.NotContains(t, retirement, "counter")
	for _, family := range wholeDNSKeepSets {
		require.Contains(t, retirement, "delete map inet opensandbox "+family.tcp)
		require.Contains(t, retirement, "delete set inet opensandbox "+family.other)
	}
	require.Contains(t, retirement, "delete chain inet opensandbox "+group+"\n")
	require.Contains(t, retirement, "delete set inet opensandbox "+group+"_ports\n")
	require.Contains(t, r.scripts[before+1], "192.0.2.50 timeout 50s")
	require.Equal(t, observation.Add(time.Minute), m.domains["new.example"].addresses[fresh.Addr].dnsUntil)
	require.Equal(t, liveUntil, m.tracker.dynamicIPs[live.Addr])
	require.Equal(t, directUntil, m.tracker.dynamicIPs[direct.Addr])
	require.Same(t, knownLive, m.domains["live.example"])
	require.Contains(t, m.tracker.directIPs, direct.Addr)
	require.NotContains(t, m.tracker.dynamicIPs, old.Addr)
	before = len(r.scripts)
	require.NoError(t, m.tracker.refreshActiveConnections(ctx, nil, m))
	require.Len(t, r.scripts, before, "expired activity cannot mint a close grace after reclamation")
}

// Advance once cleanup has sampled twice and the retry has sampled before rendering.
func delayQuotaRetryFormatting(m *Manager, now *time.Time, delay time.Duration) {
	reads := 0
	m.tracker.now = func() time.Time {
		reads++
		if reads == 4 {
			*now = now.Add(delay)
		}
		return *now
	}
}

func TestDNSHistoryEntryQuotaReclaimsBeforeGrant(t *testing.T) {
	m, r, now := newQuotaManager(t)
	ports := alternatingTCPSpans(1, 256)
	addr := staticHistoryAddress(0)
	d := staticHistory(8192, wholeDNSEstablishedKeep{ports: ports})
	d.CatchAll = false
	d.PortDrops = []EstablishedPortDrop{
		{Prefix: netip.MustParsePrefix("198.18.0.0/19"), Ranges: ports},
		{Addr: addr, Ports: []int{65535}},
	}
	m.setLastDropsLocked(d, now.Add(-establishedCarryTTL()), confirmedHistoryRefs(d.wholeDNSKeeps))
	before := len(r.scripts)
	require.NoError(t, m.AddResolvedDomain(t.Context(), "new.example", []ResolvedIP{{Addr: addr}}))
	require.Len(t, r.scripts, before+2, "the entry quota can fill independently of the host quota")
	require.True(t, strings.HasPrefix(r.scripts[before], flushWithdrawal))
	require.Contains(t, r.scripts[before+1], "198.18.0.0 timeout 60s")
	require.Empty(t, m.lastDrops.wholeDNSKeeps)
}

func TestDNSHistoryQuotaReclaimPreservesLiveClosingPollCredit(t *testing.T) {
	ctx := t.Context()
	m, r, now := newQuotaManager(t)
	active := historyIP("198.18.0.2")
	active.TTL = time.Minute
	direct := historyIP("198.18.0.3")
	require.NoError(t, m.AddResolvedIPs(ctx, []ResolvedIP{direct}))
	require.NoError(t, m.AddResolvedDomain(ctx, "active.example", []ResolvedIP{active}))
	require.NoError(t, m.AddResolvedDomain(ctx, "expired.example", []ResolvedIP{active}))
	require.NoError(t, m.tracker.refreshActiveConnections(ctx, []tcpConnection{
		{remote: active.Addr, state: "ESTABLISHED"},
		{remote: direct.Addr, state: "ESTABLISHED"},
	}, m))
	creditedUntil := m.tracker.previousActiveGrace
	*now = creditedUntil.Add(-time.Minute)
	require.NoError(t, m.AddResolvedDomain(ctx, "active.example", []ResolvedIP{active}))
	*now = creditedUntil.Add(time.Second)
	liveUntil := m.domains["active.example"].addresses[active.Addr].dnsUntil
	seedFullQuotaHistory(m, now.Add(-establishedCarryTTL()))
	require.NoError(t, m.AddResolvedDomain(ctx, "new.example", []ResolvedIP{historyIP("192.0.2.50")}))
	require.Equal(t, liveUntil, m.domains["active.example"].addresses[active.Addr].dnsUntil)
	require.Contains(t, m.domains["expired.example"].addresses, active.Addr)
	before := len(r.scripts)
	require.NoError(t, m.tracker.refreshActiveConnections(ctx, nil, m))
	require.Len(t, r.scripts, before+1)
	require.Contains(t, r.scripts[before], "198.18.0.2 timeout 360s")
	require.Contains(t, r.scripts[before], "198.18.0.3 timeout 360s", "retirement must not consume direct closing credit")
	require.Equal(t, now.Add(dynSetTimeoutS*time.Second), m.domains["active.example"].addresses[active.Addr].tcpUntil)
	require.Zero(t, m.domains["expired.example"].addresses[active.Addr].tcpUntil, "the expired owner cannot borrow closing credit")
}

func TestDNSHistoryQuotaReclaimRejectsElapsedAnswerAtomically(t *testing.T) {
	for _, outcome := range []string{"entire answer", "part of answer", "during cleanup", "during retry formatting"} {
		t.Run(outcome, func(t *testing.T) {
			m, r, now := newQuotaManager(t)
			short, long := historyIP("198.18.0.2"), historyIP("192.0.2.50")
			long.TTL = time.Minute
			known := ResolvedIP{Addr: short.Addr, TTL: 3 * time.Minute}
			require.NoError(t, m.AddResolvedDomain(t.Context(), "old.example", []ResolvedIP{known}))
			seedFullQuotaHistory(m, now.Add(-establishedCarryTTL()))
			// A longer installed permit for the short member cannot hide an expired observation.
			ips := []ResolvedIP{short, long}
			if outcome == "entire answer" {
				ips = []ResolvedIP{historyIP("192.0.2.50")}
			}
			r.beforeReclaim = func() error {
				if outcome == "during retry formatting" {
					delayQuotaRetryFormatting(m, now, 61*time.Second)
					return nil
				}
				if outcome != "during cleanup" {
					*now = now.Add(61 * time.Second)
					return nil
				}
				expiry := now.Add(time.Minute)
				m.tracker.now = func() time.Time {
					if now.Before(expiry.Add(-time.Nanosecond)) {
						*now = expiry.Add(-time.Nanosecond)
						return *now
					}
					return expiry
				}
				return nil
			}
			before := len(r.scripts)
			want := "expired during history reclamation"
			if outcome == "during retry formatting" {
				want = "expired before installation"
			}
			err := m.AddResolvedDomain(t.Context(), "new.example", ips)
			require.Equal(t, before+1, len(r.scripts), "only the retirement may commit")
			require.ErrorContains(t, err, want)
			require.NotContains(t, m.domains, "new.example")
			require.NotContains(t, m.tracker.dynamicIPs, long.Addr)
			require.Empty(t, m.lastDrops.wholeDNSKeeps)
		})
	}
}

func TestDNSHistoryQuotaReclaimDoesNotRetryUnconfirmedRetirement(t *testing.T) {
	for _, outcome := range []string{"before carry expiry", "unchanged", "unknown"} {
		t.Run(outcome, func(t *testing.T) {
			m, r, now := newQuotaManager(t)
			committed, wantWrites := now.Add(-establishedCarryTTL()), len(r.scripts)
			var cause error = errWholeDNSHistoryHosts
			switch outcome {
			case "before carry expiry":
				committed = committed.Add(time.Second)
			case "unchanged":
				cause = errors.New("history retirement did not run")
				r.beforeReclaim = func() error { return &ApplyError{Effect: ApplyUnchanged, Err: cause} }
				wantWrites++
			case "unknown":
				cause = errors.New("flush chain inet opensandbox: No such file or directory")
				r.beforeReclaim = func() error { return &ApplyError{Effect: ApplyUnknown, Err: cause} }
				wantWrites++
			}
			seedFullQuotaHistory(m, committed)
			index := m.wholeDNSReadmission
			grant := func() error {
				return m.AddResolvedDomain(t.Context(), "new.example", []ResolvedIP{historyIP("192.0.2.50")})
			}
			require.ErrorIs(t, grant(), cause)
			require.Len(t, m.lastDrops.wholeDNSKeeps, staticHistoryHosts)
			require.Equal(t, committed, m.lastDropsAt)
			require.Same(t, index, m.wholeDNSReadmission)
			require.NotContains(t, m.domains, "new.example")
			if outcome == "unknown" {
				require.ErrorIs(t, grant(), errStaticStateUncertain)
			}
			require.Len(t, r.scripts, wantWrites)
		})
	}
}

func TestDNSHistoryQuotaReclaimHonorsCancellationAndQuiescence(t *testing.T) {
	for _, outcome := range []string{"cancel before retire", "cancel after retire", "quiesce after retire"} {
		t.Run(outcome, func(t *testing.T) {
			m, r, now := newQuotaManager(t)
			seedFullQuotaHistory(m, now.Add(-establishedCarryTTL()))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := len(r.scripts)
			wantErr := error(context.Canceled)
			switch outcome {
			case "cancel before retire":
				cancel()
			case "cancel after retire":
				r.beforeReclaim = func() error { cancel(); return nil }
			case "quiesce after retire":
				wantErr = ErrQuiesced
				r.beforeReclaim = func() error { m.quiesced.Store(true); return nil }
			}
			require.ErrorIs(t, m.AddResolvedDomain(ctx, "new.example", []ResolvedIP{historyIP("192.0.2.50")}), wantErr)
			if outcome == "cancel before retire" {
				require.Len(t, r.scripts, before)
				require.NotNil(t, m.wholeDNSReadmission)
			} else {
				require.Len(t, r.scripts, before+1, "retire but do not retry")
				require.Nil(t, m.wholeDNSReadmission)
			}
			require.NotContains(t, m.domains, "new.example")
		})
	}
}

func TestDNSRevalidationCanReclaimExpiredHistoryWithoutLosingOwner(t *testing.T) {
	m, r, now := newQuotaManager(t)
	known := historyIP("192.0.2.51")
	known.TTL = time.Minute
	require.NoError(t, m.AddResolvedDomain(t.Context(), "known.example", []ResolvedIP{known}))
	entry := m.domains["known.example"]
	*now = now.Add(61 * time.Second)
	seedFullQuotaHistory(m, now.Add(-establishedCarryTTL()))
	observation := *now
	r.beforeReclaim = func() error { *now = now.Add(10 * time.Second); return nil }
	before := len(r.scripts)
	require.NoError(t, m.applyDomainRefresh(t.Context(), "known.example", entry, []ResolvedIP{known}))
	require.Len(t, r.scripts, before+2)
	require.Contains(t, r.scripts[before+1], "192.0.2.51 timeout 110s")
	require.Same(t, entry, m.domains["known.example"])
	require.Equal(t, observation.Add(2*time.Minute), entry.addresses[known.Addr].dnsUntil)
}
