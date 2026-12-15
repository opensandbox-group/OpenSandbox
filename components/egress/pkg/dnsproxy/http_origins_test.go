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
	"runtime"
	"sync/atomic"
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

func TestHTTPOriginsWithdrawalsOnly(t *testing.T) {
	scope := NewHTTPOrigins()
	limited := scope.WithdrawalsOnly()
	addr := netip.MustParseAddrPort("192.0.2.1:80")
	replacement := netip.MustParseAddrPort("192.0.2.2:80")
	q, reply := originAnswer(t, "api.example", dns.TypeA, "api.example. 60 IN A 192.0.2.1")
	scope.observe(q, reply, scope.now())
	pin := scope.Pin(addr)
	require.True(t, scope.Allows(pin, "api.example"))
	require.False(t, limited.Allows(pin, "api.example"))
	require.False(t, scope.Allows(limited.Pin(addr), "api.example"))

	q, reply = originAnswer(t, "api.example", dns.TypeA, "api.example. 60 IN A 192.0.2.2")
	proxy := new(Proxy)
	proxy.writeForwardedReply(&failedOriginReply{fakeRespWriter{remote: addrFromIP("127.0.0.1")}}, q, reply, limited, scope.now())
	require.True(t, scope.Allows(pin, "api.example"))
	proxy.writeForwardedReply(&fakeRespWriter{}, q, reply, limited, scope.now())
	require.False(t, scope.Allows(pin, "api.example"))
	require.False(t, scope.Allows(scope.Pin(replacement), "api.example"))

	// A name first seen while grants were withheld still makes a later
	// authorized answer for the same address ambiguous.
	q, reply = originAnswer(t, "other.example", dns.TypeA, "other.example. 60 IN A 192.0.2.2")
	scope.observe(q, reply, scope.now())
	require.False(t, scope.Allows(scope.Pin(replacement), "other.example"))
}

func TestHTTPOriginsWithheldRefreshDoesNotExtendGrant(t *testing.T) {
	scope := NewHTTPOrigins()
	now := time.Unix(1000, 0)
	scope.now = func() time.Time { return now }
	dest := netip.MustParseAddrPort("192.0.2.1:80")
	q, reply := originAnswer(t, "api.example", dns.TypeA, "api.example. 10 IN A 192.0.2.1")
	scope.observe(q, reply, now)
	pin := scope.Pin(dest)
	now = now.Add(5 * time.Second)
	scope.WithdrawalsOnly().observe(q, reply, now)
	require.True(t, scope.Allows(pin, "api.example"))
	now = now.Add(5 * time.Second)
	require.False(t, scope.Allows(pin, "api.example"))
	require.False(t, scope.Allows(scope.Pin(dest), "api.example"))
	scope.observe(q, reply, now)
	require.True(t, scope.Allows(scope.Pin(dest), "api.example"))
	require.False(t, scope.Allows(pin, "api.example"))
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
	duringOverflow := now.Add(time.Second)
	now = now.Add(298 * time.Second)
	require.True(t, scope.Allows(scope.Pin(first), "two.example"))
	require.False(t, scope.Allows(pin, "one.example"))
	require.Equal(t, HTTPOriginDenied, scope.CheckAt(first, "two.example", duringOverflow.UnixNano()))
	require.Equal(t, runtime.GOOS == "linux", scope.CheckAt(first, "two.example", now.UnixNano()) == HTTPOriginAllowed)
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

func TestHTTPOriginsNonAddressNXDOMAIN(t *testing.T) {
	for _, typ := range []uint16{dns.TypeTXT, dns.TypeHTTPS} {
		t.Run(dns.TypeToString[typ], func(t *testing.T) {
			scope := NewHTTPOrigins()
			host := "api.example"
			v4 := netip.MustParseAddrPort("192.0.2.1:80")
			v6 := netip.MustParseAddrPort("[2001:db8::1]:80")
			q, a := originAnswer(t, host, dns.TypeA, "api.example. 60 IN A 192.0.2.1")
			scope.observe(q, a, scope.now())
			q, a = originAnswer(t, host, dns.TypeAAAA, "api.example. 60 IN AAAA 2001:db8::1")
			scope.observe(q, a, scope.now())
			pins := []HTTPDestination{scope.Pin(v4), scope.Pin(v6)}
			q, a = originAnswer(t, host, typ)
			scope.observe(q, a, scope.now()) // NODATA only applies to the requested RRtype.
			for _, pin := range pins {
				require.True(t, scope.Allows(pin, host))
			}
			a.SetRcode(q, dns.RcodeNameError)
			scope.observe(q, a, scope.now())
			for _, pin := range append(pins, scope.Pin(v4), scope.Pin(v6)) {
				require.False(t, scope.Allows(pin, host))
			}
		})
	}
}

type blockingOriginWriter struct {
	fakeRespWriter
	written chan struct{}
	resume  chan struct{}
}

func (w *blockingOriginWriter) WriteMsg(m *dns.Msg) error {
	err := w.fakeRespWriter.WriteMsg(m)
	close(w.written)
	<-w.resume
	return err
}

func TestHTTPOriginsOrderConcurrentReplies(t *testing.T) {
	scope := NewHTTPOrigins()
	proxy := new(Proxy)
	host := "api.example"
	q1, first := originAnswer(t, host, dns.TypeA, "api.example. 60 IN A 192.0.2.1")
	q2, second := originAnswer(t, host, dns.TypeA, "api.example. 60 IN A 192.0.2.2")
	writer := &blockingOriginWriter{written: make(chan struct{}), resume: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		proxy.writeForwardedReply(writer, q1, first, scope, scope.now())
	}()
	<-writer.written
	started, finished := make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		defer close(finished)
		proxy.writeForwardedReply(&fakeRespWriter{}, q2, second, scope, scope.now())
	}()
	<-started
	select {
	case <-finished:
		t.Error("replacement finished while the first publication was still in progress")
	case <-time.After(50 * time.Millisecond):
	}
	close(writer.resume)
	<-done
	<-finished
	require.False(t, scope.Allows(scope.Pin(netip.MustParseAddrPort("192.0.2.1:80")), host))
	require.True(t, scope.Allows(scope.Pin(netip.MustParseAddrPort("192.0.2.2:80")), host))
}

