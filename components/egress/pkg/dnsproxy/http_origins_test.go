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
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func originAnswer(t *testing.T, host string, typ uint16, records ...string) (*dns.Msg, *dns.Msg) {
	t.Helper()
	q := new(dns.Msg).SetQuestion(host+".", typ)
	reply := new(dns.Msg).SetReply(q)
	for _, record := range records {
		rr, err := dns.NewRR(record)
		require.NoError(t, err)
		reply.Answer = append(reply.Answer, rr)
	}
	return q, reply
}

func TestHTTPOriginsForwardAnswerAndPin(t *testing.T) {
	var now = time.Unix(1000, 0)
	scope := NewHTTPOrigins()
	scope.now = func() time.Time { return now }
	addr := netip.MustParseAddrPort("192.0.2.3:80")
	before := scope.Pin(addr)
	q, reply := originAnswer(t, "service.example", dns.TypeA,
		"Backend.example. 60 IN A 192.0.2.3",
		"service.example. 12 IN CNAME cluster.example.",
		"other.example. 60 IN A 192.0.2.4",
		"Cluster.example. 8 IN CNAME backend.example.")
	scope.observe(q, reply, now)
	require.False(t, scope.Allows(before, "service.example"))
	pin := scope.Pin(addr)
	require.True(t, scope.Allows(pin, "SERVICE.example"))
	require.False(t, scope.Allows(pin, "cluster.example"))
	require.False(t, scope.Allows(pin, "192.0.2.3"))
	require.False(t, scope.Allows(scope.Pin(netip.MustParseAddrPort("192.0.2.3:443")), "service.example"))
	require.False(t, scope.Allows(scope.Pin(netip.MustParseAddrPort("192.0.2.4:80")), "service.example"))
	now = now.Add(8 * time.Second)
	require.False(t, scope.Allows(pin, "service.example"))
	scope.observe(q, reply, now)
	require.False(t, scope.Allows(pin, "service.example"), "fresh evidence cannot revive an expired connection pin")
	renewed := scope.Pin(addr)
	require.True(t, scope.Allows(renewed, "service.example"))
	require.False(t, NewHTTPOrigins().Allows(renewed, "service.example"))
	scope.Revoke()
	scope.observe(q, reply, now)
	require.False(t, scope.Allows(renewed, "service.example"))
	require.False(t, scope.Allows(scope.Pin(addr), "service.example"))
}

func TestHTTPOriginsWithdrawReplacedOrNegativeAnswers(t *testing.T) {
	scope := NewHTTPOrigins()
	q, reply := originAnswer(t, "api.example", dns.TypeA, "api.example. 60 IN A 192.0.2.1")
	scope.observe(q, reply, scope.now())
	pin := scope.Pin(netip.MustParseAddrPort("192.0.2.1:80"))
	q6, reply6 := originAnswer(t, "api.example", dns.TypeAAAA, "api.example. 60 IN AAAA 2001:db8::1")
	scope.observe(q6, reply6, scope.now())
	pin6 := scope.Pin(netip.MustParseAddrPort("[2001:db8::1]:80"))
	require.True(t, scope.Allows(pin, "api.example"))
	q, reply = originAnswer(t, "api.example", dns.TypeA, "api.example. 60 IN A 192.0.2.2")
	scope.observe(q, reply, scope.now())
	require.False(t, scope.Allows(pin, "api.example"))
	require.True(t, scope.Allows(pin6, "api.example"))
	reply.SetRcode(q, dns.RcodeNameError)
	scope.observe(q, reply, scope.now())
	require.False(t, scope.Allows(pin6, "api.example"))
}

