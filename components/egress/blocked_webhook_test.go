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
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/egress/pkg/actionhandler"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/events"
	"github.com/alibaba/opensandbox/egress/pkg/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
	"github.com/alibaba/opensandbox/egress/pkg/subject"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

type recordingBlockedWebhookNft struct {
	stubNft
	mu  sync.Mutex
	ips []netip.Addr
}

func (r *recordingBlockedWebhookNft) AddBlockedWebhookIPs(_ context.Context, ips []nftables.ResolvedIP) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ip := range ips {
		r.ips = append(r.ips, ip.Addr.Unmap())
	}
	return nil
}

func inOriginDNSFixture(t *testing.T) bool {
	t.Helper()
	// The DNS proxy caches nameserver exemptions process-wide. Isolate the
	// loopback exemption so this fixture can forward without SO_MARK on Linux.
	const childEnv = "OPENSANDBOX_TEST_DNS_EXEMPT_CHILD"
	if os.Getenv(childEnv) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), childEnv+"=1", constants.EnvNameserverExempt+"=127.0.0.1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return false
	}
	return true
}

func TestBlockedWebhookDoesNotRecurseThroughDNSProxyUnderDefaultDeny(t *testing.T) {
	if !inOriginDNSFixture(t) {
		return
	}
	const resolvedWebhookIP = "198.51.100.42"
	upstreamConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var upstreamWebhookQueries atomic.Int32
	upstreamDNS := &dns.Server{
		PacketConn: upstreamConn,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
			reply := new(dns.Msg)
			reply.SetReply(q)
			if len(q.Question) > 0 && q.Question[0].Name == "webhook.ops.internal." {
				upstreamWebhookQueries.Add(1)
				if q.Question[0].Qtype == dns.TypeA {
					reply.Answer = []dns.RR{
						&dns.A{
							Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
							A:   net.ParseIP(resolvedWebhookIP).To4(),
						},
					}
				}
			}
			_ = w.WriteMsg(reply)
		}),
	}
	go func() { _ = upstreamDNS.ActivateAndServe() }()
	defer func() { _ = upstreamDNS.Shutdown() }()

	t.Setenv(constants.EnvDNSUpstream, upstreamConn.LocalAddr().String())
	t.Setenv(constants.EnvSandboxID, "sbx-webhook-storm")

	var (
		receivedMu sync.Mutex
		received   []string
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		var payload struct {
			Hostname string `json:"hostname"`
		}
		_ = json.Unmarshal(body, &payload)
		receivedMu.Lock()
		received = append(received, payload.Hostname)
		receivedMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhookSrv.Close()

	_, port, err := net.SplitHostPort(webhookSrv.Listener.Addr().String())
	require.NoError(t, err)

	// Start dnsproxy on an ephemeral loopback port under strict default-deny
	// (webhook.ops.internal is NOT allowed by sandbox policy).
	probeLn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	proxyListenAddr := probeLn.LocalAddr().String()
	require.NoError(t, probeLn.Close())

	dir := t.TempDir()
	hostsPath := filepath.Join(dir, "hosts")
	resolvPath := filepath.Join(dir, "resolv.conf")
	require.NoError(t, os.WriteFile(hostsPath, []byte(""), 0o600))
	require.NoError(t, os.WriteFile(resolvPath, []byte("nameserver 127.0.0.1\n"), 0o600))

	proxy, err := dnsproxy.NewWithResolvPath(policy.DefaultDenyPolicy(), proxyListenAddr, nil, nil, resolvPath)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, proxy.Start(ctx))
	defer func() { _ = proxy.Shutdown() }()

	nftRecorder := &recordingBlockedWebhookNft{}
	var controlledSockets atomic.Int32
	control := func(string, string, syscall.RawConn) error {
		controlledSockets.Add(1)
		return nil
	}
	var dialedTargets []string
	var dialedMu sync.Mutex
	localDialer := &net.Dialer{Timeout: 2 * time.Second, Control: control}
	rawDial := func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		dialedMu.Lock()
		dialedTargets = append(dialedTargets, addr)
		dialedMu.Unlock()
		return localDialer.DialContext(dialCtx, network, webhookSrv.Listener.Addr().String())
	}

	webhookURL := "http://webhook.ops.internal:" + port + "/blocked"
	sub, err := newBlockedWebhookSubscriberWithDial(webhookURL, hostsPath, resolvPath, proxy, nftRecorder, control, rawDial)
	require.NoError(t, err)

	broadcaster := events.NewBroadcaster(ctx, events.BroadcasterConfig{QueueSize: 32})
	broadcaster.AddSubscriber(sub)
	proxy.SetBlockedBroadcaster(broadcaster)
	defer broadcaster.Close()

	// Trigger a denied sandbox DNS lookup against proxyListenAddr.
	query := new(dns.Msg)
	query.SetQuestion("denied.example.com.", dns.TypeA)
	client := &dns.Client{Timeout: 2 * time.Second}
	resp, _, err := client.Exchange(query, proxyListenAddr)
	require.NoError(t, err)
	require.Equal(t, dns.RcodeNameError, resp.Rcode)

	require.Eventually(t, func() bool {
		receivedMu.Lock()
		defer receivedMu.Unlock()
		return len(received) == 1
	}, 3*time.Second, 20*time.Millisecond)

	// Give any hypothetical recursive storm time to fire and verify zero recursion.
	time.Sleep(150 * time.Millisecond)

	receivedMu.Lock()
	gotHostnames := append([]string(nil), received...)
	receivedMu.Unlock()
	require.Equal(t, []string{"denied.example.com"}, gotHostnames, "webhook lookup must never trigger recursive BlockedEvents")
	require.Positive(t, upstreamWebhookQueries.Load(), "webhook host must resolve directly against upstream")
	require.Positive(t, controlledSockets.Load(), "webhook HTTP dial must use controlled socket mark callback")

	dialedMu.Lock()
	gotDialed := append([]string(nil), dialedTargets...)
	dialedMu.Unlock()
	require.Equal(t, []string{net.JoinHostPort(resolvedWebhookIP, port)}, gotDialed)

	nftRecorder.mu.Lock()
	recordedIPs := append([]netip.Addr(nil), nftRecorder.ips...)
	nftRecorder.mu.Unlock()
	require.Contains(t, recordedIPs, netip.MustParseAddr(resolvedWebhookIP), "resolved webhook IP must be installed into mark-scoped nft set")
}

