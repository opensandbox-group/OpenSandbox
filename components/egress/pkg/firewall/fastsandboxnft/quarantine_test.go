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

package fastsandboxnft

import (
	"context"
	"errors"
	"fmt"
	"github.com/alibaba/opensandbox/egress/pkg/fastsandbox/subject"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/observability/droptelemetry"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/stretchr/testify/require"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestSubjectQuarantineHooksDropByAddress(t *testing.T) {
	r := &fakeRunner{}
	a := NewApplier(r.Run, Options{SubjectQuarantine: true})
	require.NoError(t, a.ApplyReset(context.Background()))
	for _, chain := range []string{"quarantine_in", "quarantine_fwd", "quarantine_out"} {
		prefix := "add rule inet " + TableName + " " + chain + " "
		var rules []string
		for _, line := range strings.Split(r.last(), "\n") {
			if rule, ok := strings.CutPrefix(line, prefix); ok {
				rules = append(rules, rule)
			}
		}
		require.ElementsMatch(t, []string{
			`ip saddr @quarantined_v4 counter drop comment "subject quarantine"`,
			`ip daddr @quarantined_v4 counter drop comment "subject quarantine"`,
			`ip6 saddr @quarantined_v6 counter drop comment "subject quarantine"`,
			`ip6 daddr @quarantined_v6 counter drop comment "subject quarantine"`,
		}, rules)
	}
}

func TestSubjectQuarantineRebindRequiresConsistentStatus(t *testing.T) {
	ctx := context.Background()
	r := &fakeRunner{}
	s := subject.FromSandboxUID("a")
	att := testSlot("a", "10.0.0.5")
	persisted := true
	a := NewApplier(r.Run, Options{
		SubjectQuarantine: true,
		QuarantineStatus:  func(subject.Subject) (bool, error) { return persisted, nil },
	})
	require.NoError(t, a.ApplyDenyFirst(ctx, s, att))
	persisted = false
	writes := r.count()
	for _, next := range []string{"10.0.0.5", "10.0.0.9"} {
		require.Error(t, a.ApplyDenyFirst(ctx, s, testSlot("a", next)))
		require.Equal(t, writes, r.count())
		require.Equal(t, att.IP, a.quarantined[s])
		require.Equal(t, att.IP, a.subjects[s].att.IP)
	}
	persisted = true
	require.NoError(t, a.ApplyDenyFirst(ctx, s, att))
	require.NoError(t, a.Remove(ctx, s))
	require.Contains(t, r.last(), "delete element inet "+TableName+" quarantined_v4 { 10.0.0.5 }")
}

func TestSubjectQuarantineLifecycle(t *testing.T) {
	for _, mitm := range []int{0, 18000} {
		for _, ip := range []string{"10.0.0.5", "fd00::5"} {
			t.Run(fmt.Sprintf("mitm=%d/%s", mitm, ip), func(t *testing.T) {
				ctx := context.Background()
				r := &fakeRunner{}
				s := subject.FromSandboxUID("a")
				other := subject.FromSandboxUID("b")
				persisted := map[subject.Subject]bool{}
				a := NewApplier(r.Run, Options{SubjectQuarantine: true, MitmRedirectPort: mitm, QuarantineStatus: func(s subject.Subject) (bool, error) { return persisted[s], nil }})
				require.NoError(t, a.ApplyReset(ctx))
				for _, hook := range []string{"input", "forward", "output"} {
					require.Contains(t, r.last(), "hook "+hook+" priority -150")
				}
				require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("a", ip)))
				require.NoError(t, a.ApplyDenyFirst(ctx, other, testSlot("b", "10.0.0.6")))
				require.NoError(t, a.ApplyPolicy(ctx, s, &policy.NetworkPolicy{DefaultAction: policy.ActionAllow}))
				persisted[s] = true
				r.fail = func(string) error { return errors.New("rejected") }
				require.Error(t, a.Quarantine(ctx, s))
				require.Empty(t, a.quarantined)
				r.fail = nil
				require.NoError(t, a.Quarantine(ctx, s))
				require.Contains(t, r.last(), "add element inet "+TableName+" "+quarantineSet(netip.MustParseAddr(ip))+" { "+ip+" }")
				require.Contains(t, r.last(), "flush set inet "+TableName+" "+dynSetName(s, "v4"))
				require.NotContains(t, r.last(), string(other))
				require.ErrorIs(t, a.AddResolvedIPs(ctx, s, "example.com", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.1")}}), ErrLeaseRejected)
				require.NoError(t, a.Quarantine(ctx, s)) // retry: add element is idempotent
				require.NoError(t, a.ApplyAlwaysRulesReload(ctx, nil, map[subject.Subject]*policy.NetworkPolicy{s: &policy.NetworkPolicy{DefaultAction: policy.ActionAllow}}))
				require.Contains(t, r.last(), "{ "+ip+" }")
				require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("a", "10.0.0.9")))
				require.Contains(t, r.last(), "delete element inet "+TableName+" "+quarantineSet(netip.MustParseAddr(ip))+" { "+ip+" }")
				require.Equal(t, netip.MustParseAddr("10.0.0.9"), a.quarantined[s])
				require.NoError(t, a.Remove(ctx, s))
				require.NotContains(t, a.quarantined, s)
				require.Contains(t, r.last(), "delete element inet "+TableName+" quarantined_v4 { 10.0.0.9 }")
				require.Contains(t, a.subjects, other)
			})
		}
	}
}
func TestSubjectQuarantineRestoredBeforeBinding(t *testing.T) {
	s := subject.FromSandboxUID("old")
	ip := netip.MustParseAddr("10.0.0.5")
	r := &fakeRunner{}
	a := NewApplier(r.Run, Options{SubjectQuarantine: true, Quarantined: map[subject.Subject]netip.Addr{s: ip}})
	require.NoError(t, a.ApplyReset(context.Background()))
	require.Contains(t, r.last(), "quarantined_v4 { 10.0.0.5 }")
	require.NoError(t, a.Remove(context.Background(), s))
	require.Empty(t, a.quarantined)
	require.Contains(t, r.last(), "delete element inet "+TableName+" quarantined_v4 { 10.0.0.5 }")
}
func TestSubjectQuarantineReservesRestoredSlotUntilRemoval(t *testing.T) {
	ctx := context.Background()
	old, next := subject.FromSandboxUID("old"), subject.FromSandboxUID("next")
	for _, addr := range []string{"::ffff:10.0.0.5", "fd00::5"} {
		t.Run(addr, func(t *testing.T) {
			r := &fakeRunner{}
			ip := netip.MustParseAddr(addr)
			a := NewApplier(r.Run, Options{SubjectQuarantine: true, Quarantined: map[subject.Subject]netip.Addr{old: ip}})
			require.NoError(t, a.ApplyReset(ctx))
			slot := testSlot("next", ip.Unmap().String())
			before := r.count()
			require.Error(t, a.ApplyDenyFirst(ctx, next, slot))
			require.Equal(t, before, r.count())
			require.Empty(t, a.subjects)
			require.Equal(t, ip.Unmap(), a.quarantined[old])

			other := testSlot("next", "10.0.0.9")
			require.NoError(t, a.ApplyDenyFirst(ctx, next, other))
			require.NoError(t, a.Quarantine(ctx, next))
			before = r.count()
			require.Error(t, a.ApplyDenyFirst(ctx, next, slot))
			require.Equal(t, before, r.count())
			require.Equal(t, other.IP, a.subjects[next].att.IP)
			require.Equal(t, other.IP, a.quarantined[next])
			require.NoError(t, a.Remove(ctx, old))
			require.NoError(t, a.ApplyDenyFirst(ctx, next, slot))
			require.Equal(t, ip.Unmap(), a.quarantined[next])
		})
	}
}

