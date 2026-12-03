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
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/telemetry"
)

func TestProxyUpdatePolicy(t *testing.T) {
	proxy, err := New(nil, "127.0.0.1:15353", nil, nil)
	require.NoError(t, err, "init proxy")

	require.NotNil(t, proxy.CurrentPolicy(), "expected default deny policy (non-nil)")
	require.Equal(t, policy.ActionDeny, proxy.CurrentPolicy().Evaluate("example.com."), "expected default deny")

	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
	require.NoError(t, err, "parse policy")

	proxy.UpdatePolicy(pol)
	require.NotNil(t, proxy.CurrentPolicy(), "expected policy after update")
	require.Equal(t, policy.ActionAllow, proxy.CurrentPolicy().Evaluate("example.com."), "policy evaluation mismatch")

	proxy.UpdatePolicy(nil)
	require.NotNil(t, proxy.CurrentPolicy(), "expected default deny policy after clearing")
	require.Equal(t, policy.ActionDeny, proxy.CurrentPolicy().Evaluate("example.com."), "expected default deny after clearing")
}

func TestProxyAlwaysOverlayPrecedence(t *testing.T) {
	deny, err := policy.ParseValidatedEgressRule(policy.ActionDeny, "nope.test")
	require.NoError(t, err)
	pol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"nope.test"}]}`)
	require.NoError(t, err)
	proxy, err := New(pol, "127.0.0.1:15353", []policy.EgressRule{deny}, nil)
	require.NoError(t, err)
	require.Equal(t, policy.ActionAllow, proxy.CurrentPolicy().Evaluate("nope.test."), "user policy without overlay")
	require.Equal(t, policy.ActionDeny, proxy.effectivePolicy.Evaluate("nope.test."), "effective policy includes always deny")
}

func TestClosedDNSDoesNotForwardWildcardQueries(t *testing.T) {
	t.Setenv(constants.EnvNameserverExempt, "127.0.0.1")
	resetNameserverExemptCache(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		connection, err := listener.Accept()
		if err == nil {
			_ = connection.Close()
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	forwarded := make(chan *dns.Msg, 8)
	upstream := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		forwarded <- r.Copy()
		resp := new(dns.Msg)
		resp.SetReply(r)
		if r.Question[0].Qtype == dns.TypeA {
			address := "203.0.113.7"
			if r.Question[0].Name == "free.example.com." {
				address = "127.0.0.1"
			}
			resp.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP(address)}}
		}
		_ = w.WriteMsg(resp)
	})}
	started := make(chan struct{})
	upstream.NotifyStartedFunc = func() { close(started) }
	go func() { _ = upstream.ActivateAndServe() }()
	t.Cleanup(func() { _ = upstream.Shutdown() })
	<-started

	pol, err := policy.ParsePolicy(`{"dnsMode":"closed","defaultAction":"deny","egress":[
		{"action":"deny","target":"blocked.example.com"},
		{"action":"allow","target":"exact.example.com"},
		{"action":"allow","target":"*.example.com"}
	]}`)
	require.NoError(t, err)
	proxy := &Proxy{upstreams: []string{conn.LocalAddr().String()}, activeUpstreams: []string{conn.LocalAddr().String()}, upstreamExchangeTimeout: time.Second}
	proxy.UpdatePolicy(pol)
	for _, tc := range []struct {
		host    string
		qtype   uint16
		rcode   int
		address string
	}{
		{"free.example.com.", dns.TypeA, dns.RcodeSuccess, closedDNSIPv4},
		{"free.example.com.", dns.TypeAAAA, dns.RcodeSuccess, closedDNSIPv6},
		{"free.example.com.", dns.TypeTXT, dns.RcodeRefused, ""},
		{"blocked.example.com.", dns.TypeA, dns.RcodeNameError, ""},
		{"blocked.example.com.", dns.TypeTXT, dns.RcodeRefused, ""},
		{"exact.example.com.", dns.TypeA, dns.RcodeSuccess, "203.0.113.7"},
	} {
		w := &fakeRespWriter{remote: addrFromIP("10.0.0.5")}
		q := new(dns.Msg)
		q.SetQuestion(tc.host, tc.qtype)
		proxy.serveDNS(w, q)
		require.Len(t, w.msgs, 1)
		require.Equal(t, tc.rcode, w.msgs[0].Rcode, tc.host)
		if tc.address != "" {
			require.Len(t, w.msgs[0].Answer, 1)
			switch answer := w.msgs[0].Answer[0].(type) {
			case *dns.A:
				require.Equal(t, tc.address, answer.A.String())
			case *dns.AAAA:
				require.Equal(t, tc.address, answer.AAAA.String())
			default:
				t.Fatalf("unexpected DNS answer %T", answer)
			}
		}
	}
	require.Equal(t, "exact.example.com.", (<-forwarded).Question[0].Name)
	select {
	case query := <-forwarded:
		t.Fatalf("unexpected upstream query: %s", query.Question[0].Name)
	default:
	}
	multi := new(dns.Msg)
	multi.SetQuestion("exact.example.com.", dns.TypeA)
	multi.Question = append(multi.Question, dns.Question{Name: "free.example.com.", Qtype: dns.TypeA, Qclass: dns.ClassINET})
	w := &fakeRespWriter{remote: addrFromIP("10.0.0.5")}
	proxy.serveDNS(w, multi)
	require.Equal(t, dns.RcodeRefused, w.msgs[0].Rcode)
	select {
	case query := <-forwarded:
		t.Fatalf("multi-question packet reached upstream: %v", query.Question)
	default:
	}
	withExtra := new(dns.Msg)
	withExtra.SetQuestion("ExAcT.Example.Com.", dns.TypeA)
	withExtra.Extra = []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: "free.example.com.", Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{"secret"}}}
	w = &fakeRespWriter{remote: addrFromIP("10.0.0.5")}
	proxy.serveDNS(w, withExtra)
	require.Equal(t, dns.RcodeSuccess, w.msgs[0].Rcode)
	clean := <-forwarded
	require.Equal(t, "exact.example.com.", clean.Question[0].Name)
	require.Equal(t, "ExAcT.Example.Com.", w.msgs[0].Question[0].Name)
	require.Empty(t, clean.Answer)
	require.Empty(t, clean.Ns)
	for _, rr := range clean.Extra {
		require.IsType(t, &dns.OPT{}, rr, "only proxy-added EDNS0 may be forwarded")
	}
	proxy.SetInfraDomain("infra.example.com", nil)
	infra := new(dns.Msg)
	infra.SetQuestion("infra.example.com.", dns.TypeA)
	infra.Extra = withExtra.Extra
	w = &fakeRespWriter{remote: addrFromIP("10.0.0.5")}
	proxy.serveDNS(w, infra)
	require.Equal(t, dns.RcodeSuccess, w.msgs[0].Rcode)
	clean = <-forwarded
	require.Equal(t, "infra.example.com.", clean.Question[0].Name)
	for _, rr := range clean.Extra {
		require.IsType(t, &dns.OPT{}, rr)
	}
	require.Nil(t, proxy.onResolved)
	_, err = proxy.ResolveClosedDomain(context.Background(), "free.example.com", port)
	require.ErrorContains(t, err, "installer unavailable")
	installed := false
	proxy.SetOnResolved(func(domain string, ips []nftables.ResolvedIP) error {
		require.Equal(t, "free.example.com", domain)
		require.Len(t, ips, 1)
		require.Equal(t, "127.0.0.1", ips[0].Addr.String())
		installed = true
		return nil
	})
	address, err := proxy.ResolveClosedDomain(context.Background(), "free.example.com", port)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", address)
	require.True(t, installed, "nft grant must precede the address returned to mitmproxy")
	_, err = proxy.ResolveClosedDomain(context.Background(), "blocked.example.com", port)
	require.ErrorContains(t, err, "denied")
}

func TestClosedDNSFallsBackToReachableIPv6(t *testing.T) {
	t.Setenv(constants.EnvUpstreamProxy, "")
	t.Setenv(constants.EnvNameserverExempt, "127.0.0.1")
	resetNameserverExemptCache(t)
	t.Cleanup(func() { resetNameserverExemptCache(t) })

	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	go func() {
		connection, err := listener.Accept()
		if err == nil {
			_ = connection.Close()
		}
	}()

	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	upstream := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		response := new(dns.Msg)
		response.SetReply(r)
		if r.Question[0].Qtype == dns.TypeA {
			response.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP("127.0.0.2")}}
		} else {
			response.Answer = []dns.RR{&dns.AAAA{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 60}, AAAA: net.ParseIP("::1")}}
		}
		_ = w.WriteMsg(response)
	})}
	started := make(chan struct{})
	upstream.NotifyStartedFunc = func() { close(started) }
	go func() { _ = upstream.ActivateAndServe() }()
	t.Cleanup(func() { _ = upstream.Shutdown() })
	<-started

	pol, err := policy.ParsePolicy(`{"dnsMode":"closed","defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	proxy := &Proxy{upstreams: []string{conn.LocalAddr().String()}, activeUpstreams: []string{conn.LocalAddr().String()}, upstreamExchangeTimeout: time.Second}
	proxy.UpdatePolicy(pol)
	var installed []nftables.ResolvedIP
	proxy.SetOnResolved(func(_ string, ips []nftables.ResolvedIP) error {
		installed = append([]nftables.ResolvedIP(nil), ips...)
		return nil
	})
	address, err := proxy.ResolveClosedDomain(context.Background(), "free.example.com", port)
	require.NoError(t, err)
	require.Equal(t, "::1", address)
	require.Len(t, installed, 2, "both resolved families need a lease before probing")
	require.NoError(t, listener.Close())
	_, err = proxy.ResolveClosedDomain(context.Background(), "free.example.com", port)
	require.ErrorContains(t, err, "no reachable closed DNS address")
}