func TestHTTPOriginsGrantStartsAtConfirmedWrite(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cross-process accept timestamps use Linux CLOCK_BOOTTIME")
	}
	scope := NewHTTPOrigins()
	var nanos atomic.Int64
	nanos.Store(100)
	sampled := make(chan struct{}, 1)
	scope.now = func() time.Time {
		now := time.Unix(0, nanos.Load())
		select {
		case sampled <- struct{}{}:
		default:
		}
		return now
	}
	q, reply := originAnswer(t, "api.example", dns.TypeA, "api.example. 10 IN A 192.0.2.8")
	w := &blockingOriginWriter{written: make(chan struct{}), resume: make(chan struct{})}
	done := make(chan struct{})
	scope.mu.Lock()
	go func() {
		defer close(done)
		new(Proxy).writeForwardedReply(w, q, reply, scope, time.Unix(0, 100))
	}()
	<-w.written
	nanos.Store(200)
	close(w.resume)
	// Delay cache installation after WriteMsg returns. An accept in that
	// interval must still qualify once the confirmed grant is installed.
	select {
	case <-sampled:
	case <-time.After(time.Second):
		t.Error("grant timestamp was delayed by cache installation")
	}
	nanos.Store(300)
	scope.mu.Unlock()
	<-done
	addr := netip.MustParseAddrPort("192.0.2.8:80")
	require.Equal(t, HTTPOriginDenied, scope.CheckAt(addr, "api.example", 199))
	require.Equal(t, HTTPOriginDenied, scope.CheckAt(addr, "api.example", 200))
	require.Equal(t, HTTPOriginAllowed, scope.CheckAt(addr, "api.example", 201))
}

func TestHTTPOriginsAtAccept(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cross-process accept timestamps use Linux CLOCK_BOOTTIME")
	}
	scope := NewHTTPOrigins()
	now := time.Unix(100, 0)
	scope.now = func() time.Time { return now }
	addr := netip.MustParseAddrPort("192.0.2.8:80")
	q, answer := originAnswer(t, "api.example", dns.TypeA, "api.example. 10 IN A 192.0.2.8")
	allows := func(accepted time.Time) bool {
		return scope.CheckAt(addr, "api.example", accepted.UnixNano()) == HTTPOriginAllowed
	}

	// A withheld observation can record an alias but cannot start a grant.
	limited := scope.WithdrawalsOnly()
	limited.observe(q, answer, now)
	early := now.Add(time.Second)
	now = early.Add(time.Second)
	scope.observe(q, answer, now)
	require.False(t, allows(early))
	require.False(t, allows(now))
	now = now.Add(time.Nanosecond)
	accepted := now
	require.True(t, allows(accepted))
	require.False(t, allows(now.Add(time.Nanosecond)))
	require.Equal(t, HTTPOriginDenied, limited.CheckAt(addr, "api.example", accepted.UnixNano()))

	scope.replyMu.Lock()
	duringPublication := scope.CheckAt(addr, "api.example", accepted.UnixNano())
	scope.replyMu.Unlock()
	require.Equal(t, HTTPOriginBusy, duringPublication)
	now = now.Add(5 * time.Second)
	scope.observe(q, answer, now)
	require.True(t, allows(accepted))
	now = now.Add(5 * time.Second)
	limited.observe(q, answer, now)
	now = now.Add(5 * time.Second)
	require.False(t, allows(accepted), "a withheld refresh cannot extend the grant")
	scope.observe(q, answer, now)
	require.False(t, allows(accepted), "a new grant cannot revive a socket across an expiry gap")
	now = now.Add(time.Second)
	require.True(t, allows(now))
	scope.Revoke()
	require.False(t, allows(now))
}
