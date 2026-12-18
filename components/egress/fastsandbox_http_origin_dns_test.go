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
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func inOriginDNSFixture(t *testing.T) bool {
	t.Helper()
	// The DNS proxy caches nameserver exemptions process-wide. Isolate the
	// loopback exemption so this fixture can forward without SO_MARK on Linux.
	const childEnv = "OPENSANDBOX_TEST_HTTP_ORIGINS_DNS_CHILD"
	if os.Getenv(childEnv) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), childEnv+"=1", constants.EnvNameserverExempt+"=127.0.0.1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return false
	}
	return true
}

func TestFastSandboxHTTPOriginsPolicyMutationRevokesPin(t *testing.T) {
	if !inOriginDNSFixture(t) {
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
			proxy, _ := startOriginTestDNS(t, s, subj)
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

func TestFastSandboxHTTPOriginsDuringVaultExport(t *testing.T) {
	if !inOriginDNSFixture(t) {
		return
	}
	h := newVaultPersistHarness(t)
	s := h.srv
	s.startSubjectDrainWithTLSAdmission(true)
	t.Cleanup(func() { s.subjectDrain.cancel(); <-s.subjectDrain.done })
	receiver := readinessReceiver(t, s)
	register := func(uid, ip string) {
		t.Helper()
		require.Equal(t, http.StatusOK, doAction(t, s, bindBody(t, uid, ip, testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
		waitReadiness(t, s, uid, testFenceR, testFenceA)
	}
	register(snapshotTestUID, snapshotTestIP)
	source := netip.MustParseAddr("127.0.0.1")
	register(testUID, source.String())
	subj := subject.FromSandboxUID(testUID)
	body := strings.Replace(vaultCredential(), `"hosts":`, `"schemes":["http"],"hosts":`, 1)
	require.Equal(t, http.StatusCreated, doVault(t, s, http.MethodPost, testUID, body, "").Code)
	checkMutationInstalled(t, s, receiver, testUID, testFenceR, testFenceA)
	scope := s.httpOriginsForDNS(subj, source, h.reg.EffectivePolicy(subj))
	require.NotNil(t, scope)
	proxy, setNXDOMAIN := startOriginTestDNS(t, s, subj)
	host := "api.example.com"
	dest := netip.MustParseAddrPort("192.0.2.19:80")
	query := func(rcode int) {
		t.Helper()
		reply, _, err := new(dns.Client).Exchange(new(dns.Msg).SetQuestion(host+".", dns.TypeA), proxy)
		require.NoError(t, err)
		require.Equal(t, rcode, reply.Rcode)
		if rcode == dns.RcodeSuccess {
			require.Len(t, reply.Answer, 1)
		}
	}
	pinAddress := func() dnsproxy.HTTPDestination {
		t.Helper()
		query(dns.RcodeSuccess)
		var pin dnsproxy.HTTPDestination
		require.Eventually(t, func() bool {
			pin = scope.Pin(dest)
			return scope.Allows(pin, host)
		}, time.Second, 5*time.Millisecond)
		return pin
	}
	withdraw := func(pin dnsproxy.HTTPDestination) {
		t.Helper()
		setNXDOMAIN(true)
		query(dns.RcodeNameError)
		require.Eventually(t, func() bool { return !scope.Allows(pin, host) }, time.Second, 5*time.Millisecond)
		require.False(t, scope.Allows(scope.Pin(dest), host))
		setNXDOMAIN(false)
		query(dns.RcodeSuccess)
		require.False(t, scope.Allows(scope.Pin(dest), host))
	}
	pin := pinAddress()

	// Unrelated subject export holds only its own commit stripe (not global s.mu),
	// so testUID's DNS must remain fully operational without degrading to WithdrawalsOnly.
	require.NotEqual(t, s.subjectCommitStripe(subject.FromSandboxUID(snapshotTestUID)), s.subjectCommitStripe(subj))
	otherEntered, otherResume := make(chan struct{}), make(chan struct{})
	h.fileFor(snapshotTestUID).onSnapshot = sync.OnceFunc(func() {
		close(otherEntered)
		<-otherResume
	})
	otherExport := snapshotBody(t, snapshotTestUID, testFenceR, testFenceA, "VAULT_EXPORT", filepath.Join(t.TempDir(), "other-vault.json"))
	otherResult := make(chan int, 1)
	go func() { otherResult <- doAction(t, s, otherExport).Code }()
	finishOtherExport := sync.OnceFunc(func() {
		close(otherResume)
		require.Equal(t, http.StatusOK, <-otherResult)
	})
	defer finishOtherExport()
	select {
	case <-otherEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("unrelated Vault export did not reach its source snapshot")
	}
	setNXDOMAIN(true)
	query(dns.RcodeNameError)
	require.Eventually(t, func() bool { return !scope.Allows(pin, host) }, time.Second, 5*time.Millisecond)
	setNXDOMAIN(false)
	pin = pinAddress()
	finishOtherExport()

	// Same-subject export holds testUID's commit stripe, so testUID degrades to
	// WithdrawalsOnly while its own export snapshot is in flight.
	entered, resume := make(chan struct{}), make(chan struct{})
	h.fileFor(testUID).onSnapshot = sync.OnceFunc(func() {
		close(entered)
		<-resume
	})
	export := snapshotBody(t, testUID, testFenceR, testFenceA, "VAULT_EXPORT", filepath.Join(t.TempDir(), "vault.json"))
	result := make(chan int, 1)
	go func() { result <- doAction(t, s, export).Code }()
	finishExport := sync.OnceFunc(func() {
		close(resume)
		require.Equal(t, http.StatusOK, <-result)
	})
	defer finishExport()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Vault export did not reach its source snapshot")
	}

	withdraw(pin)
	finishExport()

	pin = pinAddress()
	func() {
		s.policyCommitMu.Lock()
		defer s.policyCommitMu.Unlock()
		withdraw(pin)
	}()

	// Fresh evidence can be granted while another metadata reader is active.
	s.mu.RLock()
	defer s.mu.RUnlock()
	fresh := pinAddress()
	require.False(t, scope.Allows(pin, host))
	require.True(t, scope.Allows(fresh, host))
}

func startOriginTestDNS(t *testing.T, s *fastSandboxPolicyServer, subj subject.Subject) (string, func(bool)) {
	t.Helper()
	up, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	answer := &dns.A{Hdr: dns.RR_Header{Name: "api.example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP("192.0.2.19")}
	var nxdomain atomic.Bool
	ready := make(chan struct{})
	upstream := &dns.Server{PacketConn: up, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		reply := new(dns.Msg).SetReply(q)
		if nxdomain.Load() {
			reply.Rcode = dns.RcodeNameError
		} else {
			reply.Answer = []dns.RR{answer}
		}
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
	return addr, nxdomain.Store
}