func TestClosedDNSGatewayOwnsResolution(t *testing.T) {
	t.Setenv(constants.EnvUpstreamProxy, "http://gateway.example.com:3128")
	pol, err := policy.ParsePolicy(`{"dnsMode":"closed","defaultAction":"deny","egress":[{"action":"allow","target":"*.example.com"}]}`)
	require.NoError(t, err)
	proxy := &Proxy{}
	proxy.UpdatePolicy(pol)
	address, err := proxy.ResolveClosedDomain(context.Background(), "free.example.com", 443)
	require.NoError(t, err)
	require.Equal(t, "free.example.com", address)
	_, err = proxy.ResolveClosedDomain(context.Background(), "free.example.com", 0)
	require.ErrorContains(t, err, "invalid closed DNS port")
	_, err = proxy.ResolveClosedDomain(context.Background(), "denied.example.org", 443)
	require.ErrorContains(t, err, "policy denied")
}

func TestExtractResolvedIPs(t *testing.T) {
	msg := new(dns.Msg)
	msg.Answer = []dns.RR{
		&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Ttl: 120}, A: net.ParseIP("1.2.3.4")},
		&dns.AAAA{Hdr: dns.RR_Header{Name: "example.com.", Ttl: 60}, AAAA: net.ParseIP("2001:db8::1")},
		&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Ttl: 90}, A: net.ParseIP("5.6.7.8")},
	}
	ips := extractResolvedIPs(msg)
	require.Len(t, ips, 3, "expected 3 IPs")
	// Order follows Answer; check first A and AAAA
	require.Equal(t, "1.2.3.4", ips[0].Addr.String(), "first IP mismatch")
	require.Equal(t, 120*time.Second, ips[0].TTL, "first IP TTL mismatch")
	require.Equal(t, "2001:db8::1", ips[1].Addr.String(), "second IP mismatch")
	require.Equal(t, 60*time.Second, ips[1].TTL, "second IP TTL mismatch")
	require.Equal(t, "5.6.7.8", ips[2].Addr.String(), "third IP mismatch")
	require.Equal(t, 90*time.Second, ips[2].TTL, "third IP TTL mismatch")
}

