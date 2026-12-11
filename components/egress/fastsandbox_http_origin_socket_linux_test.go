//go:build linux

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
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"

	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestFastSandboxHTTPOriginUnixAdmission(t *testing.T) {
	if !inOriginDNSFixture(t) {
		return
	}
	s, _, _ := fastSandboxTestServer(t)
	s.startSubjectDrainWithTLSAdmission(true)
	t.Cleanup(func() { s.subjectDrain.cancel(); <-s.subjectDrain.done })
	h := readinessReceiver(t, s)
	source := netip.MustParseAddr("127.0.0.1")
	subj := subject.FromSandboxUID(testUID)
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, source.String(), testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	waitReadiness(t, s, testUID, testFenceR, testFenceA)
	body := strings.Replace(vaultCredential(), `"hosts":`, `"schemes":["http"],"hosts":`, 1)
	require.Equal(t, 201, doVault(t, s, http.MethodPost, testUID, body, "").Code)
	checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
	s.mu.Lock()
	s.subjectDrain.current.proxyPID = os.Getpid() // this test process is the Unix caller
	id := s.subjectDrain.acked[subj].identity
	s.mu.Unlock()

	addr, setNXDOMAIN := startOriginTestDNS(t, s, subj)
	clock := func() int64 {
		var ts unix.Timespec
		require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts))
		return ts.Nano()
	}
	early := clock()
	resp, _, err := new(dns.Client).Exchange(new(dns.Msg).SetQuestion("api.example.com.", dns.TypeA), addr)
	require.NoError(t, err)
	require.Equal(t, dns.RcodeSuccess, resp.Rcode)
	require.Len(t, resp.Answer, 1)

	dir, err := os.MkdirTemp("", "origin-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "active.sock")
	_, cleanup, err := credentialvault.StartFastSandboxActiveSocketServer(s.handleCredentialVaultActive, nil, s.httpOriginHandler(), path, -1)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup(context.Background())) })
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := http.Client{Transport: transport, Timeout: time.Second}
	call := func(check httpOriginCheck, token string) int {
		data, e := json.Marshal(check)
		require.NoError(t, e)
		r, e := http.NewRequest(http.MethodPost, "http://local/credential-vault/_http-origin", bytes.NewReader(data))
		require.NoError(t, e)
		r.Header.Set("Authorization", "Bearer "+token)
		res, e := client.Do(r)
		require.NoError(t, e)
		require.NoError(t, res.Body.Close())
		return res.StatusCode
	}
	check := httpOriginCheck{Subject: subj, Revision: id, Source: source, Destination: netip.MustParseAddrPort("192.0.2.19:80"), Host: "api.example.com"}
	require.Eventually(t, func() bool {
		check.AcceptedBoot = clock()
		return call(check, h.SessionToken) == http.StatusNoContent
	}, time.Second, 5*time.Millisecond, "a delivered DNS answer and current subject admit a newly accepted socket")
	prior := check
	prior.AcceptedBoot = early
	require.Equal(t, http.StatusForbidden, call(prior, h.SessionToken))
	require.Equal(t, http.StatusForbidden, call(check, "other-session"))
	prior = check
	prior.Revision.DecisionEpoch++
	require.Equal(t, http.StatusForbidden, call(prior, h.SessionToken))
	require.False(t, s.permitsHTTPOrigin(os.Getpid()+1, "Bearer "+h.SessionToken, check))
	setNXDOMAIN(true)
	reply, _, err := new(dns.Client).Exchange(new(dns.Msg).SetQuestion("api.example.com.", dns.TypeA), addr)
	require.NoError(t, err)
	require.Equal(t, dns.RcodeNameError, reply.Rcode)
	require.Eventually(t, func() bool { return call(check, h.SessionToken) == http.StatusForbidden }, time.Second, 5*time.Millisecond)
	setNXDOMAIN(false)
	_, _, err = new(dns.Client).Exchange(new(dns.Msg).SetQuestion("api.example.com.", dns.TypeA), addr)
	require.NoError(t, err)
	fresh := check
	require.Eventually(t, func() bool {
		fresh.AcceptedBoot = clock()
		return call(fresh, h.SessionToken) == http.StatusNoContent
	}, time.Second, 5*time.Millisecond)
	require.Equal(t, http.StatusForbidden, call(check, h.SessionToken))
	check = fresh
	require.Equal(t, 200, doAction(t, s, removeBody(t, testUID, testFenceR, testFenceA)).Code)
	require.Equal(t, http.StatusForbidden, call(check, h.SessionToken))
}
