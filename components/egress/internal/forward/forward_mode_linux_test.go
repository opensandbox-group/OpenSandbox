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

//go:build linux

package forward

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/alibaba/opensandbox/egress/internal/shared"
	"github.com/alibaba/opensandbox/egress/pkg/constants"
	"github.com/alibaba/opensandbox/egress/pkg/dnsproxy"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/iptables"
	"github.com/alibaba/opensandbox/egress/pkg/firewall/nftables"
	"github.com/alibaba/opensandbox/egress/pkg/forwarder"
	"github.com/alibaba/opensandbox/egress/pkg/policy"
)

const (
	gatewayTestName  = "gateway.example."
	gatewayTestIPv4  = "198.18.0.2"
	gatewayTestIPv6  = "2001:db8::2"
	gatewayTestSize  = 128
	gatewayTestTable = "forward_gateway_test"
)

func runForwardGatewayInNetNS(t *testing.T, test func(*testing.T)) {
	t.Helper()
	if os.Getenv("OPENSANDBOX_NFT_TEST") != "1" {
		t.Skip("requires opt-in private network namespace")
	}
	const parentEnv = "OSB_FORWARD_GATEWAY_PARENT_NS"
	current, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	if parent := os.Getenv(parentEnv); parent != "" {
		require.NotEqual(t, parent, current)
		test(t)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "unshare", "--net", os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), parentEnv+"="+current)
	out, err := cmd.CombinedOutput()
	t.Logf("\n%s", out)
	require.NoError(t, err)
}

func forwardGatewayIPCommand(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip %v: %w: %s", args, err, out)
	}
	return nil
}

// Keep the gateway on the other end of a veth so its marked connections
// traverse the real output filter and need the scoped nft elements.
func listenForwardGatewayPeer(t *testing.T, ctx context.Context) ([]net.Listener, string) {
	t.Helper()
	require.NoError(t, forwardGatewayIPCommand(ctx, "link", "set", "lo", "up"))
	require.NoError(t, forwardGatewayIPCommand(ctx, "link", "add", "gw-test", "type", "veth", "peer", "name", "gw-peer"))
	require.NoError(t, forwardGatewayIPCommand(ctx, "addr", "add", "198.18.0.1/24", "dev", "gw-test"))
	require.NoError(t, forwardGatewayIPCommand(ctx, "addr", "add", "2001:db8::1/64", "dev", "gw-test", "nodad"))
	require.NoError(t, forwardGatewayIPCommand(ctx, "link", "set", "gw-test", "up"))

	peerCtx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	thread := make(chan int, 1)
	moved := make(chan struct{})
	type result struct {
		listeners []net.Listener
		err       error
	}
	listener := make(chan result, 1)
	go func() {
		// The thread exits with this goroutine and never returns to the Go
		// scheduler carrying the peer namespace.
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			listener <- result{err: err}
			return
		}
		thread <- unix.Gettid()
		select {
		case <-moved:
		case <-peerCtx.Done():
			return
		}
		for _, args := range [][]string{
			{"addr", "add", gatewayTestIPv4 + "/24", "dev", "gw-peer"},
			{"addr", "add", gatewayTestIPv6 + "/64", "dev", "gw-peer", "nodad"},
			{"link", "set", "gw-peer", "up"},
		} {
			if err := forwardGatewayIPCommand(peerCtx, args...); err != nil {
				listener <- result{err: err}
				return
			}
		}
		ipv4, err := net.Listen("tcp4", gatewayTestIPv4+":0")
		if err != nil {
			listener <- result{err: err}
			return
		}
		defer ipv4.Close()
		port := ipv4.Addr().(*net.TCPAddr).Port
		ipv6, err := net.Listen("tcp6", net.JoinHostPort(gatewayTestIPv6, fmt.Sprint(port)))
		if err != nil {
			listener <- result{err: err}
			return
		}
		defer ipv6.Close()
		listener <- result{listeners: []net.Listener{ipv4, ipv6}}
		<-peerCtx.Done()
	}()
	var peerNS string
	select {
	case tid := <-thread:
		require.NoError(t, forwardGatewayIPCommand(ctx, "link", "set", "gw-peer", "netns", fmt.Sprint(tid)))
		peerNS = fmt.Sprintf("/proc/%d/task/%d/ns/net", os.Getpid(), tid)
		close(moved)
	case failed := <-listener:
		t.Fatal(failed.err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out creating gateway peer namespace")
	}
	peer := awaitForwardGatewayTestValue(t, listener)
	require.NoError(t, peer.err)
	return peer.listeners, peerNS
}

