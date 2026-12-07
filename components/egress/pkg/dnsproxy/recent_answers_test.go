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

package dnsproxy

import (
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

func resolved(addr string, ttl time.Duration) nftables.ResolvedIP {
	return nftables.ResolvedIP{Addr: netip.MustParseAddr(addr), TTL: ttl}
}

func TestRecentAnswers_RecordAndLookup(t *testing.T) {
	c := newRecentAnswers()
	c.record("api.example.com", []nftables.ResolvedIP{resolved("198.51.100.7", 60*time.Second)})

	require.True(t, c.active("api.example.com", netip.MustParseAddr("198.51.100.7")))
	// Lookups normalize like DomainLeaseActive (case, trailing dot, Unmap).
	require.True(t, c.active("API.example.com.", netip.MustParseAddr("::ffff:198.51.100.7")))
	// An address the proxy never answered, or a never-answered name, fails closed.
	require.False(t, c.active("api.example.com", netip.MustParseAddr("203.0.113.9")))
	require.False(t, c.active("other.example.com", netip.MustParseAddr("198.51.100.7")))
	require.False(t, c.active("", netip.MustParseAddr("198.51.100.7")))
	require.False(t, c.active("api.example.com", netip.Addr{}))
	// A disabled cache (nil receiver) is a universal miss.
	require.False(t, (*recentAnswers)(nil).active("api.example.com", netip.MustParseAddr("198.51.100.7")))
}

func TestRecentAnswers_TTLExpiry(t *testing.T) {
	now := time.Now()
	c := newRecentAnswers()
	c.now = func() time.Time { return now }
	c.record("api.example.com", []nftables.ResolvedIP{resolved("198.51.100.7", 60*time.Second)})
	addr := netip.MustParseAddr("198.51.100.7")

	require.True(t, c.active("api.example.com", addr))
	// ClampTTL parity with the nft dynamic sets: TTL + slack, max 360s.
	now = now.Add(nftables.ClampTTL(60*time.Second) - time.Second)
	require.True(t, c.active("api.example.com", addr))
	now = now.Add(2 * time.Second)
	require.False(t, c.active("api.example.com", addr), "expired records must fail closed")

	// A repeat answer keeps the longer deadline.
	c.record("api.example.com", []nftables.ResolvedIP{resolved("198.51.100.7", 60*time.Second)})
	require.True(t, c.active("api.example.com", addr))
}

func TestRecentAnswers_Bounded(t *testing.T) {
	now := time.Now()
	c := newRecentAnswers()
	c.now = func() time.Time { return now }

	for i := 0; i < recentAnswersMaxDomains+10; i++ {
		c.record(fmt.Sprintf("host-%d.example.com", i),
			[]nftables.ResolvedIP{resolved("198.51.100.7", 60*time.Second)})
	}
	require.LessOrEqual(t, len(c.entries), recentAnswersMaxDomains)

	for i := 0; i < recentAnswersMaxAddrsPerName+10; i++ {
		c.record("fanout.example.com",
			[]nftables.ResolvedIP{resolved(fmt.Sprintf("10.1.%d.%d", i/256, i%256), 60*time.Second)})
	}
	require.LessOrEqual(t, len(c.entries["fanout.example.com"]), recentAnswersMaxAddrsPerName)
}

// End to end through serveDNS: an answered query is recorded (dialed IPs the
// proxy really handed out pass the lookup), everything else fails closed, and
// the bookkeeping stays off until EnableRecentAnswers.
func TestServeDNSRecordsRecentAnswers(t *testing.T) {
	t.Setenv(constants.EnvNameserverExempt, "127.0.0.1")
	resetNameserverExemptCache(t)

	upstream := startInfraUpstream(t) // answers 10.9.8.7 for any A query
	allow, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"api.example.com"}]}`)
	require.NoError(t, err)
	proxy := &Proxy{
		upstreams:               []string{upstream},
		activeUpstreams:         []string{upstream},
		upstreamExchangeTimeout: time.Second,
		effectivePolicy:         allow,
		userPolicy:              allow,
	}
	answered := netip.MustParseAddr("10.9.8.7")

	query := func() {
		w := &fakeRespWriter{remote: addrFromIP("10.0.0.9")}
		q := new(dns.Msg)
		q.SetQuestion("api.example.com.", dns.TypeA)
		proxy.serveDNS(w, q)
		require.Len(t, w.msgs, 1)
		require.Equal(t, dns.RcodeSuccess, w.msgs[0].Rcode)
	}

	// Disabled by default (dns+nft keeps its nft lease source): nothing is
	// recorded and lookups miss.
	query()
	require.False(t, proxy.RecentAnswerActive("api.example.com", answered))

	proxy.EnableRecentAnswers()
	proxy.EnableRecentAnswers() // idempotent
	query()
	require.True(t, proxy.RecentAnswerActive("api.example.com", answered),
		"an address the proxy answered must be bindable")
	require.False(t, proxy.RecentAnswerActive("api.example.com", netip.MustParseAddr("203.0.113.9")),
		"an address the proxy never answered must fail closed")
	require.False(t, proxy.RecentAnswerActive("other.example.com", answered),
		"a name the proxy never answered must fail closed")
}