func TestExtractResolvedIPs_EmptyOrNil(t *testing.T) {
	require.Nil(t, extractResolvedIPs(nil), "nil msg: expected nil")
	msg := new(dns.Msg)
	require.Nil(t, extractResolvedIPs(msg), "empty answer: expected nil")
	msg.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: "x."}, Target: "y."}}
	require.Nil(t, extractResolvedIPs(msg), "CNAME only: expected nil")
}

func TestForwardAddsEDNS0BufferSize(t *testing.T) {
	t.Cleanup(func() { resetNameserverExemptCache(t) })
	t.Setenv(constants.EnvNameserverExempt, "127.0.0.1")
	resetNameserverExemptCache(t)

	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	seen := make(chan uint16, 1)
	server := &dns.Server{
		PacketConn: conn,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
			opt := r.IsEdns0()
			require.NotNil(t, opt)
			seen <- opt.UDPSize()

			resp := new(dns.Msg)
			resp.SetReply(r)
			resp.Answer = []dns.RR{
				&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP("1.2.3.4")},
			}
			_ = w.WriteMsg(resp)
		}),
	}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })

	proxy := &Proxy{
		upstreams:               []string{conn.LocalAddr().String()},
		activeUpstreams:         []string{conn.LocalAddr().String()},
		upstreamExchangeTimeout: time.Second,
	}
	query := new(dns.Msg)
	query.SetQuestion("example.com.", dns.TypeA)

	resp, failure, err := proxy.forward(query, "udp")
	require.NoError(t, err)
	require.Empty(t, failure, "a successful forward must not report a failure reason")
	require.Len(t, resp.Answer, 1)
	require.Equal(t, uint16(4096), <-seen)
}