func TestParseNftOptionsPopulatesBlockedWebhookScopedEndpoint(t *testing.T) {
	t.Setenv(constants.EnvBlockedWebhook, "https://webhook.ops.internal:8443/hook")
	opts, err := parseNftOptions(nil)
	require.NoError(t, err)
	require.NotNil(t, opts.BlockedWebhook)
	require.Equal(t, 8443, opts.BlockedWebhook.Port)
	require.Equal(t, uint32(constants.BlockedWebhookMarkValue), opts.BlockedWebhook.Mark)

	t.Setenv(constants.EnvBlockedWebhook, "ftp://invalid.example.com")
	_, err = parseNftOptions(nil)
	require.Error(t, err, "invalid OPENSANDBOX_EGRESS_DENY_WEBHOOK must fail closed at startup")
}

func bindNamedSubject(t *testing.T, srv *fastSandboxPolicyServer, uid, sandboxName, ip, runtimeID, attID string, polJSON string) {
	t.Helper()
	quoted, err := json.Marshal(polJSON)
	require.NoError(t, err)
	setEnv := actionhandler.Envelope{
		APIVersion:   constants.ActionsAPIVersion,
		Operation:    actionhandler.OperationSetBinding,
		InvocationID: "inv-set-" + uid,
		Sandbox:      actionhandler.SandboxRef{UID: uid, Name: sandboxName, Namespace: "ns"},
		Revision: actionhandler.Revision{
			SpecGeneration:    1,
			RuntimeInstanceID: runtimeID,
			AttachmentID:      attID,
			RouteGeneration:   1,
		},
		Attachment: &actionhandler.Attachment{Network: actionhandler.NetworkAttachment{
			IP:          netip.MustParseAddr(ip),
			Gateway:     netip.MustParseAddr(testGW),
			PrivateCIDR: netip.MustParsePrefix("10.0.0.0/8"),
			HostVeth:    "veth-" + uid,
		}},
		Binding: &actionhandler.Binding{Input: json.RawMessage(quoted)},
	}
	rawSet, err := json.Marshal(setEnv)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, doAction(t, srv, string(rawSet)).Code)

	for seq, hookName := range []string{constants.HookRuntimeReady, constants.HookDataPlaneReady} {
		hookEnv := actionhandler.Envelope{
			APIVersion:   constants.ActionsAPIVersion,
			Operation:    actionhandler.OperationLifecycleHook,
			InvocationID: fmt.Sprintf("inv-hook-%s-%d", uid, seq),
			Sandbox:      actionhandler.SandboxRef{UID: uid, Name: sandboxName, Namespace: "ns"},
			Revision:     setEnv.Revision,
			Hook:         &actionhandler.Hook{Name: hookName, Sequence: uint64(seq + 1)},
		}
		rawHook, err := json.Marshal(hookEnv)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, doAction(t, srv, string(rawHook)).Code)
	}
}

