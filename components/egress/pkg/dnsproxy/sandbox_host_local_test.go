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
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

func startSentinelUpstream(t *testing.T, hits *atomic.Int32) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	server := &dns.Server{
		PacketConn: conn,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
			hits.Add(1)
			resp := new(dns.Msg)
			resp.SetRcode(r, dns.RcodeServerFailure)
			_ = w.WriteMsg(resp)
		}),
	}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	return conn.LocalAddr().String()
}

func TestServeDNSSandboxHostLocalIPv4(t *testing.T) {
	t.Setenv(envHostIP, "10.20.30.40")

	var upstreamHits atomic.Int32
	upstream := startSentinelUpstream(t, &upstreamHits)
	allow, err := policy.ParsePolicy(`{"defaultAction":"deny","egress":[{"action":"allow","target":"sandbox.host.local"}]}`)
	require.NoError(t, err)

	var resolved []nftables.ResolvedIP
	proxy := &Proxy{
		upstreams:               []string{upstream},
		activeUpstreams:         []string{upstream},
		upstreamExchangeTimeout: time.Second,
		effectivePolicy:         allow,
		userPolicy:              allow,
	}
	proxy.SetOnResolved(func(_ string, ips []nftables.ResolvedIP) error {
		resolved = append(resolved, ips...)
		return nil
	})

	// Case-insensitive A query resolves locally to HOST_IP.
	wA := &fakeRespWriter{remote: addrFromIP("127.0.0.1")}
	qA := new(dns.Msg)
	qA.SetQuestion("SANDBOX.HOST.LOCAL.", dns.TypeA)
	proxy.serveDNS(wA, qA)

	require.Len(t, wA.msgs, 1)
	require.Equal(t, dns.RcodeSuccess, wA.msgs[0].Rcode)
	require.True(t, wA.msgs[0].Authoritative)
	require.Len(t, wA.msgs[0].Answer, 1)
	aRec, ok := wA.msgs[0].Answer[0].(*dns.A)
	require.True(t, ok)
	require.Equal(t, "10.20.30.40", aRec.A.String())
	require.Equal(t, uint32(sandboxHostLocalTTL), aRec.Hdr.Ttl)
	require.Len(t, resolved, 1)
	require.Equal(t, "10.20.30.40", resolved[0].Addr.String())

	// AAAA query against IPv4 HOST_IP returns NODATA (NOERROR + empty answer), never hitting upstream.
	wAAAA := &fakeRespWriter{remote: addrFromIP("127.0.0.1")}
	qAAAA := new(dns.Msg)
	qAAAA.SetQuestion("sandbox.host.local.", dns.TypeAAAA)
	proxy.serveDNS(wAAAA, qAAAA)

	require.Len(t, wAAAA.msgs, 1)
	require.Equal(t, dns.RcodeSuccess, wAAAA.msgs[0].Rcode)
	require.Empty(t, wAAAA.msgs[0].Answer)
	require.Zero(t, upstreamHits.Load(), "sandbox.host.local must never be forwarded upstream")
}

func TestServeDNSSandboxHostLocalIPv6(t *testing.T) {
	t.Setenv(envHostIP, "2001:db8::42")

	var upstreamHits atomic.Int32
	upstream := startSentinelUpstream(t, &upstreamHits)
	allow, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
	require.NoError(t, err)

	proxy := &Proxy{
		upstreams:               []string{upstream},
		activeUpstreams:         []string{upstream},
		upstreamExchangeTimeout: time.Second,
		effectivePolicy:         allow,
		userPolicy:              allow,
	}

	wAAAA := &fakeRespWriter{remote: addrFromIP("127.0.0.1")}
	qAAAA := new(dns.Msg)
	qAAAA.SetQuestion("sandbox.host.local.", dns.TypeAAAA)
	proxy.serveDNS(wAAAA, qAAAA)

	require.Len(t, wAAAA.msgs, 1)
	require.Equal(t, dns.RcodeSuccess, wAAAA.msgs[0].Rcode)
	require.Len(t, wAAAA.msgs[0].Answer, 1)
	aaaaRec, ok := wAAAA.msgs[0].Answer[0].(*dns.AAAA)
	require.True(t, ok)
	require.Equal(t, "2001:db8::42", aaaaRec.AAAA.String())

	wA := &fakeRespWriter{remote: addrFromIP("127.0.0.1")}
	qA := new(dns.Msg)
	qA.SetQuestion("sandbox.host.local.", dns.TypeA)
	proxy.serveDNS(wA, qA)

	require.Len(t, wA.msgs, 1)
	require.Equal(t, dns.RcodeSuccess, wA.msgs[0].Rcode)
	require.Empty(t, wA.msgs[0].Answer)
	require.Zero(t, upstreamHits.Load())
}