func TestHTTPOriginsAmbiguityAndCapacity(t *testing.T) {
	now := time.Unix(1000, 0)
	scope := NewHTTPOrigins()
	scope.now = func() time.Time { return now }
	observe := func(host string, addr string, ttl int) {
		q, reply := originAnswer(t, host, dns.TypeA, fmt.Sprintf("%s. %d IN A %s", host, ttl, addr))
		scope.observe(q, reply, now)
	}
	first := netip.MustParseAddrPort("192.0.2.1:80")
	observe("one.example", "192.0.2.1", 300)
	pin := scope.Pin(first)
	require.True(t, scope.Allows(pin, "one.example"))
	observe("two.example", "192.0.2.1", 1)
	require.False(t, scope.Allows(pin, "one.example"))
	require.False(t, scope.Allows(scope.Pin(first), "two.example"))
	for i := 1; i <= maxHTTPOriginIPs; i++ {
		observe(fmt.Sprintf("host%d.example", i), fmt.Sprintf("198.51.100.%d", i), 2)
	}
	require.LessOrEqual(t, len(scope.byIP), maxHTTPOriginIPs)
	now = now.Add(3 * time.Second)
	observe("two.example", "192.0.2.1", 300)
	require.False(t, scope.Allows(scope.Pin(first), "two.example"), "clearing a full cache must preserve ambiguity")
	now = now.Add(298 * time.Second)
	require.True(t, scope.Allows(scope.Pin(first), "two.example"))
	require.False(t, scope.Allows(pin, "one.example"))
}

func TestHTTPOriginsRequireOneCompleteAddressAnswer(t *testing.T) {
	addr6 := netip.MustParseAddr("2001:db8::1")
	q, reply := originAnswer(t, "api.example", dns.TypeAAAA, "api.example. 20 IN AAAA 2001:db8::1")
	_, ips := forwardOrigins(q, reply)
	require.Equal(t, 20*time.Second, ips[addr6])
	for _, mutate := range []func(*dns.Msg){
		func(m *dns.Msg) { m.Truncated = true },
		func(m *dns.Msg) { m.Rcode = dns.RcodeNameError },
		func(m *dns.Msg) { m.Question = append(m.Question, m.Question[0]) },
		func(m *dns.Msg) { m.Question[0].Name = "different.example." },
		func(m *dns.Msg) { m.Question[0].Qtype = dns.TypeA },
		func(m *dns.Msg) { m.Answer[0].Header().Ttl = 0 },
		func(m *dns.Msg) { m.Extra, m.Answer = m.Answer, nil },
	} {
		candidate := reply.Copy()
		mutate(candidate)
		_, ips := forwardOrigins(q, candidate)
		require.Empty(t, ips)
	}
	for _, records := range [][]string{
		{"api.example. 60 IN CNAME backend.example.", "backend.example. 60 IN CNAME api.example."},
		{"api.example. 60 IN CNAME first.example.", "api.example. 60 IN CNAME second.example.", "first.example. 60 IN A 192.0.2.4"},
		{"api.example. 60 IN CNAME first.example.", "api.example. 60 IN A 192.0.2.4"},
	} {
		q, reply := originAnswer(t, "api.example", dns.TypeA, records...)
		_, ips := forwardOrigins(q, reply)
		require.Empty(t, ips)
	}
}

type failedOriginReply struct{ fakeRespWriter }

func (*failedOriginReply) WriteMsg(*dns.Msg) error { return errors.New("reply failed") }

func TestHTTPOriginsObserveDeliveredPolicyAnswersOnly(t *testing.T) {
	proxy := selectorProxy(t)
	first, second := NewHTTPOrigins(), NewHTTPOrigins()
	var reject bool
	proxy.SetQueryPolicySelector(func(remote netip.Addr) (*QueryPolicy, string) {
		evidence := first
		if remote.String() == "10.0.0.6" {
			evidence = second
		}
		return &QueryPolicy{Policy: &policy.NetworkPolicy{DefaultAction: policy.ActionAllow}, HTTPOrigins: evidence,
			OnResolved: func(string, []nftables.ResolvedIP) error {
				if reject {
					return errors.New("no lease")
				}
				return nil
			}}, ""
	})
	addr := netip.MustParseAddrPort("1.2.3.4:80")
	ask := func(ip string, failReply bool) {
		w := fakeRespWriter{remote: addrFromIP(ip)}
		var writer dns.ResponseWriter = &w
		if failReply {
			writer = &failedOriginReply{w}
		}
		proxy.serveDNS(writer, new(dns.Msg).SetQuestion("example.com.", dns.TypeA))
	}
	ask("10.0.0.5", false)
	require.True(t, first.Allows(first.Pin(addr), "example.com"))
	require.False(t, second.Allows(second.Pin(addr), "example.com"))
	ask("10.0.0.6", true)
	require.False(t, second.Allows(second.Pin(addr), "example.com"))
	reject = true
	ask("10.0.0.6", false)
	require.False(t, second.Allows(second.Pin(addr), "example.com"))
}
