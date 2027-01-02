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

package forwarder

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var testDst = netip.MustParseAddrPort("203.0.113.10:443")

// connectGateway is a CONNECT proxy that records the request, answers with
// status, then (on 2xx) sends a server-first banner and echoes the tunnel.
type connectGateway struct {
	status      int
	connectResp string
	requests    chan *http.Request
}

func (g *connectGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.requests <- r
	if r.Method != http.MethodConnect {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if g.status < 200 || g.status > 299 {
		w.WriteHeader(g.status)
		return
	}
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	resp := g.connectResp
	if resp == "" {
		resp = "HTTP/1.1 200 Connection Established\r\n\r\nbanner|"
	}
	_, _ = rw.WriteString(resp)
	_ = rw.Flush()
	_, _ = io.Copy(conn, rw)
}

func newGateway(t *testing.T, status int, useTLS bool) (*httptest.Server, *connectGateway) {
	t.Helper()
	gw := &connectGateway{status: status, requests: make(chan *http.Request, 4)}
	var srv *httptest.Server
	if useTLS {
		srv = httptest.NewTLSServer(gw)
	} else {
		srv = httptest.NewServer(gw)
	}
	t.Cleanup(srv.Close)
	return srv, gw
}

func newTestForwarder(t *testing.T, srv *httptest.Server, useTLS bool, id Identity) *Forwarder {
	t.Helper()
	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	cfg := Config{Scheme: "http", Host: host, Port: port, Authorization: "Bearer secret", Identity: id}
	if useTLS {
		cfg.Scheme = "https"
		pool := x509.NewCertPool()
		pool.AddCert(srv.Certificate())
		cfg.RootCAs = pool
	}
	f, err := New(cfg)
	require.NoError(t, err)
	f.originalDst = func(net.Conn) (netip.AddrPort, error) { return testDst, nil }
	return f
}

// tcpPair returns a connected (sandbox side, forwarder side) TCP pair.
func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	server := <-accepted
	require.NotNil(t, server)
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	return client, server
}

func TestNewValidatesConfig(t *testing.T) {
	base := Config{Scheme: "http", Host: "gw.example.com", Port: 3128, Authorization: "Bearer x", Identity: Identity{SandboxID: "sbx-1"}}
	_, err := New(base)
	require.NoError(t, err)

	cases := map[string]func(c *Config){
		"scheme":         func(c *Config) { c.Scheme = "socks5" },
		"port":           func(c *Config) { c.Port = 0 },
		"missing auth":   func(c *Config) { c.Authorization = " " },
		"auth CRLF":      func(c *Config) { c.Authorization = "Bearer x\r\nX-Evil: 1" },
		"missing id":     func(c *Config) { c.Identity.SandboxID = "" },
		"id whitespace":  func(c *Config) { c.Identity.SandboxID = "sbx 1" },
		"namespace CRLF": func(c *Config) { c.Identity.Namespace = "ns\r\nX-Evil: 1" },
		"tenant non-ascii": func(c *Config) {
			c.Identity.TenantName = "租户"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := base
			mutate(&c)
			_, err := New(c)
			require.Error(t, err)
		})
	}
}

func TestConnectRequestHeaders(t *testing.T) {
	f, err := New(Config{Scheme: "http", Host: "gw", Port: 1, Authorization: "Bearer t",
		Identity: Identity{SandboxID: "sbx-1"}})
	require.NoError(t, err)
	require.Equal(t,
		"CONNECT 203.0.113.10:443 HTTP/1.1\r\nHost: 203.0.113.10:443\r\n"+
			"Proxy-Authorization: Bearer t\r\nOpenSandbox-Sandbox-Id: sbx-1\r\n\r\n",
		string(f.connectRequest(testDst)))

	f.cfg.Identity = Identity{SandboxID: "sbx-1", Namespace: "team-a", TenantName: "acme"}
	require.Contains(t, string(f.connectRequest(testDst)),
		"OpenSandbox-Sandbox-Id: sbx-1\r\nOpenSandbox-Sandbox-Namespace: team-a\r\nOpenSandbox-Tenant-Name: acme\r\n\r\n")
}