type forwardGatewayNftGate struct {
	entered chan struct{}
	release chan struct{}
	reject  bool
}

type forwardGatewayFixture struct {
	ctx         context.Context
	proxy       *dnsproxy.Proxy
	names       []string
	manager     *nftables.Manager
	target      string
	gatewayPort int
	peerNS      string
	roots       *x509.CertPool
	badTLS      chan error
	a, aaaa     atomic.Int32
	nftUpdates  atomic.Int32
	connects    atomic.Int32
	nftGate     atomic.Pointer[forwardGatewayNftGate]
}

func newForwardGatewayFixture(t *testing.T, dnsRelease <-chan struct{}, https bool) *forwardGatewayFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &forwardGatewayFixture{ctx: ctx}

	gateways, peerNS := listenForwardGatewayPeer(t, ctx)
	f.peerNS = peerNS
	f.gatewayPort = gateways[0].Addr().(*net.TCPAddr).Port
	// Count SYNs before the scope filter, which could otherwise hide premature dials.
	script := fmt.Sprintf(`add table inet %[1]s
add chain inet %[1]s output { type filter hook output priority -150; }
add counter inet %[1]s sent_syn
add rule inet %[1]s output ip daddr %[2]s tcp dport %[4]d tcp flags & (syn | ack) == syn counter name sent_syn
add rule inet %[1]s output ip6 daddr %[3]s tcp dport %[4]d tcp flags & (syn | ack) == syn counter name sent_syn
`, gatewayTestTable, gatewayTestIPv4, gatewayTestIPv6, f.gatewayPort)
	_, err := applyForwardGatewayTestNft(exec.CommandContext(ctx, "nft", "-f", "-"), script)
	require.NoError(t, err)
	echo, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = echo.Close() })
	go serveForwardGatewayTestTCP(echo, func(conn net.Conn) { _, _ = io.CopyN(conn, conn, 1) })
	f.target = net.JoinHostPort("198.18.0.3", fmt.Sprint(echo.Addr().(*net.TCPAddr).Port))
	handleGateway := func(conn net.Conn) {
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil || req.Method != http.MethodConnect || req.Host != f.target {
			return
		}
		f.connects.Add(1)
		origin, err := net.DialTimeout("tcp", echo.Addr().String(), time.Second)
		if err != nil {
			return
		}
		defer origin.Close()
		_ = origin.SetDeadline(time.Now().Add(15 * time.Second))
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		if _, err := io.CopyN(origin, br, 1); err == nil {
			_, _ = io.CopyN(conn, origin, 1)
		}
	}
	if https {
		good := forwardGatewayTestCertificate(t, strings.TrimSuffix(gatewayTestName, "."))
		bad := forwardGatewayTestCertificate(t, "other-gateway.example")
		f.roots = x509.NewCertPool()
		f.roots.AddCert(good.Leaf)
		f.roots.AddCert(bad.Leaf)
		f.badTLS = make(chan error, 2)
		go serveForwardGatewayTestTCP(tls.NewListener(gateways[0], &tls.Config{Certificates: []tls.Certificate{good}}), handleGateway)
		go serveForwardGatewayTestTCP(tls.NewListener(gateways[1], &tls.Config{Certificates: []tls.Certificate{bad}}), func(conn net.Conn) {
			err := conn.(*tls.Conn).Handshake()
			select {
			case f.badTLS <- err:
			case <-ctx.Done():
				return
			}
			if err == nil {
				handleGateway(conn)
			}
		})
	} else {
		for _, gateway := range gateways {
			go serveForwardGatewayTestTCP(gateway, handleGateway)
		}
	}

	packet, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = packet.Close() })
	dnsReady := make(chan struct{})
	dnsServer := &dns.Server{PacketConn: packet, NotifyStartedFunc: func() { close(dnsReady) }}
	dnsServer.Handler = dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		reply := new(dns.Msg)
		reply.SetReply(q)
		question := q.Question[0]
		header := dns.RR_Header{Name: gatewayTestName, Rrtype: question.Qtype, Class: dns.ClassINET, Ttl: 120}
		switch question.Qtype {
		case dns.TypeA:
			f.a.Add(1)
			reply.Answer = []dns.RR{&dns.A{Hdr: header, A: net.ParseIP(gatewayTestIPv4)}}
		case dns.TypeAAAA:
			f.aaaa.Add(1)
			reply.Answer = []dns.RR{&dns.AAAA{Hdr: header, AAAA: net.ParseIP(gatewayTestIPv6)}}
		}
		if dnsRelease != nil {
			select {
			case <-dnsRelease:
			case <-ctx.Done():
				return
			}
		}
		_ = w.WriteMsg(reply)
	})
	go func() { _ = dnsServer.ActivateAndServe() }()
	awaitForwardGatewayTestValue(t, dnsReady)
	t.Cleanup(func() {
		cancel()
		_ = dnsServer.Shutdown()
	})
	t.Setenv(constants.EnvDNSUpstream, packet.LocalAddr().String())
	t.Setenv(constants.EnvDNSUpstreamTimeout, "8")
	resolvPath := filepath.Join(t.TempDir(), "resolv.conf")
	require.NoError(t, os.WriteFile(resolvPath, nil, 0600))
	allowAll, err := policy.ParsePolicy(`{"defaultAction":"allow"}`)
	require.NoError(t, err)
	f.proxy, err = dnsproxy.NewWithResolvPath(allowAll, "", nil, nil, resolvPath)
	require.NoError(t, err)

	f.manager = nftables.NewManagerWithRunnerAndOptions(f.runNft, nftables.Options{
		UpstreamProxy: &nftables.UpstreamProxyEndpoint{Port: f.gatewayPort, Mark: constants.ForwarderMarkValue},
	})
	require.NoError(t, f.manager.ApplyStatic(ctx, policy.DefaultDenyPolicy()))
	addGatewayIPs := forwardGatewayAuthorizer(f.manager)
	f.names = registerForwardInfraDomain(f.proxy, gatewayTestName, resolvPath, func(domain string, ips []nftables.ResolvedIP) {
		_ = addGatewayIPs(ctx, domain, ips)
	})
	require.Equal(t, []string{strings.TrimSuffix(gatewayTestName, ".")}, f.names)
	return f
}