func TestSubjectQuarantineRejectsAmbiguousRestore(t *testing.T) {
	r := &fakeRunner{}
	a := NewApplier(r.Run, Options{SubjectQuarantine: true, Quarantined: map[subject.Subject]netip.Addr{
		subject.FromSandboxUID("a"): netip.MustParseAddr("10.0.0.5"),
		subject.FromSandboxUID("b"): netip.MustParseAddr("::ffff:10.0.0.5"),
	}})
	require.Error(t, a.ApplyReset(context.Background()))
	require.Zero(t, r.count())
	require.False(t, a.tableReady)
}

func TestSubjectQuarantineOff(t *testing.T) {
	r := &fakeRunner{}
	a := NewApplier(r.Run)
	require.NoError(t, a.ApplyReset(context.Background()))
	require.NotContains(t, r.last(), "quarantin")
	require.Error(t, a.Quarantine(context.Background(), "s-a"))
}

func TestSubjectQuarantineSampleInstrumentation(t *testing.T) {
	r := &fakeRunner{}
	a := NewApplier(r.Run, Options{SubjectQuarantine: true, MitmRedirectPort: 18000})
	require.NoError(t, a.ApplyReset(context.Background()))
	cfg := droptelemetry.Config{Mode: droptelemetry.Sample, Rate: "20/second", Burst: 40, Group: 3085}
	rendered, err := droptelemetry.Instrument(r.last(), TableName, cfg, dropReasons(r.last()))
	require.NoError(t, err)
	require.Contains(t, rendered, `counter drop comment "subject quarantine"`)
	require.NotContains(t, rendered, `prefix "osb:quarantin`)
}