func TestResolveDomain(t *testing.T) {
	t.Setenv(constants.EnvNameserverExempt, "127.0.0.1")
	resetNameserverExemptCache(t)
	t.Cleanup(func() { resetNameserverExemptCache(t) })
	for _, outcome := range []string{"success", "servfail", "truncated", "negative", "mixed-negative", "timeout"} {
		t.Run(outcome, func(t *testing.T) {
			conn, err := net.ListenPacket("udp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			server := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(writer dns.ResponseWriter, query *dns.Msg) {
				response := new(dns.Msg)
				response.SetReply(query)
				if outcome == "negative" {
					response.Rcode = dns.RcodeNameError
				} else if query.Question[0].Qtype == dns.TypeA {
					response.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 40}, A: net.ParseIP("192.0.2.1")}}
				} else {
					switch outcome {
					case "success":
						response.Answer = []dns.RR{&dns.AAAA{Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 50}, AAAA: net.ParseIP("2001:db8::1")}}
					case "servfail":
						response.Rcode = dns.RcodeServerFailure
					case "truncated":
						response.Truncated = true
					case "mixed-negative":
						response.Rcode = dns.RcodeNameError
					case "timeout":
						return
					}
				}
				_ = writer.WriteMsg(response)
			})}
			ready := make(chan struct{})
			server.NotifyStartedFunc = func() { close(ready) }
			go func() { _ = server.ActivateAndServe() }()
			t.Cleanup(func() { _ = server.Shutdown() })
			<-ready
			proxy := &Proxy{upstreams: []string{conn.LocalAddr().String()}, upstreamExchangeTimeout: 5 * time.Second}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			started := time.Now()
			ips, err := proxy.ResolveDomain(ctx, "example.com")
			require.Less(t, time.Since(started), 2*time.Second, "caller deadline must bound upstream exchange")
			switch outcome {
			case "success":
				require.NoError(t, err)
				require.Equal(t, []nftables.ResolvedIP{
					{Addr: netip.MustParseAddr("192.0.2.1"), TTL: 40 * time.Second},
					{Addr: netip.MustParseAddr("2001:db8::1"), TTL: 50 * time.Second},
				}, ips)
			case "negative":
				require.NoError(t, err)
				require.Empty(t, ips)
			default:
				require.Error(t, err)
				require.Empty(t, ips, "partial A results must not renew after AAAA fails")
			}
		})
	}
}

// A failed lookup has to be classifiable: serveDNS turns the reason into the
// egress.dns.query.failed_total attribute, which is the only signal an operator gets that
// resolution is broken rather than merely denied by policy.
func TestForwardClassifiesFailures(t *testing.T) {
	t.Run("no upstreams configured", func(t *testing.T) {
		proxy := &Proxy{upstreamExchangeTimeout: time.Second}
		query := new(dns.Msg)
		query.SetQuestion("example.com.", dns.TypeA)

		resp, failure, err := proxy.forward(query, "udp")

		require.Error(t, err)
		require.Nil(t, resp)
		require.Equal(t, telemetry.DNSFailureNoUpstreams, failure)
	})

	t.Run("every upstream unreachable", func(t *testing.T) {
		// Exempt loopback so the dialer skips SO_MARK: without CAP_NET_ADMIN it fails with
		// EPERM, which would classify as upstream_error for the wrong reason.
		t.Setenv(constants.EnvNameserverExempt, "127.0.0.1")
		resetNameserverExemptCache(t)

		// Port 1 on loopback: nothing listens, so the exchange fails rather than timing out.
		proxy := &Proxy{
			upstreams:               []string{"127.0.0.1:1"},
			activeUpstreams:         []string{"127.0.0.1:1"},
			upstreamExchangeTimeout: 200 * time.Millisecond,
		}
		query := new(dns.Msg)
		query.SetQuestion("example.com.", dns.TypeA)

		resp, failure, err := proxy.forward(query, "udp")

		require.Error(t, err)
		require.Nil(t, resp)
		require.Equal(t, telemetry.DNSFailureUpstreamError, failure)
	})

	t.Run("upstream answers with a failover rcode", func(t *testing.T) {
		t.Setenv(constants.EnvNameserverExempt, "127.0.0.1")
		resetNameserverExemptCache(t)

		conn, err := net.ListenPacket("udp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		server := &dns.Server{
			PacketConn: conn,
			Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
				resp := new(dns.Msg)
				resp.SetRcode(r, dns.RcodeServerFailure)
				_ = w.WriteMsg(resp)
			}),
		}
		started := make(chan struct{})
		server.NotifyStartedFunc = func() { close(started) }
		go func() { _ = server.ActivateAndServe() }()
		t.Cleanup(func() { _ = server.Shutdown() })
		<-started

		proxy := &Proxy{
			upstreams:               []string{conn.LocalAddr().String()},
			activeUpstreams:         []string{conn.LocalAddr().String()},
			upstreamExchangeTimeout: time.Second,
		}
		query := new(dns.Msg)
		query.SetQuestion("example.com.", dns.TypeA)

		resp, failure, err := proxy.forward(query, "udp")

		require.Error(t, err, "SERVFAIL from the only upstream must exhaust the chain")
		require.Nil(t, resp)
		require.Equal(t, telemetry.DNSFailureRcode, failure)
	})
}

