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
	_ "embed"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/credentialvault"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/mitmproxy"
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
	check := installHTTPOriginBinding(t, s, h)
	s.mu.Lock()
	s.subjectDrain.current.proxyPID = os.Getpid() // this test process is the Unix caller
	s.mu.Unlock()

	addr, setNXDOMAIN := startOriginTestDNS(t, s, check.Subject)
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
	call := originSocketCaller(t, path)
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
	require.Equal(t, dnsproxy.HTTPOriginDenied, s.checkHTTPOrigin(os.Getpid()+1, "Bearer "+h.SessionToken, check))
	for _, lock := range []sync.Locker{&s.policyCommitMu, s.subjectCommitLock(check.Subject), &s.mu} {
		func() {
			lock.Lock()
			defer lock.Unlock()
			require.Equal(t, http.StatusServiceUnavailable, call(check, h.SessionToken))
		}()
		require.Equal(t, http.StatusNoContent, call(check, h.SessionToken))
	}
	func() {
		// A same-subject commit holds only the overlay read lock and its stripe.
		s.policyCommitMu.RLock()
		defer s.policyCommitMu.RUnlock()
		stripe := s.subjectCommitLock(check.Subject)
		stripe.Lock()
		defer stripe.Unlock()
		require.Equal(t, http.StatusServiceUnavailable, call(check, h.SessionToken))
	}()
	require.Equal(t, http.StatusNoContent, call(check, h.SessionToken))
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

func installHTTPOriginBinding(t *testing.T, s *fastSandboxPolicyServer, h *mitmproxy.SubjectRevisionIPCConfig) httpOriginCheck {
	t.Helper()
	source := netip.MustParseAddr("127.0.0.1")
	subj := subject.FromSandboxUID(testUID)
	require.Equal(t, 200, doAction(t, s, bindBody(t, testUID, source.String(), testFenceR, testFenceA, 1, vaultAllowPolicy())).Code)
	waitReadiness(t, s, testUID, testFenceR, testFenceA)
	body := strings.Replace(vaultCredential(), `"hosts":`, `"schemes":["http"],"hosts":`, 1)
	require.Equal(t, 201, doVault(t, s, http.MethodPost, testUID, body, "").Code)
	id := checkMutationInstalled(t, s, h, testUID, testFenceR, testFenceA)
	return httpOriginCheck{Subject: subj, Revision: id, Source: source, Destination: netip.MustParseAddrPort("192.0.2.19:80"), Host: "api.example.com"}
}