func TestFastSandboxDenyWebhookAttributesPerSubjectSandboxIDAndLoadsLogSkip(t *testing.T) {
	if !inOriginDNSFixture(t) {
		return
	}
	// Shared multi-tenant Fast Sandbox Pods do not set a Pod-wide OPENSANDBOX_EGRESS_SANDBOX_ID.
	t.Setenv(constants.EnvSandboxID, "")

	srv, reg, _ := fastSandboxTestServer(t)

	denyPol := `{"defaultAction":"deny","egress":[]}`
	bindNamedSubject(t, srv, "uid-a", "sbx-tenant-a", "127.0.0.1", "rt-a", "att-a", denyPol)
	bindNamedSubject(t, srv, "uid-b", "sbx-tenant-b", "10.244.1.20", "rt-b", "att-b", denyPol)

	selector := newFastSandboxQueryPolicySelector(reg, srv, nil)
	qpA, reasonA := selector(netip.MustParseAddr("127.0.0.1"))
	require.Empty(t, reasonA)
	require.NotNil(t, qpA)
	require.Equal(t, "sbx-tenant-a", qpA.SandboxID)

	qpB, reasonB := selector(netip.MustParseAddr("10.244.1.20"))
	require.Empty(t, reasonB)
	require.NotNil(t, qpB)
	require.Equal(t, "sbx-tenant-b", qpB.SandboxID)
	require.Equal(t, "uid-unmapped", srv.sandboxIDForSubject(subject.FromSandboxUID("uid-unmapped")))

	type webhookDelivery struct {
		Hostname  string `json:"hostname"`
		SandboxID string `json:"sandboxId"`
		Source    string `json:"source"`
	}
	var (
		deliveriesMu sync.Mutex
		deliveries   []webhookDelivery
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		var d webhookDelivery
		_ = json.Unmarshal(body, &d)
		deliveriesMu.Lock()
		deliveries = append(deliveries, d)
		deliveriesMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhookSrv.Close()

	dir := t.TempDir()
	hostsPath := filepath.Join(dir, "hosts")
	resolvPath := filepath.Join(dir, "resolv.conf")
	logSkipPath := filepath.Join(dir, "log_skip.always")
	badLogSkipPath := filepath.Join(dir, "bad_log_skip.always")
	require.NoError(t, os.WriteFile(hostsPath, []byte(""), 0o600))
	require.NoError(t, os.WriteFile(resolvPath, []byte("nameserver 127.0.0.1\n"), 0o600))
	require.NoError(t, os.WriteFile(logSkipPath, []byte("# noisy telemetry\nquiet.allowed.example\n*.internal.example\n"), 0o600))
	require.NoError(t, os.WriteFile(badLogSkipPath, []byte("10.0.0.1\n"), 0o600))

	probeLn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	proxyListenAddr := probeLn.LocalAddr().String()
	require.NoError(t, probeLn.Close())

	proxy, err := dnsproxy.NewWithResolvPath(policy.DefaultDenyPolicy(), proxyListenAddr, nil, nil, resolvPath)
	require.NoError(t, err)
	proxy.SetQueryPolicySelector(selector)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Invalid log_skip entry and invalid webhook URL must fail closed during setup.
	_, err = configureFastSandboxDNSExtras(ctx, proxy, badLogSkipPath, "", hostsPath, resolvPath)
	require.Error(t, err)
	_, err = configureFastSandboxDNSExtras(ctx, proxy, logSkipPath, "ftp://bad.webhook", hostsPath, resolvPath)
	require.Error(t, err)

	closeExtras, err := configureFastSandboxDNSExtras(ctx, proxy, logSkipPath, webhookSrv.URL, hostsPath, resolvPath)
	require.NoError(t, err)
	defer closeExtras()

	require.NoError(t, proxy.Start(ctx))
	defer func() { _ = proxy.Shutdown() }()

	client := &dns.Client{Timeout: 2 * time.Second}
	q1 := new(dns.Msg)
	q1.SetQuestion("denied-tenant-a.example.com.", dns.TypeA)
	resp1, _, err := client.Exchange(q1, proxyListenAddr)
	require.NoError(t, err)
	require.Equal(t, dns.RcodeNameError, resp1.Rcode)

	// Rebind 127.0.0.1 to a second sandbox tenant and confirm webhook payload sandboxId switches cleanly.
	require.Equal(t, http.StatusOK, doAction(t, srv, removeBody(t, "uid-a", "rt-a", "att-a")).Code)
	bindNamedSubject(t, srv, "uid-c", "sbx-tenant-c", "127.0.0.1", "rt-c", "att-c", denyPol)

	q2 := new(dns.Msg)
	q2.SetQuestion("denied-tenant-c.example.com.", dns.TypeA)
	resp2, _, err := client.Exchange(q2, proxyListenAddr)
	require.NoError(t, err)
	require.Equal(t, dns.RcodeNameError, resp2.Rcode)

	require.Eventually(t, func() bool {
		deliveriesMu.Lock()
		defer deliveriesMu.Unlock()
		return len(deliveries) == 2
	}, 3*time.Second, 20*time.Millisecond)

	deliveriesMu.Lock()
	got := append([]webhookDelivery(nil), deliveries...)
	deliveriesMu.Unlock()
	require.Equal(t, []webhookDelivery{
		{Hostname: "denied-tenant-a.example.com", SandboxID: "sbx-tenant-a", Source: "opensandbox-egress"},
		{Hostname: "denied-tenant-c.example.com", SandboxID: "sbx-tenant-c", Source: "opensandbox-egress"},
	}, got)
}