func forwardGatewayTestCertificate(t *testing.T, host string) tls.Certificate {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: private, Leaf: leaf}
}

func serveForwardGatewayTestTCP(ln net.Listener, handle func(net.Conn)) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
			handle(conn)
		}()
	}
}

func (f *forwardGatewayFixture) runNft(ctx context.Context, script string) ([]byte, error) {
	if strings.HasPrefix(script, "add element inet "+nftables.TableName+" upstream_proxy_v4 ") {
		f.nftUpdates.Add(1)
		if gate := f.nftGate.Load(); gate != nil {
			gate.entered <- struct{}{}
			select {
			case <-gate.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if gate.reject {
				// A missing element rejects the transaction and keeps the old leases.
				script += "delete element inet " + nftables.TableName + " upstream_proxy_v4 { 192.0.2.254 }\n"
			}
		}
	}
	return applyForwardGatewayTestNft(exec.CommandContext(ctx, "nft", "-f", "-"), script)
}

func applyForwardGatewayTestNft(cmd *exec.Cmd, script string) ([]byte, error) {
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("nft apply failed: %w (output: %s)", err, out)
	}
	return out, nil
}

func (f *forwardGatewayFixture) dropIPv4SYNs(t *testing.T) {
	t.Helper()
	script := fmt.Sprintf(`add table inet %[1]s
add chain inet %[1]s input { type filter hook input priority 0; }
add counter inet %[1]s dropped_syn
add rule inet %[1]s input ip daddr %[2]s tcp dport %[3]d tcp flags & (syn | ack) == syn counter name dropped_syn drop
`, gatewayTestTable, gatewayTestIPv4, f.gatewayPort)
	cmd := exec.CommandContext(f.ctx, "nsenter", "--net="+f.peerNS, "nft", "-f", "-")
	_, err := applyForwardGatewayTestNft(cmd, script)
	require.NoError(t, err)
}

func (f *forwardGatewayFixture) sentSYNs(t *testing.T) string {
	t.Helper()
	out, err := exec.CommandContext(f.ctx, "nft", "list", "counter", "inet", gatewayTestTable, "sent_syn").CombinedOutput()
	require.NoError(t, err, "%s", out)
	return string(out)
}