func originSocketCaller(t *testing.T, path string) func(httpOriginCheck, string) int {
	t.Helper()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := http.Client{Transport: transport, Timeout: time.Second}
	return func(check httpOriginCheck, token string) int {
		t.Helper()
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
}

//go:embed tests/fixtures/http_origin_peer.py
var httpOriginPeerAddon []byte

func TestFastSandboxHTTPOriginMitmdumpPeer(t *testing.T) {
	if os.Getenv("OPENSANDBOX_TEST_HTTP_ORIGIN_IMAGE") != "1" {
		t.Skip("requires the egress runtime image and its mitmproxy user")
	}
	if !inOriginDNSFixture(t) {
		return
	}
	uid, gid, _, err := mitmproxy.LookupUser(mitmproxy.RunAsUser)
	require.NoError(t, err)
	require.NotZero(t, uid)
	owner := subjectTestOwner(t)
	owner.cfg.uid, owner.cfg.gid, owner.cfg.tlsAdmission = int(uid), int(gid), true
	owner.stop = func(r *mitmproxy.Running) { mitmproxy.GracefulShutdown(r, time.Second) }
	dir := owner.cfg.parent
	require.NoError(t, os.Chmod(dir, 0o711))
	addon := filepath.Join(dir, "http_origin_peer.py")
	require.NoError(t, os.WriteFile(addon, httpOriginPeerAddon, 0o644))

	s, _, _ := fastSandboxTestServer(t)
	startSocket := func(path string, bound bool) {
		t.Setenv(constants.EnvCredentialProxySocket, path)
		startFastSandboxActiveSocket(t.Context(), s, bound)
	}
	allPath := filepath.Join(dir, "all", "active.sock")
	startSocket(allPath, false)
	require.Equal(t, http.StatusNotFound, originSocketCaller(t, allPath)(httpOriginCheck{}, ""))

	path := filepath.Join(dir, "vault", "active.sock")
	startSocket(path, true)

	probePath := filepath.Join(dir, "probe.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: probePath})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	require.NoError(t, os.Chown(probePath, -1, int(gid)))
	require.NoError(t, os.Chmod(probePath, 0o660))
	launch := func() *mitmproxy.Running {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		child, err := owner.launch(ctx, mitmproxy.Config{ListenPort: constants.DefaultMitmproxyPort, ListenHost: "127.0.0.1", ScriptPaths: []string{addon}}, mitmproxy.Launch)
		require.NoError(t, err)
		return child
	}
	running := launch()
	owner.attach(s, running)
	stop := func() {
		owner.stop(running)
		require.NoError(t, owner.close(running))
		running = nil
	}
	t.Cleanup(func() {
		owner.stopDrain()
		if running != nil {
			stop()
		}
	})

	handoff := &owner.sessions[running].handoff
	check := installHTTPOriginBinding(t, s, handoff)
	addr, _ := startOriginTestDNS(t, s, check.Subject)
	confirmDNS := func() {
		require.Eventually(t, func() bool {
			scope := s.subjectDrain.originsForSubject(check.Subject)
			return scope != nil && s.httpOriginsForDNS(check.Subject, check.Source, s.reg.EffectivePolicy(check.Subject)) == scope
		}, time.Second, time.Millisecond, "replayed revision must publish a full DNS scope")
		reply, _, err := new(dns.Client).Exchange(new(dns.Msg).SetQuestion(check.Host+".", dns.TypeA), addr)
		require.NoError(t, err)
		require.Equal(t, dns.RcodeSuccess, reply.Rcode)
		require.Eventually(t, func() bool {
			scope := s.subjectDrain.originsForSubject(check.Subject)
			return scope != nil && scope.Allows(scope.Pin(check.Destination), check.Host)
		}, time.Second, time.Millisecond)
	}
	confirmDNS()
	check.AcceptedBoot = checkMitmdumpPeer(t, listener, running, uid, check)
	require.Equal(t, http.StatusForbidden, originSocketCaller(t, path)(check, handoff.SessionToken))

	oldPID := running.Cmd.Process.Pid
	stop()
	running = launch()
	owner.published(running)
	handoff = &owner.sessions[running].handoff
	check.Revision = checkMutationInstalled(t, s, handoff, testUID, testFenceR, testFenceA)
	confirmDNS()
	check.AcceptedBoot = checkMitmdumpPeer(t, listener, running, uid, check)
	// Isolate PID rotation from token/ACK rotation using the successor's
	// otherwise valid evidence and session token.
	require.NotEqual(t, oldPID, running.Cmd.Process.Pid)
	require.Equal(t, dnsproxy.HTTPOriginDenied, s.checkHTTPOrigin(oldPID, "Bearer "+handoff.SessionToken, check))
}

func checkMitmdumpPeer(t *testing.T, listener *net.UnixListener, running *mitmproxy.Running, uid uint32, check httpOriginCheck) int64 {
	t.Helper()
	require.NoError(t, listener.SetDeadline(time.Now().Add(5*time.Second)))
	probe, err := listener.AcceptUnix()
	require.NoError(t, err)
	defer probe.Close()
	require.NoError(t, probe.SetDeadline(time.Now().Add(5*time.Second)))
	var before, after unix.Timespec
	require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &before))
	require.NoError(t, json.NewEncoder(probe).Encode(check))
	var result struct {
		PID, UID, Status int
		BootNanos        int64
		TimeNamespace    uint64
	}
	require.NoError(t, json.NewDecoder(probe).Decode(&result))
	require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &after))
	require.Equal(t, running.Cmd.Process.Pid, result.PID)
	require.Equal(t, int(uid), result.UID)
	var namespace unix.Stat_t
	require.NoError(t, unix.Stat("/proc/self/ns/time", &namespace))
	require.Equal(t, namespace.Ino, result.TimeNamespace)
	require.GreaterOrEqual(t, result.BootNanos, before.Nano())
	require.LessOrEqual(t, result.BootNanos, after.Nano())
	require.Equal(t, http.StatusNoContent, result.Status)

	return result.BootNanos
}