func TestServeDNSSandboxHostLocalWithoutHostIPReturnsNXDOMAIN(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hostIP string
	}{
		{"unset", ""},
		{"whitespace", "   "},
		{"invalid", "not-an-ip"},
		{"zoned ipv6", "fe80::1%eth0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envHostIP, tc.hostIP)

			var upstreamHits atomic.Int32
			upstream := startSentinelUpstream(t, &upstreamHits)
			allow, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
			require.NoError(t, err)

			resolvedCalled := false
			proxy := &Proxy{
				upstreams:               []string{upstream},
				activeUpstreams:         []string{upstream},
				upstreamExchangeTimeout: time.Second,
				effectivePolicy:         allow,
				userPolicy:              allow,
			}
			proxy.SetOnResolved(func(string, []nftables.ResolvedIP) error {
				resolvedCalled = true
				return nil
			})

			for _, qtype := range []uint16{dns.TypeA, dns.TypeAAAA} {
				w := &fakeRespWriter{remote: addrFromIP("127.0.0.1")}
				q := new(dns.Msg)
				q.SetQuestion("sandbox.host.local.", qtype)
				proxy.serveDNS(w, q)

				require.Len(t, w.msgs, 1)
				require.Equal(t, dns.RcodeNameError, w.msgs[0].Rcode)
				require.Empty(t, w.msgs[0].Answer)
			}
			require.False(t, resolvedCalled)
			require.Zero(t, upstreamHits.Load(), "missing HOST_IP must fail locally without forwarding upstream")
		})
	}
}

func TestServeDNSSandboxHostLocalRespectsDenyPolicy(t *testing.T) {
	t.Setenv(envHostIP, "10.20.30.40")

	var upstreamHits atomic.Int32
	upstream := startSentinelUpstream(t, &upstreamHits)
	resolvedCalled := false
	proxy := &Proxy{
		upstreams:               []string{upstream},
		activeUpstreams:         []string{upstream},
		upstreamExchangeTimeout: time.Second,
		effectivePolicy:         policy.DefaultDenyPolicy(),
		userPolicy:              policy.DefaultDenyPolicy(),
	}
	proxy.SetOnResolved(func(string, []nftables.ResolvedIP) error {
		resolvedCalled = true
		return nil
	})

	w := &fakeRespWriter{remote: addrFromIP("127.0.0.1")}
	q := new(dns.Msg)
	q.SetQuestion("sandbox.host.local.", dns.TypeA)
	proxy.serveDNS(w, q)

	require.Len(t, w.msgs, 1)
	require.Equal(t, dns.RcodeNameError, w.msgs[0].Rcode)
	require.Empty(t, w.msgs[0].Answer)
	require.False(t, resolvedCalled)
	require.Zero(t, upstreamHits.Load())
}

func TestResolveDomainAndInfraSandboxHostLocal(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := startSentinelUpstream(t, &upstreamHits)
	proxy := &Proxy{
		upstreams:               []string{upstream},
		activeUpstreams:         []string{upstream},
		upstreamExchangeTimeout: time.Second,
	}

	t.Setenv(envHostIP, "10.20.30.40")
	ips, err := proxy.ResolveDomain(context.Background(), "sandbox.host.local")
	require.NoError(t, err)
	require.Len(t, ips, 1)
	require.Equal(t, "10.20.30.40", ips[0].Addr.String())

	infraIPs, err := proxy.ResolveInfra(context.Background(), "sandbox.host.local.")
	require.NoError(t, err)
	require.Len(t, infraIPs, 1)
	require.Equal(t, "10.20.30.40", infraIPs[0].Addr.String())

	t.Setenv(envHostIP, "")
	ips, err = proxy.ResolveDomain(context.Background(), "sandbox.host.local")
	require.NoError(t, err)
	require.Nil(t, ips)

	infraIPs, err = proxy.ResolveInfra(context.Background(), "sandbox.host.local")
	require.NoError(t, err)
	require.Nil(t, infraIPs)
	require.Zero(t, upstreamHits.Load())
}

func TestServeDNSSandboxHostLocalInfraDomain(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := startSentinelUpstream(t, &upstreamHits)
	sandboxResolved := false
	proxy := &Proxy{
		upstreams:               []string{upstream},
		activeUpstreams:         []string{upstream},
		upstreamExchangeTimeout: time.Second,
		effectivePolicy:         policy.DefaultDenyPolicy(),
		userPolicy:              policy.DefaultDenyPolicy(),
	}
	proxy.SetOnResolved(func(string, []nftables.ResolvedIP) error {
		sandboxResolved = true
		return nil
	})

	var infraIPs []nftables.ResolvedIP
	proxy.SetInfraDomain("sandbox.host.local", func(_ string, ips []nftables.ResolvedIP) {
		infraIPs = append(infraIPs, ips...)
	})

	// With HOST_IP set, infra registration receives the local IP without touching upstream or sandbox policy.
	t.Setenv(envHostIP, "10.20.30.40")
	w := &fakeRespWriter{remote: addrFromIP("127.0.0.1")}
	q := new(dns.Msg)
	q.SetQuestion("sandbox.host.local.", dns.TypeA)
	proxy.serveDNS(w, q)

	require.Len(t, w.msgs, 1)
	require.Equal(t, dns.RcodeSuccess, w.msgs[0].Rcode)
	require.Len(t, infraIPs, 1)
	require.Equal(t, "10.20.30.40", infraIPs[0].Addr.String())
	require.False(t, sandboxResolved)

	// Without HOST_IP, local NXDOMAIN leaves the infra callback untouched.
	infraIPs = nil
	t.Setenv(envHostIP, "")
	wMissing := &fakeRespWriter{remote: addrFromIP("127.0.0.1")}
	proxy.serveDNS(wMissing, q)

	require.Len(t, wMissing.msgs, 1)
	require.Equal(t, dns.RcodeNameError, wMissing.msgs[0].Rcode)
	require.Empty(t, infraIPs)
	require.Zero(t, upstreamHits.Load())
}