func (f *forwardGatewayFixture) requireNoGatewaySockets(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	port := fmt.Sprintf(":%d", f.gatewayPort)
	args := []string{"-Htan", "state", "connected", "exclude", "time-wait", "(", "sport", "=", port, "or", "dport", "=", port, ")"}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		out, err := exec.CommandContext(ctx, "ss", args...).CombinedOutput()
		require.NoError(c, err, "%s", out)
		require.Empty(c, string(out), "workload namespace")
		peerArgs := append([]string{"--net=" + f.peerNS, "ss"}, args...)
		out, err = exec.CommandContext(ctx, "nsenter", peerArgs...).CombinedOutput()
		require.NoError(c, err, "%s", out)
		require.Empty(c, string(out), "gateway namespace")
	}, 2*time.Second, 20*time.Millisecond)
}

func (f *forwardGatewayFixture) requireLeases(t *testing.T) {
	t.Helper()
	for set, ip := range map[string]string{"upstream_proxy_v4": gatewayTestIPv4, "upstream_proxy_v6": gatewayTestIPv6} {
		out, err := exec.CommandContext(f.ctx, "nft", "get", "element", "inet", nftables.TableName, set, "{", ip, "}").CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), ip+" timeout")
	}
}

func (f *forwardGatewayFixture) startForwarder(t *testing.T, coalesce bool, waiting chan<- struct{}) *forwarder.Forwarder {
	t.Helper()
	authorize := forwardGatewayAuthorizer(f.manager)
	resolve := shared.NewForwardHostResolver(nil, f.names, f.proxy.ResolveInfra, authorize)
	if coalesce {
		resolve = newForwardGatewayResolver(f.ctx, nil, f.names, f.proxy.ResolveInfra, authorize)
	}
	scheme := "http"
	if f.roots != nil {
		scheme = "https"
	}
	fwd, err := forwarder.New(forwarder.Config{
		Scheme: scheme, Host: gatewayTestName, Port: f.gatewayPort, RootCAs: f.roots,
		Identity: forwarder.Identity{SandboxID: "forward-gateway-test"}, Authorization: "Bearer fixture",
		Mark: constants.ForwarderMarkValue,
		ResolveHost: func(ctx context.Context, host string) ([]netip.Addr, error) {
			if waiting != nil {
				ctx = forwardGatewayWaitingContext{ctx, waiting}
			}
			return resolve(ctx, host)
		},
	})
	require.NoError(t, err)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() { _ = fwd.Serve(ln) }()
	require.NoError(t, iptables.SetupForwardRedirect(ln.Addr().(*net.TCPAddr).Port))
	return fwd
}

type forwardGatewayDialResult struct {
	latency time.Duration
	err     error
}

func (f *forwardGatewayFixture) dialBurst(n int) <-chan forwardGatewayDialResult {
	finished := make(chan forwardGatewayDialResult, n)
	start := make(chan struct{})
	for range n {
		go func() {
			<-start
			finished <- f.dialEcho()
		}()
	}
	close(start)
	return finished
}

func (f *forwardGatewayFixture) dialEcho() forwardGatewayDialResult {
	began := time.Now()
	deadline := began.Add(12 * time.Second)
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.DialContext(f.ctx, "tcp4", f.target)
	if err != nil {
		return forwardGatewayDialResult{err: err}
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)
	if _, err := conn.Write([]byte{'x'}); err != nil {
		return forwardGatewayDialResult{err: err}
	}
	var b [1]byte
	if _, err := io.ReadFull(conn, b[:]); err != nil {
		return forwardGatewayDialResult{err: err}
	}
	latency := time.Since(began)
	if b[0] != 'x' {
		return forwardGatewayDialResult{err: fmt.Errorf("unexpected echo byte %q", b[0])}
	}
	return forwardGatewayDialResult{latency: latency}
}