func TestRelayThroughGateway(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		t.Run("tls="+strconv.FormatBool(useTLS), func(t *testing.T) {
			srv, gw := newGateway(t, http.StatusOK, useTLS)
			f := newTestForwarder(t, srv, useTLS, Identity{SandboxID: "sbx-1", Namespace: "team-a"})
			sandbox, accepted := tcpPair(t)
			go f.handle(accepted)

			req := <-gw.requests
			require.Equal(t, http.MethodConnect, req.Method)
			require.Equal(t, "203.0.113.10:443", req.Host)
			require.Equal(t, "Bearer secret", req.Header.Get("Proxy-Authorization"))
			require.Equal(t, "sbx-1", req.Header.Get(HeaderSandboxID))
			require.Equal(t, "team-a", req.Header.Get(HeaderSandboxNamespace))
			require.Empty(t, req.Header.Values(HeaderTenantName))

			_ = sandbox.SetDeadline(time.Now().Add(5 * time.Second))
			// Server-first bytes sent right after the 2xx must not be lost.
			banner := make([]byte, len("banner|"))
			_, err := io.ReadFull(sandbox, banner)
			require.NoError(t, err)
			require.Equal(t, "banner|", string(banner))

			payload := []byte("\x16\x03\x01opaque-tls-bytes")
			_, err = sandbox.Write(payload)
			require.NoError(t, err)
			echo := make([]byte, len(payload))
			_, err = io.ReadFull(sandbox, echo)
			require.NoError(t, err)
			require.Equal(t, payload, echo)
		})
	}
}

func TestRelayIgnoresConnectBodyFramingHeaders(t *testing.T) {
	cases := []struct {
		name        string
		connectResp string
		banner      string
	}{
		{
			name:        "content-length server-first",
			connectResp: "HTTP/1.1 200 Connection Established\r\nContent-Length: 5\r\n\r\nHELLO|PAYLOAD",
			banner:      "HELLO|PAYLOAD",
		},
		{
			name:        "content-length client-first",
			connectResp: "HTTP/1.1 200 Connection Established\r\nContent-Length: 5\r\n\r\n",
			banner:      "",
		},
		{
			name:        "chunked server-first",
			connectResp: "HTTP/1.1 200 Connection Established\r\nTransfer-Encoding: chunked\r\n\r\nHELLO|PAYLOAD",
			banner:      "HELLO|PAYLOAD",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, gw := newGateway(t, http.StatusOK, false)
			gw.connectResp = tc.connectResp
			f := newTestForwarder(t, srv, false, Identity{SandboxID: "sbx-1"})
			f.handshakeTimeout = 2 * time.Second
			sandbox, accepted := tcpPair(t)
			go f.handle(accepted)
			<-gw.requests

			_ = sandbox.SetDeadline(time.Now().Add(5 * time.Second))
			if tc.banner != "" {
				got := make([]byte, len(tc.banner))
				_, err := io.ReadFull(sandbox, got)
				require.NoError(t, err)
				require.Equal(t, tc.banner, string(got))
			}

			payload := []byte("\x16\x03\x01client-first-hello")
			_, err := sandbox.Write(payload)
			require.NoError(t, err)
			echo := make([]byte, len(payload))
			_, err = io.ReadFull(sandbox, echo)
			require.NoError(t, err)
			require.Equal(t, payload, echo)
		})
	}
}

func TestRelayUpstreamResetAbortsBothDirections(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\npartial")
		_ = rw.Flush()
		// Wait until the sandbox has received the initial bytes, then RST.
		buf := make([]byte, 4)
		_, _ = io.ReadFull(rw, buf)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)

	f := newTestForwarder(t, srv, false, Identity{SandboxID: "sbx-1"})
	sandbox, accepted := tcpPair(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.handle(accepted)
	}()

	_ = sandbox.SetDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len("partial"))
	_, err := io.ReadFull(sandbox, got)
	require.NoError(t, err)
	require.Equal(t, "partial", string(got))

	// Trigger the gateway RST while keeping the sandbox connection open.
	_, err = sandbox.Write([]byte("ping"))
	require.NoError(t, err)

	// relay must terminate without waiting for the sandbox to close.
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("relay blocked after upstream reset while sandbox stayed open")
	}

	// Sandbox must observe a connection error (RST), not a clean EOF.
	_, err = sandbox.Read(make([]byte, 1))
	require.Error(t, err)
	require.NotErrorIs(t, err, io.EOF)
}

func TestRelayPreservesHalfClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = rw.Flush()
		req, err := io.ReadAll(rw)
		if err != nil {
			return
		}
		_, _ = conn.Write(append([]byte("reply:"), req...))
	}))
	t.Cleanup(srv.Close)

	f := newTestForwarder(t, srv, false, Identity{SandboxID: "sbx-1"})
	sandbox, accepted := tcpPair(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.handle(accepted)
	}()

	_ = sandbox.SetDeadline(time.Now().Add(5 * time.Second))
	_, err := sandbox.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, sandbox.(*net.TCPConn).CloseWrite())

	reply, err := io.ReadAll(sandbox)
	require.NoError(t, err)
	require.Equal(t, "reply:hello", string(reply))

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not finish after clean half-close")
	}
}

func requireClosed(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := c.Read(make([]byte, 1))
	require.Error(t, err)
	var ne net.Error
	require.False(t, errors.As(err, &ne) && ne.Timeout(), "connection was not closed: %v", err)
}

func TestGatewayRejectionClosesClient(t *testing.T) {
	srv, gw := newGateway(t, http.StatusForbidden, false)
	f := newTestForwarder(t, srv, false, Identity{SandboxID: "sbx-1"})
	sandbox, accepted := tcpPair(t)
	go f.handle(accepted)
	<-gw.requests
	requireClosed(t, sandbox)
}

func TestGatewayDialFailureNeverDialsDirect(t *testing.T) {
	srv, _ := newGateway(t, http.StatusOK, false)
	f := newTestForwarder(t, srv, false, Identity{SandboxID: "sbx-1"})
	var dials atomic.Int32
	f.dialGateway = func(context.Context) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("gateway down")
	}
	sandbox, accepted := tcpPair(t)
	go f.handle(accepted)
	requireClosed(t, sandbox)
	require.Equal(t, int32(1), dials.Load())
}

func TestNonRoutableDestinationsRefused(t *testing.T) {
	srv, _ := newGateway(t, http.StatusOK, false)
	for _, target := range []string{"127.0.0.1:18082", "169.254.169.254:80", "224.0.0.251:5353", "0.0.0.0:80"} {
		t.Run(target, func(t *testing.T) {
			f := newTestForwarder(t, srv, false, Identity{SandboxID: "sbx-1"})
			f.originalDst = func(net.Conn) (netip.AddrPort, error) {
				return netip.MustParseAddrPort(target), nil
			}
			var dials atomic.Int32
			f.dialGateway = func(context.Context) (net.Conn, error) {
				dials.Add(1)
				return nil, errors.New("unexpected")
			}
			sandbox, accepted := tcpPair(t)
			go f.handle(accepted)
			requireClosed(t, sandbox)
			require.Zero(t, dials.Load())
		})
	}
}

func TestProbeGateway(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		srv, gw := newGateway(t, http.StatusOK, useTLS)
		f := newTestForwarder(t, srv, useTLS, Identity{SandboxID: "sbx-1"})
		f.SetResolveHost(func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(f.cfg.Host), netip.IPv6Loopback()}, nil
		})
		require.NoError(t, f.ProbeGateway(context.Background()))
		select {
		case <-gw.requests:
			t.Fatal("probe must not send CONNECT")
		default:
		}
	}

	// Untrusted TLS listener fails the probe like it would fail a tunnel.
	srv, _ := newGateway(t, http.StatusOK, true)
	f := newTestForwarder(t, srv, false, Identity{SandboxID: "sbx-1"})
	f.cfg.Scheme = "https"
	require.Error(t, f.ProbeGateway(context.Background()))

	srv.Close()
	require.Error(t, f.ProbeGateway(context.Background()))
}

func TestProbeGatewaySingleStackReturnsFirstTLSError(t *testing.T) {
	srv, _ := newGateway(t, http.StatusOK, true)
	f := newTestForwarder(t, srv, true, Identity{SandboxID: "sbx-1"})
	f.cfg.RootCAs = x509.NewCertPool()
	f.handshakeTimeout = 500 * time.Millisecond

	backup := netip.MustParseAddr("127.0.0.2")
	// The listen backlog allows TCP to connect while leaving TLS unanswered.
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: backup.AsSlice(), Port: f.cfg.Port})
	if errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Skipf("second IPv4 loopback address unavailable: %v", err)
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	f.SetResolveHost(func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr(f.cfg.Host), backup}, nil
	})

	var certErr x509.UnknownAuthorityError
	require.ErrorAs(t, f.ProbeGateway(t.Context()), &certErr)
	require.NoError(t, ln.SetDeadline(time.Now().Add(50*time.Millisecond)))
	conn, err := ln.AcceptTCP()
	if conn != nil {
		_ = conn.Close()
	}
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "probe must stop dialing after the first TCP success")
}