// failingRespWriter records every reply attempt and always fails the write, so
// the serveDNS stages can be exercised end to end on their error path.
type failingRespWriter struct {
	fakeRespWriter
	attempts int
}

func (w *failingRespWriter) WriteMsg(m *dns.Msg) error {
	w.attempts++
	return errors.New("simulated reply write failure")
}

// newFailingWriter returns a writer whose replies always fail, seen from ip.
func newFailingWriter(ip string) *failingRespWriter {
	return &failingRespWriter{fakeRespWriter: fakeRespWriter{remote: addrFromIP(ip)}}
}

// A handled query whose reply write fails used to be indistinguishable from an
// unhandled one: every WriteMsg error in serveDNS was swallowed (issue #1704).
// writeReply must attempt the write exactly once on every decision stage so the
// failure is observable instead of silently lost.
func TestServeDNSReplyWriteFailuresAreSurfaced(t *testing.T) {
	newQuery := func() *dns.Msg {
		q := new(dns.Msg)
		q.SetQuestion("example.com.", dns.TypeA)
		return q
	}

	t.Run("deny", func(t *testing.T) {
		proxy := &Proxy{
			effectivePolicy: policy.DefaultDenyPolicy(),
			userPolicy:      policy.DefaultDenyPolicy(),
		}
		w := newFailingWriter("10.0.0.9")
		proxy.serveDNS(w, newQuery())
		require.Equal(t, 1, w.attempts, "deny reply must be attempted exactly once")
	})

	t.Run("unknown source", func(t *testing.T) {
		proxy := &Proxy{
			effectivePolicy: policy.DefaultDenyPolicy(),
			userPolicy:      policy.DefaultDenyPolicy(),
		}
		proxy.SetQueryPolicySelector(func(netip.Addr) (*QueryPolicy, string) { return nil, "" })
		w := newFailingWriter("10.0.0.9")
		proxy.serveDNS(w, newQuery())
		require.Equal(t, 1, w.attempts, "fail-closed reply must be attempted exactly once")
	})

	t.Run("upstream error", func(t *testing.T) {
		// Exempt loopback so the dialer skips SO_MARK (see TestForwardClassifiesFailures).
		t.Setenv(constants.EnvNameserverExempt, "127.0.0.1")
		resetNameserverExemptCache(t)

		proxy := &Proxy{
			upstreams:               []string{"127.0.0.1:1"},
			activeUpstreams:         []string{"127.0.0.1:1"},
			upstreamExchangeTimeout: 200 * time.Millisecond,
		}
		w := newFailingWriter("10.0.0.9")
		proxy.serveDNS(w, newQuery())
		require.Equal(t, 1, w.attempts, "SERVFAIL reply must be attempted exactly once")
	})

	t.Run("answer after allow decision", func(t *testing.T) {
		proxy := selectorProxy(t)
		allowPol, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"}]}`)
		require.NoError(t, err)
		proxy.SetQueryPolicySelector(func(netip.Addr) (*QueryPolicy, string) {
			return &QueryPolicy{Policy: allowPol}, ""
		})
		w := newFailingWriter("10.0.0.9")
		proxy.serveDNS(w, newQuery())
		require.Equal(t, 1, w.attempts, "answer reply must be attempted exactly once")
	})
}