func TestForwardGatewayDialKernelPrivateNS(t *testing.T) {
	runForwardGatewayInNetNS(t, func(t *testing.T) {
		dnsRelease := make(chan struct{})
		f := newForwardGatewayFixture(t, dnsRelease, false)
		waiting := make(chan struct{}, gatewayTestSize)
		f.startForwarder(t, true, waiting)
		admit := &forwardGatewayNftGate{entered: make(chan struct{}, gatewayTestSize), release: make(chan struct{})}
		f.nftGate.Store(admit)

		clients := f.dialBurst(gatewayTestSize)
		for range gatewayTestSize {
			awaitForwardGatewayTestValue(t, waiting)
		}
		require.Eventually(t, func() bool { return f.a.Load() == 1 && f.aaaa.Load() == 1 }, time.Second, time.Millisecond)
		// Keep DNS pending and verify authorization and dialing wait for the answers.
		time.Sleep(2300 * time.Millisecond)
		require.Zero(t, f.nftUpdates.Load())
		noSYNs := f.sentSYNs(t)
		require.Contains(t, noSYNs, "packets 0 bytes 0")
		close(dnsRelease)
		awaitForwardGatewayTestValue(t, admit.entered)
		require.Equal(t, noSYNs, f.sentSYNs(t))
		close(admit.release)
		for range gatewayTestSize {
			require.NoError(t, awaitForwardGatewayTestValue(t, clients).err)
		}
		require.EqualValues(t, 1, f.a.Load())
		require.EqualValues(t, 1, f.aaaa.Load())
		require.EqualValues(t, 1, f.nftUpdates.Load())
		require.EqualValues(t, gatewayTestSize, f.connects.Load())
		f.requireLeases(t)

		const failedBatchSize = 8
		fail := &forwardGatewayNftGate{entered: make(chan struct{}, failedBatchSize), release: make(chan struct{}), reject: true}
		f.nftGate.Store(fail)
		beforeFailure := f.sentSYNs(t)
		failed := f.dialBurst(failedBatchSize)
		for range failedBatchSize {
			awaitForwardGatewayTestValue(t, waiting)
		}
		awaitForwardGatewayTestValue(t, fail.entered)
		f.requireLeases(t)
		require.Never(t, func() bool { return f.connects.Load() != gatewayTestSize }, 100*time.Millisecond, 5*time.Millisecond)
		close(fail.release)
		for range failedBatchSize {
			require.ErrorIs(t, awaitForwardGatewayTestValue(t, failed).err, unix.ECONNRESET)
		}
		require.Equal(t, beforeFailure, f.sentSYNs(t))
		require.EqualValues(t, gatewayTestSize, f.connects.Load())
		require.EqualValues(t, 2, f.nftUpdates.Load())
		f.requireLeases(t)

		f.nftGate.Store(nil)
		require.NoError(t, awaitForwardGatewayTestValue(t, f.dialBurst(1)).err)
		require.EqualValues(t, 3, f.nftUpdates.Load())
		require.EqualValues(t, gatewayTestSize+1, f.connects.Load())
		t.Log("verified delayed DNS: A=1 AAAA=1 nft=1 echoes=128; failed renewal rejected all eight tunnels; next renewal succeeded")
	})
}

func TestForwardGatewayStaggeredDialKernelPrivateNS(t *testing.T) {
	runForwardGatewayInNetNS(t, func(t *testing.T) {
		f := newForwardGatewayFixture(t, nil, false)
		f.dropIPv4SYNs(t)
		f.startForwarder(t, true, nil)
		clients := f.dialBurst(gatewayTestSize)
		for range gatewayTestSize {
			require.NoError(t, (<-clients).err)
		}
		f.requireNoGatewaySockets(t)
		f.requireLeases(t)
		require.EqualValues(t, gatewayTestSize, f.connects.Load())
		out, err := exec.CommandContext(f.ctx, "nsenter", "--net="+f.peerNS, "nft", "list", "counter", "inet", gatewayTestTable, "dropped_syn").CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), "packets ")
		require.NotContains(t, string(out), "packets 0 bytes 0")
	})
}