func TestDialGatewayUsesCustomResolveHost(t *testing.T) {
	srv, gw := newGateway(t, http.StatusOK, false)
	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	var resolvedHost string
	f, err := New(Config{
		Scheme:        "http",
		Host:          "gateway.isolated.invalid",
		Port:          port,
		Authorization: "Bearer tok",
		Identity:      Identity{SandboxID: "sbx-1"},
	})
	require.NoError(t, err)
	f.SetResolveHost(func(_ context.Context, host string) ([]netip.Addr, error) {
		resolvedHost = host
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	})
	f.originalDst = func(net.Conn) (netip.AddrPort, error) {
		return netip.MustParseAddrPort("203.0.113.10:443"), nil
	}

	require.NoError(t, f.ProbeGateway(context.Background()))
	require.Equal(t, "gateway.isolated.invalid", resolvedHost)

	sandbox, accepted := tcpPair(t)
	go f.handle(accepted)
	req := <-gw.requests
	require.Equal(t, "Bearer tok", req.Header.Get("Proxy-Authorization"))
	_ = sandbox.Close()
}

func dialTestAddrs(ctx context.Context, timeout time.Duration, ips []netip.Addr, port int,
	dial func(context.Context, string) (net.Conn, error),
) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	return dialResolvedAddrs(ctx, deadline, ips, port, dial, func(_ context.Context, conn net.Conn) (net.Conn, error) {
		return conn, nil
	})
}

