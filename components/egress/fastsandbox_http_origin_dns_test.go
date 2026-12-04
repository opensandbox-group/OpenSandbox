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

package main

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestFastSandboxHTTPOriginsPolicyMutationRevokesPin(t *testing.T) {
	// The DNS proxy caches nameserver exemptions process-wide. Isolate the
	// loopback exemption so this fixture can forward without SO_MARK on Linux.
	const childEnv = "OPENSANDBOX_TEST_HTTP_ORIGINS_DNS_CHILD"
	if os.Getenv(childEnv) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFastSandboxHTTPOriginsPolicyMutationRevokesPin$")
		cmd.Env = append(os.Environ(), childEnv+"=1", constants.EnvNameserverExempt+"=127.0.0.1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	for _, mutation := range []string{http.MethodPut, http.MethodDelete, "null binding"} {
		t.Run(mutation, func(t *testing.T) {
			s, reg, _ := fastSandboxTestServer(t)
			s.startSubjectDrainWithTLSAdmission(true)
			t.Cleanup(func() { s.subjectDrain.cancel(); <-s.subjectDrain.done })
			h := readinessReceiver(t, s)
			subj := subject.FromSandboxUID(testUID)
			source := netip.MustParseAddr("127.0.0.1")
			require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, source.String(), testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
			waitReadiness(t, s, testUID, testFenceR, testFenceA)
			body := strings.Replace(vaultCredential(), `"hosts":`, `"schemes":["http"],"hosts":`, 1)
			require.Equal(t, 201, doVault(t, s, http.MethodPost, testUID, body, "").Code)
			checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
			scope := s.httpOriginsForDNS(subj, source, reg.EffectivePolicy(subj))
			require.NotNil(t, scope)
			proxy := startOriginTestDNS(t, s, subj)
			host := "api.example.com"
			dest := netip.MustParseAddrPort("192.0.2.19:80")
			resp, _, err := new(dns.Client).Exchange(new(dns.Msg).SetQuestion(host+".", dns.TypeA), proxy)
			require.NoError(t, err)
			require.Equal(t, dns.RcodeSuccess, resp.Rcode)
			require.Len(t, resp.Answer, 1)
			var pin dnsproxy.HTTPDestination
			require.Eventually(t, func() bool {
				pin = scope.Pin(dest)
				return scope.Allows(pin, host)
			}, time.Second, 5*time.Millisecond)
			switch mutation {
			case http.MethodPut:
				require.Equal(t, 200, doPolicy(t, s, mutation, testUID, policyPutDoc(*vaultAllowPolicy(), 0, false, false), "").Code)
			case http.MethodDelete:
				require.Equal(t, 204, doPolicy(t, s, mutation, testUID, "", "").Code)
			default:
				require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, source.String(), testFenceR, testFenceA, 2, nil)).Code)
				require.Nil(t, reg.EffectivePolicy(subj))
			}
			require.False(t, scope.Allows(pin, host))
			require.False(t, scope.Allows(scope.Pin(dest), host))
		})
	}
}

func startOriginTestDNS(t *testing.T, s *fastSandboxPolicyServer, subj subject.Subject) string {
	t.Helper()
	up, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	answer := &dns.A{Hdr: dns.RR_Header{Name: "api.example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP("192.0.2.19")}
	ready := make(chan struct{})
	upstream := &dns.Server{PacketConn: up, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		reply := new(dns.Msg).SetReply(q)
		reply.Answer = []dns.RR{answer}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = upstream.ActivateAndServe() }()
	<-ready
	t.Cleanup(func() { _ = upstream.Shutdown() })
	t.Setenv(constants.EnvDNSUpstream, up.LocalAddr().String())
	port, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := port.Addr().String()
	require.NoError(t, port.Close())
	eff := s.reg.EffectivePolicy(subj)
	proxy, err := dnsproxy.New(eff, addr, nil, nil)
	require.NoError(t, err)
	proxy.SetQueryPolicySelector(func(remote netip.Addr) (*dnsproxy.QueryPolicy, string) {
		eff := s.reg.EffectivePolicy(subj)
		return &dnsproxy.QueryPolicy{Policy: eff, HTTPOrigins: s.httpOriginsForDNS(subj, remote, eff)}, ""
	})
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, proxy.Start(ctx))
	t.Cleanup(func() { cancel(); _ = proxy.Shutdown() })
	return addr
}