func TestSetOnResolved(t *testing.T) {
	proxy, err := New(policy.DefaultDenyPolicy(), "", nil, nil)
	require.NoError(t, err)
	proxy.SetOnResolved(func(_ string, _ []nftables.ResolvedIP) error { return nil })
	require.NotNil(t, proxy.onResolved, "SetOnResolved did not set callback")
	proxy.SetOnResolved(nil)
	require.Nil(t, proxy.onResolved, "SetOnResolved(nil) did not clear callback")
}

func TestMaybeNotifyResolved_CallsCallbackWhenAOrAAAA(t *testing.T) {
	proxy, err := New(policy.DefaultDenyPolicy(), "", nil, nil)
	require.NoError(t, err)
	ch := make(chan struct {
		domain string
		ips    []nftables.ResolvedIP
	}, 1)
	proxy.SetOnResolved(func(domain string, ips []nftables.ResolvedIP) error {
		ch <- struct {
			domain string
			ips    []nftables.ResolvedIP
		}{domain, ips}
		return nil
	})

	msg := new(dns.Msg)
	msg.Answer = []dns.RR{
		&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Ttl: 120}, A: net.ParseIP("1.2.3.4")},
	}
	require.NoError(t, proxy.maybeNotifyResolved("example.com.", msg))

	select {
	case got := <-ch:
		require.Equal(t, "example.com.", got.domain, "domain mismatch")
		require.Len(t, got.ips, 1, "expected one resolved IP")
		require.Equal(t, "1.2.3.4", got.ips[0].Addr.String(), "resolved IP mismatch")
	case <-time.After(2 * time.Second):
		require.FailNow(t, "callback was not invoked")
	}
}

func TestMaybeNotifyResolved_NoCallWhenOnResolvedNil(t *testing.T) {
	proxy, err := New(policy.DefaultDenyPolicy(), "", nil, nil)
	require.NoError(t, err)
	msg := new(dns.Msg)
	msg.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "x.", Ttl: 60}, A: net.ParseIP("10.0.0.1")}}
	require.NoError(t, proxy.maybeNotifyResolved("x.", msg))
}

func TestMaybeNotifyResolved_NoCallWhenNoAOrAAAA(t *testing.T) {
	proxy, err := New(policy.DefaultDenyPolicy(), "", nil, nil)
	require.NoError(t, err)
	ch := make(chan struct {
		domain string
		ips    []nftables.ResolvedIP
	}, 1)
	proxy.SetOnResolved(func(domain string, ips []nftables.ResolvedIP) error {
		ch <- struct {
			domain string
			ips    []nftables.ResolvedIP
		}{domain, ips}
		return nil
	})

	msg := new(dns.Msg)
	msg.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: "x."}, Target: "y."}}
	require.NoError(t, proxy.maybeNotifyResolved("x.", msg))

	select {
	case <-ch:
		require.FailNow(t, "callback should not be invoked when resp has no A/AAAA")
	case <-time.After(200 * time.Millisecond):
		// Expected: no callback
	}
}

func TestMaybeNotifyResolved_ReturnsInstallationError(t *testing.T) {
	proxy := &Proxy{}
	installErr := errors.New("policy installation failed")
	proxy.SetOnResolved(func(string, []nftables.ResolvedIP) error { return installErr })
	msg := &dns.Msg{Answer: []dns.RR{
		&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Ttl: 60}, A: net.ParseIP("1.2.3.4")},
	}}

	require.ErrorIs(t, proxy.maybeNotifyResolved("example.com.", msg), installErr)
}