func TestDialResolvedAddrsSharesDeadlineAcrossAddresses(t *testing.T) {
	c1, c2 := net.Pipe()
	t.Cleanup(func() {
		_ = c1.Close()
		_ = c2.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	var attempted []string
	conn, err := dialTestAddrs(
		ctx,
		5*time.Second,
		[]netip.Addr{netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("198.51.100.2")},
		3128,
		func(attemptCtx context.Context, addr string) (net.Conn, error) {
			attempted = append(attempted, addr)
			if addr == "198.51.100.1:3128" {
				// Simulate silent SYN drop blocking until this attempt's share expires.
				<-attemptCtx.Done()
				return nil, attemptCtx.Err()
			}
			return c1, nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, c1, conn)
	require.Equal(t, []string{"198.51.100.1:3128", "198.51.100.2:3128"}, attempted)

	// When all addresses silently drop SYNs, the final attempt must also be
	// bounded by dialTimeout rather than inheriting a longer parent context.
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer parentCancel()
	start := time.Now()
	_, err = dialTestAddrs(
		parentCtx,
		120*time.Millisecond,
		[]netip.Addr{netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("198.51.100.2")},
		3128,
		func(attemptCtx context.Context, _ string) (net.Conn, error) {
			<-attemptCtx.Done()
			return nil, attemptCtx.Err()
		},
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), time.Second, "all attempts must stay within dialTimeout")
}

func TestDialResolvedAddrsStaggersFamilies(t *testing.T) {
	const (
		primary = "198.51.100.1:3128"
		next4   = "198.51.100.2:3128"
		backup  = "[2001:db8::1]:3128"
		next6   = "[2001:db8::2]:3128"
	)
	dialErr := errors.New("dial failed")
	for _, tc := range []struct {
		name         string
		candidates   []string
		blackholes   []string
		winner       string
		budget       time.Duration
		winnerDelay  time.Duration
		holdPrimary  bool
		wantOrder    []string
		quickRefusal bool
		wantErr      error
	}{
		{
			name: "primary succeeds", candidates: []string{primary, backup}, winner: primary,
			budget: time.Second, wantOrder: []string{primary},
		},
		{
			name: "fast refusal opens both slots", candidates: []string{primary, next4, backup}, winner: next4,
			budget: 1400 * time.Millisecond, blackholes: []string{backup}, wantOrder: []string{primary, backup, next4}, quickRefusal: true,
		},
		{
			name: "last available candidate keeps shared budget", candidates: []string{primary, next4, backup}, winner: backup,
			budget: 1400 * time.Millisecond, winnerDelay: 900 * time.Millisecond, wantOrder: []string{primary, backup, next4}, quickRefusal: true,
		},
		{
			name: "starting the last candidate releases earlier slices", candidates: []string{primary, next4, backup, next6}, winner: backup,
			budget: 1400 * time.Millisecond, winnerDelay: 900 * time.Millisecond, wantOrder: []string{primary, backup, next4, next6}, quickRefusal: true,
		},
		{
			name: "short parent deadline", candidates: []string{primary, backup}, winner: backup,
			budget: 180 * time.Millisecond, holdPrimary: true, wantOrder: []string{primary, backup},
		},
		{
			name: "third candidate gets time", candidates: []string{primary, next4, backup}, winner: next4,
			budget: 1200 * time.Millisecond, blackholes: []string{primary, backup}, wantOrder: []string{primary, backup, next4},
		},
		{
			name: "all attempts time out", candidates: []string{primary, backup},
			budget: 900 * time.Millisecond, blackholes: []string{primary, backup}, wantOrder: []string{primary, backup},
			wantErr: context.DeadlineExceeded,
		},
		{
			name: "IPv6 first preserves the remaining order", candidates: []string{backup, next6, primary, next4}, winner: next4,
			budget: 1600 * time.Millisecond, blackholes: []string{backup}, wantOrder: []string{backup, primary, next6, next4},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ips := make([]netip.Addr, 0, len(tc.candidates))
			for _, addr := range tc.candidates {
				ip := netip.MustParseAddrPort(addr).Addr()
				if ip.Is4() {
					ip = netip.AddrFrom16(ip.As16())
				}
				ips = append(ips, ip)
			}
			snapshot := append([]netip.Addr(nil), ips...)
			winner, peer := net.Pipe()
			t.Cleanup(func() { _ = winner.Close(); _ = peer.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
			defer cancel()
			deadline, _ := ctx.Deadline()
			var mu sync.Mutex
			var order []string
			started := make(map[string]time.Time)
			var active, peak int
			backupStarted := make(chan struct{}, 1)
			conn, err := dialTestAddrs(ctx, 5*time.Second, ips, 3128, func(attemptCtx context.Context, addr string) (net.Conn, error) {
				mu.Lock()
				active++
				peak = max(peak, active)
				order = append(order, addr)
				started[addr] = time.Now()
				mu.Unlock()
				defer func() {
					mu.Lock()
					active--
					mu.Unlock()
				}()
				if tc.holdPrimary && addr == primary {
					// Suppress the failure result until the fallback timer starts the other family.
					select {
					case <-backupStarted:
					case <-ctx.Done():
					}
					return nil, dialErr
				}
				if tc.quickRefusal && addr == backup {
					backupStarted <- struct{}{}
				}
				if addr == tc.winner {
					if tc.holdPrimary {
						backupStarted <- struct{}{}
					}
					if tc.quickRefusal && addr == next4 {
						select {
						case <-backupStarted:
						case <-attemptCtx.Done():
							return nil, attemptCtx.Err()
						}
					}
					if tc.winnerDelay > 0 {
						select {
						case <-time.After(tc.winnerDelay):
						case <-attemptCtx.Done():
							return nil, attemptCtx.Err()
						}
					}
					return winner, nil
				}
				for _, blackhole := range tc.blackholes {
					if addr == blackhole {
						<-attemptCtx.Done()
						return nil, attemptCtx.Err()
					}
				}
				return nil, dialErr
			})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Nil(t, conn)
			} else {
				require.NoError(t, err)
				require.Same(t, winner, conn)
			}
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return active == 0
			}, time.Second, time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, snapshot, ips)
			if tc.quickRefusal {
				// Once the slots open, their workers can enter the dialer in either order.
				require.ElementsMatch(t, tc.wantOrder, order)
				require.Equal(t, tc.wantOrder[0], order[0])
			} else {
				require.Equal(t, tc.wantOrder, order)
			}
			require.LessOrEqual(t, peak, 2)
			for addr, start := range started {
				require.True(t, start.Before(deadline), "attempt to %s started after the total deadline", addr)
			}
			if tc.quickRefusal {
				require.Less(t, started[backup].Sub(started[primary]), gatewayFallbackDelay)
				require.Less(t, started[next4].Sub(started[primary]), gatewayFallbackDelay)
			}
			if tc.holdPrimary {
				require.Equal(t, 2, peak)
				require.GreaterOrEqual(t, started[backup].Sub(started[primary]), tc.budget/2-15*time.Millisecond)
			}
			if len(tc.blackholes) > 0 && !tc.quickRefusal {
				require.Equal(t, 2, peak)
				require.GreaterOrEqual(t, started[tc.wantOrder[1]].Sub(started[tc.wantOrder[0]]), gatewayFallbackDelay-15*time.Millisecond)
			}
		})
	}
}