func TestSubjectQuarantineDisabledIgnoresRestoredState(t *testing.T) {
	ctx := context.Background()
	s := subject.FromSandboxUID("a")
	att := testSlot("a", "10.0.0.5")
	r := &fakeRunner{}
	a := NewApplier(r.Run, Options{Quarantined: map[subject.Subject]netip.Addr{s: att.IP}})
	require.NoError(t, a.ApplyReset(ctx))
	require.NoError(t, a.Remove(ctx, s))
	require.Equal(t, 1, r.count(), "a restored marker has no effect while disabled")
	require.NoError(t, a.ApplyDenyFirst(ctx, s, att))
	require.NoError(t, a.ApplyPolicy(ctx, s, &policy.NetworkPolicy{DefaultAction: policy.ActionAllow}))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.org", []nftables.ResolvedIP{{Addr: netip.MustParseAddr("192.0.2.8"), TTL: time.Minute}}))
	require.NoError(t, a.Remove(ctx, s))
	for _, batch := range r.scripts {
		require.NotContains(t, batch, "quarantined_")
	}
}

func TestSubjectQuarantineInvalidRestoredAddress(t *testing.T) {
	ctx := context.Background()
	s := subject.FromSandboxUID("a")
	for _, ip := range []netip.Addr{{}, netip.MustParseAddr("fe80::1%eth0")} {
		r := &fakeRunner{}
		a := NewApplier(r.Run, Options{SubjectQuarantine: true, Quarantined: map[subject.Subject]netip.Addr{s: ip}})
		require.Error(t, a.ApplyReset(ctx))
		require.Error(t, a.ApplyDenyFirst(ctx, s, testSlot("a", "10.0.0.5")))
		require.Error(t, a.Remove(ctx, s))
		require.Zero(t, r.count())
	}
}

func TestSubjectQuarantineRebuildSeedsOnlyRetainedAddresses(t *testing.T) {
	ctx := context.Background()
	s, neighbor := subject.FromSandboxUID("a"), subject.FromSandboxUID("b")
	r := &fakeRunner{}
	a := NewApplier(r.Run, Options{SubjectQuarantine: true, Quarantined: map[subject.Subject]netip.Addr{
		s: netip.MustParseAddr("10.0.0.5"), neighbor: netip.MustParseAddr("10.0.0.6"),
	}})
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("a", "10.0.0.9")))
	require.NotContains(t, r.last(), "quarantined_v4 { 10.0.0.5 }")
	require.Contains(t, r.last(), "quarantined_v4 { 10.0.0.6 }")
	require.Contains(t, r.last(), "quarantined_v4 { 10.0.0.9 }")

	r.fail = func(batch string) error {
		if !strings.HasPrefix(batch, "delete table") {
			return errors.New("incremental removal failed")
		}
		return nil
	}
	require.NoError(t, a.Remove(ctx, s))
	require.Equal(t, 3, r.count())
	require.Contains(t, r.last(), "add element inet "+TableName+" quarantined_v4 { 10.0.0.6 }")
	require.NotContains(t, r.last(), "10.0.0.9")
	require.NotContains(t, a.quarantined, s)
}

func TestSubjectQuarantineDiscardsLateMirrorRetry(t *testing.T) {
	ctx := context.Background()
	s := subject.FromSandboxUID("a")
	att := testSlot("a", "10.0.0.5")
	dst := netip.MustParseAddr("192.0.2.8")
	r := &fakeRunner{}
	a := NewApplier(r.Run, Options{SubjectQuarantine: true})
	require.NoError(t, a.ApplyDenyFirst(ctx, s, att))
	require.NoError(t, a.ApplyPolicy(ctx, s, &policy.NetworkPolicy{DefaultAction: policy.ActionAllow}))
	require.NoError(t, a.AddResolvedIPs(ctx, s, "example.org", []nftables.ResolvedIP{{Addr: dst, TTL: time.Minute}}))
	a.conntrack = func(context.Context) ([]conntrackEntry, error) {
		return []conntrackEntry{{src: att.IP, dst: dst, state: "ESTABLISHED"}}, nil
	}
	calls := 0
	a.sandboxMir = func(context.Context, subject.Subject, []nftables.ResolvedIP) error {
		calls++
		require.NoError(t, a.Quarantine(ctx, s))
		return errors.New("mirror unavailable")
	}
	a.refreshTick(ctx)
	require.Equal(t, 1, calls)
	require.NotContains(t, a.states, s)
	writes := r.count()
	a.refreshTick(ctx)
	require.Equal(t, writes, r.count())
	require.Equal(t, 1, calls)
}