func TestServeDNSPolicyInstallationBeforeReply(t *testing.T) {
	for _, qtype := range []uint16{dns.TypeA, dns.TypeAAAA} {
		t.Run(dns.Type(qtype).String(), func(t *testing.T) {
			for _, failInstall := range []bool{false, true} {
				name := "success"
				if failInstall {
					name = "failure"
				}
				t.Run(name, func(t *testing.T) {
					proxy := selectorProxy(t)
					allow, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
					require.NoError(t, err)
					proxy.UpdatePolicy(allow)
					entered := make(chan []nftables.ResolvedIP, 1)
					release := make(chan struct{})
					released := false
					defer func() {
						if !released {
							close(release)
						}
					}()
					proxy.SetOnResolved(func(domain string, ips []nftables.ResolvedIP) error {
						entered <- ips
						<-release
						if failInstall {
							return errors.New("policy installation failed")
						}
						return nil
					})

					conn, err := net.ListenPacket("udp", "127.0.0.1:0")
					require.NoError(t, err)
					server := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(proxy.serveDNS)}
					started := make(chan struct{})
					server.NotifyStartedFunc = func() { close(started) }
					go func() { _ = server.ActivateAndServe() }()
					t.Cleanup(func() { _ = server.Shutdown() })
					<-started

					type result struct {
						msg *dns.Msg
						err error
					}
					replies := make(chan result, 1)
					go func() {
						query := new(dns.Msg)
						query.SetQuestion("example.com.", qtype)
						client := &dns.Client{Net: "udp", Timeout: 2 * time.Second}
						reply, _, exchangeErr := client.Exchange(query, conn.LocalAddr().String())
						replies <- result{msg: reply, err: exchangeErr}
					}()

					wantIP := "1.2.3.4"
					if qtype == dns.TypeAAAA {
						wantIP = "2001:db8::1234"
					}
					select {
					case ips := <-entered:
						require.Len(t, ips, 1)
						require.Equal(t, wantIP, ips[0].Addr.String())
					case <-time.After(2 * time.Second):
						t.Fatal("policy installer did not receive the upstream answer")
					}
					select {
					case got := <-replies:
						t.Fatalf("client received a reply before installation completed: %v (%v)", got.msg, got.err)
					case <-time.After(50 * time.Millisecond):
					}
					close(release)
					released = true
					select {
					case got := <-replies:
						require.NoError(t, got.err)
						require.NotNil(t, got.msg)
						if failInstall {
							require.Equal(t, dns.RcodeServerFailure, got.msg.Rcode)
							require.Empty(t, got.msg.Answer, "failed grants must not expose usable addresses")
							require.Empty(t, got.msg.Ns)
							require.Empty(t, got.msg.Extra)
						} else {
							require.Equal(t, dns.RcodeSuccess, got.msg.Rcode)
							require.Len(t, got.msg.Answer, 1)
							switch rr := got.msg.Answer[0].(type) {
							case *dns.A:
								require.Equal(t, wantIP, rr.A.String())
							case *dns.AAAA:
								require.Equal(t, wantIP, rr.AAAA.String())
							default:
								t.Fatalf("unexpected address answer: %T", rr)
							}
						}
					case <-time.After(2 * time.Second):
						t.Fatal("client did not receive a reply after installation completed")
					}
				})
			}
		})
	}
}

func TestProxyShouldSkipOutboundLog_Default(t *testing.T) {
	p := &Proxy{}
	require.False(t, p.shouldSkipOutboundLog("metadata.internal"),
		"default (no SetLogSkip call) must preserve current behavior: log every outbound")
}

func TestProxyShouldSkipOutboundLog_MatchesAndMisses(t *testing.T) {
	p := &Proxy{}
	p.SetLogSkip([]string{"metadata.internal", "*.cluster.local"})

	require.True(t, p.shouldSkipOutboundLog("metadata.internal"), "exact pattern hit")
	require.True(t, p.shouldSkipOutboundLog("svc.cluster.local"), "wildcard subdomain hit")
	require.True(t, p.shouldSkipOutboundLog("METADATA.INTERNAL."), "case + trailing dot normalised")
	require.False(t, p.shouldSkipOutboundLog("cluster.local"),
		"wildcard *.cluster.local must not match bare cluster.local")
	require.False(t, p.shouldSkipOutboundLog("evil.com"), "non-listed host must not be skipped")
}

func TestProxyShouldSkipOutboundLog_ClearedByEmptyList(t *testing.T) {
	p := &Proxy{}
	p.SetLogSkip([]string{"metadata.internal"})
	require.True(t, p.shouldSkipOutboundLog("metadata.internal"))

	p.SetLogSkip(nil)
	require.False(t, p.shouldSkipOutboundLog("metadata.internal"),
		"clearing the list must re-enable logging for all hosts")
}