func TestDialResolvedAddrsConnectionOwnership(t *testing.T) {
	for _, name := range []string{"simultaneous successes", "late loser", "parent canceled"} {
		t.Run(name, func(t *testing.T) {
			ips := []netip.Addr{netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("2001:db8::1")}
			primary, primaryPeer := net.Pipe()
			backup, backupPeer := net.Pipe()
			for _, c := range []net.Conn{primary, primaryPeer, backup, backupPeer} {
				t.Cleanup(func() { _ = c.Close() })
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan context.Context, len(ips))
			release := make(chan struct{})
			var releaseOnce sync.Once
			finish := func() { releaseOnce.Do(func() { close(release) }) }
			defer finish()
			type dialResult struct {
				net.Conn
				err error
			}
			done := make(chan dialResult, 1)
			go func() {
				conn, err := dialTestAddrs(ctx, 3*time.Second, ips, 3128, func(attemptCtx context.Context, addr string) (net.Conn, error) {
					started <- attemptCtx
					<-release
					if addr == "198.51.100.1:3128" {
						if name == "late loser" {
							<-attemptCtx.Done()
						}
						return primary, nil
					}
					return backup, nil
				})
				done <- dialResult{conn, err}
			}()
			await := func() context.Context {
				t.Helper()
				select {
				case attempt := <-started:
					return attempt
				case <-time.After(time.Second):
					t.Fatal("expected two staggered dials")
					return nil
				}
			}
			first, second := await(), await()
			if name == "parent canceled" {
				cancel()
			} else {
				finish()
			}
			var got dialResult
			select {
			case got = <-done:
			case <-time.After(time.Second):
				t.Fatal("dial did not return a result")
			}
			require.ErrorIs(t, first.Err(), context.Canceled)
			require.ErrorIs(t, second.Err(), context.Canceled)
			require.Empty(t, started)
			if name == "parent canceled" {
				require.ErrorIs(t, got.err, context.Canceled)
				require.Nil(t, got.Conn)
				finish()
				requireClosed(t, primaryPeer)
				requireClosed(t, backupPeer)
				return
			}
			require.NoError(t, got.err)
			winnerPeer, loserPeer := backupPeer, primaryPeer
			if name == "simultaneous successes" && got.Conn == primary {
				winnerPeer, loserPeer = primaryPeer, backupPeer
			} else {
				require.Same(t, backup, got.Conn)
			}
			requireClosed(t, loserPeer)
			require.NoError(t, winnerPeer.SetDeadline(time.Now().Add(time.Second)))
			written := make(chan error, 1)
			go func() { _, err := got.Write([]byte{'x'}); written <- err }()
			var data [1]byte
			_, err := io.ReadFull(winnerPeer, data[:])
			require.NoError(t, err)
			require.Equal(t, byte('x'), data[0])
			require.NoError(t, <-written)
		})
	}
}

func TestDialGatewayIncludesResolutionInDialTimeout(t *testing.T) {
	f, err := New(Config{
		Scheme:        "http",
		Host:          "slow-gateway.invalid",
		Port:          3128,
		Authorization: "Bearer tok",
		Identity:      Identity{SandboxID: "sbx-1"},
	})
	require.NoError(t, err)
	f.dialTimeout = 120 * time.Millisecond

	var resolveDeadline time.Time
	f.SetResolveHost(func(ctx context.Context, _ string) ([]netip.Addr, error) {
		var ok bool
		resolveDeadline, ok = ctx.Deadline()
		require.True(t, ok, "resolveHost must inherit dialTimeout deadline")
		select {
		case <-time.After(80 * time.Millisecond):
			return []netip.Addr{netip.MustParseAddr("198.51.100.1")}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	parentCtx, parentCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer parentCancel()
	start := time.Now()
	_, err = f.dialGatewayConn(parentCtx)
	require.Error(t, err)
	require.Less(t, resolveDeadline.Sub(start), 500*time.Millisecond, "resolveHost must be bounded by dialTimeout, not parentCtx")
	require.Less(t, time.Since(start), time.Second, "resolution + dial must stay within dialTimeout")
}