func TestSubjectQuarantineRefreshIgnoresRetiredBinding(t *testing.T) {
	for _, during := range []string{"conntrack read", "mirror success", "mirror failure"} {
		t.Run(during, func(t *testing.T) {
			ctx := context.Background()
			s := subject.FromSandboxUID("a")
			old := testSlot("a", "10.0.0.5")
			pol := &policy.NetworkPolicy{DefaultAction: policy.ActionAllow}
			dst := netip.MustParseAddr("192.0.2.8")
			leases := []nftables.ResolvedIP{{Addr: dst, TTL: time.Minute}}
			r := &fakeRunner{}
			a := NewApplier(r.Run, Options{SubjectQuarantine: true})
			require.NoError(t, a.ApplyDenyFirst(ctx, s, old))
			require.NoError(t, a.ApplyPolicy(ctx, s, pol))
			require.NoError(t, a.AddResolvedIPs(ctx, s, "example.org", leases))

			var writesAfterRebind int
			rebind := func() {
				require.NoError(t, a.Quarantine(ctx, s))
				require.NoError(t, a.Remove(ctx, s))
				require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("a", "10.0.0.6")))
				require.NoError(t, a.ApplyPolicy(ctx, s, pol))
				require.NoError(t, a.AddResolvedIPs(ctx, s, "example.org", leases))
				if during == "mirror success" {
					a.mu.Lock()
					a.markPendingLocked(s, leases)
					a.mu.Unlock()
				}
				writesAfterRebind = r.count()
			}
			a.conntrack = func(context.Context) ([]conntrackEntry, error) {
				if during == "conntrack read" {
					rebind()
				}
				return []conntrackEntry{{src: old.IP, dst: dst, state: "ESTABLISHED"}}, nil
			}
			mirrorCalls := 0
			a.sandboxMir = func(context.Context, subject.Subject, []nftables.ResolvedIP) error {
				mirrorCalls++
				if during != "conntrack read" {
					rebind()
				}
				if during == "mirror failure" {
					return errors.New("mirror unavailable")
				}
				return nil
			}

			a.refreshTick(ctx)
			require.NotZero(t, writesAfterRebind)
			require.Equal(t, writesAfterRebind, r.count(), "stale activity must not renew the new binding")
			if during == "conntrack read" {
				require.Zero(t, mirrorCalls)
			} else {
				require.Equal(t, 1, mirrorCalls)
			}
			_, pending := a.states[s].pending[dst]
			require.Equal(t, during == "mirror success", pending, "old receipt must not change the new binding's retries")
		})
	}
}

func TestSubjectQuarantineRetirementKeepsDropUntilMarkerConfirmed(t *testing.T) {
	ctx := context.Background()
	r := &fakeRunner{}
	a := NewApplier(r.Run, Options{SubjectQuarantine: true})
	s := subject.Subject("s-one")
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("one", "10.0.0.5")))
	require.NoError(t, a.Quarantine(ctx, s))
	require.NoError(t, a.RemoveKeepingQuarantine(ctx, s))
	require.NotContains(t, a.subjects, s)
	require.Contains(t, a.quarantined, s)
	require.NotContains(t, r.last(), "delete element inet "+TableName+" quarantined")
	before := r.count()
	require.NoError(t, a.RemoveKeepingQuarantine(ctx, s))
	require.Equal(t, before, r.count())
	require.NoError(t, a.ApplyReset(ctx))
	require.Contains(t, r.last(), "quarantined_v4 { 10.0.0.5 }")
	r.fail = func(string) error { return errors.New("clear rejected") }
	require.Error(t, a.ClearQuarantine(ctx, s))
	require.Contains(t, a.quarantined, s)
	r.fail = nil
	require.NoError(t, a.ClearQuarantine(ctx, s))
	require.NotContains(t, a.quarantined, s)
}

func TestSubjectQuarantineRetirementFallbackRetainsDrop(t *testing.T) {
	ctx := context.Background()
	r := &fakeRunner{}
	a := NewApplier(r.Run, Options{SubjectQuarantine: true})
	s := subject.FromSandboxUID("one")
	require.NoError(t, a.ApplyDenyFirst(ctx, s, testSlot("one", "10.0.0.5")))
	require.NoError(t, a.Quarantine(ctx, s))
	r.fail = func(batch string) error {
		if !strings.HasPrefix(batch, "delete table") {
			return errors.New("incremental removal failed")
		}
		return nil
	}
	require.NoError(t, a.RemoveKeepingQuarantine(ctx, s))
	require.Contains(t, r.last(), "add element inet "+TableName+" quarantined_v4 { 10.0.0.5 }")
	require.NotContains(t, r.last(), "delete element")
	require.Contains(t, a.quarantined, s)
	require.NotContains(t, a.subjects, s)
}