// forward advertises a 4096-byte EDNS0 buffer upstream; a UDP client that sent
// no OPT must still get a reply that fits in 512 bytes, with TC set, and no OPT.
func TestServeDNSFitsReplyForNonEDNSUDPClient(t *testing.T) {
	t.Cleanup(func() { resetNameserverExemptCache(t) })
	const records = 15 // about 900 bytes: under the upstream's 4096, over 512
	upstream := startLargeAnswerUpstream(t, records)
	allow, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"big.example.com"}]}`)
	require.NoError(t, err)
	proxy := &Proxy{
		upstreams:               []string{upstream},
		activeUpstreams:         []string{upstream},
		upstreamExchangeTimeout: time.Second,
		effectivePolicy:         allow,
		userPolicy:              allow,
	}
	query := new(dns.Msg)
	query.SetQuestion("big.example.com.", dns.TypeTXT)
	require.Nil(t, query.IsEdns0())

	udpClient := &fakeRespWriter{remote: &net.UDPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 5353}}
	proxy.serveDNS(udpClient, query)
	require.Len(t, udpClient.msgs, 1)
	reply := udpClient.msgs[0]
	packed, err := reply.Pack()
	require.NoError(t, err)
	require.LessOrEqual(t, len(packed), dns.MinMsgSize, "a non-EDNS UDP client only accepts 512 bytes")
	require.True(t, reply.Truncated, "dropped records must set TC so the client retries over TCP")
	require.Nil(t, reply.IsEdns0(), "no OPT record in a reply to a query that had none")

	edns := query.Copy()
	edns.SetEdns0(4096, false)
	ednsClient := &fakeRespWriter{remote: &net.UDPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 5353}}
	proxy.serveDNS(ednsClient, edns)
	require.Len(t, ednsClient.msgs, 1)
	require.False(t, ednsClient.msgs[0].Truncated, "an EDNS0 client keeps the full answer")
	require.Len(t, ednsClient.msgs[0].Answer, records)
}

// startLargeAnswerUpstream serves the same answer set over UDP and TCP on one
// port. Over UDP it truncates to the client's EDNS0 size, as resolvers do.
func startLargeAnswerUpstream(t *testing.T, records int) string {
	t.Helper()
	t.Setenv(constants.EnvNameserverExempt, "127.0.0.1")
	resetNameserverExemptCache(t)

	handler := dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		resp := new(dns.Msg)
		resp.SetReply(r)
		for i := range records {
			resp.Answer = append(resp.Answer, &dns.TXT{
				Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60},
				Txt: []string{fmt.Sprintf("record-%03d-%s", i, strings.Repeat("x", 40))},
			})
		}
		if _, udp := w.RemoteAddr().(*net.UDPAddr); udp {
			size := uint16(dns.MinMsgSize)
			if opt := r.IsEdns0(); opt != nil {
				size = opt.UDPSize()
			}
			resp.Truncate(int(size))
		}
		_ = w.WriteMsg(resp)
	})

	packetConn, listener := listenUDPAndTCPOnOnePort(t)
	for _, server := range []*dns.Server{
		{PacketConn: packetConn, Handler: handler},
		{Listener: listener, Handler: handler},
	} {
		started := make(chan struct{})
		server.NotifyStartedFunc = func() { close(started) }
		go func() { _ = server.ActivateAndServe() }()
		t.Cleanup(func() { _ = server.Shutdown() })
		<-started
	}
	return packetConn.LocalAddr().String()
}

// listenUDPAndTCPOnOnePort binds UDP and TCP on the same free port, retrying
// when the TCP side of the port the UDP socket got is already taken.
func listenUDPAndTCPOnOnePort(t *testing.T) (net.PacketConn, net.Listener) {
	t.Helper()
	for range 10 {
		packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
		require.NoError(t, err)
		listener, err := net.Listen("tcp", packetConn.LocalAddr().String())
		if err == nil {
			return packetConn, listener
		}
		_ = packetConn.Close()
	}
	t.Fatal("no port free for both UDP and TCP")
	return nil, nil
}

// A client retries over TCP after a truncated UDP answer; that retry must
// reach the upstream over TCP too, or the answer stays truncated.
func TestServeDNSForwardsTCPQueriesOverTCP(t *testing.T) {
	t.Cleanup(func() { resetNameserverExemptCache(t) })
	const records = 100
	upstream := startLargeAnswerUpstream(t, records)
	allow, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"big.example.com"}]}`)
	require.NoError(t, err)
	proxy := &Proxy{
		upstreams:               []string{upstream},
		activeUpstreams:         []string{upstream},
		upstreamExchangeTimeout: time.Second,
		effectivePolicy:         allow,
		userPolicy:              allow,
	}
	query := new(dns.Msg)
	query.SetQuestion("big.example.com.", dns.TypeTXT)

	udpClient := &fakeRespWriter{remote: &net.UDPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 5353}}
	proxy.serveDNS(udpClient, query)
	require.Len(t, udpClient.msgs, 1)
	require.True(t, udpClient.msgs[0].Truncated, "a UDP client gets the truncated answer and retries over TCP")

	tcpClient := &fakeRespWriter{remote: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 5353}}
	proxy.serveDNS(tcpClient, query)
	require.Len(t, tcpClient.msgs, 1)
	require.False(t, tcpClient.msgs[0].Truncated)
	require.Len(t, tcpClient.msgs[0].Answer, records)
}