func TestForwardGatewayTLSFallbackKernelPrivateNS(t *testing.T) {
	runForwardGatewayInNetNS(t, func(t *testing.T) {
		f := newForwardGatewayFixture(t, nil, true)
		fwd := f.startForwarder(t, true, nil)
		unblockIPv4 := func() {
			t.Helper()
			// Force the IPv6 TCP connection and certificate rejection to happen first.
			require.Error(t, awaitForwardGatewayTestValue(t, f.badTLS))
			out, err := exec.CommandContext(f.ctx, "nsenter", "--net="+f.peerNS, "nft", "delete", "table", "inet", gatewayTestTable).CombinedOutput()
			require.NoError(t, err, "%s", out)
		}

		f.dropIPv4SYNs(t)
		var health gatewayHealth
		probeCtx, stopProbe := context.WithCancel(f.ctx)
		defer stopProbe()
		go health.run(probeCtx, fwd.ProbeGateway)
		unblockIPv4()
		require.Eventually(t, func() bool { return !errors.Is(health.err(), errGatewayNotProbed) }, gatewayProbeTimeout, 5*time.Millisecond)
		stopProbe()
		rec := httptest.NewRecorder()
		forwardHTTPHandler(health.err).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		require.Equal(t, http.StatusOK, rec.Code, "%v", health.err())
		require.Zero(t, f.connects.Load())

		f.dropIPv4SYNs(t)
		clients := f.dialBurst(1)
		unblockIPv4()
		require.NoError(t, awaitForwardGatewayTestValue(t, clients).err)
		require.EqualValues(t, 1, f.connects.Load())
		f.requireNoGatewaySockets(t)
	})
}

type forwardGatewayLatencySample struct {
	durations []time.Duration
	timeouts  int
	failures  int
}

func (sample *forwardGatewayLatencySample) collect(clients <-chan forwardGatewayDialResult, n int) {
	for range n {
		got := <-clients
		var netErr net.Error
		switch {
		case got.err == nil:
			sample.durations = append(sample.durations, got.latency)
		case errors.As(got.err, &netErr) && netErr.Timeout():
			sample.timeouts++
		default:
			sample.failures++
		}
	}
	slices.Sort(sample.durations)
}

func (sample *forwardGatewayLatencySample) percentile(p int) time.Duration {
	if len(sample.durations) == 0 {
		return 0
	}
	return sample.durations[(p*len(sample.durations)+99)/100-1]
}

// TestForwardGatewayDialTailLatencyKernelPrivateNS is a manual benchmark.
// Run with scripts/ci-nft-go-test.sh ./internal/forward TestForwardGatewayDialTailLatencyKernelPrivateNS.
func TestForwardGatewayDialTailLatencyKernelPrivateNS(t *testing.T) {
	runForwardGatewayInNetNS(t, func(t *testing.T) {
		f := newForwardGatewayFixture(t, nil, false)
		for round := range 6 {
			order := []bool{false, true}
			if round%2 == 1 {
				slices.Reverse(order)
			}
			for _, coalesce := range order {
				f.startForwarder(t, coalesce, nil)
				for _, n := range []int{1, gatewayTestSize} {
					bursts := 1
					if n == 1 {
						bursts = 16
					}
					before := f.nftUpdates.Load()
					var sample forwardGatewayLatencySample
					for range bursts {
						sample.collect(f.dialBurst(n), n)
					}
					t.Logf("round=%d coalesced=%t concurrency=%d p50=%s p95=%s p99=%s success=%d timeout=%d other_failure=%d nft=%d",
						round+1, coalesce, n, sample.percentile(50), sample.percentile(95), sample.percentile(99),
						len(sample.durations), sample.timeouts, sample.failures, f.nftUpdates.Load()-before)
				}
			}
		}
	})
}

// TestForwardGatewayStaggeredDialTailLatencyKernelPrivateNS samples the same
// two network conditions for both the serial baseline and the staggered dialer.
func TestForwardGatewayStaggeredDialTailLatencyKernelPrivateNS(t *testing.T) {
	runForwardGatewayInNetNS(t, func(t *testing.T) {
		f := newForwardGatewayFixture(t, nil, false)
		f.startForwarder(t, true, nil)
		for _, scenario := range []struct {
			name          string
			blackholeIPv4 bool
		}{
			{name: "dual_healthy"},
			{name: "ipv4_blackhole", blackholeIPv4: true},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				if scenario.blackholeIPv4 {
					f.dropIPv4SYNs(t)
				}
				for round := 1; round <= 6; round++ {
					var sample forwardGatewayLatencySample
					sample.collect(f.dialBurst(gatewayTestSize), gatewayTestSize)
					t.Logf("scenario=%s round=%d success=%d/%d timeout=%d other_failure=%d p99=%s",
						scenario.name, round, len(sample.durations), gatewayTestSize, sample.timeouts, sample.failures, sample.percentile(99))
				}
			})
		}
	})
}
